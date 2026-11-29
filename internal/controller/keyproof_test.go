/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

var _ = Describe("Key possession proof", func() {
	var (
		ns         string
		vmName     string
		minionID   string
		mock       *mockSaltClient
		reconciler *VirtualMachineReconciler
		req        reconcile.Request
		key        *rsa.PrivateKey
	)

	BeforeEach(func() {
		ns = newNamespace(ctx, "proof-")
		makeSaltKeyConfig(ctx, ns)
		setKeyAcceptance(ctx, ns, saltv1alpha1.KeyAcceptancePreseed)
		vmName = "proof-vm-" + randomSuffix()
		minionID = ns + "." + vmName
		var err error
		key, err = rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		mock = &mockSaltClient{ProofKey: key}
		reconciler = newTestReconciler(mock)
		req = reconcile.Request{NamespacedName: types.NamespacedName{Name: vmName, Namespace: ns}}
	})

	pinged := func(annotations map[string]string) {
		GinkgoHelper()
		der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		sent, _ := json.Marshal([]string{string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))})
		vm := createManagedVM(ctx, vmName, ns, mergeAnnotations(map[string]string{
			AnnotationKeyStatus:        keyStatusAccepted,
			AnnotationMinionID:         minionID,
			AnnotationMatchMethod:      matchMethodPreseed,
			AnnotationKeyCleared:       annotationTrue,
			AnnotationMinionPublicKeys: string(sent),
			AnnotationSaltStatus:       "Pinged",
			AnnotationAcceptedAt:       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		}, annotations))
		setVMStatus(ctx, vm, "Running", "10.0.0.9")
	}

	reconcileN := func(n int) {
		GinkgoHelper()
		for range n {
			_, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
		}
	}

	annotation := func(key string) string {
		return getVM(ctx, req.NamespacedName).GetAnnotations()[key]
	}

	It("should prove the key before the pillar refresh, and continue once the signature verifies", func() {
		pinged(nil)

		reconcileN(1)
		Expect(mock.Syncs).To(Equal(1))
		Expect(mock.Challenges).To(BeEmpty())
		reconcileN(1)
		Expect(mock.Challenges).To(HaveLen(1))
		Expect(mock.Challenges[0]).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(mock.Refreshes).To(BeZero())
		reconcileN(1)
		Expect(annotation(AnnotationSaltStatus)).To(Equal(saltStatusKeyProven))
		Expect(mock.Refreshes).To(BeZero())
		Expect(drainEvents(reconciler)).To(ContainElement(And(
			HavePrefix("Normal SaltKeyProven "), ContainSubstring(minionID), HaveSuffix("(JID: jid-prove-0)"))))

		reconcileN(1)
		Expect(mock.Refreshes).To(Equal(1))
	})

	It("should fail a minion that signs with another key, naming the denied key, and run nothing more", func() {
		other, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		mock.ProofKey = other
		mock.KeyStateList = []string{"accepted", "denied"}
		pinged(nil)

		reconcileN(3)
		Expect(annotation(AnnotationKeyStatus)).To(Equal(keyStatusFailed))
		Expect(annotation(AnnotationSaltStatus)).To(Equal(saltStatusFailedKeyProof))
		Expect(annotation(AnnotationReady)).To(Equal(annotationFalse))
		Expect(annotation(AnnotationHealth)).To(Equal("Degraded: the minion answering for this ID does not hold the operator's key"))
		Expect(drainEvents(reconciler)).To(ContainElement(And(
			HavePrefix("Warning SaltKeyNotHeld "), ContainSubstring(minionID),
			ContainSubstring("does not hold the operator's key"), ContainSubstring("denied"))))

		reconcileN(2)
		Expect(mock.Refreshes).To(BeZero())
		Expect(mock.Syncs).To(Equal(1))
		Expect(mock.Challenges).To(HaveLen(1))
	})

	It("should continue when the key state shows accepted and denied but the signature verifies", func() {
		mock.KeyStateList = []string{"accepted", "denied"}
		pinged(nil)

		reconcileN(3)
		Expect(annotation(AnnotationSaltStatus)).To(Equal(saltStatusKeyProven))
		Expect(annotation(AnnotationKeyStatus)).To(Equal(keyStatusAccepted))
		Expect(drainEvents(reconciler)).NotTo(ContainElement(ContainSubstring("SaltKeyNotHeld")))
	})

	It("should retry a minion without the module within the bootstrap window and then fail, never continuing", func() {
		mock.ProofMissing = true
		pinged(nil)

		reconcileN(3)
		Expect(annotation(AnnotationSaltStatus)).To(Equal("Pinged"))
		Expect(annotation(AnnotationKeyStatus)).To(Equal(keyStatusAccepted))
		Expect(drainEvents(reconciler)).To(ContainElement(And(
			HavePrefix("Warning SaltKeyProofRetry "), ContainSubstring("no proof"))))

		vm := getVM(ctx, req.NamespacedName)
		vm.SetAnnotations(mergeAnnotations(vm.GetAnnotations(), map[string]string{
			AnnotationAcceptedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		}))
		Expect(k8sClient.Update(ctx, vm)).To(Succeed())
		reconcileN(3)
		Expect(annotation(AnnotationKeyStatus)).To(Equal(keyStatusFailed))
		Expect(annotation(AnnotationSaltStatus)).To(Equal(saltStatusFailedKeyProof))
		Expect(drainEvents(reconciler)).To(ContainElement(And(
			HavePrefix("Warning SaltKeyNotHeld "), ContainSubstring("raas-setup -check"),
			ContainSubstring("keyProof: off"))))
		Expect(mock.Refreshes).To(BeZero())
	})

	It("should skip the proof when the connection sets keyProof off", func() {
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-raas-creds", Namespace: ns}, s)).To(Succeed())
		p := client.MergeFrom(s.DeepCopy())
		s.Data["keyProof"] = []byte("off")
		Expect(k8sClient.Patch(ctx, s, p)).To(Succeed())
		pinged(nil)

		reconcileN(1)
		Expect(mock.Syncs).To(BeZero())
		Expect(mock.Challenges).To(BeEmpty())
		Expect(mock.Refreshes).To(Equal(1))
	})

	It("should send a new challenge when the answered one is no longer known, as after a restart", func() {
		pinged(nil)
		reconcileN(2)
		Expect(mock.Challenges).To(HaveLen(1))

		reconciler = newTestReconciler(mock)
		reconcileN(1)
		Expect(mock.Challenges).To(HaveLen(2))
		Expect(annotation(AnnotationSaltStatus)).To(Equal("Pinged"))
		reconcileN(1)
		Expect(annotation(AnnotationSaltStatus)).To(Equal(saltStatusKeyProven))
	})

	It("should forget a challenge whose prove job got no answer in time", func() {
		mock.ProofSilent = true
		pinged(nil)
		reconcileN(2)
		Expect(mock.Challenges).To(HaveLen(1))
		_, known := reconciler.proofChallenges.Load("jid-prove-0")
		Expect(known).To(BeTrue())

		vm := getVM(ctx, req.NamespacedName)
		vm.SetAnnotations(mergeAnnotations(vm.GetAnnotations(), map[string]string{
			AnnotationPendingStep: `{"fun":"vcf_keys.prove","jid":"jid-prove-0","at":"` +
				time.Now().Add(-postAcceptStepTimeout-time.Minute).UTC().Format(time.RFC3339) + `"}`,
		}))
		Expect(k8sClient.Update(ctx, vm)).To(Succeed())
		reconcileN(1)
		Expect(drainEvents(reconciler)).To(ContainElement(ContainSubstring("no answer within")))
		_, known = reconciler.proofChallenges.Load("jid-prove-0")
		Expect(known).To(BeFalse())
	})

	It("should not prove a VM whose key discovery accepted", func() {
		pinged(map[string]string{AnnotationMatchMethod: matchMethodName})

		reconcileN(1)
		Expect(mock.Syncs).To(BeZero())
		Expect(mock.Refreshes).To(Equal(1))
	})
})
