package salt_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

func proofKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func signProof(t *testing.T, key *rsa.PrivateKey, alg, id, message string) json.RawMessage {
	t.Helper()
	var hash crypto.Hash
	var digest []byte
	switch alg {
	case "PKCS1v15-SHA224":
		d := sha256.Sum224([]byte(message))
		hash, digest = crypto.SHA224, d[:]
	default:
		d := sha1.Sum([]byte(message))
		hash, digest = crypto.SHA1, d[:]
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, hash, digest)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"id": id, "alg": alg, "sig": base64.StdEncoding.EncodeToString(sig)})
	return raw
}

func TestKeyProofChallenge_FreshHex(t *testing.T) {
	a, err := salt.NewKeyProofChallenge()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := salt.NewKeyProofChallenge()
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a) || a == b {
		t.Fatalf("want two different 64-character hex challenges, got %q and %q", a, b)
	}
}

func TestVerifyKeyProof(t *testing.T) {
	const id, challenge = "team-a.web-01", "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	key, pub := proofKey(t)
	other, _ := proofKey(t)
	msg := "vcf-salt-operator:" + id + ":" + challenge
	if got := string(salt.KeyProofMessage(id, challenge)); got != msg {
		t.Fatalf("message %q, want %q", got, msg)
	}
	cases := []struct {
		label   string
		ret     json.RawMessage
		notHeld bool
		other   string
	}{
		{"SHA-224 by the operator's key", signProof(t, key, "PKCS1v15-SHA224", id, msg), false, ""},
		{"SHA-1 by the operator's key", signProof(t, key, "PKCS1v15-SHA1", id, msg), false, "Salt 3008"},
		{"another key", signProof(t, other, "PKCS1v15-SHA224", id, msg), true, ""},
		{"another challenge",
			signProof(t, key, "PKCS1v15-SHA224", id, "vcf-salt-operator:"+id+":"+strings.Repeat("0", 64)), true, ""},
		{"another minion ID in the message",
			signProof(t, key, "PKCS1v15-SHA224", id, "vcf-salt-operator:team-b.web-01:"+challenge), true, ""},
		{"another minion ID in the answer", signProof(t, key, "PKCS1v15-SHA224", "team-b.web-01", msg), true, ""},
		{"an unknown algorithm",
			json.RawMessage(`{"id":"team-a.web-01","alg":"PKCS1v15-MD5","sig":"AAAA"}`), false, "algorithm"},
		{"a module error string", json.RawMessage(`"'vcf_keys.prove' is not available."`), false, "no proof"},
		{"no answer", json.RawMessage(`null`), false, "no proof"},
		{"a signature that is not base64",
			json.RawMessage(`{"id":"team-a.web-01","alg":"PKCS1v15-SHA224","sig":"%%"}`), false, "no proof"},
	}
	for _, tc := range cases {
		err := salt.VerifyKeyProof(pub, id, challenge, tc.ret)
		switch {
		case !tc.notHeld && tc.other == "":
			if err != nil {
				t.Errorf("%s: want verified, got %v", tc.label, err)
			}
		case tc.notHeld:
			if !errors.Is(err, salt.ErrKeyNotHeld) {
				t.Errorf("%s: want ErrKeyNotHeld, got %v", tc.label, err)
			}
		default:
			if err == nil || errors.Is(err, salt.ErrKeyNotHeld) || !strings.Contains(err.Error(), tc.other) {
				t.Errorf("%s: want an error naming %q that is not ErrKeyNotHeld, got %v", tc.label, tc.other, err)
			}
		}
	}
	err := salt.VerifyKeyProof("not a key", id, challenge, cases[0].ret)
	if err == nil || errors.Is(err, salt.ErrKeyNotHeld) {
		t.Errorf("an unreadable public key: want a plain error, got %v", err)
	}
}

func TestOperatorJobMismatch_KeyProofTakesOnlyTheChallenge(t *testing.T) {
	job := func(kwarg map[string]any) *salt.Job {
		j := &salt.Job{Cmd: "local", Fun: salt.KeyProofFun}
		j.Arg.Arg = []any{}
		j.Arg.Kwarg = kwarg
		return j
	}
	input := func(edit func(map[string]any)) map[string]any {
		def := map[string]any{"display_name": "challenge", "input_type": "string", "required": true,
			"hidden": false, "default": nil, "help": nil}
		edit(def)
		return map[string]any{"challenge": def}
	}
	cases := []struct {
		label string
		job   *salt.Job
		want  string
	}{
		{"as saved", job(salt.OperatorJobKwarg(salt.KeyProofFun)), ""},
		{"no input", job(map[string]any{}), "does not take exactly the input challenge"},
		{"a fixed challenge", job(map[string]any{"challenge": "abc"}), "has no input challenge"},
		{"a default", job(input(func(d map[string]any) { d["default"] = "abc" })), "input challenge has a default value"},
		{"optional", job(input(func(d map[string]any) { d["required"] = false })),
			"input challenge is not a required string"},
		{"an extra input", job(func() map[string]any {
			k := salt.OperatorJobKwarg(salt.KeyProofFun)
			k["extra"] = "x"
			return k
		}()), "does not take exactly the input challenge"},
	}
	for _, tc := range cases {
		if got := tc.job.Mismatch(salt.KeyProofFun); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.label, got, tc.want)
		}
	}
	ping := job(salt.OperatorJobKwarg(salt.KeyProofFun))
	ping.Fun = "test.ping"
	if got := ping.Mismatch("test.ping"); got != "has arguments" {
		t.Errorf("test.ping with the challenge input: got %q, want %q", got, "has arguments")
	}
}

func TestOperatorJobFuns_IncludeTheKeyProof(t *testing.T) {
	for _, fun := range []string{salt.SyncModulesFun, salt.KeyProofFun} {
		found := false
		for _, f := range salt.OperatorJobFuns {
			found = found || f == fun
		}
		if !found {
			t.Errorf("%s is not an operator job, so raas-setup would not save and grant it", fun)
		}
	}
}

func TestDispatchKeyProof_SendsTheChallengeToTheSavedJob(t *testing.T) {
	var routed []map[string]any
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		switch method {
		case "get_jobs":
			fun := map[string]string{
				salt.OperatorJobName(salt.KeyProofFun):    salt.KeyProofFun,
				salt.OperatorJobName(salt.SyncModulesFun): salt.SyncModulesFun,
			}[kwarg["name"].(string)]
			return map[string]any{"ret": map[string]any{"results": []any{operatorJob(fun)}}}
		case "route_cmd":
			routed = append(routed, kwarg)
			return map[string]any{"ret": "jid-1"}
		}
		return map[string]any{"ret": nil}
	})
	defer server.Close()
	c := loggedIn(t, server.URL, logr.Discard())

	if _, err := c.DispatchSyncModules(context.Background(), "vm-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DispatchKeyProof(context.Background(), "vm-a", "abc123"); err != nil {
		t.Fatal(err)
	}
	if len(routed) != 2 {
		t.Fatalf("want 2 route_cmd calls, got %d", len(routed))
	}
	sync, _ := json.Marshal(routed[0])
	want := `{"job_uuid":"job-saltutil.sync_modules","tgt":{"test-cluster":{"tgt":"L@vm-a","tgt_type":"compound"}}}`
	if string(sync) != want {
		t.Errorf("sync route_cmd\n got: %s\nwant: %s", sync, want)
	}
	prove, _ := json.Marshal(routed[1])
	if want := `{"arg":{"arg":[],"kwarg":{"challenge":"abc123"}},"job_uuid":"job-vcf_keys.prove",` +
		`"tgt":{"test-cluster":{"tgt":"L@vm-a","tgt_type":"compound"}}}`; string(prove) != want {
		t.Errorf("prove route_cmd\n got: %s\nwant: %s", prove, want)
	}
}
