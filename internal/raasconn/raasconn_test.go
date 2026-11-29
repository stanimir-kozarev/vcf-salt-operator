/*
SPDX-License-Identifier: MIT-0
*/

package raasconn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

const opNS = "svc-salt"

var def = Default{Namespace: opNS, SecretName: "raas-connection"}

func newReader(t *testing.T, objs ...*corev1.Secret) *fakeclient.ClientBuilder {
	t.Helper()
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	b := fakeclient.NewClientBuilder().WithScheme(s)
	for _, o := range objs {
		b = b.WithObjects(o)
	}
	return b
}

func secret(ns, name string, data map[string]string) *corev1.Secret {
	d := map[string][]byte{}
	for k, v := range data {
		d[k] = []byte(v)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Data: d}
}

func defaultSecret(skipTLS string) *corev1.Secret {
	return secret(opNS, "raas-connection", map[string]string{
		KeyURL: "https://raas.platform", KeyMasterID: "master-01",
		KeyUsername: "u", KeyPassword: "p", KeySkipTLSVerify: skipTLS,
	})
}

func cfg(spec saltv1alpha1.SaltKeyConfigSpec) *saltv1alpha1.SaltKeyConfig {
	return &saltv1alpha1.SaltKeyConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-alpha", Name: "default"},
		Spec:       spec,
	}
}

func reason(t *testing.T, err error) string {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("expected *Error, got %v", err)
	}
	return e.Reason
}

func TestResolve(t *testing.T) {
	tenantCreds := secret("team-alpha", "creds", map[string]string{KeyUsername: "tu", KeyPassword: "tp"})
	cases := []struct {
		name    string
		secrets []*corev1.Secret
		def     Default
		spec    saltv1alpha1.SaltKeyConfigSpec
		reason  string
		wantURL string
		source  string
	}{
		{"default connection", []*corev1.Secret{defaultSecret("")}, def,
			saltv1alpha1.SaltKeyConfigSpec{}, "", "https://raas.platform", SourceDefaultConnection},
		{"default restated exactly", []*corev1.Secret{defaultSecret("")}, def,
			saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://raas.platform", MasterID: "master-01"},
			"", "https://raas.platform", SourceDefaultConnection},
		{"default with another endpoint", []*corev1.Secret{defaultSecret("")}, def,
			saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://attacker.example"}, ReasonConnectionMismatch, "", ""},
		{"default with another master", []*corev1.Secret{defaultSecret("")}, def,
			saltv1alpha1.SaltKeyConfigSpec{MasterID: "other"}, ReasonConnectionMismatch, "", ""},
		{"default cannot be downgraded to skip TLS", []*corev1.Secret{defaultSecret("false")}, def,
			saltv1alpha1.SaltKeyConfigSpec{SkipTLSVerify: true}, ReasonConnectionMismatch, "", ""},
		{"default that allows skip TLS", []*corev1.Secret{defaultSecret("true")}, def,
			saltv1alpha1.SaltKeyConfigSpec{SkipTLSVerify: true}, "", "https://raas.platform", SourceDefaultConnection},
		{"no default configured", nil, Default{},
			saltv1alpha1.SaltKeyConfigSpec{}, ReasonDefaultNotSet, "", ""},
		{"default Secret missing", nil, def,
			saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretNotFound, "", ""},
		{"default Secret incomplete", []*corev1.Secret{secret(opNS, "raas-connection", map[string]string{
			KeyUsername: "u", KeyPassword: "p"})}, def,
			saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, "", ""},
		{"namespace Secret", []*corev1.Secret{tenantCreds, defaultSecret("")}, def,
			saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://raas.team", MasterID: "m", CredentialsSecret: "creds"},
			"", "https://raas.team", SourceNamespaceSecret},
		{"namespace Secret without endpoint", []*corev1.Secret{tenantCreds}, Default{},
			saltv1alpha1.SaltKeyConfigSpec{CredentialsSecret: "creds"}, ReasonIncompleteSpec, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReader(t, tc.secrets...).Build()
			conn, err := Resolve(context.Background(), r, cfg(tc.spec), tc.def)
			if tc.reason != "" {
				if got := reason(t, err); got != tc.reason {
					t.Fatalf("reason %q, want %q", got, tc.reason)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if conn.URL != tc.wantURL || conn.Source != tc.source {
				t.Fatalf("got %s from %s, want %s from %s", conn.URL, conn.Source, tc.wantURL, tc.source)
			}
		})
	}
}

func TestDefaultLoad(t *testing.T) {
	ctx := context.Background()

	conn, err := def.Load(ctx, newReader(t, defaultSecret("true")).Build())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if conn.URL != "https://raas.platform" || conn.MasterID != "master-01" || !conn.SkipTLSVerify {
		t.Fatalf("unexpected connection %+v", conn)
	}

	if _, err := def.Load(ctx, newReader(t).Build()); reason(t, err) != ReasonSecretNotFound {
		t.Fatalf("missing Secret: want %s, got %v", ReasonSecretNotFound, err)
	}

	partial := secret(opNS, "raas-connection", map[string]string{KeyURL: "https://raas.platform", KeyUsername: "u"})
	if _, err := def.Load(ctx, newReader(t, partial).Build()); reason(t, err) != ReasonSecretInvalid {
		t.Fatalf("incomplete Secret: want %s, got %v", ReasonSecretInvalid, err)
	}
}

func writeCredential(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "credential.json")
	if err := os.WriteFile(p, []byte(content), 0o400); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultLoad_CredentialFile(t *testing.T) {
	ctx := context.Background()
	noCredential := secret(opNS, "raas-connection", map[string]string{
		KeyURL: "https://raas.platform", KeyMasterID: "master-01", KeySkipTLSVerify: "true",
	})

	t.Run("the file supplies the credential and the Secret the rest", func(t *testing.T) {
		d := def
		d.CredentialFile = writeCredential(t, `{"username": "svc-op", "password": "from-vault"}`)
		conn, err := d.Load(ctx, newReader(t, noCredential).Build())
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if conn.Username != "svc-op" || conn.Password != "from-vault" ||
			conn.URL != "https://raas.platform" || conn.MasterID != "master-01" || !conn.SkipTLSVerify {
			t.Fatalf("unexpected connection %+v", conn)
		}
	})

	t.Run("a credential in the Secret as well as the file is refused", func(t *testing.T) {
		d := def
		d.CredentialFile = writeCredential(t, `{"username": "svc-op", "password": "from-vault"}`)
		onlyPassword := secret(opNS, "raas-connection", map[string]string{
			KeyURL: "https://raas.platform", KeyMasterID: "master-01", KeyPassword: "left-over",
		})
		for _, s := range []*corev1.Secret{defaultSecret("false"), onlyPassword} {
			_, err := d.Load(ctx, newReader(t, s).Build())
			if reason(t, err) != ReasonSecretInvalid || strings.Contains(err.Error(), "left-over") {
				t.Fatalf("want %s without the value, got %v", ReasonSecretInvalid, err)
			}
		}
	})

	t.Run("an empty file, as CyberArk creates before its first write, waits for the agent", func(t *testing.T) {
		d := def
		d.CredentialFile = writeCredential(t, "\n")
		if _, err := d.Load(ctx, newReader(t, noCredential).Build()); reason(t, err) != ReasonCredentialMissing {
			t.Fatalf("want %s, got %v", ReasonCredentialMissing, err)
		}
	})

	t.Run("a missing file waits for the agent", func(t *testing.T) {
		d := def
		d.CredentialFile = filepath.Join(t.TempDir(), "credential.json")
		if _, err := d.Load(ctx, newReader(t, noCredential).Build()); reason(t, err) != ReasonCredentialMissing {
			t.Fatalf("want %s, got %v", ReasonCredentialMissing, err)
		}
	})

	for name, content := range map[string]string{
		"not JSON":          `username=svc-op password=s3cr3t-value`,
		"no password":       `{"username": "svc-op"}`,
		"an empty username": `{"username": "", "password": "s3cr3t-value"}`,
	} {
		t.Run("a file with "+name+" is invalid and its content is not reported", func(t *testing.T) {
			d := def
			d.CredentialFile = writeCredential(t, content)
			_, err := d.Load(ctx, newReader(t, noCredential).Build())
			if reason(t, err) != ReasonCredentialInvalid {
				t.Fatalf("want %s, got %v", ReasonCredentialInvalid, err)
			}
			if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "svc-op") {
				t.Fatalf("the error repeats the file content: %v", err)
			}
		})
	}

	t.Run("the Secret still needs url and masterID", func(t *testing.T) {
		d := def
		d.CredentialFile = writeCredential(t, `{"username": "svc-op", "password": "from-vault"}`)
		partial := secret(opNS, "raas-connection", map[string]string{KeyURL: "https://raas.platform"})
		_, err := d.Load(ctx, newReader(t, partial).Build())
		if reason(t, err) != ReasonSecretInvalid || strings.Contains(err.Error(), "password") {
			t.Fatalf("want %s naming only url and masterID, got %v", ReasonSecretInvalid, err)
		}
	})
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

func TestCABundle(t *testing.T) {
	ca := testCA(t)
	withCA := func(skipTLS, bundle string) *corev1.Secret {
		s := defaultSecret(skipTLS)
		s.Data[KeyCABundle] = []byte(bundle)
		return s
	}
	tenant := func(bundle string) *corev1.Secret {
		return secret("team-alpha", "creds", map[string]string{KeyUsername: "tu", KeyPassword: "tp", KeyCABundle: bundle})
	}
	tenantSpec := saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://raas.team", MasterID: "m", CredentialsSecret: "creds"}
	skipSpec := tenantSpec
	skipSpec.SkipTLSVerify = true
	cases := []struct {
		name   string
		secret *corev1.Secret
		spec   saltv1alpha1.SaltKeyConfigSpec
		reason string
	}{
		{"default connection with a CA bundle", withCA("false", ca), saltv1alpha1.SaltKeyConfigSpec{}, ""},
		{"default connection with a CA bundle and skip TLS", withCA("true", ca), saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid},
		{"default connection with a CA bundle that is no PEM", withCA("false", "not a certificate"),
			saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid},
		{"namespace Secret with a CA bundle", tenant(ca), tenantSpec, ""},
		{"namespace Secret with a CA bundle and skip TLS", tenant(ca), skipSpec, ReasonSecretInvalid},
		{"namespace Secret with a CA bundle that is no PEM", tenant("-----BEGIN CERTIFICATE-----"), tenantSpec, ReasonSecretInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := Resolve(context.Background(), newReader(t, tc.secret).Build(), cfg(tc.spec), def)
			if tc.reason != "" {
				if got := reason(t, err); got != tc.reason {
					t.Fatalf("reason %q, want %q", got, tc.reason)
				}
				if strings.Contains(err.Error(), "BEGIN") || strings.Contains(err.Error(), "not a certificate") {
					t.Fatalf("error quotes the bundle: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if conn.CABundle != string(tc.secret.Data[KeyCABundle]) {
				t.Fatalf("CA bundle not carried into the connection")
			}
		})
	}
}

func testMasterPub(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestMasterPublicKey(t *testing.T) {
	pub := testMasterPub(t)
	withPub := func(key string) *corev1.Secret {
		s := defaultSecret("false")
		s.Data[KeyMasterPubKey] = []byte(key)
		return s
	}
	tenant := func(key string) *corev1.Secret {
		return secret("team-alpha", "creds", map[string]string{KeyUsername: "tu", KeyPassword: "tp", KeyMasterPubKey: key})
	}
	tenantSpec := saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://raas.team", MasterID: "m", CredentialsSecret: "creds"}
	cases := []struct {
		name   string
		secret *corev1.Secret
		spec   saltv1alpha1.SaltKeyConfigSpec
		reason string
	}{
		{"default connection without a master key", defaultSecret("false"), saltv1alpha1.SaltKeyConfigSpec{}, ""},
		{"default connection with a master key", withPub(pub), saltv1alpha1.SaltKeyConfigSpec{}, ""},
		{"default connection with a certificate instead", withPub(testCA(t)), saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid},
		{"default connection with two keys", withPub(pub + pub), saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid},
		{"default connection with a broken key", withPub("-----BEGIN PUBLIC KEY-----\nMIIBroken\n-----END PUBLIC KEY-----\n"),
			saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid},
		{"namespace Secret with a master key", tenant(pub), tenantSpec, ""},
		{"namespace Secret with text that is no key", tenant("master.pub"), tenantSpec, ReasonSecretInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := Resolve(context.Background(), newReader(t, tc.secret).Build(), cfg(tc.spec), def)
			if tc.reason != "" {
				if got := reason(t, err); got != tc.reason {
					t.Fatalf("reason %q, want %q", got, tc.reason)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if conn.MasterPubKey != string(tc.secret.Data[KeyMasterPubKey]) {
				t.Fatalf("master public key not carried into the connection")
			}
		})
	}
}

func tenantSecret(name, namespaces string, extra map[string]string) *corev1.Secret {
	data := map[string]string{
		KeyURL: "https://raas.platform", KeyMasterID: "master-" + name,
		KeyUsername: "u-" + name, KeyPassword: "p-" + name, KeyNamespaces: namespaces,
	}
	maps.Copy(data, extra)
	return secret(opNS, "raas-connection-"+name, data)
}

func TestResolveTenant(t *testing.T) {
	pub := testMasterPub(t)
	tenants := Default{Namespace: opNS, SecretName: "raas-connection",
		TenantSecrets: []string{"raas-connection-acme", "raas-connection-globex"}}
	acme := tenantSecret("acme", "team-alpha, team-beta", map[string]string{KeyMasterPubKey: pub})
	globex := tenantSecret("globex", "team-gamma", nil)
	cases := []struct {
		name       string
		secrets    []*corev1.Secret
		def        Default
		namespace  string
		spec       saltv1alpha1.SaltKeyConfigSpec
		reason     string
		wantMaster string
	}{
		{"a listed namespace uses its tenant", []*corev1.Secret{defaultSecret(""), acme, globex}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-acme"},
		{"the second namespace of a tenant", []*corev1.Secret{defaultSecret(""), acme, globex}, tenants,
			"team-beta", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-acme"},
		{"another tenant", []*corev1.Secret{defaultSecret(""), acme, globex}, tenants,
			"team-gamma", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-globex"},
		{"an unlisted namespace uses the default", []*corev1.Secret{defaultSecret(""), acme, globex}, tenants,
			"team-delta", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-01"},
		{"a tenant without a default connection", []*corev1.Secret{acme, globex},
			Default{Namespace: opNS, TenantSecrets: tenants.TenantSecrets},
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-acme"},
		{"a namespace in two tenants", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma,team-alpha", nil)}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{}, ReasonConnectionAmbiguous, ""},
		{"a listed namespace naming its own Secret", []*corev1.Secret{defaultSecret(""), acme, globex,
			secret("team-alpha", "creds", map[string]string{KeyUsername: "tu", KeyPassword: "tp"})}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://raas.platform", MasterID: "master-globex",
				CredentialsSecret: "creds"}, ReasonConnectionMismatch, ""},
		{"a listed namespace naming another tenant's master", []*corev1.Secret{defaultSecret(""), acme, globex}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{MasterID: "master-globex"}, ReasonConnectionMismatch, ""},
		{"a listed namespace restating its tenant", []*corev1.Secret{defaultSecret(""), acme, globex}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{RaasURL: "https://raas.platform", MasterID: "master-acme"},
			"", "master-acme"},
		{"a listed namespace asking to skip TLS", []*corev1.Secret{defaultSecret("true"), acme, globex}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{SkipTLSVerify: true}, ReasonConnectionMismatch, ""},
		{"a missing tenant Secret fails an unlisted namespace closed", []*corev1.Secret{defaultSecret(""), acme}, tenants,
			"team-delta", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretNotFound, ""},
		{"a missing tenant Secret fails its own namespace closed", []*corev1.Secret{defaultSecret(""), acme}, tenants,
			"team-gamma", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretNotFound, ""},
		{"a tenant Secret without a password fails its own namespace closed", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma", map[string]string{KeyPassword: ""})}, tenants,
			"team-gamma", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, ""},
		{"a tenant Secret without a password leaves another tenant working", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma", map[string]string{KeyPassword: ""})}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-acme"},
		{"a tenant Secret without a password leaves an unlisted namespace on the default", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma", map[string]string{KeyPassword: ""})}, tenants,
			"team-delta", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-01"},
		{"a tenant Secret without namespaces", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", " , ", nil)}, tenants,
			"team-delta", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, ""},
		{"a tenant namespace list split by spaces", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma team-epsilon", nil)}, tenants,
			"team-gamma", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, ""},
		{"a tenant namespace in upper case", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "Team-Gamma", nil)}, tenants,
			"team-gamma", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, ""},
		{"a tenant namespace longer than a namespace name", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma,"+strings.Repeat("a", 64), nil)}, tenants,
			"team-delta", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, ""},
		{"a tenant Secret with a broken master key fails its own namespace closed", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma", map[string]string{KeyMasterPubKey: "master.pub"})}, tenants,
			"team-gamma", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, ""},
		{"a tenant Secret with a broken master key leaves another tenant working", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma", map[string]string{KeyMasterPubKey: "master.pub"})}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{}, "", "master-acme"},
		{"a broken tenant Secret listing another tenant's namespace fails it closed", []*corev1.Secret{defaultSecret(""), acme,
			tenantSecret("globex", "team-gamma,team-alpha", map[string]string{KeyPassword: ""})}, tenants,
			"team-alpha", saltv1alpha1.SaltKeyConfigSpec{}, ReasonSecretInvalid, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg(tc.spec)
			c.Namespace = tc.namespace
			conn, err := Resolve(context.Background(), newReader(t, tc.secrets...).Build(), c, tc.def)
			if tc.reason != "" {
				if err == nil {
					t.Fatalf("got master %s, want reason %q", conn.MasterID, tc.reason)
				}
				if got := reason(t, err); got != tc.reason {
					t.Fatalf("reason %q, want %q", got, tc.reason)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if conn.MasterID != tc.wantMaster {
				t.Fatalf("master %s, want %s", conn.MasterID, tc.wantMaster)
			}
			if tc.wantMaster == "master-acme" {
				if conn.Username != "u-acme" || conn.Password != "p-acme" || conn.MasterPubKey != pub ||
					conn.Source != SourceTenantPrefix+"raas-connection-acme" {
					t.Fatalf("tenant connection fields not carried: %+v", conn)
				}
			}
		})
	}
}

func TestResolveTenantCredentialFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	defaultFile := filepath.Join(dir, "credential.json")
	tenantFile := filepath.Join(dir, "tenant-acme.json")
	for p, c := range map[string]string{
		defaultFile: `{"username": "svc-op", "password": "default-pw"}`,
		tenantFile:  `{"username": "svc-acme", "password": "acme-pw"}`,
	} {
		if err := os.WriteFile(p, []byte(c), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	noCredential := secret(opNS, "raas-connection", map[string]string{
		KeyURL: "https://raas.platform", KeyMasterID: "master-01"})
	fileTenant := func(extra map[string]string) *corev1.Secret {
		data := map[string]string{KeyURL: "https://raas.platform", KeyMasterID: "master-acme",
			KeyNamespaces: "team-alpha", KeyCredentialFile: tenantFile}
		maps.Copy(data, extra)
		return secret(opNS, "raas-connection-acme", data)
	}
	withFile := Default{Namespace: opNS, SecretName: "raas-connection", CredentialFile: defaultFile,
		TenantSecrets: []string{"raas-connection-acme"}}
	cases := []struct {
		name   string
		def    Default
		tenant *corev1.Secret
		reason string
		msg    string
	}{
		{"the agent's tenant file supplies the credential", withFile, fileTenant(nil), "", ""},
		{"a password in the Secret as well", withFile, fileTenant(map[string]string{KeyPassword: "left-over"}),
			ReasonSecretInvalid, "must not contain"},
		{"a username in the Secret as well", withFile, fileTenant(map[string]string{KeyUsername: "u"}),
			ReasonSecretInvalid, "must not contain"},
		{"a file outside the agent's directory", withFile,
			fileTenant(map[string]string{KeyCredentialFile: "/etc/passwd"}), ReasonSecretInvalid, "directory"},
		{"a relative path into the directory", withFile,
			fileTenant(map[string]string{KeyCredentialFile: dir + "/../" + filepath.Base(dir) + "/tenant-acme.json"}),
			ReasonSecretInvalid, "directory"},
		{"a credential file without an agent", Default{Namespace: opNS, SecretName: "raas-connection",
			TenantSecrets: []string{"raas-connection-acme"}}, fileTenant(nil), ReasonSecretInvalid, "no credential agent"},
		{"a file the agent has not written yet", withFile,
			fileTenant(map[string]string{KeyCredentialFile: filepath.Join(dir, "tenant-globex.json")}),
			ReasonCredentialMissing, "does not exist yet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg(saltv1alpha1.SaltKeyConfigSpec{})
			conn, err := Resolve(ctx, newReader(t, noCredential, tc.tenant).Build(), c, tc.def)
			if tc.reason != "" {
				if err == nil {
					t.Fatalf("got %s as %s, want reason %q", conn.MasterID, conn.Username, tc.reason)
				}
				if got := reason(t, err); got != tc.reason || strings.Contains(err.Error(), "left-over") ||
					!strings.Contains(err.Error(), tc.msg) {
					t.Fatalf("reason %q, want %q, error %v", got, tc.reason, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if conn.MasterID != "master-acme" || conn.Username != "svc-acme" || conn.Password != "acme-pw" {
				t.Fatalf("tenant credential not taken from its file: %+v", conn)
			}
		})
	}
	t.Run("a tenant file not written yet holds only that tenant's namespaces", func(t *testing.T) {
		c := cfg(saltv1alpha1.SaltKeyConfigSpec{})
		c.Namespace = "team-delta"
		waiting := fileTenant(map[string]string{KeyCredentialFile: filepath.Join(dir, "tenant-globex.json")})
		conn, err := Resolve(ctx, newReader(t, noCredential, waiting).Build(), c, withFile)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if conn.MasterID != "master-01" || conn.Username != "svc-op" {
			t.Fatalf("unlisted namespace not on the default connection: %+v", conn)
		}
	})
}
