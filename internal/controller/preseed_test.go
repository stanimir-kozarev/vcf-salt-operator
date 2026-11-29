/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

const (
	testOldPub  = "-----BEGIN PUBLIC KEY-----\nb2xk\n-----END PUBLIC KEY-----\n"
	testOldPriv = "-----BEGIN RSA PRIVATE KEY-----\nb2xk\n-----END RSA PRIVATE KEY-----\n"
)

func testMasterPubKey() string {
	GinkgoHelper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

var sharedMasterPub = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
})

func newNamespace(ctx context.Context, prefix string) string {
	GinkgoHelper()
	name := prefix + randomSuffix()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	Expect(k8sClient.Create(ctx, ns)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
	return name
}

func setKeyAcceptance(ctx context.Context, namespace, mode string) {
	GinkgoHelper()
	cfg := &saltv1alpha1.SaltKeyConfig{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-config", Namespace: namespace}, cfg)).To(Succeed())
	patch := client.MergeFrom(cfg.DeepCopy())
	cfg.Spec.KeyAcceptance = mode
	Expect(k8sClient.Patch(ctx, cfg, patch)).To(Succeed())
}

func setAcceptTimeout(ctx context.Context, namespace, timeout string) {
	GinkgoHelper()
	cfg := &saltv1alpha1.SaltKeyConfig{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-config", Namespace: namespace}, cfg)).To(Succeed())
	patch := client.MergeFrom(cfg.DeepCopy())
	cfg.Spec.AcceptTimeout = timeout
	Expect(k8sClient.Patch(ctx, cfg, patch)).To(Succeed())
}

func setGuestProbe(ctx context.Context, key types.NamespacedName, guestInfoKey string) {
	GinkgoHelper()
	vm := getVM(ctx, key)
	patch := client.MergeFrom(vm.DeepCopy())
	Expect(unstructured.SetNestedSlice(vm.Object, []any{map[string]any{"key": guestInfoKey}},
		"spec", "readinessProbe", "guestInfo")).To(Succeed())
	Expect(k8sClient.Patch(ctx, vm, patch)).To(Succeed())
}

func withGuestProbe(vm *unstructured.Unstructured) *unstructured.Unstructured {
	GinkgoHelper()
	Expect(unstructured.SetNestedSlice(vm.Object, []any{map[string]any{"key": guestSignalKey}},
		"spec", "readinessProbe", "guestInfo")).To(Succeed())
	return vm
}

func setReadyCondition(ctx context.Context, key types.NamespacedName, status string) {
	GinkgoHelper()
	setCondition(ctx, key, map[string]any{"type": "Ready", "status": status})
}

func setCreatedCondition(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	setCondition(ctx, key, createdCondition())
}

func setCondition(ctx context.Context, key types.NamespacedName, cond map[string]any) {
	GinkgoHelper()
	vm := getVM(ctx, key)
	conds, _, _ := unstructured.NestedSlice(vm.Object, "status", "conditions")
	conds = slices.DeleteFunc(conds, func(c any) bool {
		m, ok := c.(map[string]any)
		return ok && m["type"] == cond["type"]
	})
	Expect(unstructured.SetNestedSlice(vm.Object, append(conds, cond), "status", "conditions")).To(Succeed())
	Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())
}

func createManagedVM(ctx context.Context, name, namespace string, annotations map[string]string) *unstructured.Unstructured {
	GinkgoHelper()
	vm := withGuestProbe(makeVM(name, namespace, mergeAnnotations(map[string]string{AnnotationManaged: "true"}, annotations)))
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	DeferCleanup(func() {
		latest := &unstructured.Unstructured{}
		latest.SetGroupVersionKind(virtualMachineGVK)
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), latest); err == nil {
			p := client.MergeFrom(latest.DeepCopy())
			latest.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, latest, p)
			_ = k8sClient.Delete(ctx, latest)
		}
	})
	return vm
}

func getVM(ctx context.Context, key types.NamespacedName) *unstructured.Unstructured {
	GinkgoHelper()
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(virtualMachineGVK)
	Expect(k8sClient.Get(ctx, key, vm)).To(Succeed())
	return vm
}

func drainEvents(r *VirtualMachineReconciler) []string {
	var out []string
	events := r.Recorder.(*record.FakeRecorder).Events
	for {
		select {
		case e := <-events:
			out = append(out, e)
		default:
			return out
		}
	}
}

var _ = Describe("Preseed key acceptance", func() {
	var (
		ns         string
		vmName     string
		minionID   string
		mock       *mockSaltClient
		reconciler *VirtualMachineReconciler
		req        reconcile.Request
		secretKey  types.NamespacedName
	)

	BeforeEach(func() {
		ns = newNamespace(ctx, "preseed-")
		makeSaltKeyConfig(ctx, ns)
		setKeyAcceptance(ctx, ns, saltv1alpha1.KeyAcceptancePreseed)
		setAcceptTimeout(ctx, ns, "10m")
		vmName = "pre-vm-" + randomSuffix()
		minionID = ns + "." + vmName
		mock = &mockSaltClient{}
		reconciler = newTestReconciler(mock)
		req = reconcile.Request{NamespacedName: types.NamespacedName{Name: vmName, Namespace: ns}}
		secretKey = types.NamespacedName{Name: vmName + bootstrapSecretSuffix, Namespace: ns}
	})

	sentKeys := func() []string {
		GinkgoHelper()
		var keys []string
		Expect(json.Unmarshal([]byte(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationMinionPublicKeys]), &keys)).To(Succeed())
		return keys
	}

	keyBits := func(secret *corev1.Secret) int {
		GinkgoHelper()
		block, _ := pem.Decode(secret.Data["minion.pem"])
		Expect(block).NotTo(BeNil())
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		Expect(err).NotTo(HaveOccurred())
		return key.N.BitLen()
	}

	It("should generate the key at the configured size", func() {
		reconciler.MinionKeyBits = 4096
		createManagedVM(ctx, vmName, ns, nil)
		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(keyBits(secret)).To(Equal(4096))
	})

	It("should generate the key and write the bootstrap Secret before the VM runs", func() {
		vm := createManagedVM(ctx, vmName, ns, nil)

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(mock.AcceptedKeys).To(BeEmpty())
		Expect(mock.Pings).To(BeZero())

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(secret.Data).To(HaveLen(4))
		Expect(string(secret.Data["minion.pem"])).To(HavePrefix("-----BEGIN RSA PRIVATE KEY-----"))
		Expect(keyBits(secret)).To(Equal(3072))
		Expect(string(secret.Data["minion.pub"])).To(HavePrefix("-----BEGIN PUBLIC KEY-----"))
		Expect(string(secret.Data["minion_master.pub"])).To(Equal(sharedMasterPub()))
		Expect(string(secret.Data["minion_id"])).To(Equal(minionID))
		Expect(mock.Preaccepted).To(Equal([]string{minionID + " " + string(secret.Data["minion.pub"])}))
		Expect(sentKeys()).To(Equal([]string{string(secret.Data["minion.pub"])}))
		Expect(drainEvents(reconciler)).To(ContainElement(And(
			HavePrefix("Normal SaltKeyPreseeded "), HaveSuffix("(JID: jid-preaccept)"))))
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(secret.OwnerReferences[0].UID).To(Equal(vm.GetUID()))
		Expect(secret.OwnerReferences[0].Kind).To(Equal("VirtualMachine"))

		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(updated.GetAnnotations()[AnnotationMinionID]).To(Equal(minionID))
		Expect(updated.GetAnnotations()[AnnotationMatchMethod]).To(Equal(matchMethodPreseed))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationAcceptedAt))
		Expect(updated.GetFinalizers()).To(ContainElement(saltFinalizer))
	})

	It("should wait for the preseeded VM to run without generating another key", func() {
		createManagedVM(ctx, vmName, ns, map[string]string{
			AnnotationKeyStatus: keyStatusPreseeded,
			AnnotationMinionID:  vmName,
		})

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
	})

	It("should mark the key Accepted once the preseeded VM runs, starting the bootstrap clock then", func() {
		vm := createManagedVM(ctx, vmName, ns, map[string]string{
			AnnotationKeyStatus: keyStatusPreseeded,
			AnnotationMinionID:  vmName,
		})
		setVMStatus(ctx, vm, "Running", "10.0.0.9")

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(mock.AcceptedKeys).To(BeEmpty())

		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal("Accepted"))
		Expect(updated.GetAnnotations()[AnnotationAcceptedAt]).NotTo(BeEmpty())
	})

	It("should adopt a VM whose key discovery already accepted, without a new key or Secret", func() {
		vm := createManagedVM(ctx, vmName, ns, map[string]string{
			AnnotationKeyStatus:   "Accepted",
			AnnotationMinionID:    vmName,
			AnnotationMatchMethod: "name",
		})
		setVMStatus(ctx, vm, "Running", "10.0.0.9")

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationMatchMethod]).To(Equal("name"))
	})

	It("should pin the master key from the RaaS connection without reading it from the master", func() {
		key := testMasterPubKey()
		creds := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-raas-creds", Namespace: ns}, creds)).To(Succeed())
		creds.Data["masterPublicKey"] = []byte(key)
		Expect(k8sClient.Update(ctx, creds)).To(Succeed())
		createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion_master.pub"])).To(Equal(key))
	})

	It("should generate no key when the RaaS connection has no masterPublicKey", func() {
		creds := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-raas-creds", Namespace: ns}, creds)).To(Succeed())
		delete(creds.Data, "masterPublicKey")
		Expect(k8sClient.Update(ctx, creds)).To(Succeed())
		createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).To(MatchError(ContainSubstring("keyAcceptance preseed needs masterPublicKey")))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationMinionPublicKeys))
	})

	It("should generate no key for a VM without the guest probe until the probe is added", func() {
		vm := makeVM(vmName, ns, map[string]string{AnnotationManaged: "true"})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() {
			latest := getVM(ctx, req.NamespacedName)
			p := client.MergeFrom(latest.DeepCopy())
			latest.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, latest, p)
			_ = k8sClient.Delete(ctx, latest)
		})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusFailed))
		Expect(drainEvents(reconciler)).To(ContainElement(And(
			HavePrefix("Warning SaltGuestProbeMissing "), ContainSubstring("spec.readinessProbe.guestInfo"),
			ContainSubstring("keyAcceptance: discovery"))))

		setGuestProbe(ctx, req.NamespacedName, guestSignalKey)
		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, secretKey, &corev1.Secret{})).To(Succeed())
		Expect(mock.Preaccepted).To(HaveLen(1))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
	})

	It("should resend the key it already wrote when the key job failed, never a new one", func() {
		mock.PreacceptErr = errors.New("no RaaS job is readable by this account")
		createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).To(MatchError(ContainSubstring("no RaaS job")))
		first := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, first)).To(Succeed())
		vm := getVM(ctx, req.NamespacedName)
		Expect(vm.GetAnnotations()).NotTo(HaveKey(AnnotationKeyStatus))
		Expect(vm.GetFinalizers()).To(ContainElement(saltFinalizer))
		Expect(sentKeys()).To(Equal([]string{string(first.Data["minion.pub"])}))

		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).To(MatchError(ContainSubstring("no RaaS job")))

		mock.PreacceptErr = nil
		mock.KeyStateList = []string{"accepted"}
		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		second := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, second)).To(Succeed())
		Expect(second.Data).To(Equal(first.Data))
		Expect(second.ResourceVersion).To(Equal(first.ResourceVersion))
		Expect(mock.Preaccepted).To(Equal([]string{minionID + " " + string(first.Data["minion.pub"])}))
		Expect(sentKeys()).To(Equal([]string{string(first.Data["minion.pub"])}))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
	})

	It("should wait, fail without a key, and continue by itself once the accepted key is gone", func() {
		mock.KeyStateList = []string{"accepted"}
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretKey.Name,
				Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "vmoperator.vmware.com/v1alpha4", Kind: "VirtualMachine",
					Name: vmName, UID: "00000000-0000-0000-0000-000000000001",
				}},
			},
			Data: map[string][]byte{
				"minion.pem": []byte(testOldPriv), "minion.pub": []byte(testOldPub), "minion_id": []byte(minionID),
			},
		})).To(Succeed())
		vm := createManagedVM(ctx, vmName, ns, nil)

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationStaleKeySince]).NotTo(BeEmpty())
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationKeyStatus))
		Expect(drainEvents(reconciler)).To(BeEmpty())

		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		updated = getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationKeyStatus))

		patch := client.MergeFrom(updated.DeepCopy())
		updated.SetAnnotations(mergeAnnotations(updated.GetAnnotations(), map[string]string{
			AnnotationStaleKeySince: time.Now().Add(-staleKeyGrace - time.Second).UTC().Format(time.RFC3339),
		}))
		Expect(k8sClient.Patch(ctx, updated, patch)).To(Succeed())

		result, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(staleKeyRecheck))
		updated = getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusFailed))
		Expect(updated.GetAnnotations()[AnnotationMatchMethod]).To(Equal(matchMethodPreseed))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationMinionID))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationKeyCleared))
		Expect(updated.GetFinalizers()).NotTo(ContainElement(saltFinalizer))
		Expect(drainEvents(reconciler)).To(ContainElement(SatisfyAll(
			HavePrefix("Warning SaltKeyConflict "), ContainSubstring("rename the VM"),
			ContainSubstring("salt-key -d "+minionID))))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal(bootstrapKeyCleared))
		Expect(string(secret.Data["minion.pub"])).To(Equal(bootstrapKeyCleared))
		Expect(string(secret.Data["minion_id"])).To(Equal(minionID))

		result, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(staleKeyRecheck))
		Expect(drainEvents(reconciler)).To(BeEmpty())
		Expect(mock.Preaccepted).To(BeEmpty())

		mock.KeyStateErr = errors.New("key_state: HTTP 500")
		result, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(staleKeyRecheck))
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusFailed))

		mock.KeyStateErr = nil
		mock.KeyStateList = nil
		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(HaveLen(1))
		updated = getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationStaleKeySince))
		Expect(drainEvents(reconciler)).To(ContainElement(HavePrefix("Normal SaltKeyConflictResolved ")))
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(HavePrefix("-----BEGIN RSA PRIVATE KEY-----"))
		Expect(secret.OwnerReferences[0].UID).To(Equal(vm.GetUID()))
	})

	runningWithAcceptedKey := func(ip string) {
		GinkgoHelper()
		mock.KeyStateList = []string{"accepted"}
		mock.MinionIPList = []string{"127.0.0.1", "10.0.0.5"}
		vm := createManagedVM(ctx, vmName, ns, nil)
		setVMStatus(ctx, vm, "Running", ip)
	}

	backdateStaleKey := func() {
		GinkgoHelper()
		updated := getVM(ctx, req.NamespacedName)
		patch := client.MergeFrom(updated.DeepCopy())
		updated.SetAnnotations(mergeAnnotations(updated.GetAnnotations(), map[string]string{
			AnnotationStaleKeySince: time.Now().Add(-staleKeyGrace - time.Second).UTC().Format(time.RFC3339),
		}))
		Expect(k8sClient.Patch(ctx, updated, patch)).To(Succeed())
	}

	It("should take over a running VM whose record was lost, without a new key", func() {
		runningWithAcceptedKey("10.0.0.5")

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationStaleKeySince]).NotTo(BeEmpty())
		Expect(mock.Pings).To(Equal(0))

		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(1))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationKeyStatus))

		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusAccepted))
		Expect(updated.GetAnnotations()[AnnotationMinionID]).To(Equal(minionID))
		Expect(updated.GetAnnotations()[AnnotationMatchMethod]).To(Equal(matchMethodPreseed))
		Expect(updated.GetAnnotations()).To(HaveKey(AnnotationAcceptedAt))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationStaleKeySince))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationProbeJID))
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		events := drainEvents(reconciler)
		Expect(events).To(ContainElement(SatisfyAll(
			HavePrefix("Normal SaltMinionReadopted "), ContainSubstring("10.0.0.5"), ContainSubstring("jid-ping"))))
		Expect(events).NotTo(ContainElement(HavePrefix("Warning SaltKeyConflict ")))
	})

	It("should not report a second key clear after taking a VM over", func() {
		runningWithAcceptedKey("10.0.0.5")
		for range 3 {
			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyCleared]).To(Equal(annotationTrue))
		Expect(drainEvents(reconciler)).To(ContainElement(SatisfyAll(
			HavePrefix("Normal SaltMinionReadopted "), ContainSubstring(vmName+bootstrapSecretSuffix))))

		setGuestProbe(ctx, req.NamespacedName, guestSignalKey)
		setReadyCondition(ctx, req.NamespacedName, "True")
		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(drainEvents(reconciler)).NotTo(ContainElement(ContainSubstring("SaltKeyCleared")))
	})

	DescribeTable("should keep the conflict when a check for taking the minion over fails",
		func(setup func()) {
			runningWithAcceptedKey("10.0.0.5")
			setup()
			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			backdateStaleKey()
			for range 2 {
				_, err = reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
			}
			updated := getVM(ctx, req.NamespacedName)
			Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusFailed))
			Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationMinionID))
			Expect(mock.Preaccepted).To(BeEmpty())
			events := drainEvents(reconciler)
			Expect(events).To(ContainElement(SatisfyAll(
				HavePrefix("Warning SaltKeyConflict "), ContainSubstring("lost its SaltMinion record"))))
			Expect(events).NotTo(ContainElement(HavePrefix("Normal SaltMinionReadopted ")))
		},
		Entry("the minion does not answer", func() { mock.PingFails = true }),
		Entry("the minion reports another IP", func() { mock.MinionIPList = []string{"10.0.0.9"} }),
		Entry("the minion's IPs cannot be read", func() { mock.MinionIPErr = errors.New("minion_cache: HTTP 500") }),
		Entry("the VM has no IP", func() {
			vm := getVM(ctx, req.NamespacedName)
			setVMStatus(ctx, vm, "Running", "")
		}),
	)

	It("should take over a VM whose record was lost while another namespace has a VM of the same name", func() {
		runningWithAcceptedKey("10.0.0.5")
		other := newNamespace(ctx, "preseed-twin-")
		Expect(k8sClient.Create(ctx, makeVM(vmName, other, nil))).To(Succeed())
		for range 3 {
			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusAccepted))
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(drainEvents(reconciler)).To(ContainElement(HavePrefix("Normal SaltMinionReadopted ")))
	})

	It("should take over a VM in conflict once its minion answers", func() {
		runningWithAcceptedKey("10.0.0.5")
		mock.PingFails = true
		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		backdateStaleKey()
		for range 2 {
			_, err = reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusFailed))

		mock.PingFails = false
		for range 2 {
			_, err = reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusAccepted))
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(drainEvents(reconciler)).To(ContainElement(HavePrefix("Normal SaltMinionReadopted ")))
	})

	It("should preseed when an accepted key for the minion ID goes away within the grace period", func() {
		mock.KeyStateList = []string{"accepted"}
		createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(BeEmpty())

		mock.KeyStateList = nil
		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(HaveLen(1))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationStaleKeySince))
	})

	It("should preseed when the key state cannot be read", func() {
		mock.KeyStateErr = errors.New("key_state: HTTP 500")
		createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(HaveLen(1))
	})

	It("should give VMs of the same name in two namespaces their own minion IDs", func() {
		otherNS := newNamespace(ctx, "other-")
		makeSaltKeyConfig(ctx, otherNS)
		setKeyAcceptance(ctx, otherNS, saltv1alpha1.KeyAcceptancePreseed)
		createManagedVM(ctx, vmName, otherNS, nil)
		createManagedVM(ctx, vmName, ns, nil)

		otherReq := reconcile.Request{NamespacedName: types.NamespacedName{Name: vmName, Namespace: otherNS}}
		_, err := reconcileStep(ctx, reconciler, otherReq)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())

		Expect(mock.Preaccepted).To(HaveLen(2))
		Expect(mock.Preaccepted[0]).To(HavePrefix(otherNS + "." + vmName + " "))
		Expect(mock.Preaccepted[1]).To(HavePrefix(minionID + " "))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(getVM(ctx, otherReq.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		for _, e := range drainEvents(reconciler) {
			Expect(e).NotTo(ContainSubstring("SaltMinionIDInUse"))
			if !strings.Contains(e, otherNS+"."+vmName) {
				Expect(e).NotTo(ContainSubstring(otherNS))
			}
		}
	})

	DescribeTable("should generate no key for a VM whose name is not a DNS label",
		func(name string) {
			bad := types.NamespacedName{Name: name, Namespace: ns}
			createManagedVM(ctx, name, ns, nil)
			result, err := reconcileStep(ctx, reconciler, reconcile.Request{NamespacedName: bad})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
			Expect(mock.Preaccepted).To(BeEmpty())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
				types.NamespacedName{Name: name + bootstrapSecretSuffix, Namespace: ns}, &corev1.Secret{}))).To(BeTrue())
			Expect(getVM(ctx, bad).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusFailed))
			Expect(drainEvents(reconciler)).To(ContainElement(SatisfyAll(
				HavePrefix("Warning SaltVMNameInvalid "), ContainSubstring(name))))
		},
		Entry("a dot", "web.01"),
		Entry("longer than 63 characters", "vm-"+strings.Repeat("a", 61)),
	)

	It("should overwrite a stale bootstrap Secret left by an earlier VM of the same name", func() {
		stale := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretKey.Name,
				Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "vmoperator.vmware.com/v1alpha4", Kind: "VirtualMachine",
					Name: vmName, UID: "00000000-0000-0000-0000-000000000001",
				}},
			},
			Data: map[string][]byte{"minion.pem": []byte(testOldPriv), "minion.pub": []byte(testOldPub)},
		}
		Expect(k8sClient.Create(ctx, stale)).To(Succeed())
		vm := createManagedVM(ctx, vmName, ns, nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(HavePrefix("-----BEGIN RSA PRIVATE KEY-----"))
		Expect(string(secret.Data["minion.pub"])).NotTo(Equal(testOldPub))
		Expect(secret.OwnerReferences[0].UID).To(Equal(vm.GetUID()))
	})

	pingReadyVM := func(annotations map[string]string) {
		GinkgoHelper()
		vm := createManagedVM(ctx, vmName, ns, mergeAnnotations(map[string]string{
			AnnotationKeyStatus:  "Accepted",
			AnnotationMinionID:   vmName,
			AnnotationAcceptedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		}, annotations))
		setVMStatus(ctx, vm, "Running", "10.0.0.9")
	}

	bootstrapData := func() map[string][]byte {
		return map[string][]byte{
			"minion.pem":        []byte("priv-" + vmName),
			"minion.pub":        []byte("pub-" + vmName),
			"minion_master.pub": []byte("master-written-at-preseed"),
			"minion_id":         []byte(vmName),
		}
	}
	createBootstrapSecret := func() {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretKey.Name, Namespace: secretKey.Namespace},
			Data:       bootstrapData(),
		})).To(Succeed())
	}

	It("should not wait inside the reconcile for the first ping's answer, and retry after the step limit", func() {
		mock.Unanswered = true
		pingReadyVM(map[string]string{AnnotationAcceptedAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)})

		for range 2 {
			result, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(stepPollInterval))
		}
		Expect(mock.Pings).To(Equal(1))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(BeEmpty())
		raw := updated.GetAnnotations()[AnnotationPendingStep]
		Expect(raw).To(ContainSubstring(`"fun":"test.ping"`))
		Expect(drainEvents(reconciler)).To(BeEmpty())

		var step pendingStep
		Expect(json.Unmarshal([]byte(raw), &step)).To(Succeed())
		step.At = time.Now().Add(-postAcceptStepTimeout - time.Second).UTC().Format(time.RFC3339)
		backdated, _ := json.Marshal(step)
		patch := client.MergeFrom(updated.DeepCopy())
		updated.SetAnnotations(mergeAnnotations(updated.GetAnnotations(), map[string]string{AnnotationPendingStep: string(backdated)}))
		Expect(k8sClient.Patch(ctx, updated, patch)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(60 * time.Second))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationPendingStep))
		Expect(drainEvents(reconciler)).To(ContainElement(SatisfyAll(
			ContainSubstring("SaltPingRetry"), ContainSubstring("no answer within 2m0s"), ContainSubstring("jid-ping"))))

		_, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(2))
	})

	It("should replace only the key pair in the bootstrap Secret after the first ping", func() {
		createBootstrapSecret()
		pingReadyVM(map[string]string{AnnotationMatchMethod: matchMethodPreseed})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(1))

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(secret.Data).To(Equal(map[string][]byte{
			"minion.pem":        []byte(bootstrapKeyCleared),
			"minion.pub":        []byte(bootstrapKeyCleared),
			"minion_master.pub": []byte("master-written-at-preseed"),
			"minion_id":         []byte(vmName),
		}))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("Pinged"))
		Expect(updated.GetAnnotations()[AnnotationKeyCleared]).To(Equal(annotationTrue))
		events := drainEvents(reconciler)
		Expect(events).To(ContainElement(And(
			ContainSubstring("SaltKeyCleared"), ContainSubstring("after the first ping"))))
		Expect(events).To(ContainElement(And(
			HavePrefix("Normal SaltPingSucceeded "), HaveSuffix("(JID: jid-ping)"))))
	})

	It("should not write the Secret again on a later ping", func() {
		pingReadyVM(map[string]string{
			AnnotationMatchMethod: matchMethodPreseed,
			AnnotationKeyCleared:  annotationTrue,
		})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(1))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		Expect(drainEvents(reconciler)).NotTo(ContainElement(ContainSubstring("SaltKeyCleared")))
	})

	It("should mark a VM whose bootstrap Secret is gone as cleared without creating one", func() {
		pingReadyVM(map[string]string{AnnotationMatchMethod: matchMethodPreseed})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyCleared]).To(Equal(annotationTrue))
	})

	It("should keep the private key while the first ping is retried", func() {
		createBootstrapSecret()
		mock.PingFails = true
		pingReadyVM(map[string]string{
			AnnotationMatchMethod: matchMethodPreseed,
			AnnotationAcceptedAt:  time.Now().UTC().Format(time.RFC3339),
		})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(secret.Data).To(Equal(bootstrapData()))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationKeyCleared))
	})

	It("should clear the private key when the ping fails for good", func() {
		createBootstrapSecret()
		mock.PingFails = true
		pingReadyVM(map[string]string{AnnotationMatchMethod: matchMethodPreseed})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal(bootstrapKeyCleared))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Ping"))
		Expect(updated.GetAnnotations()[AnnotationKeyCleared]).To(Equal(annotationTrue))
		Expect(drainEvents(reconciler)).To(ContainElement(ContainSubstring("after the failed ping")))
	})

	preseededVM := func() {
		GinkgoHelper()
		createManagedVM(ctx, vmName, ns, map[string]string{
			AnnotationKeyStatus:   keyStatusPreseeded,
			AnnotationMinionID:    vmName,
			AnnotationMatchMethod: matchMethodPreseed,
		})
		createBootstrapSecret()
	}

	It("should clear the private key on the guest signal before the VM has an IP", func() {
		preseededVM()
		setGuestProbe(ctx, req.NamespacedName, guestSignalKey)
		setReadyCondition(ctx, req.NamespacedName, "True")

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(BeZero())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal(bootstrapKeyCleared))
		Expect(string(secret.Data["minion.pub"])).To(Equal(bootstrapKeyCleared))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyCleared]).To(Equal(annotationTrue))
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(drainEvents(reconciler)).To(ContainElement(ContainSubstring("after the guest signal")))
	})

	It("should ignore a Ready condition from a probe that does not name the signal key", func() {
		preseededVM()
		setGuestProbe(ctx, req.NamespacedName, "some-other-key")
		setReadyCondition(ctx, req.NamespacedName, "True")

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(secret.Data).To(Equal(bootstrapData()))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationKeyCleared))
	})

	It("should keep the private key while the signal probe is not Ready", func() {
		preseededVM()
		setGuestProbe(ctx, req.NamespacedName, guestSignalKey)
		setReadyCondition(ctx, req.NamespacedName, "False")

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(secret.Data).To(Equal(bootstrapData()))
	})

	It("should not touch the Secret again once cleared, whatever the guest signal does", func() {
		preseededVM()
		setGuestProbe(ctx, req.NamespacedName, guestSignalKey)
		setReadyCondition(ctx, req.NamespacedName, "True")
		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		drainEvents(reconciler)

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		patch := client.MergeFrom(secret.DeepCopy())
		secret.Data["minion.pem"] = []byte("rewritten")
		Expect(k8sClient.Patch(ctx, secret, patch)).To(Succeed())

		for _, status := range []string{"False", "True"} {
			setReadyCondition(ctx, req.NamespacedName, status)
			_, err = reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal("rewritten"))
		Expect(drainEvents(reconciler)).NotTo(ContainElement(ContainSubstring("SaltKeyCleared")))
	})

	It("should keep the private key of a preseeded VM not yet created in vSphere past acceptTimeout", func() {
		setAcceptTimeout(ctx, ns, "1ms")
		preseededVM()
		time.Sleep(10 * time.Millisecond)

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal("priv-" + vmName))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationKeyCleared))
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(drainEvents(reconciler)).To(BeEmpty())
		Expect(mock.Pings).To(Equal(0))
		Expect(mock.Pings).To(Equal(0))
	})

	It("should accept a preseeded VM with no IP once its minion answers the ping", func() {
		preseededVM()
		setCondition(ctx, req.NamespacedName, createdConditionAt(time.Now().Add(-preseedProbeDelay)))

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(preseedProbeInterval))
		Expect(mock.Pings).To(Equal(1))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(updated.GetAnnotations()[AnnotationProbeJID]).To(Equal("jid-ping"))
		Expect(drainEvents(reconciler)).To(BeEmpty())

		result, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(mock.Pings).To(Equal(1))
		updated = getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal("Accepted"))
		Expect(updated.GetAnnotations()).To(HaveKey(AnnotationAcceptedAt))
		events := drainEvents(reconciler)
		Expect(events).To(ContainElement(ContainSubstring("answered test.ping with the preseeded key")))
		Expect(events).To(ContainElement(ContainSubstring("jid-ping")))
	})

	It("should probe again without an event while the minion of a preseeded VM with no IP does not answer", func() {
		preseededVM()
		setCondition(ctx, req.NamespacedName, createdConditionAt(time.Now().Add(-preseedProbeDelay)))
		mock.PingFails = true

		for range 2 {
			result, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(preseedProbeInterval))
		}
		Expect(mock.Pings).To(Equal(2))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationKeyCleared))
		Expect(drainEvents(reconciler)).To(BeEmpty())
	})

	It("should not probe a preseeded VM before the first probe delay after its creation", func() {
		preseededVM()
		setCreatedCondition(ctx, req.NamespacedName)

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", preseedProbeInterval))
		Expect(result.RequeueAfter).To(BeNumerically("<=", preseedProbeDelay))
		Expect(mock.Pings).To(Equal(0))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationProbeJID))
	})

	It("should not probe a preseeded VM whose status says powered off", func() {
		preseededVM()
		setCondition(ctx, req.NamespacedName, createdConditionAt(time.Now().Add(-preseedProbeDelay)))
		vm := getVM(ctx, req.NamespacedName)
		Expect(unstructured.SetNestedField(vm.Object, "PoweredOff", "status", "powerState")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(preseedProbeInterval))
		Expect(mock.Pings).To(Equal(0))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
	})

	It("should clear the private key and mark a preseeded VM with no IP TimedOut after acceptTimeout, without a new key", func() {
		setAcceptTimeout(ctx, ns, "1ms")
		preseededVM()
		setCreatedCondition(ctx, req.NamespacedName)
		mock.PingFails = true

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal(bootstrapKeyCleared))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyCleared]).To(Equal(annotationTrue))
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusTimedOut))
		events := drainEvents(reconciler)
		Expect(events).To(ContainElement(ContainSubstring("after acceptTimeout 1ms")))
		Expect(events).To(ContainElement(ContainSubstring("SaltKeyTimeout")))
		Expect(events).To(ContainElement(ContainSubstring("keeps pinging the minion")))

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">=", preseedProbeInterval))
		Expect(result.RequeueAfter).To(BeNumerically("<=", preseedProbeInterval*11/10))
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(mock.Pings).To(Equal(1))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusTimedOut))
	})

	unmanage := func() {
		GinkgoHelper()
		vm := getVM(ctx, req.NamespacedName)
		patch := client.MergeFrom(vm.DeepCopy())
		vm.SetAnnotations(mergeAnnotations(vm.GetAnnotations(), map[string]string{AnnotationManaged: "false"}))
		controllerutil.AddFinalizer(vm, saltFinalizer)
		Expect(k8sClient.Patch(ctx, vm, patch)).To(Succeed())
		DeferCleanup(func() {
			vm := getVM(ctx, req.NamespacedName)
			patch := client.MergeFrom(vm.DeepCopy())
			vm.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, vm, patch)
		})
	}

	It("should still clear the private key of an unmanaged VM at acceptTimeout and start nothing else", func() {
		setAcceptTimeout(ctx, ns, "1ms")
		preseededVM()
		setCreatedCondition(ctx, req.NamespacedName)
		unmanage()

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(reconcile.Result{}))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal(bootstrapKeyCleared))
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyCleared]).To(Equal(annotationTrue))
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusPreseeded))
		Expect(mock.Pings).To(BeZero())
		Expect(mock.Preaccepted).To(BeEmpty())
		events := drainEvents(reconciler)
		Expect(events).To(ConsistOf(And(HavePrefix("Normal SaltKeyCleared "), ContainSubstring("after acceptTimeout 1ms"))))
	})

	It("should keep an unmanaged VM's key until acceptTimeout and come back then", func() {
		preseededVM()
		setCreatedCondition(ctx, req.NamespacedName)
		unmanage()

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 9*time.Minute))
		Expect(result.RequeueAfter).To(BeNumerically("<=", 10*time.Minute))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal("priv-" + vmName))
		Expect(mock.Pings).To(BeZero())
		Expect(drainEvents(reconciler)).To(BeEmpty())
	})

	timedOutVM := func(created time.Time, extra map[string]string) {
		GinkgoHelper()
		annotations := map[string]string{
			AnnotationKeyStatus:   keyStatusTimedOut,
			AnnotationMinionID:    vmName,
			AnnotationMatchMethod: matchMethodPreseed,
			AnnotationKeyCleared:  annotationTrue,
		}
		maps.Copy(annotations, extra)
		createManagedVM(ctx, vmName, ns, annotations)
		createBootstrapSecret()
		setCondition(ctx, req.NamespacedName, createdConditionAt(created))
	}

	It("should accept a TimedOut VM whose late minion answers, without a new key", func() {
		timedOutVM(time.Now().Add(-20*time.Minute), nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(1))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusTimedOut))

		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		updated := getVM(ctx, req.NamespacedName)
		Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusAccepted))
		Expect(updated.GetAnnotations()).To(HaveKey(AnnotationAcceptedAt))
		Expect(mock.Preaccepted).To(BeEmpty())
		events := drainEvents(reconciler)
		Expect(events).To(ContainElement(ContainSubstring("answered test.ping with the preseeded key after acceptTimeout")))
		Expect(events).To(ContainElement(ContainSubstring("jid-ping")))
		Expect(events).NotTo(ContainElement(ContainSubstring("SaltKeyCleared")))
	})

	It("should not accept a TimedOut VM on its IP alone", func() {
		timedOutVM(time.Now().Add(-20*time.Minute), nil)
		vm := getVM(ctx, req.NamespacedName)
		Expect(unstructured.SetNestedField(vm.Object, "PoweredOn", "status", "powerState")).To(Succeed())
		Expect(unstructured.SetNestedField(vm.Object, "10.0.0.9", "status", "network", "primaryIP4")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())
		mock.PingFails = true

		for range 2 {
			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusTimedOut))
		Expect(drainEvents(reconciler)).NotTo(ContainElement(ContainSubstring("SaltKeyAccepted")))
	})

	It("should not ping a TimedOut VM again before the gap since its last ping has passed", func() {
		timedOutVM(time.Now().Add(-40*time.Minute), map[string]string{
			AnnotationProbeAt: time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
		})
		mock.PingFails = true

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(0))
		Expect(result.RequeueAfter).To(BeNumerically(">", 9*time.Minute))
		Expect(result.RequeueAfter).To(BeNumerically("<=", 11*time.Minute))
	})

	It("should ping a TimedOut VM again once the gap since its last ping has passed, and read the answer a minute later", func() {
		timedOutVM(time.Now().Add(-40*time.Minute), map[string]string{
			AnnotationProbeAt: time.Now().Add(-25 * time.Minute).UTC().Format(time.RFC3339),
		})
		mock.PingFails = true

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(1))
		Expect(result.RequeueAfter).To(BeNumerically(">=", preseedProbeInterval))
		Expect(result.RequeueAfter).To(BeNumerically("<=", preseedProbeInterval*11/10))
	})

	It("should not ping a TimedOut VM whose status says powered off", func() {
		timedOutVM(time.Now().Add(-20*time.Minute), nil)
		vm := getVM(ctx, req.NamespacedName)
		Expect(unstructured.SetNestedField(vm.Object, "PoweredOff", "status", "powerState")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(0))
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusTimedOut))
	})

	It("should fail a TimedOut VM for good once the late probe limit has passed", func() {
		timedOutVM(time.Now().Add(-lateProbeLimit-time.Minute), nil)

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(mock.Pings).To(Equal(0))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal(keyStatusFailed))
		Expect(drainEvents(reconciler)).To(ContainElement(ContainSubstring("recreate the VM for a new key")))

		result, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))
		Expect(mock.Pings).To(Equal(0))
	})

	It("should clear the private key after acceptTimeout while the first ping is retried", func() {
		setAcceptTimeout(ctx, ns, "1ms")
		createBootstrapSecret()
		mock.PingFails = true
		pingReadyVM(map[string]string{
			AnnotationMatchMethod: matchMethodPreseed,
			AnnotationAcceptedAt:  time.Now().UTC().Format(time.RFC3339),
		})

		result, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
		Expect(string(secret.Data["minion.pem"])).To(Equal(bootstrapKeyCleared))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal("Accepted"))
	})

	It("should leave a VM whose key discovery accepted without a bootstrap Secret after its ping", func() {
		pingReadyVM(map[string]string{AnnotationMatchMethod: "name"})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Pings).To(Equal(1))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationKeyCleared))
	})

	deletingPreseededVM := func(keys []string) {
		GinkgoHelper()
		annotations := map[string]string{
			AnnotationManaged:     "true",
			AnnotationKeyStatus:   "Accepted",
			AnnotationMinionID:    vmName,
			AnnotationMatchMethod: matchMethodPreseed,
		}
		if keys != nil {
			raw, _ := json.Marshal(keys)
			annotations[AnnotationMinionPublicKeys] = string(raw)
		}
		vm := makeVM(vmName, ns, annotations)
		vm.SetFinalizers([]string{"test.vcf.io/hold", saltFinalizer})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() {
			latest := getVM(ctx, req.NamespacedName)
			p := client.MergeFrom(latest.DeepCopy())
			latest.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, latest, p)
		})
		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
	}

	It("should record the minion ID with the key, so a VM deleted before its key job delete through the runner", func() {
		mock.PreacceptErr = errors.New("RaaS is down")
		createManagedVM(ctx, vmName, ns, nil)
		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).To(MatchError(ContainSubstring("RaaS is down")))
		Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationMinionID]).To(Equal(minionID))
		pub := sentKeys()[0]

		Expect(k8sClient.Delete(ctx, getVM(ctx, req.NamespacedName))).To(Succeed())
		_, err = reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.PubDeleted).To(Equal([]string{minionID + " " + pub}))
		Expect(mock.DeletedKeys).To(BeEmpty())
	})

	It("should delete through the key runner with every public key it sent, newest first", func() {
		deletingPreseededVM([]string{testOldPub, "pub-new"})

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.PubDeleted).To(Equal([]string{vmName + " pub-new", vmName + " " + testOldPub}))
		Expect(mock.DeletedKeys).To(BeEmpty())
		Expect(drainEvents(reconciler)).To(ContainElement(And(
			HavePrefix("Normal SaltKeyDeleted "), ContainSubstring("delete jobs sent"),
			HaveSuffix("(JID: jid-delete-pub, jid-delete-pub)"))))
		Expect(getVM(ctx, req.NamespacedName).GetFinalizers()).NotTo(ContainElement(saltFinalizer))
	})

	It("should delete by name a VM preseeded by an earlier release, which recorded no public key", func() {
		deletingPreseededVM(nil)

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.PubDeleted).To(BeEmpty())
		Expect(mock.DeletedKeys).To(Equal([]string{vmName}))
	})

	It("should keep discovery when the namespace does not choose preseed", func() {
		setKeyAcceptance(ctx, ns, saltv1alpha1.KeyAcceptanceDiscovery)
		mock.PendingKeys = []string{minionID}
		vm := createManagedVM(ctx, vmName, ns, nil)
		setVMStatus(ctx, vm, "Running", "10.0.0.9")

		_, err := reconcileStep(ctx, reconciler, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mock.Preaccepted).To(BeEmpty())
		Expect(mock.AcceptedKeys).To(ContainElement(minionID))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
	})
})
