/*
SPDX-License-Identifier: MIT-0
*/

package controller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
	"github.com/stanimir-kozarev/vcf-salt-operator/internal/raasconn"
	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

func setPassword(t *testing.T, r *VirtualMachineReconciler, namespace, password string) {
	t.Helper()
	secret := &corev1.Secret{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: "raas-creds"}, secret); err != nil {
		t.Fatal(err)
	}
	secret.Data["password"] = []byte(password)
	if err := r.Update(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
}

func backdateConnectionCheck(r *VirtualMachineReconciler, namespace string) {
	c := r.getCache()
	c.mu.Lock()
	defer c.mu.Unlock()
	key := types.NamespacedName{Namespace: namespace, Name: "salt-config"}
	e := c.conns[key]
	e.checkedAt = e.checkedAt.Add(-connectionRecheck - time.Second)
	c.conns[key] = e
}

func TestSaltClientFromConfig_RotatedPasswordIsUsedAfterTheRecheck(t *testing.T) {
	r, cfg, logins := rejectedLoginFixture(t, "old", nil)
	var passwords []string
	r.SaltClientFactory = func(_, _, password, _ string, _ bool, _ string, _ logr.Logger) salt.Client {
		passwords = append(passwords, password)
		return &countingLoginClient{logins: logins}
	}

	first, err := r.saltClientFromConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	setPassword(t, r, "team-a", "new")

	same, err := r.saltClientFromConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if same != first || *logins != 1 {
		t.Fatalf("want the cached client within %s of the last check, got %d logins", connectionRecheck, *logins)
	}

	backdateConnectionCheck(r, "team-a")
	rotated, err := r.saltClientFromConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rotated == first || *logins != 2 || passwords[len(passwords)-1] != "new" {
		t.Fatalf("want a new client logged in with the rotated password, got %d logins with %v", *logins, passwords)
	}
}

func TestSaltClientFromConfig_CacheHitDoesNotPostponeTheRecheck(t *testing.T) {
	r, cfg, _ := rejectedLoginFixture(t, "right", nil)
	if _, err := r.saltClientFromConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: "team-a", Name: "salt-config"}
	checked := r.getCache().conns[key].checkedAt

	time.Sleep(10 * time.Millisecond)
	if _, err := r.saltClientFromConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := r.getCache().conns[key].checkedAt; !got.Equal(checked) {
		t.Fatalf("want a cache hit to keep the last check time %v, got %v", checked, got)
	}
}

func TestSaltClientFromConfig_ConfigsOnOneConnectionShareOneClient(t *testing.T) {
	r, cfgA, logins := rejectedLoginFixture(t, "right", nil)
	cfgB := addTeam(t, r, "team-b", "right")

	a, err := r.saltClientFromConfig(context.Background(), cfgA)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.saltClientFromConfig(context.Background(), cfgB)
	if err != nil {
		t.Fatal(err)
	}
	if a != b || *logins != 1 {
		t.Fatalf("want 1 shared client and 1 login for 2 configs on one connection, got %d logins", *logins)
	}
}

func TestSaltClientFromConfig_ChangedConfigIsResolvedAtOnce(t *testing.T) {
	r, cfg, logins := rejectedLoginFixture(t, "old", nil)
	if _, err := r.saltClientFromConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	setPassword(t, r, "team-a", "new")
	cfg.ResourceVersion = "2"
	if _, err := r.saltClientFromConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if *logins != 2 {
		t.Fatalf("want a changed SaltKeyConfig to read its connection again at once, got %d logins", *logins)
	}
}

func TestSaltClientFromConfig_RotatedCredentialFileIsUsedAfterTheRecheck(t *testing.T) {
	r, _, logins := rejectedLoginFixture(t, "unused", nil)
	conn := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "raas-connection", Namespace: "svc-op"},
		Data:       map[string][]byte{"url": []byte("https://raas.example"), "masterID": []byte("master")},
	}
	if err := r.Create(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(t.TempDir(), "credential.json")
	write := func(password string) {
		t.Helper()
		if err := os.WriteFile(credFile, fmt.Appendf(nil, `{"username": "svc-op", "password": %q}`, password), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("old")
	r.DefaultConnection = raasconn.Default{Namespace: "svc-op", SecretName: "raas-connection", CredentialFile: credFile}
	var passwords []string
	r.SaltClientFactory = func(_, _, password, _ string, _ bool, _ string, _ logr.Logger) salt.Client {
		passwords = append(passwords, password)
		return &countingLoginClient{logins: logins}
	}
	cfg := &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "salt-config", Namespace: "team-a", ResourceVersion: "1"},
	}

	if _, err := r.saltClientFromConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	write("rotated")
	backdateConnectionCheck(r, "team-a")
	if _, err := r.saltClientFromConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if *logins != 2 || passwords[len(passwords)-1] != "rotated" {
		t.Fatalf("want a new login with the rotated file, got %d logins with %v", *logins, passwords)
	}
}

func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestSaltClientFromConfig_ChangedCABundleGetsANewClient(t *testing.T) {
	r, cfg, logins := rejectedLoginFixture(t, "right", nil)
	setBundle := func(bundle string) {
		t.Helper()
		secret := &corev1.Secret{}
		if err := r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "raas-creds"}, secret); err != nil {
			t.Fatal(err)
		}
		secret.Data["caBundle"] = []byte(bundle)
		if err := r.Update(context.Background(), secret); err != nil {
			t.Fatal(err)
		}
	}
	var bundles []string
	r.SaltClientFactory = func(_, _, _, _ string, _ bool, caBundle string, _ logr.Logger) salt.Client {
		bundles = append(bundles, caBundle)
		return &countingLoginClient{logins: logins}
	}
	oldCA, newCA := testCA(t), testCA(t)

	setBundle(oldCA)
	first, err := r.saltClientFromConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	setBundle(newCA)
	backdateConnectionCheck(r, "team-a")
	renewed, err := r.saltClientFromConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if renewed == first || *logins != 2 || bundles[len(bundles)-1] != newCA {
		t.Fatalf("want a new client with the new CA bundle, got %d logins", *logins)
	}
}
