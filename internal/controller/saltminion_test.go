/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"maps"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

type staleCacheClient struct {
	client.Client
}

func (c staleCacheClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*saltv1alpha1.SaltMinion); ok {
		return apierrors.NewNotFound(saltv1alpha1.GroupVersion.WithResource("saltminions").GroupResource(), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func rawVM(key types.NamespacedName) *unstructured.Unstructured {
	GinkgoHelper()
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(virtualMachineGVK)
	Expect(apiClient.Get(ctx, key, vm)).To(Succeed())
	return vm
}

var _ = Describe("SaltMinion evidence record", func() {
	var (
		ns         string
		vmName     string
		mock       *mockSaltClient
		reconciler *VirtualMachineReconciler
		req        reconcile.Request
	)

	BeforeEach(func() {
		ns = newNamespace(ctx, "minion-")
		makeSaltKeyConfig(ctx, ns)
		setKeyAcceptance(ctx, ns, saltv1alpha1.KeyAcceptancePreseed)
		vmName = "sm-vm-" + randomSuffix()
		mock = &mockSaltClient{}
		reconciler = newTestReconciler(mock)
		req = reconcile.Request{NamespacedName: types.NamespacedName{Name: vmName, Namespace: ns}}
	})

	It("should keep the evidence in a SaltMinion owned by the VM and only the health on the VM", func() {
		vm := createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())

		m := minionOf(ctx, vmName, ns)
		Expect(m).NotTo(BeNil())
		Expect(m.Labels[LabelVMUID]).To(Equal(string(vm.GetUID())))
		Expect(m.OwnerReferences).To(BeEmpty())
		Expect(m.Finalizers).To(BeEmpty())
		Expect(m.Status.KeyStatus).To(Equal(keyStatusPreseeded))
		Expect(m.Status.MinionID).To(Equal(ns + "." + vmName))
		Expect(m.Status.PublicKeys).To(HaveLen(1))
		Expect(m.Status.Health).To(Equal("Progressing: key Preseeded, waiting for the Salt bootstrap"))

		raw := rawVM(req.NamespacedName).GetAnnotations()
		for k := range raw {
			Expect(isEvidence(k)).To(BeFalse(), "evidence key %s on the VM", k)
		}
		Expect(raw[AnnotationHealth]).To(Equal(m.Status.Health))
	})

	It("should ignore evidence annotations written on the VM itself", func() {
		vm := withGuestProbe(makeVM(vmName, ns, map[string]string{
			AnnotationManaged:    annotationTrue,
			AnnotationKeyStatus:  "Accepted",
			AnnotationMinionID:   vmName,
			AnnotationSaltStatus: "Ready",
			AnnotationReady:      annotationTrue,
		}))
		Expect(apiClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { _ = apiClient.Delete(ctx, vm) })

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(HaveLen(1))
		Expect(mock.Pings).To(BeZero())
		Expect(minionOf(ctx, vmName, ns).Status.KeyStatus).To(Equal(keyStatusPreseeded))
		Expect(rawVM(req.NamespacedName).GetAnnotations()[AnnotationHealth]).To(HavePrefix("Progressing:"))
	})

	DescribeTable("should replace, never trust, a SaltMinion the VM does not own",
		func(labels map[string]string) {
			stale := &saltv1alpha1.SaltMinion{ObjectMeta: metav1.ObjectMeta{
				Name: vmName, Namespace: ns, Labels: labels,
			}}
			Expect(apiClient.Create(ctx, stale)).To(Succeed())
			stale.Status = saltv1alpha1.SaltMinionStatus{
				KeyStatus: "Accepted", MinionID: vmName, MatchMethod: matchMethodPreseed,
				SaltStatus: "Ready", Ready: new(bool), PublicKeys: []string{testOldPub},
				AcceptedAt: &metav1.Time{Time: time.Now().Add(-time.Hour)},
			}
			Expect(apiClient.Status().Update(ctx, stale)).To(Succeed())
			vm := createManagedVM(ctx, vmName, ns, nil)

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.Preaccepted).To(HaveLen(1))
			m := minionOf(ctx, vmName, ns)
			Expect(m.UID).NotTo(Equal(stale.UID))
			Expect(m.Labels[LabelVMUID]).To(Equal(string(vm.GetUID())))
			Expect(m.Status.KeyStatus).To(Equal(keyStatusPreseeded))
			Expect(m.Status.SaltStatus).To(BeEmpty())
			Expect(m.Status.AcceptedAt).To(BeNil())
			Expect(m.Status.PublicKeys).To(HaveLen(1))
			Expect(m.Status.PublicKeys[0]).NotTo(Equal(testOldPub))
		},
		Entry("left by an earlier VM of the same name", map[string]string{
			LabelVMUID: "00000000-0000-0000-0000-000000000002",
		}),
		Entry("without an owner label", nil),
	)

	It("should read its own writes when the cache has not caught up", func() {
		reconciler.Client = staleCacheClient{Client: apiClient}
		reconciler.APIReader = apiClient
		createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(HaveLen(1))

		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(HaveLen(1))
		Expect(minionOf(ctx, vmName, ns).Status.PublicKeys).To(HaveLen(1))
	})

	It("should delete the key, release the VM, and delete the SaltMinion once the VM is gone", func() {
		vm := createManagedVM(ctx, vmName, ns, map[string]string{
			AnnotationKeyStatus: "Accepted", AnnotationMinionID: vmName, AnnotationMatchMethod: matchMethodPreseed,
			AnnotationMinionPublicKeys: `["pub-a"]`,
		})
		latest := rawVM(req.NamespacedName)
		p := client.MergeFrom(latest.DeepCopy())
		latest.SetFinalizers([]string{saltFinalizer})
		Expect(apiClient.Patch(ctx, latest, p)).To(Succeed())
		Expect(apiClient.Delete(ctx, vm)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.PubDeleted).To(Equal([]string{vmName + " pub-a"}))
		Expect(apiClient.Get(ctx, req.NamespacedName, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "vmoperator.vmware.com/v1alpha4", "kind": "VirtualMachine",
		}})).NotTo(Succeed())
		Expect(minionOf(ctx, vmName, ns)).NotTo(BeNil())

		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(minionOf(ctx, vmName, ns)).To(BeNil())
	})

	It("should release a deleted VM whose SaltMinion is gone", func() {
		vm := createManagedVM(ctx, vmName, ns, map[string]string{
			AnnotationKeyStatus: "Accepted", AnnotationMinionID: vmName, AnnotationMatchMethod: matchMethodPreseed,
			AnnotationMinionPublicKeys: `["pub-a"]`,
		})
		latest := rawVM(req.NamespacedName)
		p := client.MergeFrom(latest.DeepCopy())
		latest.SetFinalizers([]string{saltFinalizer})
		Expect(apiClient.Patch(ctx, latest, p)).To(Succeed())
		Expect(apiClient.Delete(ctx, minionOf(ctx, vmName, ns))).To(Succeed())
		Expect(apiClient.Delete(ctx, vm)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.PubDeleted).To(BeEmpty())
		Expect(apiClient.Get(ctx, req.NamespacedName, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "vmoperator.vmware.com/v1alpha4", "kind": "VirtualMachine",
		}})).NotTo(Succeed())
	})

	It("should delete the SaltMinion of a VM deleted while the operator did not act on it", func() {
		vm := createManagedVM(ctx, vmName, ns, map[string]string{
			AnnotationKeyStatus: "Accepted", AnnotationMinionID: vmName,
		})
		Expect(minionOf(ctx, vmName, ns)).NotTo(BeNil())
		Expect(apiClient.Delete(ctx, vm)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(minionOf(ctx, vmName, ns)).To(BeNil())
	})

	It("should keep the SaltMinion of a live VM when an orphan check finds it owned", func() {
		createManagedVM(ctx, vmName, ns, map[string]string{AnnotationKeyStatus: "Accepted", AnnotationMinionID: vmName})
		Expect(reconciler.deleteOrphanMinion(ctx, req.NamespacedName)).To(Succeed())
		Expect(minionOf(ctx, vmName, ns)).NotTo(BeNil())
	})

	It("should delete at start a SaltMinion whose VM went while the operator was down", func() {
		Expect(apiClient.Create(ctx, &saltv1alpha1.SaltMinion{ObjectMeta: metav1.ObjectMeta{
			Name: vmName, Namespace: ns, Labels: map[string]string{LabelVMUID: "00000000-0000-0000-0000-000000000003"},
		}})).To(Succeed())
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:                 scheme.Scheme,
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		r := newTestReconciler(mock)
		r.Client = mgr.GetClient()
		r.APIReader = mgr.GetAPIReader()
		r.Recorder = &record.FakeRecorder{}
		Expect(r.SetupWithManager(mgr)).To(Succeed())
		mgrCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		Eventually(func() *saltv1alpha1.SaltMinion { return minionOf(ctx, vmName, ns) }, 30*time.Second).Should(BeNil())
	})

	It("should not write the VM or the SaltMinion on a pass that changes nothing", func() {
		createManagedVM(ctx, vmName, ns, nil)
		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		vmVersion := rawVM(req.NamespacedName).GetResourceVersion()
		minionVersion := minionOf(ctx, vmName, ns).ResourceVersion

		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(rawVM(req.NamespacedName).GetResourceVersion()).To(Equal(vmVersion))
		Expect(minionOf(ctx, vmName, ns).ResourceVersion).To(Equal(minionVersion))
	})

	It("should let the update filter ignore a health change on the VM", func() {
		vm := createManagedVM(ctx, vmName, ns, nil)
		changed := vm.DeepCopy()
		changed.SetAnnotations(mergeAnnotations(vm.GetAnnotations(), map[string]string{AnnotationHealth: "Healthy: x"}))
		Expect(ownWritesOnly(vm, changed)).To(BeTrue())
		Expect(computeIntentHash(vm.GetAnnotations())).To(Equal(computeIntentHash(changed.GetAnnotations())))
	})
})

func TestEvidenceRoundTrip(t *testing.T) {
	in := map[string]string{
		AnnotationMinionID:              "vm-1",
		AnnotationMatchMethod:           "preseed",
		AnnotationKeyStatus:             "Accepted",
		AnnotationAcceptedAt:            "2026-11-12T10:00:00Z",
		AnnotationKeyCleared:            "true",
		AnnotationMinionPublicKeys:      `["a","b"]`,
		AnnotationStaleKeySince:         "2026-11-12T09:00:00Z",
		AnnotationSaltStatus:            "Ready",
		AnnotationReady:                 "false",
		AnnotationRolesHash:             "h1",
		AnnotationHighstateJID:          "j1",
		AnnotationHighstateStatus:       "Success",
		AnnotationHighstateTime:         "2026-11-12T11:00:00Z",
		AnnotationHighstateFailedCount:  "0",
		AnnotationHighstateFailedStates: "",
		AnnotationProbeJID:              "p1",
		AnnotationPendingStep:           `{"fun":"test.ping","jid":"j2","at":"2026-11-12T12:00:00Z","masterSeen":"m"}`,
		AnnotationRetryHandled:          "r1",
		AnnotationBulkRetryHandled:      "b1",
	}
	s, err := fromEvidence(in)
	if err != nil {
		t.Fatal(err)
	}
	out := toEvidence(s)
	if !maps.Equal(in, out) {
		t.Errorf("round trip changed the evidence:\n in  %v\n out %v", in, out)
	}
	for k := range in {
		if !isEvidence(k) {
			t.Errorf("%s is not routed to the SaltMinion", k)
		}
	}
	if _, err := fromEvidence(map[string]string{AnnotationAcceptedAt: "yesterday"}); err == nil {
		t.Error("a malformed time must be refused")
	}
}

func TestSaltHealth(t *testing.T) {
	for _, tc := range []struct {
		evidence map[string]string
		want     string
	}{
		{nil, "Progressing: waiting for Salt key acceptance"},
		{map[string]string{AnnotationKeyStatus: "Preseeded"}, "Progressing: key Preseeded, waiting for the Salt bootstrap"},
		{map[string]string{AnnotationKeyStatus: "Accepted", AnnotationSaltStatus: "Pinged"}, "Progressing: Salt bootstrap at Pinged"},
		{map[string]string{AnnotationKeyStatus: "Failed"}, "Degraded: Salt key acceptance failed"},
		{map[string]string{AnnotationKeyStatus: "Failed", AnnotationStaleKeySince: "2026-11-12T09:00:00Z"},
			"Degraded: the Salt master has another accepted key for the minion ID"},
		{map[string]string{AnnotationKeyStatus: "DeleteFailed"}, "Degraded: Salt key deletion failed"},
		{map[string]string{AnnotationKeyStatus: "Accepted", AnnotationSaltStatus: "Failed/Ping"},
			"Degraded: Salt management failed at step Failed/Ping"},
		{map[string]string{AnnotationKeyStatus: "Accepted", AnnotationHighstateStatus: "Failed", AnnotationHighstateFailedStates: "a,b"},
			"Degraded: highstate failed: a,b"},
		{map[string]string{AnnotationKeyStatus: "Accepted", AnnotationHighstateStatus: "Success", AnnotationHighstateFailedCount: "2"},
			"Degraded: 2 state(s) failed in the last highstate"},
		{map[string]string{AnnotationKeyStatus: "Accepted", AnnotationReady: "true", AnnotationHighstateStatus: "Success",
			AnnotationHighstateFailedCount: "0"}, "Healthy: highstate succeeded"},
		{map[string]string{AnnotationKeyStatus: "Accepted", AnnotationReady: "false", AnnotationHighstateStatus: "Success",
			AnnotationSaltStatus: "HighstateDispatched"}, "Progressing: Salt bootstrap at HighstateDispatched"},
	} {
		if got := saltHealth(tc.evidence); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.evidence, got, tc.want)
		}
	}
	long := map[string]string{AnnotationHighstateStatus: "Failed", AnnotationKeyStatus: "Accepted",
		AnnotationHighstateFailedStates: string(make([]byte, 2000))}
	if len(saltHealth(long)) != maxHealthLength {
		t.Error("health must be capped")
	}
}
