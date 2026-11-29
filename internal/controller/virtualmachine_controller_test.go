/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

type mockSaltClient struct {
	LoginErr     error
	PendingKeys  []string
	ListErr      error
	AcceptedKeys []string
	AcceptErr    error
	DeletedKeys  []string
	DeleteErr    error
	Pings        int
	Refreshes    int
	Unanswered   bool
	PingFails    bool
	PillarFails  bool
	DispatchErr  error
	MasterSeen   []string
	KeyStateList []string
	KeyStateErr  error
	MinionIPList []string
	MinionIPErr  error
	Preaccepted  []string
	PreacceptErr error
	PubDeleted   []string
	ProofKey     *rsa.PrivateKey
	ProofMissing bool
	ProofSilent  bool
	Syncs        int
	Challenges   []string
	IntentHashes []string
	FailedState  string
}

func (m *mockSaltClient) DispatchSyncModules(_ context.Context, _ string) (string, error) {
	m.Syncs++
	return "jid-sync", nil
}

func (m *mockSaltClient) DispatchKeyProof(_ context.Context, _, challenge string) (string, error) {
	m.Challenges = append(m.Challenges, challenge)
	return fmt.Sprintf("jid-prove-%d", len(m.Challenges)-1), nil
}

func (m *mockSaltClient) proofReturn(minionID, jid string) *salt.JIDResult {
	res := &salt.JIDResult{MinionID: minionID, JID: jid, Fun: salt.KeyProofFun}
	i, err := strconv.Atoi(strings.TrimPrefix(jid, "jid-prove-"))
	if m.ProofMissing || m.ProofKey == nil || err != nil {
		res.Return = []byte(`"'vcf_keys.prove' is not available."`)
		return res
	}
	digest := sha256.Sum224(salt.KeyProofMessage(minionID, m.Challenges[i]))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, m.ProofKey, crypto.SHA224, digest[:])
	res.Return, _ = json.Marshal(map[string]string{
		"id": minionID, "alg": "PKCS1v15-SHA224", "sig": base64.StdEncoding.EncodeToString(sig)})
	res.Success = true
	return res
}

func (m *mockSaltClient) Login(_ context.Context) error { return m.LoginErr }

func (m *mockSaltClient) ListPendingKeys(_ context.Context) ([]string, error) {
	return m.PendingKeys, m.ListErr
}

func (m *mockSaltClient) ListAcceptedKeys(_ context.Context) ([]string, error) {
	return nil, nil
}

func (m *mockSaltClient) AcceptKey(_ context.Context, id string) (string, error) {
	m.AcceptedKeys = append(m.AcceptedKeys, id)
	return "jid-accept", m.AcceptErr
}

func (m *mockSaltClient) DeleteKey(_ context.Context, id string) (string, error) {
	m.DeletedKeys = append(m.DeletedKeys, id)
	return "jid-delete", m.DeleteErr
}

func (m *mockSaltClient) TestPing(_ context.Context, _ string) (string, bool, error) {
	m.Pings++
	return "jid-ping", !m.PingFails, nil
}

func (m *mockSaltClient) DispatchPing(_ context.Context, _ string) (string, error) {
	m.Pings++
	return "jid-ping", nil
}

func (m *mockSaltClient) DispatchRefreshPillar(_ context.Context, _ string) (string, error) {
	m.Refreshes++
	return "jid-pillar", nil
}

func (m *mockSaltClient) MasterLastSeen(_ context.Context) (string, error) {
	if len(m.MasterSeen) == 0 {
		return "", nil
	}
	seen := m.MasterSeen[0]
	if len(m.MasterSeen) > 1 {
		m.MasterSeen = m.MasterSeen[1:]
	}
	return seen, nil
}

func (m *mockSaltClient) MinionIPs(_ context.Context, _ string) ([]string, error) {
	return m.MinionIPList, m.MinionIPErr
}

func (m *mockSaltClient) KeyStates(_ context.Context, _ string) ([]string, error) {
	return m.KeyStateList, m.KeyStateErr
}

func (m *mockSaltClient) PreacceptKey(_ context.Context, id, pub string) (string, error) {
	if m.PreacceptErr != nil {
		return "", m.PreacceptErr
	}
	m.Preaccepted = append(m.Preaccepted, id+" "+pub)
	return "jid-preaccept", nil
}

func (m *mockSaltClient) DeleteKeyWithPub(_ context.Context, id, pub string) (string, error) {
	m.PubDeleted = append(m.PubDeleted, id+" "+pub)
	return "jid-delete-pub", m.DeleteErr
}

func (m *mockSaltClient) RefreshPillar(_ context.Context, _ string) (string, bool, error) {
	return "jid-pillar", !m.PillarFails, nil
}

func (m *mockSaltClient) DispatchHighstate(_ context.Context, _, intentHash string) (string, error) {
	m.IntentHashes = append(m.IntentHashes, intentHash)
	if m.DispatchErr != nil {
		return "", m.DispatchErr
	}
	return "mock-jid-00000000000000", nil
}

func (m *mockSaltClient) PollJID(_ context.Context, minionID, jid string) (*salt.JIDResult, bool, error) {
	if m.Unanswered && (jid == "jid-ping" || jid == "jid-pillar") {
		return nil, false, nil
	}
	if m.ProofSilent && strings.HasPrefix(jid, "jid-prove-") {
		return nil, false, nil
	}
	if strings.HasPrefix(jid, "jid-prove-") {
		return m.proofReturn(minionID, jid), true, nil
	}
	switch jid {
	case "jid-sync":
		return &salt.JIDResult{MinionID: minionID, JID: jid, Fun: salt.SyncModulesFun, Return: []byte(`[]`), Success: true}, true, nil
	case "jid-ping":
		return &salt.JIDResult{MinionID: minionID, JID: jid, Fun: "test.ping", Return: boolJSON(!m.PingFails), Success: true}, true, nil
	case "jid-pillar":
		return &salt.JIDResult{MinionID: minionID, JID: jid, Fun: "saltutil.refresh_pillar", Return: boolJSON(!m.PillarFails), Success: true}, true, nil
	}
	if m.FailedState != "" {
		ret, _ := json.Marshal(map[string]any{m.FailedState: map[string]any{"result": false}})
		return &salt.JIDResult{MinionID: minionID, JID: jid, Fun: "state.highstate", Return: ret, Retcode: 2}, true, nil
	}
	return &salt.JIDResult{
		MinionID: minionID,
		JID:      jid,
		Fun:      "state.highstate",
		Return:   []byte(`{}`),
		Retcode:  0,
		Success:  true,
	}, true, nil
}

func reconcileStep(ctx context.Context, r *VirtualMachineReconciler, req reconcile.Request) (reconcile.Result, error) {
	result, err := r.Reconcile(ctx, req)
	if err != nil {
		return result, err
	}
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(virtualMachineGVK)
	if k8sClient.Get(ctx, req.NamespacedName, vm) == nil && vm.GetAnnotations()[AnnotationPendingStep] != "" {
		return r.Reconcile(ctx, req)
	}
	return result, nil
}

func boolJSON(b bool) []byte {
	if b {
		return []byte(`true`)
	}
	return []byte(`false`)
}

func newTestReconciler(mock *mockSaltClient) *VirtualMachineReconciler {
	return &VirtualMachineReconciler{
		Client: apiClient,
		SaltClientFactory: func(_, _, _, _ string, _ bool, _ string, _ logr.Logger) salt.Client {
			return mock
		},
		Recorder: record.NewFakeRecorder(32),
	}
}

func mergeAnnotations(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	maps.Copy(out, base)
	maps.Copy(out, overlay)
	return out
}

func makeVM(name, namespace string, annotations map[string]string) *unstructured.Unstructured {
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "vmoperator.vmware.com",
		Version: "v1alpha4",
		Kind:    "VirtualMachine",
	})
	vm.SetName(name)
	vm.SetNamespace(namespace)
	if annotations != nil {
		vm.SetAnnotations(annotations)
	}
	return vm
}

func setVMStatus(ctx context.Context, vm *unstructured.Unstructured, phase, ip string) {
	GinkgoHelper()
	powerState := "PoweredOff"
	if phase == "Running" {
		powerState = "PoweredOn"
	}
	statusPatch := map[string]any{
		"status": map[string]any{
			"phase":      phase,
			"powerState": powerState,
			"network": map[string]any{
				"primaryIP4": ip,
			},
			"conditions": []any{createdCondition()},
		},
	}
	vmCopy := vm.DeepCopy()
	Expect(unstructured.SetNestedField(vmCopy.Object, statusPatch["status"], "status")).To(Succeed())
	Expect(k8sClient.Status().Update(ctx, vmCopy)).To(Succeed())
}

func setVMStatusV1Alpha4(ctx context.Context, vm *unstructured.Unstructured, powerState, ip string) {
	GinkgoHelper()
	statusPatch := map[string]any{
		"status": map[string]any{
			"powerState": powerState,
			"network": map[string]any{
				"primaryIP4": ip,
			},
			"conditions": []any{createdCondition()},
		},
	}
	vmCopy := vm.DeepCopy()
	Expect(unstructured.SetNestedField(vmCopy.Object, statusPatch["status"], "status")).To(Succeed())
	Expect(k8sClient.Status().Update(ctx, vmCopy)).To(Succeed())
}

func createdCondition() map[string]any {
	return createdConditionAt(time.Now())
}

func createdConditionAt(at time.Time) map[string]any {
	return map[string]any{
		"type":               vmConditionCreated,
		"status":             "True",
		"lastTransitionTime": at.UTC().Format(time.RFC3339),
	}
}

func makeSaltKeyConfig(ctx context.Context, namespace string) {
	GinkgoHelper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "salt-raas-creds",
			Namespace: namespace,
		},
		Data: map[string][]byte{
			"username":        []byte("admin"),
			"password":        []byte("secret"),
			"masterPublicKey": []byte(sharedMasterPub()),
		},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "salt-config",
			Namespace: namespace,
		},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://aria-config.test:443",
			CredentialsSecret: "salt-raas-creds",
			MasterID:          "test-master",
			AcceptTimeout:     "2s",
			RequeueInterval:   "1s",
		},
	}
	Expect(k8sClient.Create(ctx, cfg)).To(Succeed())

	original := cfg.DeepCopy()
	cfg.Status.Conditions = []metav1.Condition{{
		Type:               ConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonReady,
		Message:            "Credentials Secret found and valid",
		LastTransitionTime: metav1.Now(),
	}}
	Expect(k8sClient.Status().Patch(ctx, cfg, client.MergeFrom(original))).To(Succeed())
}

var _ = Describe("VirtualMachine Controller", func() {
	const testNamespace = "default"

	var (
		vmName     string
		mock       *mockSaltClient
		reconciler *VirtualMachineReconciler
		req        reconcile.Request
	)

	BeforeEach(func() {
		vmName = "test-vm-" + randomSuffix()
		mock = &mockSaltClient{}
		reconciler = newTestReconciler(mock)
		req = reconcile.Request{NamespacedName: types.NamespacedName{Name: vmName, Namespace: testNamespace}}
	})

	Context("Opt-in annotation filter", func() {
		It("should skip VMs without the managed annotation", func() {
			vm := makeVM(vmName, testNamespace, nil)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(BeEmpty())
		})

		It("should skip VMs with managed=false", func() {
			vm := makeVM(vmName, testNamespace, map[string]string{AnnotationManaged: "false"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(BeEmpty())
		})
	})

	Context("Namespace enrollment check", func() {
		It("should skip VMs in unenrolled namespaces (no SaltKeyConfig)", func() {
			vm := makeVM(vmName, testNamespace, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(BeEmpty())
		})
	})

	Context("vmSelector", func() {
		var saltCfgNS string

		BeforeEach(func() {
			saltCfgNS = "selector-" + randomSuffix()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: saltCfgNS}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
			makeSaltKeyConfig(ctx, saltCfgNS)
			cfg := &saltv1alpha1.SaltKeyConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-config", Namespace: saltCfgNS}, cfg)).To(Succeed())
			patch := client.MergeFrom(cfg.DeepCopy())
			cfg.Spec.VMSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"salt": "yes"}}
			Expect(k8sClient.Patch(ctx, cfg, patch)).To(Succeed())
			req.Namespace = saltCfgNS
			mock.PendingKeys = []string{saltCfgNS + "." + vmName}
		})

		runningVM := func(labels map[string]string) *unstructured.Unstructured {
			GinkgoHelper()
			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			vm.SetLabels(labels)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			setVMStatus(ctx, vm, "Running", "10.0.0.9")
			return vm
		}

		It("should not accept the key of a VM outside the selector", func() {
			vm := runningVM(map[string]string{"salt": "no"})
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(BeEmpty())
			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetFinalizers()).NotTo(ContainElement(saltFinalizer))
		})

		It("should accept the key of a VM inside the selector", func() {
			vm := runningVM(map[string]string{"salt": "yes"})
			DeferCleanup(func() {
				updated := &unstructured.Unstructured{}
				updated.SetGroupVersionKind(virtualMachineGVK)
				if k8sClient.Get(ctx, req.NamespacedName, updated) == nil {
					patch := client.MergeFrom(updated.DeepCopy())
					updated.SetFinalizers(nil)
					_ = k8sClient.Patch(ctx, updated, patch)
				}
				_ = k8sClient.Delete(ctx, vm)
			})

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(ContainElement(saltCfgNS + "." + vmName))
		})

		It("should still delete the key of a VM that left the selector before it was deleted", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Accepted",
				AnnotationMinionID:  vmName,
			})
			vm.SetLabels(map[string]string{"salt": "no"})
			vm.SetFinalizers([]string{"test.vcf.io/hold", saltFinalizer})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.DeletedKeys).To(ContainElement(vmName))

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetFinalizers()).NotTo(ContainElement(saltFinalizer))
			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})
	})

	Context("Create flow (Phase 5)", func() {
		var saltCfgNS string

		BeforeEach(func() {
			saltCfgNS = "create-" + randomSuffix()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: saltCfgNS}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
			makeSaltKeyConfig(ctx, saltCfgNS)
			req.Namespace = saltCfgNS
		})

		It("should requeue when VM phase is not Running", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatus(ctx, vm, "PoweredOff", "")

			result, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(mock.AcceptedKeys).To(BeEmpty())
		})

		It("should requeue when VM is PoweredOn but has no primary IP yet (v1alpha4)", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatusV1Alpha4(ctx, vm, "PoweredOn", "")

			result, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(mock.AcceptedKeys).To(BeEmpty())
		})

		It("should accept key on v1alpha4 VM with powerState=PoweredOn and primaryIP4", func() {
			mock.PendingKeys = []string{saltCfgNS + "." + vmName}

			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatusV1Alpha4(ctx, vm, "PoweredOn", "10.0.0.7")

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(ContainElement(saltCfgNS + "." + vmName))
		})

		It("should accept key when VM is Running and a pending key is its minion ID", func() {
			mock.PendingKeys = []string{saltCfgNS + "." + vmName, "other-vm"}

			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatus(ctx, vm, "Running", "10.0.0.5")

			result, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(Equal([]string{saltCfgNS + "." + vmName}))
			Expect(result.RequeueAfter).To(BeNumerically(">", 0),
				"the next step is scheduled, not left to the event of the operator's own write")

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal("Accepted"))
			Expect(updated.GetAnnotations()[AnnotationMinionID]).To(Equal(saltCfgNS + "." + vmName))
			Expect(updated.GetAnnotations()[AnnotationMatchMethod]).To(Equal("name"))
			Expect(updated.GetFinalizers()).To(ContainElement(saltFinalizer))
			Expect(drainEvents(reconciler)).To(ContainElement(And(
				HavePrefix("Normal SaltKeyAccepted "), HaveSuffix("(JID: jid-accept)"))))
		})

		It("should schedule the next pass after a highstate succeeds, so enforcement can arm", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:         "true",
				AnnotationKeyStatus:       "Accepted",
				AnnotationMinionID:        vmName,
				AnnotationSaltStatus:      "HighstateDispatched",
				AnnotationHighstateJID:    "20261019163758751561",
				AnnotationHighstateStatus: "InProgress",
			})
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

			result, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("Ready"))
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		})

		DescribeTable("should name the master when a failed ping saw it stop reporting to RaaS",
			func(masterSeen []string, wantReason string) {
				prev := minMasterSilence
				minMasterSilence = 0
				DeferCleanup(func() { minMasterSilence = prev })
				mock.PingFails = true
				mock.MasterSeen = masterSeen

				vm := makeVM(vmName, saltCfgNS, map[string]string{
					AnnotationManaged:   "true",
					AnnotationKeyStatus: "Accepted",
					AnnotationMinionID:  vmName,
				})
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

				_, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
				updated := &unstructured.Unstructured{}
				updated.SetGroupVersionKind(virtualMachineGVK)
				Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
				Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Ping"))

				events := reconciler.Recorder.(*record.FakeRecorder).Events
				var all []string
				for len(events) > 0 {
					all = append(all, <-events)
				}
				Expect(all).To(ContainElement(And(HavePrefix("Warning "+wantReason+" "), HaveSuffix("(JID: jid-ping)"))))
			},
			Entry("master silent", []string{"2026-10-19T17:54:09"}, eventMasterSilent),
			Entry("master reporting", []string{"2026-10-19T17:54:09", "2026-10-19T17:54:39"}, "SaltPingFailed"),
			Entry("master presence unreadable", []string{""}, "SaltPingFailed"),
		)

		DescribeTable("should accept no pending key but the exact minion ID",
			func(pending func() string) {
				mock.PendingKeys = []string{pending()}

				vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

				setVMStatus(ctx, vm, "Running", "10.0.1.100")

				_, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(mock.AcceptedKeys).To(BeEmpty())
				Expect(getVM(ctx, req.NamespacedName).GetAnnotations()).NotTo(HaveKey(AnnotationKeyStatus))
			},
			Entry("the bare VM name", func() string { return vmName }),
			Entry("the VM name in upper case", func() string { return strings.ToUpper(vmName) }),
			Entry("the VM's IP", func() string { return "10.0.1.100" }),
			Entry("the VM's IP with the first octet moved last", func() string { return "0.1.100.10" }),
			Entry("the VM name with a domain", func() string { return vmName + ".corp.internal" }),
			Entry("the VM name in another namespace", func() string { return "other-ns." + vmName }),
		)

		It("should be idempotent: skip when already Accepted and finalizer present", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Accepted",
				AnnotationMinionID:  vmName,
			})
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

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(BeEmpty(), "should not call AcceptKey when already Accepted")
		})

		It("should re-add finalizer when VM is Accepted but finalizer is absent (upgrade safety)", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Accepted",
				AnnotationMinionID:  vmName,
			})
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

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(BeEmpty(), "should not call AcceptKey when already Accepted")

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetFinalizers()).To(ContainElement(saltFinalizer), "finalizer should be re-added")
		})

		It("should requeue when no pending key matches yet (within timeout)", func() {
			mock.PendingKeys = []string{"completely-different-vm"}

			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatus(ctx, vm, "Running", "10.0.0.5")

			result, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(mock.AcceptedKeys).To(BeEmpty())
		})

		It("should mark Failed after accept timeout expires", func() {
			mock.PendingKeys = []string{}

			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatus(ctx, vm, "Running", "10.0.0.5")

			time.Sleep(3 * time.Second)

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal("Failed"))
		})

		It("should not mark Failed again or repeat the timeout event when already Failed", func() {
			mock.PendingKeys = []string{}

			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Failed",
			})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatus(ctx, vm, "Running", "10.0.0.5")

			time.Sleep(3 * time.Second)

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal("Failed"))
			Expect(drainEvents(reconciler)).NotTo(ContainElement(ContainSubstring("SaltKeyTimeout")))
		})

		It("should accept a matching key that appears after the accept timeout", func() {
			mock.PendingKeys = []string{saltCfgNS + "." + vmName}

			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Failed",
			})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatus(ctx, vm, "Running", "10.0.0.5")

			time.Sleep(3 * time.Second)

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.AcceptedKeys).To(ContainElement(saltCfgNS + "." + vmName))
			Expect(getVM(ctx, req.NamespacedName).GetAnnotations()[AnnotationKeyStatus]).To(Equal("Accepted"))
		})

		It("should return error on RaaS ListPendingKeys failure", func() {
			mock.ListErr = errors.New("raas connection refused")

			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			setVMStatus(ctx, vm, "Running", "10.0.0.5")

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("raas connection refused"))
		})
	})

	Context("Day-2 change detection (full intent-annotation hash)", func() {
		var saltCfgNS string

		BeforeEach(func() {
			saltCfgNS = "day2-" + randomSuffix()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: saltCfgNS}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
			makeSaltKeyConfig(ctx, saltCfgNS)
			req.Namespace = saltCfgNS
		})

		makeReadyVM := func(baseAnnotations, liveAnnotations map[string]string) *unstructured.Unstructured {
			GinkgoHelper()
			previousHash := computeIntentHash(mergeAnnotations(map[string]string{AnnotationManaged: "true"}, baseAnnotations))

			annotations := mergeAnnotations(map[string]string{
				AnnotationManaged:    "true",
				AnnotationKeyStatus:  "Accepted",
				AnnotationMinionID:   vmName,
				AnnotationSaltStatus: "Ready",
				AnnotationReady:      "true",
			}, liveAnnotations)
			annotations[AnnotationRolesHash] = previousHash

			vm := makeVM(vmName, saltCfgNS, annotations)
			vm.SetFinalizers([]string{saltFinalizer})
			return vm
		}

		It("should not dispatch when no intent annotation changed", func() {
			state := map[string]string{AnnotationRoles: "web_server"}
			vm := makeReadyVM(state, state)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("Ready"),
				"unchanged intent set must not trigger a Day-2 dispatch")
		})

		It("should still dispatch on a roles change (pre-existing behavior, not regressed)", func() {
			old := map[string]string{AnnotationRoles: "web_server"}
			live := map[string]string{AnnotationRoles: "web_server,db_server"}
			vm := makeReadyVM(old, live)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("HighstateDispatched"))
			Expect(updated.GetAnnotations()[AnnotationHighstateJID]).To(Equal("mock-jid-00000000000000"))
		})

		It("should not wait inside the reconcile for the Day-2 pillar refresh's answer", func() {
			old := map[string]string{AnnotationRoles: "web_server"}
			live := map[string]string{AnnotationRoles: "web_server,db_server"}
			vm := makeReadyVM(old, live)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })
			mock.Unanswered = true

			for range 2 {
				result, err := reconciler.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(stepPollInterval))
			}
			Expect(mock.Refreshes).To(Equal(1))
			updated := getVM(ctx, req.NamespacedName)
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("Ready"))
			Expect(updated.GetAnnotations()[AnnotationPendingStep]).To(ContainSubstring(`"fun":"saltutil.refresh_pillar"`))
			Expect(updated.GetAnnotations()[AnnotationRolesHash]).To(Equal(vm.GetAnnotations()[AnnotationRolesHash]))

			mock.Unanswered = false
			_, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			updated = getVM(ctx, req.NamespacedName)
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("HighstateDispatched"))
			Expect(updated.GetAnnotations()).NotTo(HaveKey(AnnotationPendingStep))
		})

		It("should dispatch on a cis-profile change with roles held constant", func() {
			old := map[string]string{AnnotationRoles: "web_server", "salt.vcf.io/cis-profile": "dev-standard"}
			live := map[string]string{AnnotationRoles: "web_server", "salt.vcf.io/cis-profile": "prod-strict"}
			vm := makeReadyVM(old, live)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("HighstateDispatched"),
				"a cis-profile-only change was previously invisible to the roles-only hash")
		})

		It("should dispatch on a role-less VM whose cis-profile changes", func() {
			old := map[string]string{"salt.vcf.io/cis-profile": "dev-standard"}
			live := map[string]string{"salt.vcf.io/cis-profile": "prod-strict"}
			vm := makeReadyVM(old, live)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("HighstateDispatched"),
				"a role-less VM still carries the unconditional CIS baseline, so it must not be "+
					"excluded from Day-2 drift detection just because AnnotationRoles is empty")
		})

		It("should not dispatch on a change to an operator-written status annotation", func() {
			old := map[string]string{AnnotationRoles: "web_server"}
			live := map[string]string{AnnotationRoles: "web_server", AnnotationHighstateTime: "2026-08-22T00:00:00Z"}
			vm := makeReadyVM(old, live)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationSaltStatus]).To(Equal("Ready"))
		})
	})

	Context("Recovery from a terminal Failed state", func() {
		var saltCfgNS string

		BeforeEach(func() {
			saltCfgNS = "recover-" + randomSuffix()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: saltCfgNS}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
			makeSaltKeyConfig(ctx, saltCfgNS)
			req.Namespace = saltCfgNS
		})

		makeFailedVM := func(failedStatus string, baseAnnotations, liveAnnotations map[string]string) *unstructured.Unstructured {
			GinkgoHelper()
			previousHash := computeIntentHash(mergeAnnotations(map[string]string{AnnotationManaged: "true"}, baseAnnotations))
			annotations := mergeAnnotations(map[string]string{
				AnnotationManaged:         "true",
				AnnotationKeyStatus:       "Accepted",
				AnnotationMinionID:        vmName,
				AnnotationSaltStatus:      failedStatus,
				AnnotationReady:           "false",
				AnnotationHighstateStatus: "Failed",
			}, liveAnnotations)
			annotations[AnnotationRolesHash] = previousHash
			vm := makeVM(vmName, saltCfgNS, annotations)
			vm.SetFinalizers([]string{saltFinalizer})
			return vm
		}

		setBulkRetryToken := func(token string) {
			GinkgoHelper()
			cfg := &saltv1alpha1.SaltKeyConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-config", Namespace: saltCfgNS}, cfg)).To(Succeed())
			original := cfg.DeepCopy()
			cfg.Spec.RetryToken = token
			Expect(k8sClient.Patch(ctx, cfg, client.MergeFrom(original))).To(Succeed())
		}

		getVM := func() *unstructured.Unstructured {
			GinkgoHelper()
			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			return updated
		}

		It("should stay stranded when nothing has changed and no retry was requested", func() {
			state := map[string]string{AnnotationRoles: "web_server"}
			vm := makeFailedVM("Failed/Highstate", state, state)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Highstate"),
				"a genuinely broken VM must stay visibly broken, never silently auto-retry")
		})

		It("should reset when intent changed while the VM was stranded", func() {
			old := map[string]string{AnnotationRoles: "web_server"}
			live := map[string]string{AnnotationRoles: "web_server,db_server"}
			vm := makeFailedVM("Failed/Highstate", old, live)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			annotations := getVM().GetAnnotations()
			Expect(annotations[AnnotationSaltStatus]).To(BeEmpty(), "should re-enter the chain at the start")
			Expect(annotations[AnnotationReady]).To(Equal("false"))
			Expect(annotations[AnnotationRolesHash]).NotTo(Equal(computeIntentHash(
				mergeAnnotations(map[string]string{AnnotationManaged: "true"}, old))),
				"the intent hash must be recorded at reset time, or a re-failing run loops forever")
		})

		DescribeTable("should recover from every terminal step via a retry request",
			func(failedStatus string) {
				state := map[string]string{AnnotationRoles: "web_server"}
				vm := makeFailedVM(failedStatus, state,
					mergeAnnotations(state, map[string]string{AnnotationRetryRequest: "CHG0041234"}))
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

				_, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())

				annotations := getVM().GetAnnotations()
				Expect(annotations[AnnotationSaltStatus]).To(BeEmpty())
				Expect(annotations[AnnotationRetryHandled]).To(Equal("CHG0041234"))
				Expect(annotations[AnnotationRetryRequest]).To(Equal("CHG0041234"),
					"the operator must never clear the request, or it fights Argo CD's selfHeal")
			},
			Entry("Failed/Ping", "Failed/Ping"),
			Entry("Failed/PillarRefresh", "Failed/PillarRefresh"),
			Entry("Failed/HighstateDispatch", "Failed/HighstateDispatch"),
			Entry("Failed/Highstate", "Failed/Highstate"),
		)

		It("should not act twice on a retry token it already handled", func() {
			state := map[string]string{AnnotationRoles: "web_server"}
			vm := makeFailedVM("Failed/Highstate", state, mergeAnnotations(state, map[string]string{
				AnnotationRetryRequest: "CHG0041234",
				AnnotationRetryHandled: "CHG0041234",
			}))
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Highstate"))
		})

		makeFirstChainFailedVM := func(failedStatus string, extra map[string]string) *unstructured.Unstructured {
			GinkgoHelper()
			vm := makeFailedVM(failedStatus, nil, extra)
			annotations := vm.GetAnnotations()
			delete(annotations, AnnotationRolesHash)
			delete(annotations, AnnotationHighstateStatus)
			vm.SetAnnotations(annotations)
			return vm
		}

		DescribeTable("should restart the first chain on a retry request before any highstate",
			func(failedStatus string) {
				vm := makeFirstChainFailedVM(failedStatus, map[string]string{AnnotationRetryRequest: "CHG0050001"})
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

				_, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())

				annotations := getVM().GetAnnotations()
				Expect(annotations[AnnotationSaltStatus]).To(BeEmpty(), "should re-enter the chain at the start")
				Expect(annotations[AnnotationRetryHandled]).To(Equal("CHG0050001"))
				Expect(annotations[AnnotationRolesHash]).To(BeEmpty(),
					"the first dispatch must still record the intent it actually applies")
			},
			Entry("Failed/Ping", "Failed/Ping"),
			Entry("Failed/PillarRefresh", "Failed/PillarRefresh"),
			Entry("Failed/HighstateDispatch", "Failed/HighstateDispatch"),
		)

		It("should resend the newest recorded key on a first-chain retry, and retry later when RaaS refuses", func() {
			vm := makeFirstChainFailedVM("Failed/Ping", map[string]string{
				AnnotationRetryRequest:     "CHG0050002",
				AnnotationMatchMethod:      matchMethodPreseed,
				AnnotationMinionPublicKeys: `["pub-old","pub-new"]`,
			})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			mock.PreacceptErr = errors.New("RaaS is down")
			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).To(MatchError(ContainSubstring("RaaS is down")))
			Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Ping"))
			Expect(getVM().GetAnnotations()).NotTo(HaveKey(AnnotationRetryHandled))

			mock.PreacceptErr = nil
			_, err = reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.Preaccepted).To(Equal([]string{vmName + " pub-new"}))
			Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(BeEmpty())
			Expect(drainEvents(reconciler)).To(ContainElement(And(
				HavePrefix("Normal SaltReconvergenceRequested "), ContainSubstring("key resent"),
				HaveSuffix("(JID: jid-preaccept)"))))
		})

		It("should not send a key on a first-chain retry of a VM that recorded none", func() {
			vm := makeFirstChainFailedVM("Failed/Ping", map[string]string{AnnotationRetryRequest: "CHG0050003"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.Preaccepted).To(BeEmpty())
		})

		It("should leave a first-chain failure alone without a trigger, and after handling one", func() {
			vm := makeFirstChainFailedVM("Failed/Ping", map[string]string{
				AnnotationRetryRequest: "CHG0050001",
				AnnotationRetryHandled: "CHG0050001",
			})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Ping"))
		})

		It("should restart a first-chain failure when the namespace bulk retry token changes", func() {
			vm := makeFirstChainFailedVM("Failed/Ping", nil)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })
			setBulkRetryToken("CHG0099998")

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			annotations := getVM().GetAnnotations()
			Expect(annotations[AnnotationSaltStatus]).To(BeEmpty())
			Expect(annotations[AnnotationBulkRetryHandled]).To(Equal("CHG0099998"))
		})

		It("should rescue a stranded VM when the namespace bulk retry token changes", func() {
			state := map[string]string{AnnotationRoles: "web_server"}
			vm := makeFailedVM("Failed/Highstate", state, state)
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })
			setBulkRetryToken("CHG0099999")

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			annotations := getVM().GetAnnotations()
			Expect(annotations[AnnotationSaltStatus]).To(BeEmpty())
			Expect(annotations[AnnotationBulkRetryHandled]).To(Equal("CHG0099999"))
		})

		It("should not re-run a healthy VM on a bulk retry, but should consume the token", func() {
			state := map[string]string{AnnotationRoles: "web_server"}
			annotations := mergeAnnotations(map[string]string{
				AnnotationManaged:    "true",
				AnnotationKeyStatus:  "Accepted",
				AnnotationMinionID:   vmName,
				AnnotationSaltStatus: "Ready",
				AnnotationReady:      "true",
			}, state)
			annotations[AnnotationRolesHash] = computeIntentHash(
				mergeAnnotations(map[string]string{AnnotationManaged: "true"}, state))
			vm := makeVM(vmName, saltCfgNS, annotations)
			vm.SetFinalizers([]string{saltFinalizer})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })
			setBulkRetryToken("CHG0099999")

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := getVM().GetAnnotations()
			Expect(updated[AnnotationSaltStatus]).To(Equal("Ready"), "a healthy VM must not be disturbed")
			Expect(updated[AnnotationBulkRetryHandled]).To(Equal("CHG0099999"), "but must consume the token")
		})

		It("should force a re-run on a healthy VM when a retry is explicitly requested", func() {
			state := map[string]string{AnnotationRoles: "web_server"}
			annotations := mergeAnnotations(map[string]string{
				AnnotationManaged:      "true",
				AnnotationKeyStatus:    "Accepted",
				AnnotationMinionID:     vmName,
				AnnotationSaltStatus:   "Ready",
				AnnotationReady:        "true",
				AnnotationRetryRequest: "CHG0042000",
			}, state)
			annotations[AnnotationRolesHash] = computeIntentHash(
				mergeAnnotations(map[string]string{AnnotationManaged: "true"}, state))
			vm := makeVM(vmName, saltCfgNS, annotations)
			vm.SetFinalizers([]string{saltFinalizer})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())

			updated := getVM().GetAnnotations()
			Expect(updated[AnnotationSaltStatus]).To(Equal("HighstateDispatched"))
			Expect(updated[AnnotationRetryHandled]).To(Equal("CHG0042000"))
		})

		DescribeTable("should consume the retry request when a Day-2 run fails, so it is not run again",
			func(failStep, wantEvent string, setup func(m *mockSaltClient)) {
				state := map[string]string{AnnotationRoles: "web_server"}
				annotations := mergeAnnotations(map[string]string{
					AnnotationManaged:      "true",
					AnnotationKeyStatus:    "Accepted",
					AnnotationMinionID:     vmName,
					AnnotationSaltStatus:   "Ready",
					AnnotationReady:        "true",
					AnnotationRetryRequest: "CHG0042001",
				}, state)
				annotations[AnnotationRolesHash] = computeIntentHash(
					mergeAnnotations(map[string]string{AnnotationManaged: "true"}, state))
				vm := makeVM(vmName, saltCfgNS, annotations)
				vm.SetFinalizers([]string{saltFinalizer})
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })
				setup(mock)

				_, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
				updated := getVM().GetAnnotations()
				Expect(updated[AnnotationSaltStatus]).To(Equal(failStep))
				Expect(updated[AnnotationRetryHandled]).To(Equal("CHG0042001"))
				Expect(drainEvents(reconciler)).To(ContainElement(ContainSubstring(wantEvent)))

				_, err = reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal(failStep))
				Expect(mock.Pings).To(BeZero())
			},
			Entry("refresh_pillar fails", "Failed/PillarRefresh", "returned false (JID: jid-pillar)",
				func(m *mockSaltClient) { m.PillarFails = true }),
			Entry("the highstate dispatch fails", "Failed/HighstateDispatch", "raas unavailable",
				func(m *mockSaltClient) { m.DispatchErr = errors.New("raas unavailable") }),
		)

		Describe("Scheduled enforcement", func() {
			setEnforcementInterval := func(interval string) {
				GinkgoHelper()
				cfg := &saltv1alpha1.SaltKeyConfig{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "salt-config", Namespace: saltCfgNS}, cfg)).To(Succeed())
				original := cfg.DeepCopy()
				cfg.Spec.EnforcementInterval = interval
				Expect(k8sClient.Patch(ctx, cfg, client.MergeFrom(original))).To(Succeed())
			}

			makeReadyVM := func(lastHighstateAge time.Duration) *unstructured.Unstructured {
				GinkgoHelper()
				state := map[string]string{AnnotationRoles: "web_server"}
				annotations := mergeAnnotations(map[string]string{
					AnnotationManaged:         "true",
					AnnotationKeyStatus:       "Accepted",
					AnnotationMinionID:        vmName,
					AnnotationSaltStatus:      "Ready",
					AnnotationReady:           "true",
					AnnotationHighstateStatus: "Success",
					AnnotationHighstateTime: time.Now().UTC().
						Add(-lastHighstateAge).Format(time.RFC3339),
				}, state)
				annotations[AnnotationRolesHash] = computeIntentHash(
					mergeAnnotations(map[string]string{AnnotationManaged: "true"}, state))
				vm := makeVM(vmName, saltCfgNS, annotations)
				vm.SetFinalizers([]string{saltFinalizer})
				return vm
			}

			It("should never fire on a VM stranded in a terminal Failed state", func() {
				setEnforcementInterval("1s")
				state := map[string]string{AnnotationRoles: "web_server"}
				vm := makeFailedVM("Failed/Highstate", state, mergeAnnotations(state, map[string]string{
					AnnotationHighstateTime: time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339),
				}))
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

				_, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal("Failed/Highstate"),
					"scheduled enforcement must leave terminal failures alone, not auto-retry them")
			})

			It("should not fire when no interval is configured", func() {
				vm := makeReadyVM(365 * 24 * time.Hour)
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

				result, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal("Ready"),
					"a VM with no enforcementInterval must stay dormant regardless of how old its last highstate is")
				Expect(result.RequeueAfter).To(BeZero(),
					"and must not be requeued, or the operator would poll every Ready VM forever for nothing")
			})

			It("should not fire before the interval has elapsed, and should requeue", func() {
				setEnforcementInterval("24h")
				vm := makeReadyVM(time.Hour)
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

				result, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(getVM().GetAnnotations()[AnnotationSaltStatus]).To(Equal("Ready"))
				Expect(result.RequeueAfter).To(BeNumerically(">", 22*time.Hour),
					"a VM not yet due must come back on its own when it is")
			})

			It("should reject a malformed interval at the API rather than silently disabling it", func() {
				cfg := &saltv1alpha1.SaltKeyConfig{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-interval", Namespace: saltCfgNS},
					Spec: saltv1alpha1.SaltKeyConfigSpec{
						RaasURL:             "https://aria-config.test:443",
						CredentialsSecret:   "salt-raas-creds",
						MasterID:            "test-master",
						EnforcementInterval: "24 hours",
					},
				}
				err := k8sClient.Create(ctx, cfg)
				Expect(err).To(HaveOccurred(), "a malformed duration must not reach the controller at all")
				Expect(err.Error()).To(ContainSubstring("enforcementInterval"))
			})

			It("should re-run the chain once the interval has elapsed", func() {
				setEnforcementInterval("24h")
				vm := makeReadyVM(48 * time.Hour)
				Expect(k8sClient.Create(ctx, vm)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

				_, err := reconcileStep(ctx, reconciler, req)
				Expect(err).NotTo(HaveOccurred())

				updated := getVM().GetAnnotations()
				Expect(updated[AnnotationSaltStatus]).To(Equal("HighstateDispatched"),
					"an overdue Ready VM must re-run the full chain, not just be marked")
				Expect(updated[AnnotationHighstateStatus]).To(Equal("InProgress"))
			})
		})
	})

	Context("Delete flow (Phase 6)", func() {
		var saltCfgNS string

		BeforeEach(func() {
			saltCfgNS = "delete-" + randomSuffix()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: saltCfgNS}}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })
			makeSaltKeyConfig(ctx, saltCfgNS)
			req.Namespace = saltCfgNS
		})

		It("should delete key and annotate Deleted when DeletionTimestamp is set", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Accepted",
				AnnotationMinionID:  vmName,
			})
			vm.SetFinalizers([]string{"test.vcf.io/hold"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())

			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetDeletionTimestamp()).NotTo(BeNil())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.DeletedKeys).To(ContainElement(vmName))
			Expect(drainEvents(reconciler)).To(ContainElement(And(
				HavePrefix("Normal SaltKeyDeleted "), ContainSubstring("Salt key deleted"),
				HaveSuffix("(JID: jid-delete)"))))

			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})

		It("should remove operator finalizer after successful key deletion", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Accepted",
				AnnotationMinionID:  vmName,
			})
			vm.SetFinalizers([]string{"test.vcf.io/hold", saltFinalizer})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.DeletedKeys).To(ContainElement(vmName))

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetFinalizers()).NotTo(ContainElement(saltFinalizer))

			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})

		It("should skip the RaaS delete and remove the finalizer when the key is already Deleted", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "true",
				AnnotationKeyStatus: "Deleted",
				AnnotationMinionID:  vmName,
			})
			vm.SetFinalizers([]string{"test.vcf.io/hold", saltFinalizer})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.DeletedKeys).To(BeEmpty())
			Expect(drainEvents(reconciler)).To(BeEmpty())

			updated := getVM(ctx, req.NamespacedName)
			Expect(updated.GetFinalizers()).NotTo(ContainElement(saltFinalizer))

			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})

		It("should delete the key and remove the finalizer of a VM unmanaged before its delete", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "false",
				AnnotationKeyStatus: "Accepted",
				AnnotationMinionID:  vmName,
			})
			vm.SetFinalizers([]string{"test.vcf.io/hold", saltFinalizer})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.DeletedKeys).To(ContainElement(vmName))
			Expect(drainEvents(reconciler)).To(ContainElement(HavePrefix("Normal SaltKeyDeleted ")))

			updated := getVM(ctx, req.NamespacedName)
			Expect(updated.GetFinalizers()).NotTo(ContainElement(saltFinalizer))

			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})

		It("should leave a deleted unmanaged VM alone when it does not carry the operator finalizer", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:   "false",
				AnnotationKeyStatus: "Accepted",
				AnnotationMinionID:  vmName,
			})
			vm.SetFinalizers([]string{"test.vcf.io/hold"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.DeletedKeys).To(BeEmpty())
			Expect(drainEvents(reconciler)).To(BeEmpty())

			updated := getVM(ctx, req.NamespacedName)
			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})

		It("should start no work on a live VM that was unmanaged", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:      "false",
				AnnotationKeyStatus:    "Accepted",
				AnnotationMinionID:     vmName,
				AnnotationRetryRequest: "1",
			})
			vm.SetFinalizers([]string{saltFinalizer})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			DeferCleanup(func() {
				updated := getVM(ctx, req.NamespacedName)
				patch := client.MergeFrom(updated.DeepCopy())
				updated.SetFinalizers(nil)
				_ = k8sClient.Patch(ctx, updated, patch)
				_ = k8sClient.Delete(ctx, updated)
			})

			res, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(reconcile.Result{}))
			Expect(mock.DeletedKeys).To(BeEmpty())
			Expect(mock.Pings).To(BeZero())
			Expect(drainEvents(reconciler)).To(BeEmpty())
			Expect(getVM(ctx, req.NamespacedName).GetFinalizers()).To(ContainElement(saltFinalizer))
		})

		It("should skip key deletion when no MinionID annotation is present", func() {
			vm := makeVM(vmName, saltCfgNS, map[string]string{AnnotationManaged: "true"})
			vm.SetFinalizers([]string{"test.vcf.io/hold"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(mock.DeletedKeys).To(BeEmpty(), "should not call DeleteKey if no MinionID annotation")

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})

		It("should annotate DeleteFailed but not error when RaaS delete fails", func() {
			mock.DeleteErr = errors.New("key not found")

			vm := makeVM(vmName, saltCfgNS, map[string]string{
				AnnotationManaged:  "true",
				AnnotationMinionID: vmName,
			})
			vm.SetFinalizers([]string{"test.vcf.io/hold"})
			Expect(k8sClient.Create(ctx, vm)).To(Succeed())
			Expect(k8sClient.Delete(ctx, vm)).To(Succeed())

			_, err := reconcileStep(ctx, reconciler, req)
			Expect(err).NotTo(HaveOccurred(), "fire-and-forget: delete errors must not propagate")

			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(virtualMachineGVK)
			Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
			Expect(updated.GetAnnotations()[AnnotationKeyStatus]).To(Equal("DeleteFailed"))
			Expect(drainEvents(reconciler)).To(ContainElement(And(
				HavePrefix("Warning SaltKeyDeleteFailed "), HaveSuffix("(JID: jid-delete)"))))

			patch := client.MergeFrom(updated.DeepCopy())
			updated.SetFinalizers(nil)
			_ = k8sClient.Patch(ctx, updated, patch)
		})
	})
})

var _ = Describe("VirtualMachine SaltKeyConfig watch mapper", func() {
	var (
		ns    string
		nsObj *corev1.Namespace
	)

	BeforeEach(func() {
		ns = "vm-mapper-" + randomSuffix()
		nsObj = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		Expect(k8sClient.Create(ctx, nsObj)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, nsObj) })
	})

	It("should enqueue managed VMs when their SaltKeyConfig changes", func() {
		vmName := "mapper-vm-" + randomSuffix()
		vm := makeVM(vmName, ns, map[string]string{AnnotationManaged: "true"})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())

		cfg := &saltv1alpha1.SaltKeyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: ns},
			Spec: saltv1alpha1.SaltKeyConfigSpec{
				RaasURL:           "https://aria.test:443",
				CredentialsSecret: "creds",
				MasterID:          "test-master",
			},
		}
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cfg) })

		r := newTestReconciler(&mockSaltClient{})
		reqs := r.saltKeyConfigToVMs(ctx, cfg)
		Expect(reqs).To(HaveLen(1))
		Expect(reqs[0].NamespacedName).To(Equal(types.NamespacedName{Name: vmName, Namespace: ns}))
	})

	It("should return no requests when no managed VMs exist in the namespace", func() {
		vmName := "unmanaged-vm-" + randomSuffix()
		vm := makeVM(vmName, ns, map[string]string{AnnotationManaged: "false"})
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

		cfg := &saltv1alpha1.SaltKeyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cfg2", Namespace: ns},
			Spec: saltv1alpha1.SaltKeyConfigSpec{
				RaasURL:           "https://aria.test:443",
				CredentialsSecret: "creds",
				MasterID:          "test-master",
			},
		}
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cfg) })

		r := newTestReconciler(&mockSaltClient{})
		reqs := r.saltKeyConfigToVMs(ctx, cfg)
		Expect(reqs).To(BeEmpty())
	})
})

var _ = Describe("VirtualMachine update filter", func() {
	base := func() *unstructured.Unstructured {
		vm := makeVM("filter-vm", "filter-ns", map[string]string{
			AnnotationManaged:    "true",
			AnnotationRoles:      "web_server",
			AnnotationSaltStatus: "HighstateDispatched",
		})
		vm.SetResourceVersion("100")
		Expect(unstructured.SetNestedSlice(vm.Object, []any{
			map[string]any{"type": vmBackupCondition, "status": "False"},
		}, "status", "conditions")).To(Succeed())
		return vm
	}

	DescribeTable("should skip an update only when the operator's own annotations changed",
		func(change func(vm *unstructured.Unstructured), skip bool) {
			oldVM := base()
			newVM := base()
			newVM.SetResourceVersion("101")
			change(newVM)
			Expect(ownWritesOnly(oldVM, newVM)).To(Equal(skip))
		},
		Entry("operator status annotations", func(vm *unstructured.Unstructured) {
			a := vm.GetAnnotations()
			a[AnnotationSaltStatus] = "Ready"
			a[AnnotationHighstateJID] = "20261019163758751561"
			a[AnnotationRetryHandled] = "CHG1"
			vm.SetAnnotations(a)
		}, true),
		Entry("the probe, the pending step and the stale key wait", func(vm *unstructured.Unstructured) {
			a := vm.GetAnnotations()
			a[AnnotationProbeJID] = "20261112150000000001"
			a[AnnotationPendingStep] = `{"fun":"test.ping","jid":"20261112150000000002","at":"2026-11-12T15:00:00Z"}`
			a[AnnotationStaleKeySince] = "2026-11-12T15:00:00Z"
			vm.SetAnnotations(a)
		}, true),
		Entry("nothing but the resource version", func(*unstructured.Unstructured) {}, true),
		Entry("a tenant intent annotation", func(vm *unstructured.Unstructured) {
			a := vm.GetAnnotations()
			a[AnnotationRoles] = "db_server"
			vm.SetAnnotations(a)
		}, false),
		Entry("a retry request", func(vm *unstructured.Unstructured) {
			a := vm.GetAnnotations()
			a[AnnotationRetryRequest] = "CHG2"
			vm.SetAnnotations(a)
		}, false),
		Entry("the VM status", func(vm *unstructured.Unstructured) {
			Expect(unstructured.SetNestedField(vm.Object, "10.0.0.5", "status", "network", "primaryIP4")).To(Succeed())
		}, false),
		Entry("the VM Ready condition from a readiness probe", func(vm *unstructured.Unstructured) {
			conds, _, _ := unstructured.NestedSlice(vm.Object, "status", "conditions")
			conds = append(conds, map[string]any{"type": vmConditionReady, "status": "True"})
			Expect(unstructured.SetNestedSlice(vm.Object, conds, "status", "conditions")).To(Succeed())
		}, false),
		Entry("the VM Operator backup version", func(vm *unstructured.Unstructured) {
			a := vm.GetAnnotations()
			a[vmBackupVersionAnnotation] = "1792737965138"
			vm.SetAnnotations(a)
		}, true),
		Entry("the VM Operator conversion copy", func(vm *unstructured.Unstructured) {
			a := vm.GetAnnotations()
			a[vmConversionAnnotation] = `{"apiVersion":"vmoperator.vmware.com/v1alpha5","kind":"VirtualMachine"}`
			vm.SetAnnotations(a)
		}, true),
		Entry("the VM Operator backup condition", func(vm *unstructured.Unstructured) {
			Expect(unstructured.SetNestedSlice(vm.Object, []any{
				map[string]any{"type": vmBackupCondition, "status": "True"},
			}, "status", "conditions")).To(Succeed())
		}, true),
		Entry("another VM condition", func(vm *unstructured.Unstructured) {
			Expect(unstructured.SetNestedSlice(vm.Object, []any{
				map[string]any{"type": vmBackupCondition, "status": "True"},
				map[string]any{"type": "VirtualMachineToolsReady", "status": "True"},
			}, "status", "conditions")).To(Succeed())
		}, false),
		Entry("deletion", func(vm *unstructured.Unstructured) {
			now := metav1.Now()
			vm.SetDeletionTimestamp(&now)
		}, false),
		Entry("a finalizer", func(vm *unstructured.Unstructured) {
			vm.SetFinalizers([]string{saltFinalizer})
		}, false),
	)
})

var _ = Describe("parseDurationOrDefault", func() {
	It("returns fallback for empty string", func() {
		Expect(parseDurationOrDefault("", 5*time.Second)).To(Equal(5 * time.Second))
	})
	It("returns parsed duration for valid string", func() {
		Expect(parseDurationOrDefault("10m", 5*time.Second)).To(Equal(10 * time.Minute))
	})
	It("returns fallback for invalid duration string", func() {
		Expect(parseDurationOrDefault("not-a-duration", 5*time.Second)).To(Equal(5 * time.Second))
	})
})

var suffixCounter atomic.Int64

func randomSuffix() string {
	return fmt.Sprintf("%d", suffixCounter.Add(1))
}
