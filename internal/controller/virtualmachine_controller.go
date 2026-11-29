/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/singleflight"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	utilwait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
	"github.com/stanimir-kozarev/vcf-salt-operator/internal/raasconn"
	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

const saltFinalizer = "salt.vcf.io/cleanup"

const postAcceptStepTimeout = 2 * time.Minute

const stepPollInterval = 10 * time.Second

const staleKeyGrace = 2 * time.Minute

const staleKeyRecheck = time.Minute

var minMasterSilence = time.Minute

const eventMasterSilent = "SaltMasterSilent"

const postAcceptDelay = 30 * time.Second

const maxBootstrapDuration = 10 * time.Minute

const (
	preseedProbeInterval = time.Minute
	preseedProbeDelay    = 2 * time.Minute
	lateProbeMaxInterval = 30 * time.Minute
	lateProbeLimit       = 24 * time.Hour
)

const intentHashVersion = "v2:"

const (
	intentSkewRetry         = 120 * time.Second
	intentSkewBound         = 10 * time.Minute
	stateIntentSkew         = "pillar_guard_intent_skew"
	stateIntentUnverifiable = "pillar_guard_intent_unverifiable"
)

const failedStatusPrefix = "Failed/"

const saltStatusReady = "Ready"

const saltStatusHighstateDispatched = "HighstateDispatched"

const (
	saltStatusKeyProven      = "KeyProven"
	saltStatusFailedKeyProof = failedStatusPrefix + "KeyProof"
)

const (
	keyStatusAccepted         = "Accepted"
	keyStatusFailed           = "Failed"
	highstateStatusFailed     = "Failed"
	saltStatusPillarRefreshed = "PillarRefreshed"
	keyStatusDeleted          = "Deleted"
	keyStatusPreseeded        = "Preseeded"
	keyStatusTimedOut         = "TimedOut"
	matchMethodPreseed        = "preseed"
	matchMethodName           = "name"
	bootstrapSecretSuffix     = "-salt-bootstrap"
	bootstrapKeyCleared       = "cleared"
	guestSignalKey            = "salt-key-written"
)

const (
	annotationTrue  = "true"
	annotationFalse = "false"
)

const (
	AnnotationManaged = "salt.vcf.io/managed"

	AnnotationKeyStatus = "salt.vcf.io/key-status"

	AnnotationMinionID = "salt.vcf.io/minion-id"

	AnnotationMatchMethod = "salt.vcf.io/match-method"

	AnnotationSaltStatus = "salt.vcf.io/salt-status"

	AnnotationReady = "salt.vcf.io/ready"

	AnnotationHighstateJID = "salt.vcf.io/highstate-jid"

	AnnotationHighstateStatus = "salt.vcf.io/highstate-status"

	AnnotationHighstateTime = "salt.vcf.io/highstate-time"

	AnnotationRoles = "salt.vcf.io/roles"

	AnnotationRolesHash = "salt.vcf.io/roles-hash"

	AnnotationAcceptedAt = "salt.vcf.io/accepted-at"

	AnnotationKeyCleared = "salt.vcf.io/key-cleared"

	AnnotationMinionPublicKeys = "salt.vcf.io/minion-public-keys"

	AnnotationHighstateFailedCount = "salt.vcf.io/highstate-failed-count"

	AnnotationHighstateFailedStates = "salt.vcf.io/highstate-failed-states"

	AnnotationRetryRequest = "salt.vcf.io/retry-request"

	AnnotationRetryHandled = "salt.vcf.io/retry-handled"

	AnnotationBulkRetryHandled = "salt.vcf.io/bulk-retry-handled"

	AnnotationProbeJID = "salt.vcf.io/probe-jid"

	AnnotationProbeAt = "salt.vcf.io/probe-at"

	AnnotationPendingStep = "salt.vcf.io/pending-step"

	AnnotationStaleKeySince = "salt.vcf.io/stale-key-since"
)

var nonIntentAnnotations = map[string]bool{
	AnnotationKeyStatus:             true,
	AnnotationMinionID:              true,
	AnnotationMatchMethod:           true,
	AnnotationSaltStatus:            true,
	AnnotationReady:                 true,
	AnnotationHighstateJID:          true,
	AnnotationHighstateStatus:       true,
	AnnotationHighstateTime:         true,
	AnnotationRolesHash:             true,
	AnnotationAcceptedAt:            true,
	AnnotationKeyCleared:            true,
	AnnotationMinionPublicKeys:      true,
	AnnotationHighstateFailedCount:  true,
	AnnotationHighstateFailedStates: true,
	AnnotationRetryHandled:          true,
	AnnotationBulkRetryHandled:      true,
	AnnotationProbeJID:              true,
	AnnotationProbeAt:               true,
	AnnotationPendingStep:           true,
	AnnotationStaleKeySince:         true,
	AnnotationHealth:                true,

	AnnotationRetryRequest: true,
}

var virtualMachineGVK = schema.GroupVersionKind{
	Group:   "vmoperator.vmware.com",
	Version: "v1alpha4",
	Kind:    "VirtualMachine",
}

type SaltClientFactory func(
	raasURL, username, password, masterID string, skipTLS bool, caBundle string, log logr.Logger,
) salt.Client

const (
	saltClientCacheTTL     = 20 * time.Minute
	rejectedLoginRetryWait = 5 * time.Minute
	connectionRecheck      = 30 * time.Second
)

type saltClientCache struct {
	mu       sync.Mutex
	clients  map[loginKey]cachedClient
	conns    map[types.NamespacedName]resolvedConn
	rejected map[loginKey]rejectedLogin
	logins   singleflight.Group
}

type loginKey struct {
	url           string
	masterID      string
	username      string
	password      string
	skipTLSVerify bool
	caBundle      string
}

func loginKeyOf(conn raasconn.Connection) loginKey {
	return loginKey{
		url:           conn.URL,
		masterID:      conn.MasterID,
		username:      conn.Username,
		password:      conn.Password,
		skipTLSVerify: conn.SkipTLSVerify,
		caBundle:      conn.CABundle,
	}
}

func (k loginKey) flightKey() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %q %q %t %q", k.url, k.masterID, k.username, k.password, k.skipTLSVerify, k.caBundle))
	return hex.EncodeToString(sum[:])
}

type rejectedLogin struct {
	err   error
	until time.Time
}

func (c *saltClientCache) rejectedFor(key loginKey) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.rejected[key]
	if !ok || time.Now().After(e.until) {
		delete(c.rejected, key)
		return nil
	}
	return e.err
}

func (c *saltClientCache) reject(key loginKey, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(c.rejected, func(_ loginKey, e rejectedLogin) bool { return now.After(e.until) })
	c.rejected[key] = rejectedLogin{err: err, until: now.Add(rejectedLoginRetryWait)}
}

type cachedClient struct {
	client    salt.Client
	expiresAt time.Time
}

type resolvedConn struct {
	login     loginKey
	configRV  string
	checkedAt time.Time
}

func (c *saltClientCache) connection(cfg types.NamespacedName, configRV string) (loginKey, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.conns[cfg]
	if !ok || e.configRV != configRV || time.Since(e.checkedAt) > connectionRecheck {
		return loginKey{}, false
	}
	return e.login, true
}

func (c *saltClientCache) client(key loginKey) (salt.Client, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.clients[key]
	if !ok || time.Now().After(e.expiresAt) {
		return nil, false
	}
	return e.client, true
}

func (c *saltClientCache) remember(cfg types.NamespacedName, configRV string, key loginKey, cl salt.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(c.clients, func(_ loginKey, e cachedClient) bool { return now.After(e.expiresAt) })
	maps.DeleteFunc(c.conns, func(_ types.NamespacedName, e resolvedConn) bool {
		return now.Sub(e.checkedAt) > saltClientCacheTTL
	})
	if _, ok := c.clients[key]; !ok {
		c.clients[key] = cachedClient{client: cl, expiresAt: now.Add(saltClientCacheTTL)}
	}
	c.conns[cfg] = resolvedConn{login: key, configRV: configRV, checkedAt: now}
}

type VirtualMachineReconciler struct {
	client.Client
	SaltClientFactory       SaltClientFactory
	Recorder                record.EventRecorder
	DefaultConnection       raasconn.Default
	MaxConcurrentReconciles int
	MinionKeyBits           int
	APIReader               client.Reader
	cacheOnce               sync.Once
	saltCache               *saltClientCache
	proofChallenges         sync.Map
}

func (r *VirtualMachineReconciler) getCache() *saltClientCache {
	r.cacheOnce.Do(func() {
		r.saltCache = &saltClientCache{
			clients:  make(map[loginKey]cachedClient),
			conns:    make(map[types.NamespacedName]resolvedConn),
			rejected: make(map[loginKey]rejectedLogin),
		}
	})
	return r.saltCache
}

// +kubebuilder:rbac:groups=vmoperator.vmware.com,resources=virtualmachines,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=vmoperator.vmware.com,resources=virtualmachines/status,verbs=get
// +kubebuilder:rbac:groups=salt.vcf.io,resources=saltkeyconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=salt.vcf.io,resources=saltminions,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=salt.vcf.io,resources=saltminions/status,verbs=get;patch
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=create;update;patch

func (r *VirtualMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(virtualMachineGVK)
	if err := r.Get(ctx, req.NamespacedName, vm); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.deleteOrphanMinion(ctx, req.NamespacedName)
		}
		return ctrl.Result{}, err
	}

	managed := vm.GetAnnotations()[AnnotationManaged] == annotationTrue
	deleting := !vm.GetDeletionTimestamp().IsZero()
	if !managed && !controllerutil.ContainsFinalizer(vm, saltFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.overlayEvidence(ctx, vm); err != nil {
		return ctrl.Result{}, err
	}

	saltConfig, err := r.findSaltKeyConfig(ctx, req.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if saltConfig == nil {
		return ctrl.Result{}, nil
	}

	log.Info("Reconciling VirtualMachine",
		"name", vm.GetName(),
		"namespace", vm.GetNamespace(),
		"saltConfig", saltConfig.Name,
	)

	if deleting {
		return r.reconcileDelete(ctx, vm, saltConfig)
	}
	if !managed {
		return r.clearUnmanagedKey(ctx, vm, saltConfig)
	}
	if !matchesVMSelector(saltConfig, vm) {
		log.V(1).Info("VirtualMachine does not match the SaltKeyConfig vmSelector, skipping")
		return ctrl.Result{}, nil
	}
	return r.reconcileCreate(ctx, vm, saltConfig)
}

func (r *VirtualMachineReconciler) reconcileCreate(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	requeueAfter := parseDurationOrDefault(cfg.Spec.RequeueInterval, 30*time.Second)
	acceptTimeout := parseDurationOrDefault(cfg.Spec.AcceptTimeout, 10*time.Minute)
	elapsed, created := sinceVSphereCreate(vm)
	timedOut := created && elapsed >= acceptTimeout

	if err := r.clearKeyOnTrigger(ctx, vm, acceptTimeout, timedOut); err != nil {
		return ctrl.Result{}, err
	}

	if vm.GetAnnotations()[AnnotationKeyStatus] != "Accepted" {
		preseeded := vm.GetAnnotations()[AnnotationKeyStatus] == keyStatusPreseeded
		if vm.GetAnnotations()[AnnotationKeyStatus] == keyStatusFailed &&
			vm.GetAnnotations()[AnnotationMatchMethod] == matchMethodPreseed &&
			vm.GetAnnotations()[AnnotationStaleKeySince] == "" {
			return ctrl.Result{}, nil
		}
		if vm.GetAnnotations()[AnnotationKeyStatus] == keyStatusTimedOut {
			powerState, _, _ := unstructured.NestedString(vm.Object, "status", "powerState")
			return r.watchLateMinion(ctx, vm, cfg, powerState, elapsed, acceptTimeout)
		}
		if problems := validation.IsDNS1123Label(vm.GetName()); len(problems) > 0 {
			return ctrl.Result{}, r.refuseVMName(ctx, vm, problems)
		}
		if cfg.Spec.KeyAcceptance == saltv1alpha1.KeyAcceptancePreseed && !preseeded {
			saltClient, err := r.saltClientForVM(ctx, vm, cfg)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("get salt client for %s: %w", vm.GetName(), err)
			}
			return r.runPreseedKey(ctx, vm, cfg, saltClient, requeueAfter)
		}
		phase, _, _ := unstructured.NestedString(vm.Object, "status", "phase")
		powerState, _, _ := unstructured.NestedString(vm.Object, "status", "powerState")
		primaryIP, _, _ := unstructured.NestedString(vm.Object, "status", "network", "primaryIP4")
		running := phase == "Running" || powerState == "PoweredOn"
		if (!running || primaryIP == "") && preseeded && created {
			return r.waitPreseededMinion(ctx, vm, cfg, powerState, elapsed, acceptTimeout, requeueAfter)
		}
		if !running || primaryIP == "" {
			log.Info("Waiting for VM to be running with an IP",
				"name", vm.GetName(),
				"phase", phase, "powerState", powerState, "primaryIP", primaryIP)
			return ctrl.Result{RequeueAfter: requeueAfter}, nil
		}
		if preseeded {
			return r.markPreseedAccepted(ctx, vm,
				fmt.Sprintf("VM running with the preseeded key for minion %q", vm.GetAnnotations()[AnnotationMinionID]),
				requeueAfter)
		}
		saltClient, err := r.saltClientForVM(ctx, vm, cfg)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("get salt client for %s: %w", vm.GetName(), err)
		}
		return r.runAcceptKey(ctx, vm, saltClient, acceptTimeout, requeueAfter)
	}

	if !controllerutil.ContainsFinalizer(vm, saltFinalizer) {
		fp := client.MergeFrom(vm.DeepCopy())
		controllerutil.AddFinalizer(vm, saltFinalizer)
		if err := r.patchVM(ctx, vm, fp); err != nil {
			return ctrl.Result{}, fmt.Errorf("re-add finalizer to %s: %w", vm.GetName(), err)
		}
	}

	saltClient, err := r.saltClientForVM(ctx, vm, cfg)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("get salt client for %s: %w", vm.GetName(), err)
	}
	minionID := vm.GetAnnotations()[AnnotationMinionID]
	return r.reconcilePostAccept(ctx, vm, saltClient, cfg, minionID, requeueAfter)
}

func (r *VirtualMachineReconciler) runAcceptKey(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	acceptTimeout, requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	pendingKeys, err := saltClient.ListPendingKeys(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("list pending keys for %s: %w", vm.GetName(), err)
	}

	minionID := minionIDFor(vm)
	if slices.Contains(pendingKeys, minionID) {
		log.Info("Matched pending Salt key", "name", vm.GetName(), "minionID", minionID)
		acceptJID, err := saltClient.AcceptKey(ctx, minionID)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("accept key %q for %s: %w", minionID, vm.GetName(), err)
		}
		if err := r.patchAnnotations(ctx, vm, map[string]string{
			AnnotationKeyStatus:   "Accepted",
			AnnotationMinionID:    minionID,
			AnnotationMatchMethod: matchMethodName,
			AnnotationAcceptedAt:  time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			return ctrl.Result{}, err
		}
		if !controllerutil.ContainsFinalizer(vm, saltFinalizer) {
			fp := client.MergeFrom(vm.DeepCopy())
			controllerutil.AddFinalizer(vm, saltFinalizer)
			if err := r.patchVM(ctx, vm, fp); err != nil {
				return ctrl.Result{}, err
			}
		}
		r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltKeyAccepted",
			withJID(fmt.Sprintf("Salt key accepted for minion %q", minionID), acceptJID))
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	elapsed, created := sinceVSphereCreate(vm)
	if !created || elapsed < acceptTimeout {
		log.Info("No matching pending key yet, requeueing",
			"name", vm.GetName(), "elapsed", elapsed.Round(time.Second), "timeout", acceptTimeout)
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	if vm.GetAnnotations()[AnnotationKeyStatus] == keyStatusFailed {
		return ctrl.Result{}, nil
	}
	log.Info("Accept timeout exceeded, marking as Failed",
		"name", vm.GetName(), "elapsed", elapsed.Round(time.Second))
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationKeyStatus: keyStatusFailed}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltKeyTimeout",
		fmt.Sprintf("No pending Salt key found for %q after %s", minionID, acceptTimeout))
	return ctrl.Result{}, nil
}

func (r *VirtualMachineReconciler) runPreseedKey(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
	saltClient salt.Client,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	minionID := minionIDFor(vm)

	sent := sentPublicKeys(vm)
	if len(sent) == 0 {
		if res, stop, err := r.checkStaleKey(ctx, vm, cfg, saltClient, minionID, requeueAfter); stop || err != nil {
			return res, err
		}
	}

	genCtx, cancel := context.WithTimeout(ctx, postAcceptStepTimeout)
	defer cancel()
	action := "resent to the master's key runner, already in Secret %s"
	var pub string
	if len(sent) > 0 {
		pub = sent[len(sent)-1]
	} else {
		if !hasGuestProbe(vm) {
			if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationKeyStatus: keyStatusFailed}); err != nil {
				return ctrl.Result{}, err
			}
			r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltGuestProbeMissing",
				fmt.Sprintf("No key generated for minion %q: preseed needs spec.readinessProbe.guestInfo with the key %s, "+
					"so that the private key is cleared once the guest has written it, or use keyAcceptance: discovery "+
					"for VMs without it", minionID, guestSignalKey))
			return ctrl.Result{}, nil
		}
		var err error
		if pub, err = r.writeNewKey(ctx, vm, cfg, minionID); err != nil {
			return ctrl.Result{}, err
		}
		action = "generated, written to Secret %s and sent to the master's key runner"
	}
	jid, err := saltClient.PreacceptKey(genCtx, minionID, pub)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("trust key for %s: %w", minionID, err)
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationKeyStatus:   keyStatusPreseeded,
		AnnotationMinionID:    minionID,
		AnnotationMatchMethod: matchMethodPreseed,
	}); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Preseeded Salt key", "name", vm.GetName(), "minionID", minionID, "jid", jid, "resent", len(sent) > 0)
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltKeyPreseeded",
		withJID(fmt.Sprintf("Salt key for minion %q "+action, minionID, vm.GetName()+bootstrapSecretSuffix), jid))
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *VirtualMachineReconciler) writeNewKey(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
) (string, error) {
	bits := r.MinionKeyBits
	if bits == 0 {
		bits = salt.DefaultMinionKeyBits
	}
	masterPub, err := r.masterPublicKey(ctx, cfg)
	if err != nil {
		return "", fmt.Errorf("master public key for %s: %w", minionID, err)
	}
	pair, err := salt.GenerateKeyPair(bits)
	if err != nil {
		return "", fmt.Errorf("generate key for %s: %w", minionID, err)
	}
	if err := r.writeBootstrapSecret(ctx, vm, minionID, pair, masterPub); err != nil {
		return "", err
	}
	if !controllerutil.ContainsFinalizer(vm, saltFinalizer) {
		fp := client.MergeFrom(vm.DeepCopy())
		controllerutil.AddFinalizer(vm, saltFinalizer)
		if err := r.patchVM(ctx, vm, fp); err != nil {
			return "", err
		}
	}
	sent, err := json.Marshal([]string{pair.Pub})
	if err != nil {
		return "", err
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationMinionPublicKeys: string(sent),
		AnnotationMinionID:         minionID,
	}); err != nil {
		return "", err
	}
	return pair.Pub, nil
}

func (r *VirtualMachineReconciler) checkStaleKey(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
	saltClient salt.Client,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, bool, error) {
	log := logf.FromContext(ctx)
	since := vm.GetAnnotations()[AnnotationStaleKeySince]
	conflict := since != "" && vm.GetAnnotations()[AnnotationKeyStatus] == keyStatusFailed
	states, err := saltClient.KeyStates(ctx, minionID)
	if err != nil {
		if conflict {
			log.Error(err, "Could not read the key state, checking again later", "name", vm.GetName(), "minionID", minionID)
			return ctrl.Result{RequeueAfter: staleKeyRecheck}, true, nil
		}
		log.Error(err, "Could not read the key state, preseeding anyway", "name", vm.GetName(), "minionID", minionID)
		return ctrl.Result{}, false, nil
	}
	if !slices.Contains(states, "accepted") {
		if since == "" {
			return ctrl.Result{}, false, nil
		}
		if err := r.removeAnnotation(ctx, vm, AnnotationStaleKeySince, AnnotationKeyStatus, AnnotationMatchMethod); err != nil {
			return ctrl.Result{}, true, err
		}
		if conflict {
			r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltKeyConflictResolved",
				fmt.Sprintf("No accepted key is left for minion %q, generating its key", minionID))
		}
		return ctrl.Result{}, false, nil
	}
	seen, err := time.Parse(time.RFC3339, since)
	if err != nil {
		log.Info("Minion ID already has an accepted key, waiting before failing",
			"name", vm.GetName(), "minionID", minionID, "grace", staleKeyGrace)
		now := time.Now().UTC().Format(time.RFC3339)
		return ctrl.Result{RequeueAfter: requeueAfter}, true,
			r.patchAnnotations(ctx, vm, map[string]string{AnnotationStaleKeySince: now})
	}
	if adopted, err := r.readoptMinion(ctx, vm, cfg, saltClient, minionID); adopted || err != nil {
		return ctrl.Result{RequeueAfter: requeueAfter}, true, err
	}
	if time.Since(seen) < staleKeyGrace {
		return ctrl.Result{RequeueAfter: requeueAfter}, true, nil
	}
	if conflict {
		return ctrl.Result{RequeueAfter: staleKeyRecheck}, true, nil
	}
	if err := r.clearBootstrapKey(ctx, vm); err != nil {
		return ctrl.Result{}, true, err
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationKeyStatus:   keyStatusFailed,
		AnnotationMatchMethod: matchMethodPreseed,
	}); err != nil {
		return ctrl.Result{}, true, err
	}
	r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltKeyConflict",
		fmt.Sprintf("The Salt master already has an accepted key for minion %q that the operator did not send "+
			"for this VM, and no minion with this VM's IP answers with it, so no key was generated. If this VM "+
			"was managed before and lost its SaltMinion record, start its minion and the operator takes it over "+
			"again. If a live host uses this minion ID, rename the VM. If the key is stale, as from an earlier VM "+
			"of this name that is gone, delete it with salt-key -d %s and the operator continues within a minute",
			minionID, minionID))
	return ctrl.Result{RequeueAfter: staleKeyRecheck}, true, nil
}

func (r *VirtualMachineReconciler) readoptMinion(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
	saltClient salt.Client,
	minionID string,
) (bool, error) {
	log := logf.FromContext(ctx)
	ip, _, _ := unstructured.NestedString(vm.Object, "status", "network", "primaryIP4")
	if ip == "" {
		return false, nil
	}
	ips, err := saltClient.MinionIPs(ctx, minionID)
	if err != nil {
		log.Error(err, "Could not read the minion's IPs, not taking it over", "name", vm.GetName(), "minionID", minionID)
		return false, nil
	}
	if !slices.Contains(ips, ip) {
		return false, nil
	}
	jid, answered, err := r.probePreseededMinion(ctx, vm, cfg, minionID, true)
	if err != nil || !answered {
		return false, err
	}
	if err := r.clearBootstrapKey(ctx, vm); err != nil {
		return false, err
	}
	if err := r.writeEvidence(ctx, vm, map[string]string{
		AnnotationKeyStatus:   keyStatusAccepted,
		AnnotationAcceptedAt:  time.Now().UTC().Format(time.RFC3339),
		AnnotationMinionID:    minionID,
		AnnotationMatchMethod: matchMethodPreseed,
		AnnotationKeyCleared:  annotationTrue,
	}, []string{AnnotationStaleKeySince, AnnotationProbeJID, AnnotationProbeAt}); err != nil {
		return false, err
	}
	log.Info("Took over a minion whose SaltMinion record was missing", "name", vm.GetName(), "minionID", minionID, "ip", ip)
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltMinionReadopted", withJID(fmt.Sprintf(
		"Minion %q answered test.ping and reports this VM's IP %s with the key the master already accepted, "+
			"so the operator manages it again without a new key and has removed any private key left in Secret %s", minionID, ip, vm.GetName()+bootstrapSecretSuffix), jid))
	return true, nil
}

func (r *VirtualMachineReconciler) masterPublicKey(ctx context.Context, cfg *saltv1alpha1.SaltKeyConfig) (string, error) {
	conn, err := raasconn.Resolve(ctx, r.Client, cfg, r.DefaultConnection)
	if err != nil {
		return "", err
	}
	if conn.MasterPubKey == "" {
		return "", errMasterPublicKeyMissing
	}
	return conn.MasterPubKey, nil
}

var errMasterPublicKeyMissing = errors.New("keyAcceptance preseed needs masterPublicKey in the RaaS connection, " +
	"which raas-setup prints, or use keyAcceptance: discovery, which needs no master key")

func sentPublicKeys(vm *unstructured.Unstructured) []string {
	var keys []string
	if raw := vm.GetAnnotations()[AnnotationMinionPublicKeys]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &keys)
	}
	return keys
}

func minionIDFor(vm *unstructured.Unstructured) string {
	return vm.GetNamespace() + "." + vm.GetName()
}

func (r *VirtualMachineReconciler) refuseVMName(ctx context.Context, vm *unstructured.Unstructured, problems []string) error {
	if vm.GetAnnotations()[AnnotationKeyStatus] == keyStatusFailed {
		return nil
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationKeyStatus: keyStatusFailed}); err != nil {
		return err
	}
	r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltVMNameInvalid",
		fmt.Sprintf("No key generated: the minion ID is <namespace>.<vm name>, so the VM name %q must be a DNS label, "+
			"at most 63 lower case letters, digits and hyphens with no dot (%s). Recreate the VM under such a name",
			vm.GetName(), strings.Join(problems, ", ")))
	return nil
}

func (r *VirtualMachineReconciler) writeBootstrapSecret(
	ctx context.Context,
	vm *unstructured.Unstructured,
	minionID string,
	pair *salt.KeyPair,
	masterPub string,
) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vm.GetName() + bootstrapSecretSuffix,
			Namespace: vm.GetNamespace(),
			Labels:    map[string]string{LabelManagedBy: ManagedByOperator},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: vm.GetAPIVersion(),
				Kind:       vm.GetKind(),
				Name:       vm.GetName(),
				UID:        vm.GetUID(),
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"minion.pem":        []byte(pair.Priv),
			"minion.pub":        []byte(pair.Pub),
			"minion_master.pub": []byte(masterPub),
			"minion_id":         []byte(minionID),
		},
	}
	err := r.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		err = r.Update(ctx, secret)
	}
	if err != nil {
		return fmt.Errorf("write Secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return nil
}

func (r *VirtualMachineReconciler) markPreseedAccepted(
	ctx context.Context,
	vm *unstructured.Unstructured,
	message string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationKeyStatus:  keyStatusAccepted,
		AnnotationAcceptedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltKeyAccepted", message)
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *VirtualMachineReconciler) waitPreseededMinion(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
	powerState string,
	elapsed, acceptTimeout, requeueAfter time.Duration,
) (ctrl.Result, error) {
	minionID := vm.GetAnnotations()[AnnotationMinionID]
	timedOut := elapsed >= acceptTimeout
	probe := !timedOut && powerState != "PoweredOff" && elapsed >= preseedProbeDelay
	jid, answered, err := r.probePreseededMinion(ctx, vm, cfg, minionID, probe)
	if err != nil {
		return ctrl.Result{}, err
	}
	if answered {
		return r.markPreseedAccepted(ctx, vm, withJID(fmt.Sprintf(
			"Minion %q answered test.ping with the preseeded key before the VM status showed an IP", minionID), jid),
			requeueAfter)
	}
	if !timedOut {
		wait := preseedProbeInterval
		if elapsed < preseedProbeDelay {
			wait = preseedProbeDelay - elapsed
		}
		logf.FromContext(ctx).Info("Waiting for VM to be running with an IP or for its minion to answer",
			"name", vm.GetName(), "minionID", minionID, "powerState", powerState)
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationKeyStatus: keyStatusTimedOut}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltKeyTimeout",
		fmt.Sprintf("VM not running with an IP and its minion not answering %s after creation in vSphere, private key cleared, "+
			"the operator keeps pinging the minion until %s after creation", acceptTimeout, lateProbeLimit))
	return ctrl.Result{RequeueAfter: utilwait.Jitter(preseedProbeDelay, 0.1)}, nil
}

func lateProbeInterval(sinceTimeout time.Duration) time.Duration {
	return min(max(sinceTimeout, preseedProbeDelay), lateProbeMaxInterval)
}

func (r *VirtualMachineReconciler) watchLateMinion(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
	powerState string,
	elapsed, acceptTimeout time.Duration,
) (ctrl.Result, error) {
	minionID := vm.GetAnnotations()[AnnotationMinionID]
	if elapsed >= lateProbeLimit {
		if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationKeyStatus: keyStatusFailed}); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltKeyTimeout",
			fmt.Sprintf("Minion %q did not answer test.ping within %s after creation in vSphere, recreate the VM for a new key",
				minionID, lateProbeLimit))
		return ctrl.Result{}, nil
	}
	sinceTimeout := elapsed - acceptTimeout
	next := lateProbeInterval(sinceTimeout)
	due := true
	if at, err := time.Parse(time.RFC3339, vm.GetAnnotations()[AnnotationProbeAt]); err == nil {
		sinceProbe := time.Since(at)
		if remaining := lateProbeInterval(sinceTimeout-sinceProbe) - sinceProbe; remaining > 0 {
			due, next = false, remaining
		}
	}
	probe := due && powerState != "PoweredOff"
	jid, answered, err := r.probePreseededMinion(ctx, vm, cfg, minionID, probe)
	if err != nil {
		return ctrl.Result{}, err
	}
	if answered {
		return r.markPreseedAccepted(ctx, vm, withJID(fmt.Sprintf(
			"Minion %q answered test.ping with the preseeded key after acceptTimeout %s", minionID, acceptTimeout), jid),
			parseDurationOrDefault(cfg.Spec.RequeueInterval, 30*time.Second))
	}
	if probe {
		next = preseedProbeInterval
		logf.FromContext(ctx).Info("Pinged a minion that had not answered by acceptTimeout",
			"name", vm.GetName(), "minionID", minionID, "sinceTimeout", sinceTimeout.Round(time.Second))
	}
	return ctrl.Result{RequeueAfter: min(utilwait.Jitter(next, 0.1), lateProbeLimit-elapsed)}, nil
}

func (r *VirtualMachineReconciler) probePreseededMinion(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
	probe bool,
) (string, bool, error) {
	lastJID := vm.GetAnnotations()[AnnotationProbeJID]
	if lastJID == "" && !probe {
		return "", false, nil
	}
	saltClient, err := r.saltClientForVM(ctx, vm, cfg)
	if err != nil {
		return "", false, fmt.Errorf("get salt client for %s: %w", vm.GetName(), err)
	}
	if lastJID != "" {
		result, done, err := saltClient.PollJID(ctx, minionID, lastJID)
		if err != nil {
			logf.FromContext(ctx).Error(err, "probe poll failed", "name", vm.GetName(), "jid", lastJID)
		} else if done {
			if ok, isBool := result.BoolReturn(); isBool && ok {
				return lastJID, true, nil
			}
		}
	}
	if !probe {
		return "", false, nil
	}
	dispCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	jid, err := saltClient.DispatchPing(dispCtx, minionID)
	if err != nil {
		return "", false, fmt.Errorf("dispatch probe ping to %s: %w", minionID, err)
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationProbeJID: jid,
		AnnotationProbeAt:  time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return "", false, err
	}
	return "", false, nil
}

func (r *VirtualMachineReconciler) reconcilePostAccept(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	if minionID == "" {
		logf.FromContext(ctx).Error(nil, "Accepted VM has no minion-id annotation, skipping post-accept", "name", vm.GetName())
		return ctrl.Result{}, nil
	}
	switch vm.GetAnnotations()[AnnotationSaltStatus] {
	case "":
		if acceptedAt, err := time.Parse(time.RFC3339, vm.GetAnnotations()[AnnotationAcceptedAt]); err == nil {
			if remaining := postAcceptDelay - time.Since(acceptedAt); remaining > 0 {
				logf.FromContext(ctx).Info("Waiting for minion to connect after key acceptance",
					"name", vm.GetName(), "minionID", minionID, "remaining", remaining.Round(time.Second))
				return ctrl.Result{RequeueAfter: remaining}, nil
			}
		}
		return r.runPing(ctx, vm, saltClient, minionID, requeueAfter)
	case "Pinged":
		if needsKeyProof(vm) && r.keyProofOn(ctx, cfg) {
			return r.runKeyProof(ctx, vm, saltClient, minionID, requeueAfter)
		}
		return r.runRefreshPillar(ctx, vm, saltClient, minionID, requeueAfter)
	case saltStatusKeyProven:
		return r.runRefreshPillar(ctx, vm, saltClient, minionID, requeueAfter)
	case saltStatusPillarRefreshed:
		return r.runDispatchHighstate(ctx, vm, saltClient, cfg, minionID, requeueAfter)
	case saltStatusHighstateDispatched:
		return r.runPollHighstate(ctx, vm, saltClient, minionID,
			vm.GetAnnotations()[AnnotationHighstateJID], requeueAfter)
	case "Ready":
		return r.checkReconvergence(ctx, vm, saltClient, cfg, minionID, requeueAfter)
	default:
		return r.checkReconvergence(ctx, vm, saltClient, cfg, minionID, requeueAfter)
	}
}

func (r *VirtualMachineReconciler) keyProofOn(ctx context.Context, cfg *saltv1alpha1.SaltKeyConfig) bool {
	conn, err := raasconn.Resolve(ctx, r.Client, cfg, r.DefaultConnection)
	return err != nil || conn.KeyProof
}

func needsKeyProof(vm *unstructured.Unstructured) bool {
	return vm.GetAnnotations()[AnnotationMatchMethod] == matchMethodPreseed && len(sentPublicKeys(vm)) > 0
}

func (r *VirtualMachineReconciler) runKeyProof(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	var p pendingStep
	raw := vm.GetAnnotations()[AnnotationPendingStep]
	if raw == "" || json.Unmarshal([]byte(raw), &p) != nil || (p.Fun != salt.SyncModulesFun && p.Fun != salt.KeyProofFun) {
		return r.dispatchProofStep(ctx, vm, saltClient, minionID, salt.SyncModulesFun)
	}
	challenge, known := r.proofChallenges.Load(p.JID)
	if p.Fun == salt.KeyProofFun && !known {
		return r.dispatchProofStep(ctx, vm, saltClient, minionID, salt.KeyProofFun)
	}
	started, _ := time.Parse(time.RFC3339, p.At)
	result, done, err := saltClient.PollJID(ctx, minionID, p.JID)
	if err != nil {
		logf.FromContext(ctx).Error(err, "poll failed", "name", vm.GetName(), "fun", p.Fun, "jid", p.JID)
	}
	if !done {
		if time.Since(started) < postAcceptStepTimeout {
			return ctrl.Result{RequeueAfter: stepPollInterval}, nil
		}
		r.proofChallenges.Delete(p.JID)
		return r.keyProofFailed(ctx, vm, saltClient, minionID,
			withJID(fmt.Sprintf("%s: no answer within %s", p.Fun, postAcceptStepTimeout), p.JID), false)
	}
	if p.Fun == salt.SyncModulesFun {
		if !result.Success {
			return r.keyProofFailed(ctx, vm, saltClient, minionID,
				withJID(fmt.Sprintf("%s failed: %.200s", p.Fun, result.Return), p.JID), false)
		}
		return r.dispatchProofStep(ctx, vm, saltClient, minionID, salt.KeyProofFun)
	}
	r.proofChallenges.Delete(p.JID)
	keys := sentPublicKeys(vm)
	if err := salt.VerifyKeyProof(keys[len(keys)-1], minionID, challenge.(string), result.Return); err != nil {
		return r.keyProofFailed(ctx, vm, saltClient, minionID, withJID(err.Error(), p.JID), errors.Is(err, salt.ErrKeyNotHeld))
	}
	if err := r.removeAnnotation(ctx, vm, AnnotationPendingStep); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationSaltStatus: saltStatusKeyProven}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltKeyProven", withJID(fmt.Sprintf(
		"Minion %q signed the operator's challenge with the key the operator generated for this VM", minionID), p.JID))
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *VirtualMachineReconciler) dispatchProofStep(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID, fun string,
) (ctrl.Result, error) {
	dispCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var jid, challenge string
	var err error
	if fun == salt.KeyProofFun {
		if challenge, err = salt.NewKeyProofChallenge(); err != nil {
			return ctrl.Result{}, err
		}
		jid, err = saltClient.DispatchKeyProof(dispCtx, minionID, challenge)
	} else {
		jid, err = saltClient.DispatchSyncModules(dispCtx, minionID)
	}
	if err != nil {
		return r.keyProofFailed(ctx, vm, saltClient, minionID, fmt.Sprintf("%s: %v", fun, err), false)
	}
	if challenge != "" {
		r.proofChallenges.Store(jid, challenge)
	}
	raw, err := json.Marshal(pendingStep{Fun: fun, JID: jid, At: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationPendingStep: string(raw)}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: stepPollInterval}, nil
}

func (r *VirtualMachineReconciler) keyProofFailed(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID, msg string,
	notHeld bool,
) (ctrl.Result, error) {
	if err := r.removeAnnotation(ctx, vm, AnnotationPendingStep); err != nil {
		return ctrl.Result{}, err
	}
	if !notHeld {
		if acceptedAt, err := time.Parse(time.RFC3339, vm.GetAnnotations()[AnnotationAcceptedAt]); err == nil &&
			time.Since(acceptedAt) < maxBootstrapDuration {
			r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltKeyProofRetry",
				fmt.Sprintf("Key proof for minion %q failed, retrying: %s", minionID, msg))
			return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
		}
		msg += ", so the minion did not prove it holds the operator's key. It must answer vcf_keys.prove, " +
			"which raas-setup -upload-runner stores and raas-setup -check reports, or set keyProof: off on " +
			"this connection while its master cannot serve that module"
	}
	if states, err := saltClient.KeyStates(ctx, minionID); err == nil && slices.Contains(states, "denied") {
		msg += ". The master also shows a denied key for this ID, so a different key than the operator's is " +
			"accepted for it: find the host using this minion ID, then delete the key with salt-key -d " + minionID +
			" and recreate the VM"
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationKeyStatus:  keyStatusFailed,
		AnnotationSaltStatus: saltStatusFailedKeyProof,
		AnnotationReady:      annotationFalse,
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltKeyNotHeld",
		fmt.Sprintf("Minion %q is not managed: %s", minionID, msg))
	return ctrl.Result{}, nil
}

func (r *VirtualMachineReconciler) runPing(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	step, err := r.runStep(ctx, vm, saltClient, minionID, "test.ping")
	if err != nil {
		return ctrl.Result{}, err
	}
	if step.pending {
		return ctrl.Result{RequeueAfter: stepPollInterval}, nil
	}
	jid := step.jid
	if !step.ok {
		msg := step.msg
		retryReason, failReason := "SaltPingRetry", "SaltPingFailed"
		if step.masterSilent {
			retryReason, failReason = eventMasterSilent, eventMasterSilent
		}
		log.Error(nil, "test.ping failed", "name", vm.GetName(), "minionID", minionID, "detail", msg)

		if acceptedAt, parseErr := time.Parse(time.RFC3339, vm.GetAnnotations()[AnnotationAcceptedAt]); parseErr == nil {
			if time.Since(acceptedAt) < maxBootstrapDuration {
				log.Info("test.ping transient failure, retrying in 60s",
					"name", vm.GetName(), "minionID", minionID)
				r.Recorder.Event(vm, corev1.EventTypeWarning, retryReason,
					fmt.Sprintf("test.ping failed for minion %q, retrying: %s", minionID, msg))
				return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
			}
		}

		if cErr := r.clearPreseedKey(ctx, vm, "the failed ping"); cErr != nil {
			return ctrl.Result{}, cErr
		}
		if vm.GetAnnotations()[AnnotationMatchMethod] == matchMethodPreseed {
			msg += ", if the master's key runner refused the key, the RaaS job in the SaltKeyPreseeded Event gives the reason"
		}
		if pErr := r.patchAnnotations(ctx, vm, map[string]string{
			AnnotationSaltStatus: "Failed/Ping",
			AnnotationReady:      annotationFalse,
		}); pErr != nil {
			return ctrl.Result{}, pErr
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, failReason, msg)
		return ctrl.Result{}, nil
	}

	log.Info("test.ping succeeded", "name", vm.GetName(), "minionID", minionID)
	if err := r.clearPreseedKey(ctx, vm, "the first ping"); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationSaltStatus: "Pinged"}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltPingSucceeded",
		withJID(fmt.Sprintf("test.ping succeeded for minion %q", minionID), jid))
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *VirtualMachineReconciler) clearKeyOnTrigger(
	ctx context.Context,
	vm *unstructured.Unstructured,
	acceptTimeout time.Duration,
	timedOut bool,
) error {
	switch {
	case guestSignalled(vm):
		return r.clearPreseedKey(ctx, vm, "the guest signal")
	case timedOut:
		return r.clearPreseedKey(ctx, vm, "acceptTimeout "+acceptTimeout.String())
	}
	return nil
}

func (r *VirtualMachineReconciler) clearUnmanagedKey(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
) (ctrl.Result, error) {
	acceptTimeout := parseDurationOrDefault(cfg.Spec.AcceptTimeout, 10*time.Minute)
	elapsed, created := sinceVSphereCreate(vm)
	if err := r.clearKeyOnTrigger(ctx, vm, acceptTimeout, created && elapsed >= acceptTimeout); err != nil {
		return ctrl.Result{}, err
	}
	if !created || vm.GetAnnotations()[AnnotationMatchMethod] != matchMethodPreseed ||
		vm.GetAnnotations()[AnnotationKeyCleared] == annotationTrue {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: acceptTimeout - elapsed}, nil
}

func (r *VirtualMachineReconciler) clearPreseedKey(ctx context.Context, vm *unstructured.Unstructured, trigger string) error {
	if vm.GetAnnotations()[AnnotationMatchMethod] != matchMethodPreseed ||
		vm.GetAnnotations()[AnnotationKeyCleared] == annotationTrue {
		return nil
	}
	if err := r.clearBootstrapKey(ctx, vm); err != nil {
		return err
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationKeyCleared: annotationTrue}); err != nil {
		return err
	}
	minionID := vm.GetAnnotations()[AnnotationMinionID]
	logf.FromContext(ctx).Info("Cleared the private key from the bootstrap Secret",
		"name", vm.GetName(), "minionID", minionID, "trigger", trigger)
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltKeyCleared",
		fmt.Sprintf("Private key for minion %q removed from Secret %s after %s",
			minionID, vm.GetName()+bootstrapSecretSuffix, trigger))
	return nil
}

func hasGuestProbe(vm *unstructured.Unstructured) bool {
	probes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "readinessProbe", "guestInfo")
	return slices.ContainsFunc(probes, func(p any) bool {
		m, ok := p.(map[string]any)
		return ok && m["key"] == guestSignalKey
	})
}

func guestSignalled(vm *unstructured.Unstructured) bool {
	if !hasGuestProbe(vm) {
		return false
	}
	conditions, _, _ := unstructured.NestedSlice(vm.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(c any) bool {
		m, ok := c.(map[string]any)
		return ok && m["type"] == vmConditionReady && m["status"] == "True"
	})
}

func sinceVSphereCreate(vm *unstructured.Unstructured) (time.Duration, bool) {
	conditions, _, _ := unstructured.NestedSlice(vm.Object, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != vmConditionCreated || m["status"] != "True" {
			continue
		}
		ts, _ := m["lastTransitionTime"].(string)
		createdAt, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			return 0, false
		}
		return time.Since(createdAt), true
	}
	return 0, false
}

func (r *VirtualMachineReconciler) clearBootstrapKey(ctx context.Context, vm *unstructured.Unstructured) error {
	patch, err := json.Marshal(map[string]any{"data": map[string][]byte{
		"minion.pem": []byte(bootstrapKeyCleared),
		"minion.pub": []byte(bootstrapKeyCleared),
	}})
	if err != nil {
		return err
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      vm.GetName() + bootstrapSecretSuffix,
		Namespace: vm.GetNamespace(),
	}}
	if err := r.Patch(ctx, secret, client.RawPatch(types.MergePatchType, patch)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("clear Secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return nil
}

func (r *VirtualMachineReconciler) runRefreshPillar(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	step, err := r.runStep(ctx, vm, saltClient, minionID, "saltutil.refresh_pillar")
	if err != nil {
		return ctrl.Result{}, err
	}
	if step.pending {
		return ctrl.Result{RequeueAfter: stepPollInterval}, nil
	}
	jid := step.jid
	if !step.ok {
		msg := step.msg
		retryReason, failReason := "SaltPillarRefreshRetry", "SaltPillarRefreshFailed"
		if step.masterSilent {
			retryReason, failReason = eventMasterSilent, eventMasterSilent
		}
		log.Error(nil, "refresh_pillar failed", "name", vm.GetName(), "minionID", minionID, "detail", msg)

		if acceptedAt, parseErr := time.Parse(time.RFC3339, vm.GetAnnotations()[AnnotationAcceptedAt]); parseErr == nil {
			if time.Since(acceptedAt) < maxBootstrapDuration {
				log.Info("refresh_pillar transient failure, retrying in 60s",
					"name", vm.GetName(), "minionID", minionID)
				r.Recorder.Event(vm, corev1.EventTypeWarning, retryReason,
					fmt.Sprintf("refresh_pillar failed for minion %q, retrying: %s", minionID, msg))
				return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
			}
		}

		if pErr := r.patchAnnotations(ctx, vm, map[string]string{
			AnnotationSaltStatus: "Failed/PillarRefresh",
			AnnotationReady:      annotationFalse,
		}); pErr != nil {
			return ctrl.Result{}, pErr
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, failReason, msg)
		return ctrl.Result{}, nil
	}

	log.Info("refresh_pillar succeeded", "name", vm.GetName(), "minionID", minionID)
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationSaltStatus: saltStatusPillarRefreshed}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltPillarRefreshed",
		withJID(fmt.Sprintf("refresh_pillar succeeded for minion %q", minionID), jid))
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *VirtualMachineReconciler) dispatchHighstate(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
) (string, error) {
	conn, err := raasconn.Resolve(ctx, r.Client, cfg, r.DefaultConnection)
	if err != nil {
		return "", err
	}
	var intentHash string
	if conn.IntentHash+":" == intentHashVersion {
		intentHash = computeIntentHash(vm.GetAnnotations())
	}
	return saltClient.DispatchHighstate(ctx, minionID, intentHash)
}

func (r *VirtualMachineReconciler) runDispatchHighstate(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("Dispatching state.highstate", "name", vm.GetName(), "minionID", minionID)

	dispCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	jid, err := r.dispatchHighstate(dispCtx, vm, saltClient, cfg, minionID)
	if err != nil {
		log.Error(err, "highstate dispatch failed", "name", vm.GetName(), "minionID", minionID)
		if pErr := r.patchAnnotations(ctx, vm, map[string]string{
			AnnotationSaltStatus: "Failed/HighstateDispatch",
			AnnotationReady:      annotationFalse,
		}); pErr != nil {
			return ctrl.Result{}, pErr
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltHighstateDispatchFailed",
			fmt.Sprintf("highstate dispatch failed for %q: %v", minionID, err))
		return ctrl.Result{}, nil
	}

	intentHash := computeIntentHash(vm.GetAnnotations())
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationSaltStatus:      saltStatusHighstateDispatched,
		AnnotationHighstateJID:    jid,
		AnnotationHighstateStatus: "InProgress",
		AnnotationReady:           annotationFalse,
		AnnotationRolesHash:       intentHash,
	}); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Highstate dispatched", "name", vm.GetName(), "minionID", minionID, "jid", jid)
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltHighstateDispatched",
		fmt.Sprintf("state.highstate dispatched for minion %q (JID: %s)", minionID, jid))
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func (r *VirtualMachineReconciler) runPollHighstate(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID, jid string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if jid == "" {
		log.Error(nil, "HighstateDispatched but no JID annotation, requeueing", "name", vm.GetName())
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	result, done, err := saltClient.PollJID(ctx, minionID, jid)
	if err != nil {
		log.Error(err, "PollJID transient error, requeueing", "name", vm.GetName(), "jid", jid)
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	if !done {
		log.Info("Highstate not yet complete", "name", vm.GetName(), "jid", jid)
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	now := time.Now().UTC().Format(time.RFC3339)
	failedIDs := result.FailedStateIDs()
	failedStates := strings.Join(failedIDs, ",")
	failedCount := len(failedIDs)

	if result.HighstateOK() {
		log.Info("Highstate succeeded", "name", vm.GetName(), "minionID", minionID, "jid", jid)
		if err := r.patchAnnotations(ctx, vm, map[string]string{
			AnnotationSaltStatus:            "Ready",
			AnnotationReady:                 annotationTrue,
			AnnotationHighstateStatus:       "Success",
			AnnotationHighstateTime:         now,
			AnnotationHighstateFailedCount:  "0",
			AnnotationHighstateFailedStates: "",
		}); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltHighstateSuccess",
			fmt.Sprintf("state.highstate succeeded for minion %q (JID: %s)", minionID, jid))
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	} else if refused := guardRefusal(failedIDs); refused != "" {
		return r.intentRefused(ctx, vm, minionID, jid, refused, failedStates, failedCount)
	} else {
		log.Info("Highstate failed", "name", vm.GetName(), "minionID", minionID,
			"jid", jid, "retcode", result.Retcode, "failedStates", failedStates)
		if err := r.patchAnnotations(ctx, vm, map[string]string{
			AnnotationSaltStatus:            "Failed/Highstate",
			AnnotationReady:                 annotationFalse,
			AnnotationHighstateStatus:       highstateStatusFailed,
			AnnotationHighstateTime:         now,
			AnnotationHighstateFailedCount:  strconv.Itoa(failedCount),
			AnnotationHighstateFailedStates: failedStates,
		}); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltHighstateFailed",
			fmt.Sprintf("state.highstate failed for minion %q (JID: %s, retcode: %d, failed: %s)",
				minionID, jid, result.Retcode, failedStates))
	}
	return ctrl.Result{}, nil
}

func guardRefusal(failedIDs []string) string {
	for _, key := range failedIDs {
		if parts := strings.Split(key, "_|-"); len(parts) > 1 &&
			(parts[1] == stateIntentSkew || parts[1] == stateIntentUnverifiable) {
			return parts[1]
		}
	}
	return ""
}

func (r *VirtualMachineReconciler) intentRefused(
	ctx context.Context,
	vm *unstructured.Unstructured,
	minionID, jid, refused, failedStates string,
	failedCount int,
) (ctrl.Result, error) {
	annotations := vm.GetAnnotations()
	now := time.Now().UTC()
	if refused == stateIntentSkew {
		started := now
		if guardRefusal(strings.Split(annotations[AnnotationHighstateFailedStates], ",")) == stateIntentSkew {
			if t, err := time.Parse(time.RFC3339, annotations[AnnotationHighstateTime]); err == nil {
				started = t
			}
		}
		if now.Sub(started) < intentSkewBound {
			if err := r.patchAnnotations(ctx, vm, map[string]string{
				AnnotationSaltStatus:            saltStatusPillarRefreshed,
				AnnotationReady:                 annotationFalse,
				AnnotationHighstateStatus:       "IntentSkew",
				AnnotationHighstateTime:         started.Format(time.RFC3339),
				AnnotationHighstateFailedCount:  strconv.Itoa(failedCount),
				AnnotationHighstateFailedStates: failedStates,
			}); err != nil {
				return ctrl.Result{}, err
			}
			r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltIntentSkew", fmt.Sprintf(
				"the master's pillar for %q is behind the intent the operator dispatched for, highstate %s refused by the pillar guard, "+
					"dispatching again in %s: %s", minionID, jid, intentSkewRetry, failedStates))
			return ctrl.Result{RequeueAfter: intentSkewRetry}, nil
		}
	}
	status, reason, msg := "Failed/IntentSkewPersisted", "SaltIntentSkewPersisted", fmt.Sprintf(
		"the master's pillar for %q still differs from the intent the operator dispatched for after %s, "+
			"so waiting will not cure it, compare the VM's annotations with its manifest in Git: %s",
		minionID, intentSkewBound, failedStates)
	if refused == stateIntentUnverifiable {
		status, reason, msg = "Failed/IntentUnverifiable", "SaltIntentUnverifiable", fmt.Sprintf(
			"the pillar guard could not verify the intent hash for %q, the master's ext_pillar publishes no hash or another "+
				"version than this connection's intentHash: %s", minionID, failedStates)
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{
		AnnotationSaltStatus:            status,
		AnnotationReady:                 annotationFalse,
		AnnotationHighstateStatus:       highstateStatusFailed,
		AnnotationHighstateTime:         now.Format(time.RFC3339),
		AnnotationHighstateFailedCount:  strconv.Itoa(failedCount),
		AnnotationHighstateFailedStates: failedStates,
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeWarning, reason, msg+fmt.Sprintf(" (JID: %s)", jid))
	return ctrl.Result{}, nil
}

func (r *VirtualMachineReconciler) checkReconvergence(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	annotations := vm.GetAnnotations()

	failed := strings.HasPrefix(annotations[AnnotationSaltStatus], failedStatusPrefix)

	previousHash := annotations[AnnotationRolesHash]
	if previousHash == "" {
		if !failed {
			return ctrl.Result{}, nil
		}
		return r.restartFirstChain(ctx, vm, saltClient, cfg, minionID, requeueAfter)
	}

	intentChanged := computeIntentHash(annotations) != previousHash

	retryRequest := annotations[AnnotationRetryRequest]
	retryRequested := retryRequest != "" && retryRequest != annotations[AnnotationRetryHandled]

	var bulkToken string
	if cfg != nil {
		bulkToken = cfg.Spec.RetryToken
	}
	bulkChanged := bulkToken != "" && bulkToken != annotations[AnnotationBulkRetryHandled]

	if !intentChanged && !retryRequested && (!bulkChanged || !failed) {
		if bulkChanged {
			if err := r.patchAnnotations(ctx, vm, map[string]string{
				AnnotationBulkRetryHandled: bulkToken,
			}); err != nil {
				return ctrl.Result{}, err
			}
		}

		if annotations[AnnotationSaltStatus] != saltStatusReady {
			return ctrl.Result{}, nil
		}
		due, wait := enforcementDue(cfg, string(vm.GetUID()), annotations[AnnotationHighstateTime], time.Now().UTC())
		if !due {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		log.Info("Scheduled enforcement due, re-running refresh_pillar + highstate",
			"name", vm.GetName(), "minionID", minionID,
			"lastHighstate", annotations[AnnotationHighstateTime],
			"interval", cfg.Spec.EnforcementInterval)
	}

	if failed {
		log.Info("Reconvergence triggered from a terminal state, resetting the Salt chain",
			"name", vm.GetName(), "minionID", minionID,
			"from", annotations[AnnotationSaltStatus],
			"intentChanged", intentChanged, "retryRequested", retryRequested,
			"bulkRetry", bulkChanged)
		patch := map[string]string{
			AnnotationSaltStatus:      "",
			AnnotationReady:           annotationFalse,
			AnnotationHighstateStatus: "",
			AnnotationRolesHash:       computeIntentHash(annotations),
		}
		if retryRequested {
			patch[AnnotationRetryHandled] = retryRequest
		}
		if bulkChanged {
			patch[AnnotationBulkRetryHandled] = bulkToken
		}
		if err := r.patchAnnotations(ctx, vm, patch); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltReconvergenceRequested",
			fmt.Sprintf("Re-running the Salt chain for minion %q after a terminal failure", minionID))
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	log.Info("Reconvergence triggered, running refresh_pillar + highstate",
		"name", vm.GetName(), "minionID", minionID,
		"intentChanged", intentChanged, "retryRequested", retryRequested)

	markers := map[string]string{AnnotationRolesHash: computeIntentHash(annotations)}
	if retryRequested {
		markers[AnnotationRetryHandled] = retryRequest
	}
	if bulkChanged {
		markers[AnnotationBulkRetryHandled] = bulkToken
	}

	return r.runDay2(ctx, vm, saltClient, cfg, minionID, markers, requeueAfter)
}

func (r *VirtualMachineReconciler) runDay2(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
	markers map[string]string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	step, err := r.runStep(ctx, vm, saltClient, minionID, "saltutil.refresh_pillar")
	if err != nil {
		return ctrl.Result{}, err
	}
	if step.pending {
		return ctrl.Result{RequeueAfter: stepPollInterval}, nil
	}
	if !step.ok {
		msg := "Day-2 " + step.msg
		failReason := "SaltDay2PillarFailed"
		if step.masterSilent {
			failReason = eventMasterSilent
		}
		log.Error(nil, "Day-2 refresh_pillar failed", "name", vm.GetName(), "minionID", minionID, "detail", msg)
		if pErr := r.patchAnnotations(ctx, vm, withMarkers(markers, map[string]string{
			AnnotationSaltStatus: "Failed/PillarRefresh",
			AnnotationReady:      annotationFalse,
		})); pErr != nil {
			return ctrl.Result{}, pErr
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, failReason, msg)
		return ctrl.Result{}, nil
	}

	dispCtx, dispCancel := context.WithTimeout(ctx, 30*time.Second)
	defer dispCancel()
	jid, err := r.dispatchHighstate(dispCtx, vm, saltClient, cfg, minionID)
	if err != nil {
		log.Error(err, "Day-2 highstate dispatch failed", "name", vm.GetName(), "minionID", minionID)
		if pErr := r.patchAnnotations(ctx, vm, withMarkers(markers, map[string]string{
			AnnotationSaltStatus: "Failed/HighstateDispatch",
			AnnotationReady:      annotationFalse,
		})); pErr != nil {
			return ctrl.Result{}, pErr
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltDay2HighstateFailed",
			fmt.Sprintf("Day-2 highstate dispatch failed: %v", err))
		return ctrl.Result{}, nil
	}

	if err := r.patchAnnotations(ctx, vm, withMarkers(markers, map[string]string{
		AnnotationSaltStatus:      saltStatusHighstateDispatched,
		AnnotationHighstateJID:    jid,
		AnnotationHighstateStatus: "InProgress",
		AnnotationReady:           annotationFalse,
	})); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Day-2 highstate dispatched", "name", vm.GetName(), "minionID", minionID, "jid", jid)
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltDay2Dispatched",
		fmt.Sprintf("Day-2 state.highstate dispatched for minion %q (JID: %s)", minionID, jid))
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

type pendingStep struct {
	Fun        string `json:"fun"`
	JID        string `json:"jid"`
	At         string `json:"at"`
	MasterSeen string `json:"masterSeen,omitempty"`
}

type stepResult struct {
	pending      bool
	ok           bool
	jid          string
	msg          string
	masterSilent bool
}

func (r *VirtualMachineReconciler) runStep(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID, fun string,
) (stepResult, error) {
	log := logf.FromContext(ctx)
	var p pendingStep
	if raw := vm.GetAnnotations()[AnnotationPendingStep]; raw == "" || json.Unmarshal([]byte(raw), &p) != nil || p.Fun != fun {
		return r.dispatchStep(ctx, vm, saltClient, minionID, fun)
	}
	started, _ := time.Parse(time.RFC3339, p.At)
	result, done, err := saltClient.PollJID(ctx, minionID, p.JID)
	if err != nil {
		log.Error(err, "poll failed", "name", vm.GetName(), "fun", fun, "jid", p.JID)
	}
	var res stepResult
	switch {
	case done:
		b, isBool := result.BoolReturn()
		res = stepResult{ok: isBool && b, jid: p.JID, msg: withJID(fun+" returned false", p.JID)}
		if !isBool {
			res.msg = withJID(fmt.Sprintf("%s: unexpected non-boolean return (raw: %s)", fun, result.Return), p.JID)
		}
	case time.Since(started) < postAcceptStepTimeout:
		return stepResult{pending: true}, nil
	default:
		res = stepResult{jid: p.JID, msg: withJID(fmt.Sprintf("%s: no answer within %s", fun, postAcceptStepTimeout), p.JID)}
	}
	if !res.ok {
		if silent := masterSilence(ctx, saltClient, p.MasterSeen, started); silent != "" {
			res.msg = silent + ", " + res.msg
			res.masterSilent = true
		}
	}
	return res, r.removeAnnotation(ctx, vm, AnnotationPendingStep)
}

func (r *VirtualMachineReconciler) dispatchStep(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID, fun string,
) (stepResult, error) {
	logf.FromContext(ctx).Info("Dispatching "+fun, "name", vm.GetName(), "minionID", minionID)
	dispatch := saltClient.DispatchPing
	if fun == "saltutil.refresh_pillar" {
		dispatch = saltClient.DispatchRefreshPillar
	}
	masterSeen, at := masterLastSeen(ctx, saltClient), time.Now().UTC()
	dispCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	jid, err := dispatch(dispCtx, minionID)
	if err != nil {
		return stepResult{msg: fmt.Sprintf("%s: %v", fun, err)}, nil
	}
	raw, err := json.Marshal(pendingStep{Fun: fun, JID: jid, At: at.Format(time.RFC3339), MasterSeen: masterSeen})
	if err != nil {
		return stepResult{}, err
	}
	if err := r.patchAnnotations(ctx, vm, map[string]string{AnnotationPendingStep: string(raw)}); err != nil {
		return stepResult{}, err
	}
	return stepResult{pending: true, jid: jid}, nil
}

func (r *VirtualMachineReconciler) removeAnnotation(ctx context.Context, vm *unstructured.Unstructured, keys ...string) error {
	annotations := vm.GetAnnotations()
	present := slices.DeleteFunc(slices.Clone(keys), func(k string) bool {
		_, ok := annotations[k]
		return !ok
	})
	evidence := slices.DeleteFunc(slices.Clone(present), func(k string) bool { return !isEvidence(k) })
	other := slices.DeleteFunc(present, isEvidence)
	if len(other) > 0 {
		patch := client.MergeFrom(vm.DeepCopy())
		for _, k := range other {
			delete(annotations, k)
		}
		vm.SetAnnotations(annotations)
		if err := r.patchVM(ctx, vm, patch); err != nil {
			return err
		}
	}
	if len(evidence) == 0 {
		return nil
	}
	return r.writeEvidence(ctx, vm, nil, evidence)
}

func masterLastSeen(ctx context.Context, c salt.Client) string {
	seen, err := c.MasterLastSeen(ctx)
	if err != nil {
		return ""
	}
	return seen
}

func masterSilence(ctx context.Context, c salt.Client, before string, started time.Time) string {
	if before == "" || time.Since(started) < minMasterSilence || masterLastSeen(ctx, c) != before {
		return ""
	}
	return fmt.Sprintf("the Salt master has not reported to RaaS since %s, it is down or cut off from RaaS", before)
}

func withMarkers(markers, patch map[string]string) map[string]string {
	maps.Copy(patch, markers)
	return patch
}

func (r *VirtualMachineReconciler) restartFirstChain(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	cfg *saltv1alpha1.SaltKeyConfig,
	minionID string,
	requeueAfter time.Duration,
) (ctrl.Result, error) {
	annotations := vm.GetAnnotations()

	retryRequest := annotations[AnnotationRetryRequest]
	retryRequested := retryRequest != "" && retryRequest != annotations[AnnotationRetryHandled]
	var bulkToken string
	if cfg != nil {
		bulkToken = cfg.Spec.RetryToken
	}
	bulkChanged := bulkToken != "" && bulkToken != annotations[AnnotationBulkRetryHandled]
	if !retryRequested && !bulkChanged {
		return ctrl.Result{}, nil
	}

	logf.FromContext(ctx).Info("Retry requested before the first highstate, restarting the Salt chain",
		"name", vm.GetName(), "minionID", minionID, "from", annotations[AnnotationSaltStatus],
		"retryRequested", retryRequested, "bulkRetry", bulkChanged)
	msg := fmt.Sprintf("Re-running the Salt chain for minion %q after a failure before its first highstate", minionID)
	if keys := sentPublicKeys(vm); len(keys) > 0 {
		keyCtx, cancel := context.WithTimeout(ctx, postAcceptStepTimeout)
		defer cancel()
		jid, err := saltClient.PreacceptKey(keyCtx, minionID, keys[len(keys)-1])
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("resend key for %s: %w", minionID, err)
		}
		msg = withJID(msg+", with its key resent to the master's key runner", jid)
	}
	patch := map[string]string{
		AnnotationSaltStatus: "",
		AnnotationReady:      annotationFalse,
	}
	if retryRequested {
		patch[AnnotationRetryHandled] = retryRequest
	}
	if bulkChanged {
		patch[AnnotationBulkRetryHandled] = bulkToken
	}
	if err := r.patchAnnotations(ctx, vm, patch); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(vm, corev1.EventTypeNormal, "SaltReconvergenceRequested", msg)
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

func computeIntentHash(annotations map[string]string) string {
	keys := make([]string, 0, len(annotations))
	for k := range annotations {
		if !strings.HasPrefix(k, "salt.vcf.io/") || nonIntentAnnotations[k] {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(annotations[k])
		b.WriteByte('\n')
	}
	h := sha256.Sum256([]byte(b.String()))
	return intentHashVersion + hex.EncodeToString(h[:8])
}

func (r *VirtualMachineReconciler) reconcileDelete(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	minionID := vm.GetAnnotations()[AnnotationMinionID]
	if minionID == "" || vm.GetAnnotations()[AnnotationKeyStatus] == keyStatusDeleted {
		return r.removeSaltFinalizer(ctx, vm)
	}

	saltClient, err := r.saltClientForVM(ctx, vm, cfg)
	if err != nil {
		log.Error(err, "Could not get salt client for key deletion, skipping", "name", vm.GetName())
		return ctrl.Result{}, nil
	}

	deleteJID, deleteErr := r.deleteMinionKey(ctx, vm, saltClient, minionID)
	status := keyStatusDeleted
	eventType, reason := corev1.EventTypeNormal, "SaltKeyDeleted"
	eventMsg := fmt.Sprintf("Salt key deleted for minion %q", minionID)
	if deletesByRunner(vm) {
		eventMsg = fmt.Sprintf("Salt key delete jobs sent for minion %q, the key runner deletes the accepted key "+
			"if it matches a recorded public key", minionID)
	}
	if deleteErr != nil {
		log.Error(deleteErr, "Could not delete Salt key (fire-and-forget)", "name", vm.GetName(), "minionID", minionID)
		status = "DeleteFailed"
		eventType, reason = corev1.EventTypeWarning, "SaltKeyDeleteFailed"
		eventMsg = fmt.Sprintf("Salt key deletion failed for minion %q: %v", minionID, deleteErr)
	} else {
		log.Info("Deleted Salt key", "name", vm.GetName(), "minionID", minionID)
	}

	_ = r.patchAnnotations(ctx, vm, map[string]string{AnnotationKeyStatus: status})
	r.Recorder.Event(vm, eventType, reason, withJID(eventMsg, deleteJID))
	return r.removeSaltFinalizer(ctx, vm)
}

func (r *VirtualMachineReconciler) deleteMinionKey(
	ctx context.Context,
	vm *unstructured.Unstructured,
	saltClient salt.Client,
	minionID string,
) (string, error) {
	if !deletesByRunner(vm) {
		return saltClient.DeleteKey(ctx, minionID)
	}
	var jids []string
	var errs []error
	for _, pub := range slices.Backward(sentPublicKeys(vm)) {
		jid, err := saltClient.DeleteKeyWithPub(ctx, minionID, pub)
		if jid != "" {
			jids = append(jids, jid)
		}
		errs = append(errs, err)
	}
	return strings.Join(jids, ", "), errors.Join(errs...)
}

func deletesByRunner(vm *unstructured.Unstructured) bool {
	return len(sentPublicKeys(vm)) > 0
}

func (r *VirtualMachineReconciler) removeSaltFinalizer(
	ctx context.Context,
	vm *unstructured.Unstructured,
) (ctrl.Result, error) {
	latest := &unstructured.Unstructured{}
	latest.SetGroupVersionKind(virtualMachineGVK)
	if err := r.Get(ctx, client.ObjectKeyFromObject(vm), latest); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if controllerutil.ContainsFinalizer(latest, saltFinalizer) {
		fp := client.MergeFrom(latest.DeepCopy())
		controllerutil.RemoveFinalizer(latest, saltFinalizer)
		if err := r.Patch(ctx, latest, fp); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{}, nil
}

func (r *VirtualMachineReconciler) findSaltKeyConfig(ctx context.Context, namespace string) (*saltv1alpha1.SaltKeyConfig, error) {
	configList := &saltv1alpha1.SaltKeyConfigList{}
	if err := r.List(ctx, configList, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	var enrolled *saltv1alpha1.SaltKeyConfig
	for i := range configList.Items {
		cfg := &configList.Items[i]
		if !cfg.IsReady() {
			continue
		}
		if cfg.Labels[LabelManagedBy] != ManagedByOperator {
			return cfg, nil
		}
		if enrolled == nil {
			enrolled = cfg
		}
	}
	return enrolled, nil
}

func (r *VirtualMachineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(virtualMachineGVK)

	b := ctrl.NewControllerManagedBy(mgr).
		For(vm, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool { return !ownWritesOnly(e.ObjectOld, e.ObjectNew) },
		})).
		Watches(
			&saltv1alpha1.SaltKeyConfig{},
			handler.EnqueueRequestsFromMapFunc(r.saltKeyConfigToVMs),
		).
		Watches(
			&saltv1alpha1.SaltMinion{},
			&handler.EnqueueRequestForObject{},
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc:  func(event.UpdateEvent) bool { return false },
				GenericFunc: func(event.GenericEvent) bool { return false },
			}),
		).
		Named("virtualmachine")
	if r.MaxConcurrentReconciles > 0 {
		b = b.WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles})
	}
	return b.Complete(r)
}

func ownWritesOnly(oldObj, newObj client.Object) bool {
	oldU, ok1 := oldObj.(*unstructured.Unstructured)
	newU, ok2 := newObj.(*unstructured.Unstructured)
	if !ok1 || !ok2 {
		return false
	}
	return equality.Semantic.DeepEqual(withoutOwnWrites(oldU), withoutOwnWrites(newU))
}

func withoutOwnWrites(vm *unstructured.Unstructured) map[string]any {
	c := vm.DeepCopy()
	unstructured.RemoveNestedField(c.Object, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(c.Object, "metadata", "managedFields")
	annotations := c.GetAnnotations()
	for k := range annotations {
		if nonIntentAnnotations[k] && k != AnnotationRetryRequest {
			delete(annotations, k)
		}
	}
	delete(annotations, vmBackupVersionAnnotation)
	delete(annotations, vmConversionAnnotation)
	c.SetAnnotations(annotations)

	conds, _, _ := unstructured.NestedSlice(c.Object, "status", "conditions")
	kept := make([]any, 0, len(conds))
	for _, cond := range conds {
		if m, ok := cond.(map[string]any); ok && m["type"] == vmBackupCondition {
			continue
		}
		kept = append(kept, cond)
	}
	if len(kept) == 0 {
		unstructured.RemoveNestedField(c.Object, "status", "conditions")
	} else {
		_ = unstructured.SetNestedSlice(c.Object, kept, "status", "conditions")
	}
	return c.Object
}

const (
	vmBackupVersionAnnotation = "vmoperator.vmware.com/backup-version"
	vmConversionAnnotation    = "vmoperator.vmware.com/conversion"
	vmBackupCondition         = "VirtualMachineBackupUpToDate"
	vmConditionReady          = "Ready"
	vmConditionCreated        = "VirtualMachineCreated"
)

func (r *VirtualMachineReconciler) saltKeyConfigToVMs(ctx context.Context, obj client.Object) []reconcile.Request {
	ns := obj.GetNamespace()

	vmList := &unstructured.UnstructuredList{}
	vmList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   virtualMachineGVK.Group,
		Version: virtualMachineGVK.Version,
		Kind:    virtualMachineGVK.Kind + "List",
	})
	if err := r.List(ctx, vmList, client.InNamespace(ns)); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, vm := range vmList.Items {
		if vm.GetAnnotations()[AnnotationManaged] != annotationTrue {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      vm.GetName(),
				Namespace: vm.GetNamespace(),
			},
		})
	}
	return requests
}

func matchesVMSelector(cfg *saltv1alpha1.SaltKeyConfig, vm *unstructured.Unstructured) bool {
	if cfg.Spec.VMSelector == nil {
		return true
	}
	sel, err := metav1.LabelSelectorAsSelector(cfg.Spec.VMSelector)
	if err != nil {
		return false
	}
	return sel.Matches(labels.Set(vm.GetLabels()))
}

func (r *VirtualMachineReconciler) saltClientFromConfig(
	ctx context.Context,
	cfg *saltv1alpha1.SaltKeyConfig,
) (salt.Client, error) {
	cache := r.getCache()
	key := types.NamespacedName{Name: cfg.Name, Namespace: cfg.Namespace}
	if lk, ok := cache.connection(key, cfg.ResourceVersion); ok {
		if cl, ok := cache.client(lk); ok {
			return cl, nil
		}
	}

	conn, err := raasconn.Resolve(ctx, r.Client, cfg, r.DefaultConnection)
	if err != nil {
		return nil, err
	}
	lk := loginKeyOf(*conn)
	if cl, ok := cache.client(lk); ok {
		cache.remember(key, cfg.ResourceVersion, lk, cl)
		return cl, nil
	}

	if err := cache.rejectedFor(lk); err != nil {
		return nil, fmt.Errorf("salt login for %s/%s: %w", cfg.Namespace, cfg.Name, err)
	}

	v, err, _ := cache.logins.Do(lk.flightKey(), func() (any, error) {
		cl := r.SaltClientFactory(lk.url, lk.username, lk.password, lk.masterID, lk.skipTLSVerify, lk.caBundle,
			logf.FromContext(ctx))
		if err := cl.Login(context.WithoutCancel(ctx)); err != nil {
			if errors.Is(err, salt.ErrLoginRejected) {
				cache.reject(lk, err)
			}
			return nil, err
		}
		return cl, nil
	})
	if err != nil {
		return nil, fmt.Errorf("salt login for %s/%s: %w", cfg.Namespace, cfg.Name, err)
	}

	cl := v.(salt.Client)
	cache.remember(key, cfg.ResourceVersion, lk, cl)
	return cl, nil
}

func (r *VirtualMachineReconciler) saltClientForVM(
	ctx context.Context,
	vm *unstructured.Unstructured,
	cfg *saltv1alpha1.SaltKeyConfig,
) (salt.Client, error) {
	cl, err := r.saltClientFromConfig(ctx, cfg)
	if errors.Is(err, salt.ErrLoginRejected) {
		r.Recorder.Event(vm, corev1.EventTypeWarning, "SaltLoginRejected",
			fmt.Sprintf("RaaS rejected the username or password of %s/%s, check the RaaS credentials", cfg.Namespace, cfg.Name))
	}
	return cl, err
}

func (r *VirtualMachineReconciler) patchAnnotations(
	ctx context.Context,
	vm *unstructured.Unstructured,
	additions map[string]string,
) error {
	evidence, other := make(map[string]string), make(map[string]string)
	for k, v := range additions {
		if isEvidence(k) {
			evidence[k] = v
		} else {
			other[k] = v
		}
	}
	if len(other) > 0 {
		patch := client.MergeFrom(vm.DeepCopy())
		annotations := vm.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		maps.Copy(annotations, other)
		vm.SetAnnotations(annotations)
		if err := r.patchVM(ctx, vm, patch); err != nil {
			return err
		}
	}
	if len(evidence) == 0 {
		return nil
	}
	return r.writeEvidence(ctx, vm, evidence, nil)
}

func enforcementDue(cfg *saltv1alpha1.SaltKeyConfig, uid, lastHighstate string, now time.Time) (bool, time.Duration) {
	if cfg == nil || cfg.Spec.EnforcementInterval == "" {
		return false, 0
	}
	interval, err := time.ParseDuration(cfg.Spec.EnforcementInterval)
	if err != nil || interval <= 0 {
		return false, 0
	}
	if lastHighstate == "" {
		return false, 0
	}
	last, err := time.Parse(time.RFC3339, lastHighstate)
	if err != nil {
		return false, 0
	}

	elapsed := now.Sub(last)
	effective := interval + enforcementJitter(uid, interval)
	if elapsed >= effective {
		return true, 0
	}
	return false, effective - elapsed
}

func enforcementJitter(uid string, interval time.Duration) time.Duration {
	spread := interval / 10
	if spread <= 0 || uid == "" {
		return 0
	}
	sum := sha256.Sum256([]byte(uid))
	return time.Duration(binary.BigEndian.Uint64(sum[:8]) % uint64(spread))
}

func parseDurationOrDefault(s string, fallback time.Duration) time.Duration {
	if s == "" {
		return fallback
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fallback
	}
	return d
}

func withJID(msg, jid string) string {
	if jid == "" {
		return msg
	}
	return fmt.Sprintf("%s (JID: %s)", msg, jid)
}
