/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

const AnnotationHealth = "salt.vcf.io/health"

const LabelVMUID = "salt.vcf.io/vm-uid"

const maxHealthLength = 512

func isEvidence(key string) bool {
	return nonIntentAnnotations[key] && key != AnnotationRetryRequest && key != AnnotationHealth
}

func ownedBy(m *saltv1alpha1.SaltMinion, vm *unstructured.Unstructured) bool {
	return m.Labels[LabelVMUID] == string(vm.GetUID())
}

func (r *VirtualMachineReconciler) loadMinion(
	ctx context.Context,
	reader client.Reader,
	key client.ObjectKey,
) (*saltv1alpha1.SaltMinion, error) {
	m := &saltv1alpha1.SaltMinion{}
	err := reader.Get(ctx, key, m)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get SaltMinion %s/%s: %w", key.Namespace, key.Name, err)
	}
	return m, nil
}

func (r *VirtualMachineReconciler) deleteMinion(ctx context.Context, m *saltv1alpha1.SaltMinion) error {
	uid := m.UID
	if err := r.Delete(ctx, m, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete SaltMinion %s/%s: %w", m.Namespace, m.Name, err)
	}
	return nil
}

func (r *VirtualMachineReconciler) deleteOrphanMinion(ctx context.Context, key client.ObjectKey) error {
	m, err := r.loadMinion(ctx, r.reader(), key)
	if err != nil || m == nil {
		return err
	}
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(virtualMachineGVK)
	err = r.reader().Get(ctx, key, vm)
	if err == nil && ownedBy(m, vm) {
		return nil
	}
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	return r.deleteMinion(ctx, m)
}

func (r *VirtualMachineReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *VirtualMachineReconciler) overlayEvidence(ctx context.Context, vm *unstructured.Unstructured) error {
	m, err := r.loadMinion(ctx, r.reader(), client.ObjectKeyFromObject(vm))
	if err != nil {
		return err
	}
	var evidence map[string]string
	if m != nil && ownedBy(m, vm) {
		evidence = toEvidence(m.Status)
	}
	setEvidence(vm, evidence)
	return nil
}

func setEvidence(vm *unstructured.Unstructured, evidence map[string]string) {
	annotations := vm.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	maps.DeleteFunc(annotations, func(k, _ string) bool { return isEvidence(k) })
	maps.Copy(annotations, evidence)
	vm.SetAnnotations(annotations)
}

func evidenceOf(vm *unstructured.Unstructured) map[string]string {
	evidence := make(map[string]string)
	for k, v := range vm.GetAnnotations() {
		if isEvidence(k) {
			evidence[k] = v
		}
	}
	return evidence
}

func (r *VirtualMachineReconciler) patchVM(ctx context.Context, vm *unstructured.Unstructured, patch client.Patch) error {
	evidence := evidenceOf(vm)
	err := r.Patch(ctx, vm, patch)
	setEvidence(vm, evidence)
	return err
}

func (r *VirtualMachineReconciler) writeEvidence(
	ctx context.Context,
	vm *unstructured.Unstructured,
	set map[string]string,
	remove []string,
) error {
	evidence := evidenceOf(vm)
	maps.Copy(evidence, set)
	for _, k := range remove {
		delete(evidence, k)
	}

	m, err := r.loadMinion(ctx, r.reader(), client.ObjectKeyFromObject(vm))
	if err != nil {
		return err
	}
	if m != nil && !ownedBy(m, vm) {
		if err := r.deleteMinion(ctx, m); err != nil {
			return err
		}
		m = nil
	}
	if m == nil {
		m = &saltv1alpha1.SaltMinion{ObjectMeta: metav1.ObjectMeta{
			Name:      vm.GetName(),
			Namespace: vm.GetNamespace(),
			Labels:    map[string]string{LabelVMUID: string(vm.GetUID())},
		}}
		if err := r.Create(ctx, m); err != nil {
			return fmt.Errorf("create SaltMinion %s/%s: %w", m.Namespace, m.Name, err)
		}
	}

	status, err := fromEvidence(evidence)
	if err != nil {
		return err
	}
	status.Health = saltHealth(evidence)
	if !equalStatus(m.Status, status) {
		patch := client.MergeFromWithOptions(m.DeepCopy(), client.MergeFromWithOptimisticLock{})
		m.Status = status
		if err := r.Status().Patch(ctx, m, patch); err != nil {
			return fmt.Errorf("write SaltMinion %s/%s: %w", m.Namespace, m.Name, err)
		}
	}
	setEvidence(vm, evidence)

	if vm.GetAnnotations()[AnnotationHealth] == status.Health {
		return nil
	}
	return r.patchVM(ctx, vm, healthPatch(status.Health))
}

func healthPatch(health string) client.Patch {
	raw, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{AnnotationHealth: health},
	}})
	return client.RawPatch("application/merge-patch+json", raw)
}

func equalStatus(a, b saltv1alpha1.SaltMinionStatus) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return string(ra) == string(rb)
}

func formatTime(t *metav1.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func parseTime(key, s string) (*metav1.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return &metav1.Time{Time: t}, nil
}

func putString(m map[string]string, key, value string) {
	if value != "" {
		m[key] = value
	}
}

func toEvidence(s saltv1alpha1.SaltMinionStatus) map[string]string {
	m := make(map[string]string)
	putString(m, AnnotationMinionID, s.MinionID)
	putString(m, AnnotationMatchMethod, s.MatchMethod)
	putString(m, AnnotationKeyStatus, s.KeyStatus)
	putString(m, AnnotationAcceptedAt, formatTime(s.AcceptedAt))
	if s.KeyCleared {
		m[AnnotationKeyCleared] = annotationTrue
	}
	if len(s.PublicKeys) > 0 {
		raw, _ := json.Marshal(s.PublicKeys)
		m[AnnotationMinionPublicKeys] = string(raw)
	}
	putString(m, AnnotationStaleKeySince, formatTime(s.StaleKeySince))
	putString(m, AnnotationSaltStatus, s.SaltStatus)
	if s.Ready != nil {
		m[AnnotationReady] = strconv.FormatBool(*s.Ready)
	}
	putString(m, AnnotationRolesHash, s.IntentHash)
	putString(m, AnnotationHighstateJID, s.Highstate.JID)
	putString(m, AnnotationHighstateStatus, s.Highstate.Status)
	putString(m, AnnotationHighstateTime, formatTime(s.Highstate.Time))
	if s.Highstate.FailedCount != nil {
		m[AnnotationHighstateFailedCount] = strconv.Itoa(int(*s.Highstate.FailedCount))
		m[AnnotationHighstateFailedStates] = s.Highstate.FailedStates
	}
	putString(m, AnnotationProbeJID, s.ProbeJID)
	putString(m, AnnotationProbeAt, formatTime(s.ProbeAt))
	if p := s.PendingStep; p != nil {
		raw, _ := json.Marshal(pendingStep{
			Fun: p.Function, JID: p.JID, At: p.Since.UTC().Format(time.RFC3339), MasterSeen: p.MasterSeen,
		})
		m[AnnotationPendingStep] = string(raw)
	}
	putString(m, AnnotationRetryHandled, s.RetryHandled)
	putString(m, AnnotationBulkRetryHandled, s.BulkRetryHandled)
	return m
}

func fromEvidence(m map[string]string) (saltv1alpha1.SaltMinionStatus, error) {
	s := saltv1alpha1.SaltMinionStatus{
		MinionID:         m[AnnotationMinionID],
		MatchMethod:      m[AnnotationMatchMethod],
		KeyStatus:        m[AnnotationKeyStatus],
		KeyCleared:       m[AnnotationKeyCleared] == annotationTrue,
		SaltStatus:       m[AnnotationSaltStatus],
		IntentHash:       m[AnnotationRolesHash],
		ProbeJID:         m[AnnotationProbeJID],
		RetryHandled:     m[AnnotationRetryHandled],
		BulkRetryHandled: m[AnnotationBulkRetryHandled],
		Highstate: saltv1alpha1.HighstateResult{
			JID:          m[AnnotationHighstateJID],
			Status:       m[AnnotationHighstateStatus],
			FailedStates: m[AnnotationHighstateFailedStates],
		},
	}
	var err error
	if s.AcceptedAt, err = parseTime(AnnotationAcceptedAt, m[AnnotationAcceptedAt]); err != nil {
		return s, err
	}
	if s.StaleKeySince, err = parseTime(AnnotationStaleKeySince, m[AnnotationStaleKeySince]); err != nil {
		return s, err
	}
	if s.ProbeAt, err = parseTime(AnnotationProbeAt, m[AnnotationProbeAt]); err != nil {
		return s, err
	}
	if s.Highstate.Time, err = parseTime(AnnotationHighstateTime, m[AnnotationHighstateTime]); err != nil {
		return s, err
	}
	if raw := m[AnnotationMinionPublicKeys]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &s.PublicKeys); err != nil {
			return s, fmt.Errorf("%s: %w", AnnotationMinionPublicKeys, err)
		}
	}
	if v, ok := m[AnnotationReady]; ok && v != "" {
		s.Ready = ptr.To(v == annotationTrue)
	}
	if v := m[AnnotationHighstateFailedCount]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return s, fmt.Errorf("%s: %w", AnnotationHighstateFailedCount, err)
		}
		s.Highstate.FailedCount = ptr.To(int32(n))
	}
	if raw := m[AnnotationPendingStep]; raw != "" {
		var p pendingStep
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return s, fmt.Errorf("%s: %w", AnnotationPendingStep, err)
		}
		at, err := time.Parse(time.RFC3339, p.At)
		if err != nil {
			return s, fmt.Errorf("%s: %w", AnnotationPendingStep, err)
		}
		s.PendingStep = &saltv1alpha1.PendingStep{
			Function: p.Fun, JID: p.JID, Since: metav1.Time{Time: at}, MasterSeen: p.MasterSeen,
		}
	}
	return s, nil
}

func saltHealth(m map[string]string) string {
	keyStatus, saltStatus := m[AnnotationKeyStatus], m[AnnotationSaltStatus]
	highstate, failedStates := m[AnnotationHighstateStatus], m[AnnotationHighstateFailedStates]
	failedCount := m[AnnotationHighstateFailedCount]
	withStates := func(msg string) string {
		if failedStates != "" {
			msg += ": " + failedStates
		}
		return msg
	}
	var health string
	switch {
	case keyStatus == keyStatusFailed && m[AnnotationStaleKeySince] != "":
		health = "Degraded: the Salt master has another accepted key for the minion ID"
	case keyStatus == keyStatusFailed && saltStatus == saltStatusFailedKeyProof:
		health = "Degraded: the minion answering for this ID does not hold the operator's key"
	case keyStatus == keyStatusFailed:
		health = "Degraded: Salt key acceptance failed"
	case keyStatus == keyStatusTimedOut:
		health = "Degraded: Salt minion not answering after acceptTimeout, still checking"
	case keyStatus == "DeleteFailed":
		health = "Degraded: Salt key deletion failed"
	case strings.HasPrefix(saltStatus, "Failed/"):
		health = "Degraded: Salt management failed at step " + saltStatus
	case highstate == "Failed":
		health = withStates("Degraded: highstate failed")
	case failedCount != "" && failedCount != "0":
		health = withStates("Degraded: " + failedCount + " state(s) failed in the last highstate")
	case m[AnnotationReady] == annotationTrue && highstate == "Success":
		health = "Healthy: highstate succeeded"
	case keyStatus == "":
		health = "Progressing: waiting for Salt key acceptance"
	case saltStatus == "":
		health = "Progressing: key " + keyStatus + ", waiting for the Salt bootstrap"
	default:
		health = "Progressing: Salt bootstrap at " + saltStatus
	}
	if len(health) > maxHealthLength {
		health = health[:maxHealthLength]
	}
	return health
}
