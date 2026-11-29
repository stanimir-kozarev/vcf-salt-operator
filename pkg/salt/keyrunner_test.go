package salt_test

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

func TestGenerateKeyPair_SaltFormatAndMatchingHalves(t *testing.T) {
	pair, err := salt.GenerateKeyPair(salt.DefaultMinionKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	privBlock, rest := pem.Decode([]byte(pair.Priv))
	if privBlock == nil || privBlock.Type != "RSA PRIVATE KEY" || len(strings.TrimSpace(string(rest))) != 0 {
		t.Fatalf("private key is not one PKCS#1 PEM block: %q", pair.Priv)
	}
	priv, err := x509.ParsePKCS1PrivateKey(privBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if priv.N.BitLen() != salt.DefaultMinionKeyBits {
		t.Errorf("expected %d bits, got %d", salt.DefaultMinionKeyBits, priv.N.BitLen())
	}
	pubBlock, _ := pem.Decode([]byte(pair.Pub))
	if pubBlock == nil || pubBlock.Type != "PUBLIC KEY" {
		t.Fatalf("public key is not an SPKI PEM block: %q", pair.Pub)
	}
	pub, err := x509.ParsePKIXPublicKey(pubBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !priv.PublicKey.Equal(pub.(*rsa.PublicKey)) {
		t.Error("public key does not belong to the private key")
	}
	for line := range strings.SplitSeq(strings.TrimSpace(pair.Pub), "\n") {
		if len(line) > 64 {
			t.Errorf("public key line longer than 64 characters, the master compares line by line: %q", line)
		}
	}
	other, err := salt.GenerateKeyPair(salt.DefaultMinionKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	if other.Pub == pair.Pub {
		t.Error("two calls returned the same key")
	}
}

func TestGenerateKeyPair_Sizes(t *testing.T) {
	for _, bits := range salt.MinionKeySizes {
		pair, err := salt.GenerateKeyPair(bits)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode([]byte(pair.Priv))
		priv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if priv.N.BitLen() != bits {
			t.Errorf("asked for %d bits, got %d", bits, priv.N.BitLen())
		}
	}
	for _, bits := range []int{0, 1024, 2047, 8192} {
		if _, err := salt.GenerateKeyPair(bits); err == nil {
			t.Errorf("a %d bit key was generated", bits)
		}
	}
}

func keyRunnerJob(fun string) map[string]any {
	return map[string]any{
		"uuid": "job-" + fun, "name": salt.KeyRunnerJobName(fun, "test-cluster"), "cmd": "runner", "fun": fun,
		"masters":  []any{"test-cluster"},
		"arg":      map[string]any{"arg": []any{}, "kwarg": salt.KeyRunnerInputs()},
		"tgt_uuid": nil,
	}
}

type keyRunnerRaaS struct {
	jobs   map[string][]map[string]any
	routed []map[string]any
	route  map[string]any
	url    string
}

func (r *keyRunnerRaaS) serve(t *testing.T) func() {
	t.Helper()
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		switch method {
		case "get_jobs":
			return map[string]any{"ret": map[string]any{"results": r.jobs[kwarg["name"].(string)]}}
		case "route_cmd":
			r.routed = append(r.routed, kwarg)
			if r.route != nil {
				return r.route
			}
			return map[string]any{"ret": "jid-1"}
		}
		return map[string]any{"error": map[string]any{"message": "unexpected " + method}}
	})
	r.url = server.URL
	return server.Close
}

func (r *keyRunnerRaaS) client(t *testing.T, log logr.Logger) *salt.RaaSClient {
	return loggedIn(t, r.url, log)
}

func allKeyRunnerJobs() map[string][]map[string]any {
	jobs := map[string][]map[string]any{}
	for _, fun := range salt.KeyRunnerFuns {
		jobs[salt.KeyRunnerJobName(fun, "test-cluster")] = []map[string]any{keyRunnerJob(fun)}
	}
	return jobs
}

func TestKeyRunner_RunsTheSavedJobWithIDAndPublicKeyOnly(t *testing.T) {
	r := &keyRunnerRaaS{jobs: allKeyRunnerJobs()}
	defer r.serve(t)()
	c := r.client(t, logr.Discard())

	for _, call := range []struct {
		fun string
		run func(context.Context, string, string) (string, error)
	}{
		{salt.KeyRunnerPreaccept, c.PreacceptKey},
		{salt.KeyRunnerDelete, c.DeleteKeyWithPub},
	} {
		r.routed = nil
		jid, err := call.run(context.Background(), "vm-a", testPub)
		if err != nil || jid != "jid-1" {
			t.Fatalf("%s: expected jid-1, got %q, %v", call.fun, jid, err)
		}
		got, _ := json.Marshal(r.routed[0])
		want := `{"arg":{"arg":[],"kwarg":{"id_":"vm-a","pub":` + mustJSON(testPub) + `}},` +
			`"cmd":"runner","job_uuid":"job-` + call.fun + `","masters":["test-cluster"]}`
		if string(got) != want {
			t.Errorf("%s route_cmd\n got: %s\nwant: %s", call.fun, got, want)
		}
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestKeyRunner_MissingChangedOrDuplicateJobIsRefusedWithoutRunning(t *testing.T) {
	changed := func(edit func(map[string]any)) []map[string]any {
		j := keyRunnerJob(salt.KeyRunnerPreaccept)
		edit(j)
		return []map[string]any{j}
	}
	inputs := func(edit func(map[string]any)) func(map[string]any) {
		return func(j map[string]any) {
			in := salt.KeyRunnerInputs()
			edit(in)
			j["arg"] = map[string]any{"arg": []any{}, "kwarg": in}
		}
	}
	for name, tc := range map[string]struct {
		jobs []map[string]any
		want string
	}{
		"missing":       {nil, "create it with raas-setup"},
		"duplicate":     {append(changed(func(map[string]any) {}), keyRunnerJob(salt.KeyRunnerPreaccept)), "keep one"},
		"local command": {changed(func(j map[string]any) { j["cmd"] = "local" }), "not runner"},
		"other runner":  {changed(func(j map[string]any) { j["fun"] = "salt.execute" }), `not "vcf_keys.preaccept"`},
		"positional": {changed(func(j map[string]any) {
			j["arg"] = map[string]any{"arg": []any{"x"}, "kwarg": salt.KeyRunnerInputs()}
		}), "positional"},
		"fixed target": {changed(func(j map[string]any) { j["tgt_uuid"] = "tg-1" }), "fixed target"},
		"other master": {changed(func(j map[string]any) { j["masters"] = []any{"other-cluster"} }), "not [test-cluster]"},
		"every master": {changed(func(j map[string]any) { j["masters"] = []any{"*"} }), "not [test-cluster]"},
		"extra input":  {changed(inputs(func(in map[string]any) { in["force"] = in["pub"] })), "exactly the inputs"},
		"renamed input": {changed(inputs(func(in map[string]any) {
			in["key"] = in["pub"]
			delete(in, "pub")
		})), "no input pub"},
		"optional input": {changed(inputs(func(in map[string]any) {
			in["pub"] = map[string]any{"input_type": "string", "required": false}
		})), "not a required string"},
		"default key": {changed(inputs(func(in map[string]any) {
			in["pub"] = map[string]any{"input_type": "string", "required": true, "default": "attacker key"}
		})), "default value"},
	} {
		jobName := salt.KeyRunnerJobName(salt.KeyRunnerPreaccept, "test-cluster")
		r := &keyRunnerRaaS{jobs: map[string][]map[string]any{jobName: tc.jobs}}
		closeFn := r.serve(t)
		_, err := r.client(t, logr.Discard()).PreacceptKey(context.Background(), "vm-a", testPub)
		closeFn()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected an error containing %q, got %v", name, tc.want, err)
		}
		if len(r.routed) != 0 {
			t.Errorf("%s: the job ran although it was refused", name)
		}
	}
}

func TestKeyRunner_RunRefusedByRaaSNamesTheJobAndTheFix(t *testing.T) {
	r := &keyRunnerRaaS{
		jobs: allKeyRunnerJobs(),
		route: map[string]any{"ret": nil, "error": map[string]any{
			"message": "The current user does not have the required permissions",
		}},
	}
	defer r.serve(t)()
	_, err := r.client(t, logr.Discard()).PreacceptKey(context.Background(), "vm-a", testPub)
	if err == nil || !strings.Contains(err.Error(), salt.KeyRunnerJobName(salt.KeyRunnerPreaccept, "test-cluster")) ||
		!strings.Contains(err.Error(), "raas-setup") || !strings.Contains(err.Error(), "required permissions") {
		t.Fatalf("expected the job name, raas-setup and the RaaS message, got %v", err)
	}
}

func TestKeyRunner_PrivateKeyNeverSentOrLogged(t *testing.T) {
	var logged strings.Builder
	log := funcr.New(func(_, args string) { logged.WriteString(args + "\n") }, funcr.Options{Verbosity: 9})
	r := &keyRunnerRaaS{jobs: allKeyRunnerJobs()}
	defer r.serve(t)()
	if _, err := r.client(t, log).PreacceptKey(context.Background(), "vm-a", testPub); err != nil {
		t.Fatal(err)
	}
	sent, _ := json.Marshal(r.routed)
	for _, where := range []string{string(sent), logged.String()} {
		if strings.Contains(where, "PRIVATE KEY") || strings.Contains(where, strings.Split(testPriv, "\n")[1]) {
			t.Fatalf("private key material left the operator: %s", where)
		}
	}
	if !strings.Contains(logged.String(), "dispatched key runner job") {
		t.Fatalf("expected the debug line for the runner job, got: %s", logged.String())
	}
}

func TestSaveKeyRunnerJob_SendsTheShapeRunnerMismatchAccepts(t *testing.T) {
	var sent map[string]any
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		sent = kwarg
		return map[string]any{"ret": "job-1"}
	})
	defer server.Close()
	c := loggedIn(t, server.URL, logr.Discard())
	id, err := c.SaveKeyRunnerJob(context.Background(), "", salt.KeyRunnerDelete, "salt")
	if err != nil || id != "job-1" {
		t.Fatalf("got %q, %v", id, err)
	}
	raw, _ := json.Marshal(sent)
	var job salt.Job
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	if job.Name != "vcf-salt-operator-vcf-keys-delete-salt" {
		t.Errorf("name %q", job.Name)
	}
	if m := job.RunnerMismatch(salt.KeyRunnerDelete, "salt"); m != "" {
		t.Errorf("the saved job would be refused: %s (%s)", m, raw)
	}
	if _, set := sent["job_uuid"]; set {
		t.Error("a new job must not name a job_uuid")
	}
}

func TestProbeKeyRunner_ReturnsTheRunnerTextWhateverTheSuccess(t *testing.T) {
	for name, ret := range map[string]any{
		"refusal":    map[string]any{"id": "*", "changed": false, "refused": "invalid minion id"},
		"not loaded": "'vcf_keys.preaccept' is not available.",
	} {
		var routed []map[string]any
		server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
			if method == "route_cmd" {
				routed = append(routed, kwarg)
				return map[string]any{"ret": "jid-1"}
			}
			return map[string]any{"ret": map[string]any{"test-master": map[string]any{"return": ret, "success": false}}}
		})
		text, err := loggedIn(t, server.URL, logr.Discard()).ProbeKeyRunner(context.Background(), salt.KeyRunnerPreaccept)
		server.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want, _ := ret.(string)
		if want == "" {
			want = "invalid minion id"
		}
		if !strings.Contains(text, want) {
			t.Errorf("%s: text %q", name, text)
		}
		if routed[0]["cmd"] != "runner" || routed[0]["arg"].(map[string]any)["kwarg"].(map[string]any)["id_"] != "*" {
			t.Errorf("%s: probe must run the runner with the glob ID it always refuses: %v", name, routed[0])
		}
	}
}

func TestFileContentsAndSaveFile(t *testing.T) {
	var calls []string
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		calls = append(calls, method+" "+kwarg["saltenv"].(string)+":"+kwarg["path"].(string))
		if method == "get_file" {
			if kwarg["path"] == "/missing.py" {
				return map[string]any{"ret": nil, "error": map[string]any{"message": "No file by the path"}}
			}
			return map[string]any{"ret": map[string]any{"contents": "print(1)\n"}}
		}
		if kwarg["content_type"] != "text/x-python" {
			return map[string]any{"error": map[string]any{"message": "binary content type would be base64 decoded"}}
		}
		return map[string]any{"ret": nil}
	})
	defer server.Close()
	c := loggedIn(t, server.URL, logr.Discard())
	ctx := context.Background()
	if got, ok, err := c.FileContents(ctx, "base", "/x.py"); err != nil || !ok || got != "print(1)\n" {
		t.Fatalf("existing file: %q %t %v", got, ok, err)
	}
	if _, ok, err := c.FileContents(ctx, "base", "/missing.py"); err != nil || ok {
		t.Fatalf("missing file: %t %v", ok, err)
	}
	if err := c.SaveFile(ctx, "base", "/x.py", "a", true); err != nil {
		t.Fatal(err)
	}
	if err := c.SaveFile(ctx, "base", "/y.py", "a", false); err != nil {
		t.Fatal(err)
	}
	want := "get_file base:/x.py,get_file base:/missing.py,update_file base:/x.py,save_file base:/y.py"
	if strings.Join(calls, ",") != want {
		t.Fatalf("calls %v", calls)
	}
}

func TestProbeKeyRunner_NoAnswerMeansNotLoaded(t *testing.T) {
	prev := salt.KeyRunnerProbeTimeout
	salt.KeyRunnerProbeTimeout = 3 * time.Second
	defer func() { salt.KeyRunnerProbeTimeout = prev }()
	server := mockRPCServer(t, func(method string, _ map[string]any) any {
		if method == "route_cmd" {
			return map[string]any{"ret": "jid-1"}
		}
		return map[string]any{"ret": map[string]any{}}
	})
	defer server.Close()
	text, err := loggedIn(t, server.URL, logr.Discard()).ProbeKeyRunner(context.Background(), salt.KeyRunnerPreaccept)
	if err != nil || text != "" {
		t.Fatalf("a master that never answers must read as not loaded, got %q, %v", text, err)
	}
}
