/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ = Describe("Intent handshake", func() {
	const (
		skewKey  = "test_|-pillar_guard_intent_skew_|-INTENT_SKEW operator v2:608d99144d11f85d vm v2:e3b0c44298fc1c14_|-fail_without_changes"
		unverKey = "test_|-pillar_guard_intent_unverifiable_|-intent hash unverifiable_|-fail_without_changes"
	)
	var (
		ns         string
		vmName     string
		mock       *mockSaltClient
		reconciler *VirtualMachineReconciler
		req        reconcile.Request
	)

	BeforeEach(func() {
		ns = "intent-" + randomSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		makeSaltKeyConfig(ctx, ns)
		vmName = "vm-" + randomSuffix()
		mock = &mockSaltClient{}
		reconciler = newTestReconciler(mock)
		req = reconcile.Request{NamespacedName: types.NamespacedName{Name: vmName, Namespace: ns}}
	})

	setIntentHash := func(version string) {
		GinkgoHelper()
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-raas-creds", Namespace: ns}, s)).To(Succeed())
		p := client.MergeFrom(s.DeepCopy())
		s.Data["intentHash"] = []byte(version)
		Expect(k8sClient.Patch(ctx, s, p)).To(Succeed())
	}

	createVM := func(extra map[string]string) map[string]string {
		GinkgoHelper()
		annotations := mergeAnnotations(map[string]string{
			AnnotationManaged:   "true",
			AnnotationKeyStatus: "Accepted",
			AnnotationMinionID:  vmName,
			AnnotationRoles:     "web_server",
		}, extra)
		vm := makeVM(vmName, ns, annotations)
		vm.SetFinalizers([]string{saltFinalizer})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() {
			latest := &unstructured.Unstructured{}
			latest.SetGroupVersionKind(virtualMachineGVK)
			if err := k8sClient.Get(ctx, req.NamespacedName, latest); err == nil {
				p := client.MergeFrom(latest.DeepCopy())
				latest.SetFinalizers(nil)
				_ = k8sClient.Patch(ctx, latest, p)
				_ = k8sClient.Delete(ctx, latest)
			}
		})
		setVMStatus(ctx, vm, "Running", "10.0.0.5")
		return annotations
	}

	getAnnotations := func() map[string]string {
		GinkgoHelper()
		vm := &unstructured.Unstructured{}
		vm.SetGroupVersionKind(virtualMachineGVK)
		Expect(k8sClient.Get(ctx, req.NamespacedName, vm)).To(Succeed())
		return vm.GetAnnotations()
	}

	dispatched := map[string]string{
		AnnotationSaltStatus:      saltStatusHighstateDispatched,
		AnnotationHighstateJID:    "20261129120000000000",
		AnnotationHighstateStatus: "InProgress",
	}

	It("sends the VM's intent hash by default", func() {
		annotations := createVM(map[string]string{AnnotationSaltStatus: "PillarRefreshed"})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.IntentHashes).To(Equal([]string{computeIntentHash(annotations)}))
	})

	It("sends no hash when the connection sets intentHash off", func() {
		setIntentHash("off")
		createVM(map[string]string{AnnotationSaltStatus: "PillarRefreshed"})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.IntentHashes).To(Equal([]string{""}))
	})

	It("dispatches again after 120 s on a first skew and records when it started", func() {
		mock.FailedState = skewKey
		createVM(dispatched)
		before := time.Now().UTC().Add(-time.Second)

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(intentSkewRetry))
		got := getAnnotations()
		Expect(got[AnnotationSaltStatus]).To(Equal("PillarRefreshed"))
		Expect(got[AnnotationHighstateFailedStates]).To(Equal(skewKey))
		started, err := time.Parse(time.RFC3339, got[AnnotationHighstateTime])
		Expect(err).NotTo(HaveOccurred())
		Expect(started).To(BeTemporally(">=", before.Truncate(time.Second)))
		Expect(drainEvents(reconciler)).To(ContainElement(HavePrefix("Normal SaltIntentSkew ")))
	})

	It("keeps the start of a skew that is still inside the bound", func() {
		mock.FailedState = skewKey
		started := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339)
		createVM(mergeAnnotations(dispatched, map[string]string{
			AnnotationHighstateFailedCount:  "1",
			AnnotationHighstateFailedStates: skewKey,
			AnnotationHighstateTime:         started,
		}))

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(intentSkewRetry))
		got := getAnnotations()
		Expect(got[AnnotationSaltStatus]).To(Equal("PillarRefreshed"))
		Expect(got[AnnotationHighstateTime]).To(Equal(started))
	})

	It("fails with its own reason once a skew outlasts 10 minutes", func() {
		mock.FailedState = skewKey
		createVM(mergeAnnotations(dispatched, map[string]string{
			AnnotationHighstateFailedCount:  "1",
			AnnotationHighstateFailedStates: skewKey,
			AnnotationHighstateTime:         time.Now().UTC().Add(-11 * time.Minute).Format(time.RFC3339),
		}))

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(getAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/IntentSkewPersisted"))
		Expect(drainEvents(reconciler)).To(ContainElement(HavePrefix("Warning SaltIntentSkewPersisted ")))
	})

	It("does not count an earlier ordinary failure as the start of a skew", func() {
		mock.FailedState = skewKey
		createVM(mergeAnnotations(dispatched, map[string]string{
			AnnotationHighstateFailedCount:  "1",
			AnnotationHighstateFailedStates: "pkg_|-nginx_|-nginx_|-installed",
			AnnotationHighstateTime:         time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
		}))

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(getAnnotations()[AnnotationSaltStatus]).To(Equal("PillarRefreshed"))
	})

	It("fails at once when the guard cannot verify the hash", func() {
		mock.FailedState = unverKey
		createVM(dispatched)

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(getAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/IntentUnverifiable"))
		Expect(drainEvents(reconciler)).To(ContainElement(HavePrefix("Warning SaltIntentUnverifiable ")))
	})

	It("keeps an ordinary failed state an ordinary highstate failure", func() {
		mock.FailedState = "pkg_|-nginx_|-nginx_|-installed"
		createVM(dispatched)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(getAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Highstate"))
	})
})
