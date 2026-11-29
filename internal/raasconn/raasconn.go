/*
SPDX-License-Identifier: MIT-0
*/

package raasconn

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

const (
	KeyURL            = "url"
	KeyMasterID       = "masterID"
	KeyUsername       = "username"
	KeyPassword       = "password"
	KeySkipTLSVerify  = "skipTLSVerify"
	KeyCABundle       = "caBundle"
	KeyMasterPubKey   = "masterPublicKey"
	KeyNamespaces     = "namespaces"
	KeyCredentialFile = "credentialFile"
	KeyIntentHash     = "intentHash"
	KeyKeyProof       = "keyProof"
)

const (
	ReasonSecretNotFound      = "SecretNotFound"
	ReasonSecretInvalid       = "SecretInvalid"
	ReasonGetSecretFailed     = "GetSecretFailed"
	ReasonIncompleteSpec      = "IncompleteSpec"
	ReasonDefaultNotSet       = "DefaultConnectionNotConfigured"
	ReasonConnectionMismatch  = "ConnectionMismatch"
	ReasonConnectionAmbiguous = "ConnectionAmbiguous"
	ReasonCredentialMissing   = "CredentialFileMissing"
	ReasonCredentialInvalid   = "CredentialFileInvalid"
)

const (
	SourceNamespaceSecret   = "namespace"
	SourceDefaultConnection = "default"
	SourceTenantPrefix      = "tenant:"
)

const (
	DefaultConnectionFlag = "default-connection-secret"
	CredentialFileFlag    = "default-credential-file"
	TenantSecretsFlag     = "tenant-connection-secrets"
)

type Default struct {
	Namespace      string
	SecretName     string
	CredentialFile string
	TenantSecrets  []string
}

func (d Default) Configured() bool {
	return d.Namespace != "" && d.SecretName != ""
}

type Connection struct {
	URL           string
	MasterID      string
	Username      string
	Password      string
	SkipTLSVerify bool
	CABundle      string
	MasterPubKey  string
	IntentHash    string
	KeyProof      bool
	Source        string
	keyProof      string
}

type Error struct {
	Reason  string
	Message string
}

func (e *Error) Error() string { return e.Reason + ": " + e.Message }

func Resolve(ctx context.Context, r client.Reader, cfg *saltv1alpha1.SaltKeyConfig, def Default) (*Connection, error) {
	tenant, err := def.tenantFor(ctx, r, cfg.Namespace)
	if err != nil {
		return nil, err
	}
	if tenant != nil {
		if cfg.Spec.CredentialsSecret != "" {
			return nil, &Error{ReasonConnectionMismatch, fmt.Sprintf(
				"namespace %q is assigned to the platform connection %s, so spec.credentialsSecret is not allowed",
				cfg.Namespace, strings.TrimPrefix(tenant.Source, SourceTenantPrefix))}
		}
		if err := matchSpec(cfg, tenant, "the platform connection "+strings.TrimPrefix(tenant.Source, SourceTenantPrefix)); err != nil {
			return nil, err
		}
		return tenant, nil
	}
	if cfg.Spec.CredentialsSecret != "" {
		return resolveNamespaceSecret(ctx, r, cfg)
	}
	return resolveDefault(ctx, r, cfg, def)
}

func (d Default) tenantFor(ctx context.Context, r client.Reader, namespace string) (*Connection, error) {
	var found *Connection
	for _, name := range d.TenantSecrets {
		conn, namespaces, err := d.loadTenant(ctx, r, name)
		if err != nil {
			if namespaces == nil || slices.Contains(namespaces, namespace) {
				return nil, err
			}
			continue
		}
		if !slices.Contains(namespaces, namespace) {
			continue
		}
		if found != nil {
			return nil, &Error{ReasonConnectionAmbiguous, fmt.Sprintf(
				"namespace %q is listed in the platform connections %s and %s",
				namespace, strings.TrimPrefix(found.Source, SourceTenantPrefix), name)}
		}
		found = conn
	}
	return found, nil
}

func (d Default) loadTenant(ctx context.Context, r client.Reader, name string) (*Connection, []string, error) {
	data, err := readSecret(ctx, r, d.Namespace, name)
	if err != nil {
		return nil, nil, err
	}
	namespaces := ParseList(string(data[KeyNamespaces]))
	if len(namespaces) == 0 {
		return nil, nil, &Error{ReasonSecretInvalid, fmt.Sprintf(
			"platform connection Secret %s/%s lists no namespaces", d.Namespace, name)}
	}
	for _, ns := range namespaces {
		if len(validation.IsDNS1123Label(ns)) > 0 {
			return nil, nil, &Error{ReasonSecretInvalid, fmt.Sprintf(
				"platform connection Secret %s/%s lists %q, which is not a namespace name, separate names with commas",
				d.Namespace, name, ns)}
		}
	}
	file := string(data[KeyCredentialFile])
	keys := []string{KeyURL, KeyMasterID, KeyUsername, KeyPassword}
	if file != "" {
		keys = keys[:2]
	}
	for _, k := range keys {
		if len(data[k]) == 0 {
			return nil, namespaces, &Error{ReasonSecretInvalid, fmt.Sprintf(
				"platform connection Secret %s/%s must contain non-empty keys \"url\", \"masterID\", \"namespaces\" "+
					"and either \"credentialFile\" or \"username\" and \"password\"", d.Namespace, name)}
		}
	}
	conn := &Connection{
		URL:           string(data[KeyURL]),
		MasterID:      string(data[KeyMasterID]),
		Username:      string(data[KeyUsername]),
		Password:      string(data[KeyPassword]),
		SkipTLSVerify: strings.EqualFold(string(data[KeySkipTLSVerify]), "true"),
		CABundle:      string(data[KeyCABundle]),
		MasterPubKey:  string(data[KeyMasterPubKey]),
		IntentHash:    string(data[KeyIntentHash]),
		keyProof:      string(data[KeyKeyProof]),
		Source:        SourceTenantPrefix + name,
	}
	if err := checkConnection(conn, fmt.Sprintf("platform connection Secret %s/%s", d.Namespace, name)); err != nil {
		return nil, namespaces, err
	}
	if file != "" {
		cred, err := d.tenantCredential(name, file, data)
		if err != nil {
			return nil, namespaces, err
		}
		conn.Username, conn.Password = cred.Username, cred.Password
	}
	return conn, namespaces, nil
}

func (d Default) tenantCredential(name, file string, data map[string][]byte) (*credential, error) {
	where := fmt.Sprintf("platform connection Secret %s/%s", d.Namespace, name)
	if len(data[KeyUsername]) > 0 || len(data[KeyPassword]) > 0 {
		return nil, &Error{ReasonSecretInvalid, where + ` must not contain "username" or "password" when it names a credentialFile`}
	}
	if d.CredentialFile == "" {
		return nil, &Error{ReasonSecretInvalid, where + " names a credentialFile, but the operator runs with no credential agent"}
	}
	dir := filepath.Dir(d.CredentialFile)
	if filepath.Clean(file) != file || filepath.Dir(file) != dir {
		return nil, &Error{ReasonSecretInvalid, fmt.Sprintf("%s: credentialFile must be a file in the agent's directory %s", where, dir)}
	}
	return readCredentialFile(file)
}

func ParseList(s string) []string {
	var out []string
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func matchSpec(cfg *saltv1alpha1.SaltKeyConfig, conn *Connection, what string) error {
	if cfg.Spec.RaasURL != "" && cfg.Spec.RaasURL != conn.URL {
		return &Error{ReasonConnectionMismatch, fmt.Sprintf(
			"spec.raasURL %q differs from %s", cfg.Spec.RaasURL, what)}
	}
	if cfg.Spec.MasterID != "" && cfg.Spec.MasterID != conn.MasterID {
		return &Error{ReasonConnectionMismatch, fmt.Sprintf(
			"spec.masterID %q differs from %s", cfg.Spec.MasterID, what)}
	}
	if cfg.Spec.SkipTLSVerify && !conn.SkipTLSVerify {
		return &Error{ReasonConnectionMismatch,
			"spec.skipTLSVerify cannot disable TLS verification for " + what}
	}
	return nil
}

func resolveNamespaceSecret(ctx context.Context, r client.Reader, cfg *saltv1alpha1.SaltKeyConfig) (*Connection, error) {
	if cfg.Spec.RaasURL == "" || cfg.Spec.MasterID == "" {
		return nil, &Error{ReasonIncompleteSpec,
			"spec.raasURL and spec.masterID are required when spec.credentialsSecret is set"}
	}
	data, err := readSecret(ctx, r, cfg.Namespace, cfg.Spec.CredentialsSecret)
	if err != nil {
		return nil, err
	}
	if len(data[KeyUsername]) == 0 || len(data[KeyPassword]) == 0 {
		return nil, &Error{ReasonSecretInvalid, fmt.Sprintf(
			"Secret %q must contain non-empty keys \"username\" and \"password\"", cfg.Spec.CredentialsSecret)}
	}
	conn := &Connection{
		URL:           cfg.Spec.RaasURL,
		MasterID:      cfg.Spec.MasterID,
		Username:      string(data[KeyUsername]),
		Password:      string(data[KeyPassword]),
		SkipTLSVerify: cfg.Spec.SkipTLSVerify,
		CABundle:      string(data[KeyCABundle]),
		MasterPubKey:  string(data[KeyMasterPubKey]),
		IntentHash:    string(data[KeyIntentHash]),
		keyProof:      string(data[KeyKeyProof]),
		Source:        SourceNamespaceSecret,
	}
	if err := checkConnection(conn, fmt.Sprintf("Secret %s/%s", cfg.Namespace, cfg.Spec.CredentialsSecret)); err != nil {
		return nil, err
	}
	return conn, nil
}

func resolveDefault(
	ctx context.Context,
	r client.Reader,
	cfg *saltv1alpha1.SaltKeyConfig,
	def Default,
) (*Connection, error) {
	if !def.Configured() {
		return nil, &Error{ReasonDefaultNotSet, fmt.Sprintf(
			"spec.credentialsSecret is empty and the operator has no default connection (--%s)",
			DefaultConnectionFlag)}
	}
	conn, err := def.Load(ctx, r)
	if err != nil {
		return nil, err
	}

	if cfg.Spec.RaasURL != "" && cfg.Spec.RaasURL != conn.URL {
		return nil, &Error{ReasonConnectionMismatch, fmt.Sprintf(
			"spec.raasURL %q differs from the operator's default connection, set spec.credentialsSecret to use another endpoint",
			cfg.Spec.RaasURL)}
	}
	if cfg.Spec.MasterID != "" && cfg.Spec.MasterID != conn.MasterID {
		return nil, &Error{ReasonConnectionMismatch, fmt.Sprintf(
			"spec.masterID %q differs from the operator's default connection", cfg.Spec.MasterID)}
	}
	if cfg.Spec.SkipTLSVerify && !conn.SkipTLSVerify {
		return nil, &Error{ReasonConnectionMismatch,
			"spec.skipTLSVerify cannot disable TLS verification for the operator's default connection"}
	}
	return conn, nil
}

func (d Default) Load(ctx context.Context, r client.Reader) (*Connection, error) {
	data, err := readSecret(ctx, r, d.Namespace, d.SecretName)
	if err != nil {
		return nil, err
	}
	required := `"url", "masterID", "username" and "password"`
	keys := []string{KeyURL, KeyMasterID, KeyUsername, KeyPassword}
	if d.CredentialFile != "" {
		required = `"url" and "masterID"`
		keys = keys[:2]
	}
	for _, k := range keys {
		if len(data[k]) == 0 {
			return nil, &Error{ReasonSecretInvalid, fmt.Sprintf(
				"default connection Secret %s/%s must contain non-empty keys %s", d.Namespace, d.SecretName, required)}
		}
	}
	conn := &Connection{
		URL:           string(data[KeyURL]),
		MasterID:      string(data[KeyMasterID]),
		Username:      string(data[KeyUsername]),
		Password:      string(data[KeyPassword]),
		SkipTLSVerify: strings.EqualFold(string(data[KeySkipTLSVerify]), "true"),
		CABundle:      string(data[KeyCABundle]),
		MasterPubKey:  string(data[KeyMasterPubKey]),
		IntentHash:    string(data[KeyIntentHash]),
		keyProof:      string(data[KeyKeyProof]),
		Source:        SourceDefaultConnection,
	}
	if err := checkConnection(conn, fmt.Sprintf("default connection Secret %s/%s", d.Namespace, d.SecretName)); err != nil {
		return nil, err
	}
	if d.CredentialFile != "" {
		if len(data[KeyUsername]) > 0 || len(data[KeyPassword]) > 0 {
			return nil, &Error{ReasonSecretInvalid, fmt.Sprintf(
				"default connection Secret %s/%s must not contain \"username\" or \"password\" when the credential comes from %s",
				d.Namespace, d.SecretName, d.CredentialFile)}
		}
		cred, err := readCredentialFile(d.CredentialFile)
		if err != nil {
			return nil, err
		}
		conn.Username, conn.Password = cred.Username, cred.Password
	}
	return conn, nil
}

const (
	DefaultIntentHash = "v2"
	SettingOn         = "on"
	SettingOff        = "off"
	IntentHashOff     = SettingOff
)

func checkConnection(conn *Connection, source string) error {
	if err := checkCABundle(conn, source); err != nil {
		return err
	}
	switch conn.IntentHash {
	case "", DefaultIntentHash:
		conn.IntentHash = DefaultIntentHash
	case IntentHashOff:
		conn.IntentHash = ""
	default:
		return &Error{ReasonSecretInvalid, fmt.Sprintf(
			"intentHash in %s is %q, want %s or %s", source, conn.IntentHash, DefaultIntentHash, IntentHashOff)}
	}
	switch conn.keyProof {
	case "", SettingOn:
		conn.KeyProof = true
	case SettingOff:
		conn.KeyProof = false
	default:
		return &Error{ReasonSecretInvalid, fmt.Sprintf(
			"keyProof in %s is %q, want %s or %s", source, conn.keyProof, SettingOn, SettingOff)}
	}
	return checkMasterPubKey(conn, source)
}

func checkMasterPubKey(conn *Connection, source string) error {
	if conn.MasterPubKey == "" {
		return nil
	}
	block, rest := pem.Decode([]byte(conn.MasterPubKey))
	if block == nil || block.Type != "PUBLIC KEY" || strings.TrimSpace(string(rest)) != "" {
		return &Error{ReasonSecretInvalid, fmt.Sprintf(
			"masterPublicKey in %s must be one PEM public key block", source)}
	}
	if _, err := x509.ParsePKIXPublicKey(block.Bytes); err != nil {
		return &Error{ReasonSecretInvalid, fmt.Sprintf(
			"masterPublicKey in %s is not a valid public key: %v", source, err)}
	}
	return nil
}

func checkCABundle(conn *Connection, source string) error {
	if conn.CABundle == "" {
		return nil
	}
	if conn.SkipTLSVerify {
		return &Error{ReasonSecretInvalid, fmt.Sprintf(
			"%s has a caBundle and TLS verification is skipped, set only one of them", source)}
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(conn.CABundle)) {
		return &Error{ReasonSecretInvalid, fmt.Sprintf(
			"caBundle in %s holds no PEM certificate", source)}
	}
	return nil
}

type credential struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func readCredentialFile(path string) (*credential, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &Error{ReasonCredentialMissing, fmt.Sprintf("credential file %s does not exist yet", path)}
	}
	if err != nil {
		return nil, &Error{ReasonCredentialInvalid, fmt.Sprintf("could not read credential file %s: %v", path, err)}
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, &Error{ReasonCredentialMissing, fmt.Sprintf("credential file %s is empty, not written yet", path)}
	}
	cred := &credential{}
	if json.Unmarshal(b, cred) != nil || cred.Username == "" || cred.Password == "" {
		return nil, &Error{ReasonCredentialInvalid, fmt.Sprintf(
			"credential file %s must be a JSON object with non-empty \"username\" and \"password\"", path)}
	}
	return cred, nil
}

func readSecret(ctx context.Context, r client.Reader, namespace, name string) (map[string][]byte, error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &Error{ReasonSecretNotFound, fmt.Sprintf("Secret %q not found in namespace %q", name, namespace)}
		}
		return nil, &Error{ReasonGetSecretFailed, fmt.Sprintf("Could not read Secret %s/%s: %v", namespace, name, err)}
	}
	return secret.Data, nil
}
