/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

type countingLoginClient struct {
	mockSaltClient
	logins *int
}

func (c *countingLoginClient) Login(_ context.Context) error {
	*c.logins++
	return c.LoginErr
}

func rejectedLoginFixture(t *testing.T, password string, loginErr error) (*VirtualMachineReconciler, *saltv1alpha1.SaltKeyConfig, *int) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "raas-creds", Namespace: "team-a"},
		Data:       map[string][]byte{"username": []byte("root"), "password": []byte(password)},
	}
	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "salt-config", Namespace: "team-a", ResourceVersion: "1"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			MasterID:          "master",
			CredentialsSecret: "raas-creds",
		},
	}
	logins := 0
	r := &VirtualMachineReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(),
		SaltClientFactory: func(_, _, _, _ string, _ bool, _ string, _ logr.Logger) salt.Client {
			return &countingLoginClient{mockSaltClient: mockSaltClient{LoginErr: loginErr}, logins: &logins}
		},
		Recorder: record.NewFakeRecorder(8),
	}
	return r, cfg, &logins
}

func TestSaltClientFromConfig_RejectedLoginIsNotRetriedAtOnce(t *testing.T) {
	rejected := fmt.Errorf("login failed: HTTP 401: %w", salt.ErrLoginRejected)
	r, cfg, logins := rejectedLoginFixture(t, "wrong", rejected)

	for range 3 {
		_, err := r.saltClientFromConfig(context.Background(), cfg)
		if !errors.Is(err, salt.ErrLoginRejected) {
			t.Fatalf("want ErrLoginRejected, got %v", err)
		}
	}
	if *logins != 1 {
		t.Fatalf("want 1 login to RaaS for 3 calls, got %d", *logins)
	}
}

func TestSaltClientFromConfig_ChangedPasswordIsTriedAtOnce(t *testing.T) {
	rejected := fmt.Errorf("login failed: HTTP 401: %w", salt.ErrLoginRejected)
	r, cfg, logins := rejectedLoginFixture(t, "wrong", rejected)

	if _, err := r.saltClientFromConfig(context.Background(), cfg); !errors.Is(err, salt.ErrLoginRejected) {
		t.Fatalf("want ErrLoginRejected, got %v", err)
	}
	secret := &corev1.Secret{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "raas-creds"}, secret); err != nil {
		t.Fatal(err)
	}
	secret.Data["password"] = []byte("right")
	if err := r.Update(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	_, _ = r.saltClientFromConfig(context.Background(), cfg)
	if *logins != 2 {
		t.Fatalf("want a new login after the password changed, got %d logins", *logins)
	}
}

func TestSaltClientFromConfig_OtherLoginErrorsAreRetried(t *testing.T) {
	r, cfg, logins := rejectedLoginFixture(t, "right", errors.New("login failed: HTTP 500: busy"))

	for range 2 {
		if _, err := r.saltClientFromConfig(context.Background(), cfg); err == nil {
			t.Fatal("want an error")
		}
	}
	if *logins != 2 {
		t.Fatalf("want every call to log in again after a non 401 error, got %d", *logins)
	}
}

func TestSaltClientForVM_RejectedLoginRecordsEvent(t *testing.T) {
	rejected := fmt.Errorf("login failed: HTTP 401: %w", salt.ErrLoginRejected)
	r, cfg, _ := rejectedLoginFixture(t, "wrong", rejected)

	_, _ = r.saltClientForVM(context.Background(), makeVM("vm-1", "team-a", nil), cfg)
	select {
	case ev := <-r.Recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(ev, "SaltLoginRejected") {
			t.Fatalf("want a SaltLoginRejected event, got %q", ev)
		}
	default:
		t.Fatal("want a SaltLoginRejected event, got none")
	}
}

type blockingLoginClient struct {
	mockSaltClient
	logins  *atomic.Int32
	release <-chan struct{}
}

func (c *blockingLoginClient) Login(_ context.Context) error {
	c.logins.Add(1)
	<-c.release
	return c.LoginErr
}

func addTeam(t *testing.T, r *VirtualMachineReconciler, namespace, password string) *saltv1alpha1.SaltKeyConfig {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "raas-creds", Namespace: namespace},
		Data:       map[string][]byte{"username": []byte("root"), "password": []byte(password)},
	}
	if err := r.Create(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	return &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "salt-config", Namespace: namespace, ResourceVersion: "1"},
		Spec: saltv1alpha1.SaltKeyConfigSpec{
			RaasURL:           "https://raas.example",
			MasterID:          "master",
			CredentialsSecret: "raas-creds",
		},
	}
}

func TestSaltClientFromConfig_ConcurrentLoginsOnOneConnectionShareOne(t *testing.T) {
	r, cfgA, _ := rejectedLoginFixture(t, "right", nil)
	cfgB := addTeam(t, r, "team-b", "right")
	var logins atomic.Int32
	release := make(chan struct{})
	r.SaltClientFactory = func(_, _, _, _ string, _ bool, _ string, _ logr.Logger) salt.Client {
		return &blockingLoginClient{
			mockSaltClient: mockSaltClient{LoginErr: errors.New("login failed: HTTP 500: busy")},
			logins:         &logins,
			release:        release,
		}
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, cfg := range []*saltv1alpha1.SaltKeyConfig{cfgA, cfgB} {
		wg.Go(func() { _, errs[i] = r.saltClientFromConfig(context.Background(), cfg) })
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()

	if n := logins.Load(); n != 1 {
		t.Fatalf("want 1 login to RaaS for 2 configs logging in at once on one connection, got %d", n)
	}
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("call %d: want the shared HTTP 500 error, got %v", i, err)
		}
	}
	if !strings.Contains(errs[1].Error(), "team-b/salt-config") {
		t.Fatalf("want the error to name the caller's config, got %v", errs[1])
	}
}

func TestSaltClientFromConfig_RejectionCoversEveryConfigOnTheConnection(t *testing.T) {
	rejected := fmt.Errorf("login failed: HTTP 401: %w", salt.ErrLoginRejected)
	r, cfgA, logins := rejectedLoginFixture(t, "wrong", rejected)
	cfgB := addTeam(t, r, "team-b", "wrong")
	cfgC := addTeam(t, r, "team-c", "other")

	if _, err := r.saltClientFromConfig(context.Background(), cfgA); !errors.Is(err, salt.ErrLoginRejected) {
		t.Fatalf("want ErrLoginRejected, got %v", err)
	}
	_, err := r.saltClientFromConfig(context.Background(), cfgB)
	if !errors.Is(err, salt.ErrLoginRejected) || !strings.Contains(err.Error(), "team-b/salt-config") {
		t.Fatalf("want ErrLoginRejected naming team-b/salt-config, got %v", err)
	}
	if *logins != 1 {
		t.Fatalf("want 1 login for 2 configs on one connection, got %d", *logins)
	}
	_, _ = r.saltClientFromConfig(context.Background(), cfgC)
	if *logins != 2 {
		t.Fatalf("want a config with another password to log in, got %d logins", *logins)
	}
}
