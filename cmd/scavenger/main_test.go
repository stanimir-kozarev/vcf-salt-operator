/*
SPDX-License-Identifier: MIT-0
*/

package main

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
	"github.com/stanimir-kozarev/vcf-salt-operator/internal/raasconn"
	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

type fakeSaltClient struct {
	accepted  []string
	deleted   []string
	deleteErr error
	loginErr  error
}

func (f *fakeSaltClient) Login(_ context.Context) error { return f.loginErr }

func (f *fakeSaltClient) ListPendingKeys(_ context.Context) ([]string, error) { return nil, nil }

func (f *fakeSaltClient) ListAcceptedKeys(_ context.Context) ([]string, error) {
	return f.accepted, nil
}

func (f *fakeSaltClient) AcceptKey(_ context.Context, _ string) (string, error) { return "", nil }

func (f *fakeSaltClient) DeleteKey(_ context.Context, id string) (string, error) {
	f.deleted = append(f.deleted, id)
	return "", f.deleteErr
}

func (f *fakeSaltClient) TestPing(_ context.Context, _ string) (string, bool, error) {
	return "", true, nil
}

func (f *fakeSaltClient) DispatchPing(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (f *fakeSaltClient) DispatchRefreshPillar(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (f *fakeSaltClient) RefreshPillar(_ context.Context, _ string) (string, bool, error) {
	return "", true, nil
}

func (f *fakeSaltClient) DispatchHighstate(_ context.Context, _, _ string) (string, error) {
	return "test-jid", nil
}

func (f *fakeSaltClient) PollJID(_ context.Context, minionID, jid string) (*salt.JIDResult, bool, error) {
	return &salt.JIDResult{MinionID: minionID, JID: jid, Success: true}, true, nil
}

func (f *fakeSaltClient) MasterLastSeen(_ context.Context) (string, error) {
	return "", nil
}

func (f *fakeSaltClient) KeyStates(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (f *fakeSaltClient) MinionIPs(_ context.Context, _ string) ([]string, error) { return nil, nil }

func (f *fakeSaltClient) PreacceptKey(_ context.Context, _, _ string) (string, error) { return "", nil }

func (f *fakeSaltClient) DeleteKeyWithPub(_ context.Context, _, _ string) (string, error) {
	return "", nil
}

func (f *fakeSaltClient) DispatchSyncModules(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (f *fakeSaltClient) DispatchKeyProof(_ context.Context, _, _ string) (string, error) {
	return "", nil
}

func mustResolve(t *testing.T, k8sClient client.Reader, cfg *saltv1alpha1.SaltKeyConfig) *raasconn.Connection {
	t.Helper()
	conn, err := raasconn.Resolve(context.Background(), k8sClient, cfg, raasconn.Default{})
	if err != nil {
		t.Fatalf("resolve connection: %v", err)
	}
	return conn
}

func newFakeFactory(fake *fakeSaltClient) saltClientFactory {
	return func(_, _, _, _ string, _ bool, _ string, _ logr.Logger) salt.Client {
		return fake
	}
}

func makeMinion(name, id string) *saltv1alpha1.SaltMinion {
	return &saltv1alpha1.SaltMinion{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-alpha"},
		Status:     saltv1alpha1.SaltMinionStatus{MinionID: id},
	}
}

func TestDryRunDefaultsToTrue(t *testing.T) {
	if !defaultDryRun {
		t.Fatal("defaultDryRun must stay true, the scavenger's only correlation signal can " +
			"produce false positives on a recreated VM CR")
	}

	fake := &fakeSaltClient{accepted: []string{"orphan-01"}}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "team-alpha"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(secret).Build()

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "team-alpha"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			CredentialsSecret: "creds",
			MasterID:          "master-01",
		},
	}
	g := &raasGroup{conn: mustResolve(t, k8sClient, cfg), namespaces: []string{"team-alpha"}}

	if err := scavengeRaasGroup(context.Background(), k8sClient, g, true, nil, newFakeFactory(fake)); err != nil {
		t.Fatalf("scavengeRaasGroup: %v", err)
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("dry-run must never delete, deleted %v", fake.deleted)
	}
}

func TestScavengeRaasGroup_OnlyDeletesUncorrelatedKeys(t *testing.T) {
	fake := &fakeSaltClient{accepted: []string{"live-01", "orphan-01"}}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "team-alpha"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	vm := makeMinion("web-01", "live-01")
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(secret).WithRuntimeObjects(vm).Build()

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "team-alpha"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			CredentialsSecret: "creds",
			MasterID:          "master-01",
		},
	}
	g := &raasGroup{conn: mustResolve(t, k8sClient, cfg), namespaces: []string{"team-alpha"}}

	if err := scavengeRaasGroup(context.Background(), k8sClient, g, false, nil, newFakeFactory(fake)); err != nil {
		t.Fatalf("scavengeRaasGroup: %v", err)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "orphan-01" {
		t.Fatalf("expected only orphan-01 deleted, got %v", fake.deleted)
	}
}

func TestScavengeRaasGroup_ExcludedMinionsAreNeverDeleted(t *testing.T) {
	fake := &fakeSaltClient{accepted: []string{"live-01", "saltmaster", "infra-dns", "orphan-01"}}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "team-alpha"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	vm := makeMinion("web-01", "live-01")
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(secret).WithRuntimeObjects(vm).Build()

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "team-alpha"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			CredentialsSecret: "creds",
			MasterID:          "master-01",
		},
	}
	g := &raasGroup{conn: mustResolve(t, k8sClient, cfg), namespaces: []string{"team-alpha"}}

	exclude := []string{"saltmaster", "infra-*"}
	if err := scavengeRaasGroup(context.Background(), k8sClient, g, false, exclude, newFakeFactory(fake)); err != nil {
		t.Fatalf("scavengeRaasGroup: %v", err)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "orphan-01" {
		t.Fatalf("expected only orphan-01 deleted, got %v", fake.deleted)
	}
}

func TestScavengeRaasGroup_RecreatedCRWithoutAnnotationIsTreatedAsOrphan(t *testing.T) {
	fake := &fakeSaltClient{accepted: []string{"recreated-01"}}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "team-alpha"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	vm := makeMinion("web-01", "")
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(secret).WithRuntimeObjects(vm).Build()

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "team-alpha"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			CredentialsSecret: "creds",
			MasterID:          "master-01",
		},
	}
	g := &raasGroup{conn: mustResolve(t, k8sClient, cfg), namespaces: []string{"team-alpha"}}

	if err := scavengeRaasGroup(context.Background(), k8sClient, g, true, nil, newFakeFactory(fake)); err != nil {
		t.Fatalf("scavengeRaasGroup: %v", err)
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("dry-run must never delete even the recreated-CR false positive, deleted %v", fake.deleted)
	}
}

func TestScavengeRaasGroup_DeleteFailureIsNotCountedAsDeleted(t *testing.T) {
	fake := &fakeSaltClient{accepted: []string{"orphan-01"}, deleteErr: errors.New("raas unavailable")}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "team-alpha"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(secret).Build()

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "team-alpha"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			CredentialsSecret: "creds",
			MasterID:          "master-01",
		},
	}
	g := &raasGroup{conn: mustResolve(t, k8sClient, cfg), namespaces: []string{"team-alpha"}}

	if err := scavengeRaasGroup(context.Background(), k8sClient, g, false, nil, newFakeFactory(fake)); err != nil {
		t.Fatalf("scavengeRaasGroup: %v", err)
	}
	if len(fake.deleted) != 1 {
		t.Fatalf("DeleteKey should still be attempted once, got %v", fake.deleted)
	}
}

func TestScavengeRaasGroup_PermissionRefusalStopsDeleting(t *testing.T) {
	fake := &fakeSaltClient{
		accepted:  []string{"orphan-01", "orphan-02", "orphan-03"},
		deleteErr: fmt.Errorf("key.delete: route_cmd: %w", salt.ErrPermissionDenied),
	}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "team-alpha"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(secret).Build()

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "team-alpha"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			CredentialsSecret: "creds",
			MasterID:          "master-01",
		},
	}
	g := &raasGroup{conn: mustResolve(t, k8sClient, cfg), namespaces: []string{"team-alpha"}}

	if err := scavengeRaasGroup(context.Background(), k8sClient, g, false, nil, newFakeFactory(fake)); err != nil {
		t.Fatalf("scavengeRaasGroup: %v", err)
	}
	if len(fake.deleted) != 1 {
		t.Fatalf("after a permission refusal no further delete may be tried, got %v", fake.deleted)
	}
}

func TestScavenge_DefaultConnectionEndpointOnly(t *testing.T) {
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	ready := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"}}
	tlsServer := httptest.NewTLSServer(nil)
	tlsServer.Close()
	caBundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw})
	defaultSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "raas-connection", Namespace: "svc-salt"},
		Data: map[string][]byte{
			"url": []byte("https://raas.platform"), "masterID": []byte("master-01"),
			"username": []byte("u"), "password": []byte("p"), "caBundle": caBundle,
		},
	}
	usesDefault := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-alpha"},
		Status:     saltv1alpha1.SaltKeyConfigStatus{Conditions: ready},
	}
	redirects := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "team-rogue"},
		Spec:       saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://attacker.example"},
		Status:     saltv1alpha1.SaltKeyConfigStatus{Conditions: ready},
	}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).
		WithObjects(defaultSecret, usesDefault, redirects).
		WithStatusSubresource(&saltv1alpha1.SaltKeyConfig{}).Build()
	for _, c := range []*saltv1alpha1.SaltKeyConfig{usesDefault, redirects} {
		c.Status.Conditions = ready
		if err := k8sClient.Status().Update(context.Background(), c); err != nil {
			t.Fatalf("set status: %v", err)
		}
	}

	var urls []string
	var bundles []string
	factory := func(url, user, _, _ string, _ bool, bundle string, _ logr.Logger) salt.Client {
		urls = append(urls, url+" as "+user)
		bundles = append(bundles, bundle)
		return &fakeSaltClient{}
	}
	def := raasconn.Default{Namespace: "svc-salt", SecretName: "raas-connection"}
	if err := scavenge(context.Background(), k8sClient, true, nil, def, factory); err != nil {
		t.Fatalf("scavenge: %v", err)
	}
	if len(urls) != 1 || urls[0] != "https://raas.platform as u" {
		t.Fatalf("expected one client for the default endpoint only, got %v", urls)
	}
	if bundles[0] != string(caBundle) {
		t.Fatalf("expected the client to get the connection's CA bundle")
	}
}

func TestScavenge_FailedGroupFailsTheRunAfterTheOthers(t *testing.T) {
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	ready := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"}}
	objs := make([]client.Object, 0, 4)
	cfgs := make([]*saltv1alpha1.SaltKeyConfig, 0, 2)
	for _, ns := range []string{"team-alpha", "team-beta"} {
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: ns},
			Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
		})
		cfg := &saltv1alpha1.SaltKeyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: ns},
			Spec: saltv1alpha1.SaltKeyConfigSpec{
				RaasURL:           "https://raas." + ns,
				CredentialsSecret: "creds",
				MasterID:          "master-01",
			},
		}
		objs = append(objs, cfg)
		cfgs = append(cfgs, cfg)
	}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&saltv1alpha1.SaltKeyConfig{}).Build()
	for _, c := range cfgs {
		c.Status.Conditions = ready
		if err := k8sClient.Status().Update(context.Background(), c); err != nil {
			t.Fatalf("set status: %v", err)
		}
	}

	refused := &fakeSaltClient{loginErr: errors.New("login failed: HTTP 401: RaaS rejected the username or password")}
	working := &fakeSaltClient{accepted: []string{"orphan-01"}}
	clients := map[string]*fakeSaltClient{"https://raas.team-alpha": refused, "https://raas.team-beta": working}
	factory := func(url, _, _, _ string, _ bool, _ string, _ logr.Logger) salt.Client {
		return clients[url]
	}

	err := scavenge(context.Background(), k8sClient, false, nil, raasconn.Default{}, factory)
	if err == nil {
		t.Fatal("a RaaS group whose login fails must fail the run, so the Job ends Failed")
	}
	if !errors.Is(err, refused.loginErr) {
		t.Fatalf("expected the login error in the result, got %v", err)
	}
	if len(working.deleted) != 1 || working.deleted[0] != "orphan-01" {
		t.Fatalf("the other RaaS group must still be scavenged, deleted %v", working.deleted)
	}
}

func TestScavengeRaasGroup_LiveVMListFailureFailsWithoutDeleting(t *testing.T) {
	fake := &fakeSaltClient{accepted: []string{"live-01"}}

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "team-alpha"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(secret).Build()

	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "team-alpha"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			CredentialsSecret: "creds",
			MasterID:          "master-01",
		},
	}
	g := &raasGroup{conn: mustResolve(t, k8sClient, cfg), namespaces: []string{"team-alpha"}}

	if err := scavengeRaasGroup(context.Background(), k8sClient, g, false, nil, newFakeFactory(fake)); err == nil {
		t.Fatal("a failed live VM list must fail the group")
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("without the live VM list no key may be deleted, deleted %v", fake.deleted)
	}
}

func TestLiveMinionIDsSkipsRecordsBeingDeleted(t *testing.T) {
	s := runtime.NewScheme()
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	live := makeMinion("web-01", "live-01")
	gone := makeMinion("web-02", "gone-01")
	gone.Finalizers = []string{"salt.vcf.io/cleanup"}
	gone.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(live, gone).Build()

	ids, err := liveVMMinionIDs(context.Background(), k8sClient, "team-alpha")
	if err != nil {
		t.Fatal(err)
	}
	if !ids["live-01"] || ids["gone-01"] {
		t.Fatalf("a SaltMinion being deleted must not protect its key, got %v", ids)
	}
}

func TestScavenge_TenantsOnOneRaasAreSeparateGroups(t *testing.T) {
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := saltv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add saltv1alpha1 scheme: %v", err)
	}
	ready := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"}}
	objs := make([]client.Object, 0, 4)
	for _, tenant := range []string{"acme", "globex"} {
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "raas-connection-" + tenant, Namespace: "svc-salt"},
			Data: map[string][]byte{
				"url": []byte("https://raas.fleet"), "masterID": []byte("master-" + tenant),
				"username": []byte("u-" + tenant), "password": []byte("p"), "namespaces": []byte("ns-" + tenant),
			},
		})
	}
	cfgs := make([]*saltv1alpha1.SaltKeyConfig, 0, 2)
	for _, ns := range []string{"ns-acme", "ns-globex"} {
		c := &saltv1alpha1.SaltKeyConfig{ObjectMeta: metav1.ObjectMeta{Name: "salt-config", Namespace: ns}}
		objs = append(objs, c)
		cfgs = append(cfgs, c)
	}
	k8sClient := fakeclient.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&saltv1alpha1.SaltKeyConfig{}).Build()
	for _, c := range cfgs {
		c.Status.Conditions = ready
		if err := k8sClient.Status().Update(context.Background(), c); err != nil {
			t.Fatalf("set status: %v", err)
		}
	}
	var logins []string
	factory := func(url, user, _, master string, _ bool, _ string, _ logr.Logger) salt.Client {
		logins = append(logins, user+"@"+master)
		return &fakeSaltClient{}
	}
	def := raasconn.Default{Namespace: "svc-salt",
		TenantSecrets: []string{"raas-connection-acme", "raas-connection-globex"}}
	if err := scavenge(context.Background(), k8sClient, true, nil, def, factory); err != nil {
		t.Fatalf("scavenge: %v", err)
	}
	sort.Strings(logins)
	if strings.Join(logins, " ") != "u-acme@master-acme u-globex@master-globex" {
		t.Fatalf("each tenant's master must be scavenged with its own account, got %v", logins)
	}
}
