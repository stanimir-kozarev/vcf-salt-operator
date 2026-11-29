package salt_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

const (
	testXSRF = "2|testtoken|abcdef123456|1234567890"
	testJWT  = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.test.signature"
)

func mockRaaSServer(t *testing.T, pendingKeys []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(mockRaaSMux(pendingKeys))
}

func mockRaaSMux(pendingKeys []string) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/account/login", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "_xsrf", Value: testXSRF, Path: "/"})
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var creds map[string]string
		if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if creds["username"] != "admin" || creds["password"] != "password" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"jwt": testJWT})
	})

	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testJWT {
			http.Error(w, "unauthorized: missing/invalid bearer token", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Xsrftoken") != testXSRF {
			http.Error(w, "forbidden: missing xsrf", http.StatusForbidden)
			return
		}

		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		method, _ := req["method"].(string)
		w.Header().Set("Content-Type", "application/json")

		switch method {
		case "get_minion_key_state":
			kwarg, _ := req["kwarg"].(map[string]any)
			keyState, _ := kwarg["key_state"].(string)
			var results []any
			switch keyState {
			case "pending":
				for _, k := range pendingKeys {
					results = append(results, map[string]any{"minion": k, "key_state": []string{"pending"}})
				}
			case "accepted":
				results = []any{map[string]any{"minion": "accepted-minion-1", "key_state": []string{"accepted"}}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret": map[string]any{"count": len(results), "results": results},
			})
		default:
			http.Error(w, "unknown method: "+method, http.StatusBadRequest)
		}
	})

	return mux
}

func TestLogin_VerifiesTheServerWithTheCABundle(t *testing.T) {
	server := httptest.NewTLSServer(mockRaaSMux(nil))
	defer server.Close()
	bundle := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))

	trusted := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		false, bundle, logr.Discard())
	if err := trusted.Login(context.Background()); err != nil {
		t.Fatalf("login with the server's CA in the bundle: %v", err)
	}

	untrusted := salt.NewRaaSClient(server.URL, "admin", "password", "test-master", false, "", logr.Discard())
	err := untrusted.Login(context.Background())
	var unknownCA x509.UnknownAuthorityError
	if !errors.As(err, &unknownCA) {
		t.Fatalf("want an unknown authority error without the bundle, got %v", err)
	}
}

func TestLogin_Success(t *testing.T) {
	server := mockRaaSServer(t, nil)
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		true, "", logr.Discard())
	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("expected Login to succeed, got: %v", err)
	}
}

func TestLogin_DebugLogOmitsPassword(t *testing.T) {
	server := mockRaaSServer(t, nil)
	defer server.Close()

	var logged strings.Builder
	log := funcr.New(func(prefix, args string) { logged.WriteString(args + "\n") }, funcr.Options{Verbosity: 9})
	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master", true, "", log)
	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("expected Login to succeed, got: %v", err)
	}
	if !strings.Contains(logged.String(), "/account/login") {
		t.Fatalf("expected debug output for the login, got: %s", logged.String())
	}
	if strings.Contains(logged.String(), "password") {
		t.Fatalf("debug log carries the password: %s", logged.String())
	}
}

func TestLogin_BadCredentials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "_xsrf", Value: testXSRF, Path: "/"})
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "wrong", "creds", "test-master",
		true, "", logr.Discard())
	if err := client.Login(context.Background()); !errors.Is(err, salt.ErrLoginRejected) {
		t.Fatalf("expected ErrLoginRejected for HTTP 401, got %v", err)
	}
}

func TestLogin_ServerErrorIsNotRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "_xsrf", Value: testXSRF, Path: "/"})
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "busy", http.StatusInternalServerError)
	}))
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		true, "", logr.Discard())
	err := client.Login(context.Background())
	if err == nil || errors.Is(err, salt.ErrLoginRejected) {
		t.Fatalf("expected a non rejection error for HTTP 500, got %v", err)
	}
}

func TestListPendingKeys_ReturnsPendingKeys(t *testing.T) {
	expected := []string{"vm-web-01", "vm-db-02"}
	server := mockRaaSServer(t, expected)
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		true, "", logr.Discard())
	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("login failed: %v", err)
	}

	pending, err := client.ListPendingKeys(context.Background())
	if err != nil {
		t.Fatalf("ListPendingKeys failed: %v", err)
	}
	if len(pending) != len(expected) {
		t.Fatalf("expected %d pending keys, got %d: %v", len(expected), len(pending), pending)
	}
	for i, k := range expected {
		if pending[i] != k {
			t.Errorf("key[%d]: expected %q, got %q", i, k, pending[i])
		}
	}
}

func TestListPendingKeys_Empty(t *testing.T) {
	server := mockRaaSServer(t, []string{})
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		true, "", logr.Discard())
	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("login failed: %v", err)
	}

	pending, err := client.ListPendingKeys(context.Background())
	if err != nil {
		t.Fatalf("ListPendingKeys failed: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("expected 0 pending keys, got: %v", pending)
	}
}

func TestListAcceptedKeys_ReturnsAcceptedKeys(t *testing.T) {
	server := mockRaaSServer(t, []string{"pending-vm"})
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		true, "", logr.Discard())
	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("login failed: %v", err)
	}

	accepted, err := client.ListAcceptedKeys(context.Background())
	if err != nil {
		t.Fatalf("ListAcceptedKeys failed: %v", err)
	}
	if len(accepted) != 1 || accepted[0] != "accepted-minion-1" {
		t.Errorf("expected [accepted-minion-1], got: %v", accepted)
	}
}

func TestAcceptKey_Unauthorized(t *testing.T) {
	server := mockRaaSServer(t, []string{"vm-01"})
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "wrong-user", "wrong-pass", "test-master",
		true, "", logr.Discard())

	if _, err := client.AcceptKey(context.Background(), "vm-01"); err == nil {
		t.Fatal("expected AcceptKey to fail when re-login fails after 401, got nil")
	}
}

func TestLogin_NoCookieAfterLogin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		true, "", logr.Discard())
	err := client.Login(context.Background())
	if err == nil {
		t.Fatal("expected Login to fail when server sets no _xsrf cookie, got nil")
	}
	if !strings.Contains(err.Error(), "no _xsrf cookie") || !strings.Contains(err.Error(), "HTTP 200") {
		t.Errorf("error should name the missing cookie and the HTTP status, got: %v", err)
	}
}

func TestLogin_UnreachableReportsTransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	client := salt.NewRaaSClient(url, "admin", "password", "test-master",
		true, "", logr.Discard())
	err := client.Login(context.Background())
	if err == nil {
		t.Fatal("expected Login to fail against a closed server, got nil")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("error should carry the transport cause, got: %v", err)
	}
	if strings.Contains(err.Error(), "no _xsrf cookie") {
		t.Errorf("an unreachable server must not be reported as a missing cookie, got: %v", err)
	}
}

func TestRPC_BearerJWTAndXSRFSent(t *testing.T) {
	server := mockRaaSServer(t, []string{})
	defer server.Close()

	client := salt.NewRaaSClient(server.URL, "admin", "password", "test-master",
		true, "", logr.Discard())
	if err := client.Login(context.Background()); err != nil {
		t.Fatalf("login failed: %v", err)
	}
	if _, err := client.ListPendingKeys(context.Background()); err != nil {
		t.Errorf("expected /rpc to succeed with Bearer JWT and X-Xsrftoken, got: %v", err)
	}
}

const (
	testPub  = "-----BEGIN PUBLIC KEY-----\nMIIBIjAN\n-----END PUBLIC KEY-----"
	testPriv = "-----BEGIN RSA PRIVATE KEY-----\nMIIEsecret\n-----END RSA PRIVATE KEY-----"
)

func mockRPCServer(t *testing.T, handle func(method string, kwarg map[string]any) any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/account/login", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "_xsrf", Value: testXSRF, Path: "/"})
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"jwt": testJWT})
	})
	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		method, _ := req["method"].(string)
		kwarg, _ := req["kwarg"].(map[string]any)
		w.Header().Set("Content-Type", "application/json")
		if method == "get_master_presence" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ret": map[string]any{"results": []any{
				map[string]any{"master_id": "test-master", "cluster_id": "test-cluster", "last_seen": "now"},
			}}})
			return
		}
		_ = json.NewEncoder(w).Encode(handle(method, kwarg))
	})
	return httptest.NewServer(mux)
}

func wheelServer(t *testing.T, returns map[string]any, routed *[]map[string]any) *httptest.Server {
	t.Helper()
	return mockRPCServer(t, func(method string, kwarg map[string]any) any {
		switch method {
		case "route_cmd":
			*routed = append(*routed, kwarg)
			return map[string]any{"ret": "jid-" + kwarg["fun"].(string), "error": nil}
		case "get_jid":
			fun := strings.TrimPrefix(kwarg["jid"].(string), "jid-")
			return map[string]any{"ret": map[string]any{
				"test-master": map[string]any{"return": returns[fun], "success": true},
			}}
		}
		return map[string]any{"error": map[string]any{"message": "unexpected " + method}}
	})
}

func loggedIn(t *testing.T, url string, log logr.Logger) *salt.RaaSClient {
	t.Helper()
	c := salt.NewRaaSClient(url, "admin", "password", "test-master", true, "", log)
	if err := c.Login(context.Background()); err != nil {
		t.Fatalf("login failed: %v", err)
	}
	return c
}

func TestKeyStates_FiltersToExactMinion(t *testing.T) {
	var asked any
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		asked = kwarg["minion_id"]
		return map[string]any{"ret": map[string]any{"results": []any{
			map[string]any{"minion": "vm-a", "key_state": []string{"accepted", "denied"}},
			map[string]any{"minion": "vm-a2", "key_state": []string{"pending"}},
		}}}
	})
	defer server.Close()

	states, err := loggedIn(t, server.URL, logr.Discard()).KeyStates(context.Background(), "vm-a")
	if err != nil {
		t.Fatalf("KeyStates failed: %v", err)
	}
	if asked != "vm-a" {
		t.Errorf("expected the minion_id filter vm-a, got %v", asked)
	}
	if strings.Join(states, ",") != "accepted,denied" {
		t.Errorf("expected [accepted denied], got %v", states)
	}
}

func TestMinionIPs_ReadsTheExactMinionsIPv4Grain(t *testing.T) {
	var asked any
	var method string
	server := mockRPCServer(t, func(m string, kwarg map[string]any) any {
		method, asked = m, kwarg["minion_id"]
		return map[string]any{"ret": map[string]any{"results": []any{
			map[string]any{"minion": "vm-a", "grains": map[string]any{"ipv4": []string{"127.0.0.1", "10.0.0.5"}}},
			map[string]any{"minion": "vm-a2", "grains": map[string]any{"ipv4": []string{"10.0.0.9"}}},
		}}}
	})
	defer server.Close()

	ips, err := loggedIn(t, server.URL, logr.Discard()).MinionIPs(context.Background(), "vm-a")
	if err != nil {
		t.Fatalf("MinionIPs failed: %v", err)
	}
	if method != "get_minion_cache" || asked != "vm-a" {
		t.Errorf("expected get_minion_cache for vm-a, got %s for %v", method, asked)
	}
	if strings.Join(ips, ",") != "127.0.0.1,10.0.0.5" {
		t.Errorf("expected [127.0.0.1 10.0.0.5], got %v", ips)
	}
}

func TestMasterPublicKey_FetchedOnceThenCached(t *testing.T) {
	var routed []map[string]any
	server := wheelServer(t, map[string]any{"key.master_key_str": map[string]any{
		"local": map[string]any{"master.pub": testPub},
	}}, &routed)
	defer server.Close()

	c := loggedIn(t, server.URL, logr.Discard())
	for range 2 {
		pub, err := c.MasterPublicKey(context.Background())
		if err != nil || pub != testPub {
			t.Fatalf("expected the master key, got %q, %v", pub, err)
		}
	}
	if len(routed) != 1 {
		t.Errorf("expected one wheel job, got %d", len(routed))
	}
}

func TestMasterPublicKey_RejectsAmbiguousOrNonKeyReturns(t *testing.T) {
	for name, local := range map[string]map[string]any{
		"two keys":  {"a.pub": testPub, "b.pub": testPub},
		"not a key": {"master.pub": "no key here"},
	} {
		var routed []map[string]any
		server := wheelServer(t, map[string]any{"key.master_key_str": map[string]any{"local": local}}, &routed)
		if _, err := loggedIn(t, server.URL, logr.Discard()).MasterPublicKey(context.Background()); err == nil {
			t.Errorf("%s: expected an error", name)
		}
		server.Close()
	}
}

func TestKeyStateChanges_RunAsWheelJobsOnTheCluster(t *testing.T) {
	var routed []map[string]any
	server := wheelServer(t, map[string]any{"key.accept": map[string]any{}, "key.delete": map[string]any{}}, &routed)
	defer server.Close()

	c := loggedIn(t, server.URL, logr.Discard())
	if _, err := c.AcceptKey(context.Background(), "vm-a"); err != nil {
		t.Fatalf("AcceptKey failed: %v", err)
	}
	if _, err := c.DeleteKey(context.Background(), "vm-a"); err != nil {
		t.Fatalf("DeleteKey failed: %v", err)
	}
	want := []string{
		`{"arg":{"arg":["vm-a"],"kwarg":{"include_denied":true,"include_rejected":true}},` +
			`"cmd":"wheel","fun":"key.accept","masters":["test-cluster"]}`,
		`{"arg":{"arg":["vm-a"],"kwarg":{}},"cmd":"wheel","fun":"key.delete","masters":["test-cluster"]}`,
	}
	for i, w := range want {
		got, _ := json.Marshal(routed[i])
		if string(got) != w {
			t.Errorf("route_cmd %d\n got: %s\nwant: %s", i, got, w)
		}
	}
}

func TestKeyStateChanges_FailedWheelJobIsAnError(t *testing.T) {
	server := mockRPCServer(t, func(method string, _ map[string]any) any {
		if method == "route_cmd" {
			return map[string]any{"ret": "jid-1"}
		}
		return map[string]any{"ret": map[string]any{
			"test-master": map[string]any{"return": "Exception occurred in wheel key.delete", "success": false},
		}}
	})
	defer server.Close()

	c := loggedIn(t, server.URL, logr.Discard())
	if _, err := c.AcceptKey(context.Background(), "vm-a"); err == nil {
		t.Error("expected AcceptKey to fail on a failed wheel job")
	}
	if _, err := c.DeleteKey(context.Background(), "vm-a"); err == nil {
		t.Error("expected DeleteKey to fail on a failed wheel job")
	}
}

func TestKeyStateChanges_PermissionRefusalIsTyped(t *testing.T) {
	server := mockRPCServer(t, func(method string, _ map[string]any) any {
		if method == "route_cmd" {
			return map[string]any{"ret": nil, "error": map[string]any{
				"code":    3005,
				"message": "The current user does not have the required permissions to access the resource",
			}}
		}
		return map[string]any{"ret": map[string]any{}}
	})
	defer server.Close()

	c := loggedIn(t, server.URL, logr.Discard())
	_, err := c.DeleteKey(context.Background(), "vm-a")
	if !errors.Is(err, salt.ErrPermissionDenied) {
		t.Fatalf("want ErrPermissionDenied, got %v", err)
	}
}

func TestKeyStateChanges_OtherRefusalIsNotAPermissionRefusal(t *testing.T) {
	server := mockRPCServer(t, func(method string, _ map[string]any) any {
		if method == "route_cmd" {
			return map[string]any{"ret": nil, "error": map[string]any{"code": 4000, "message": "no such master"}}
		}
		return map[string]any{"ret": map[string]any{}}
	})
	defer server.Close()

	c := loggedIn(t, server.URL, logr.Discard())
	_, err := c.DeleteKey(context.Background(), "vm-a")
	if err == nil || errors.Is(err, salt.ErrPermissionDenied) {
		t.Fatalf("want a plain error, got %v", err)
	}
}

func TestMinionJob_TargetsTheCluster(t *testing.T) {
	var routed map[string]any
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		switch method {
		case "save_job":
			return map[string]any{"ret": "job-1"}
		case "route_cmd":
			routed = kwarg
			return map[string]any{"ret": "jid-1"}
		}
		return map[string]any{"ret": map[string]any{"vm-a": map[string]any{"return": true, "success": true}}}
	})
	defer server.Close()

	_, ok, err := loggedIn(t, server.URL, logr.Discard()).TestPing(context.Background(), "vm-a")
	if err != nil || !ok {
		t.Fatalf("expected a successful ping, got %v, %v", ok, err)
	}
	got, _ := json.Marshal(routed["tgt"])
	if want := `{"test-cluster":{"tgt":"L@vm-a","tgt_type":"compound"}}`; string(got) != want {
		t.Errorf("route_cmd tgt\n got: %s\nwant: %s", got, want)
	}
}

type minionJobRaaS struct {
	jobs     map[string][]map[string]any
	saveErr  bool
	routeErr bool
	calls    []string
}

func operatorJob(fun string) map[string]any {
	return map[string]any{
		"uuid": "job-" + fun, "name": salt.OperatorJobName(fun), "cmd": "local", "fun": fun,
		"arg": map[string]any{"arg": salt.OperatorJobArgs(fun), "kwarg": salt.OperatorJobKwarg(fun)}, "tgt_uuid": nil,
	}
}

func allOperatorJobs() map[string][]map[string]any {
	jobs := map[string][]map[string]any{}
	for _, fun := range salt.OperatorJobFuns {
		name := salt.OperatorJobName(fun)
		decoy := operatorJob("cmd.run")
		decoy["name"] = name + "-old"
		jobs[name] = []map[string]any{decoy, operatorJob(fun)}
	}
	return jobs
}

func (r *minionJobRaaS) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return mockRPCServer(t, func(method string, kwarg map[string]any) any {
		switch method {
		case "get_jobs":
			name := kwarg["name"].(string)
			r.calls = append(r.calls, "get_jobs "+name)
			return map[string]any{"ret": map[string]any{"results": r.jobs[name]}}
		case "save_job":
			r.calls = append(r.calls, "save_job "+kwarg["fun"].(string))
			if r.saveErr {
				return map[string]any{"ret": nil, "error": map[string]any{"message": "Permission denied"}}
			}
			return map[string]any{"ret": "saved-" + kwarg["fun"].(string)}
		case "route_cmd":
			r.calls = append(r.calls, "route_cmd "+kwarg["job_uuid"].(string))
			if r.routeErr {
				return map[string]any{"ret": nil, "error": map[string]any{"message": "No job with uuid was found"}}
			}
			return map[string]any{"ret": "jid-" + kwarg["job_uuid"].(string)}
		}
		return map[string]any{"ret": map[string]any{"vm-a": map[string]any{"return": true, "success": true}}}
	})
}

func runMinionJobs(t *testing.T, c *salt.RaaSClient) []string {
	t.Helper()
	ctx := context.Background()
	pingJID, _, err := c.TestPing(ctx, "vm-a")
	if err != nil {
		t.Fatal(err)
	}
	pillarJID, _, err := c.RefreshPillar(ctx, "vm-a")
	if err != nil {
		t.Fatal(err)
	}
	highstateJID, err := c.DispatchHighstate(ctx, "vm-a", "")
	if err != nil {
		t.Fatal(err)
	}
	return []string{pingJID, pillarJID, highstateJID}
}

func TestMinionJobs_PreCreatedJobsFoundByNameRunWithoutSaving(t *testing.T) {
	raas := &minionJobRaaS{jobs: allOperatorJobs()}
	server := raas.serve(t)
	defer server.Close()

	jids := runMinionJobs(t, loggedIn(t, server.URL, logr.Discard()))
	want := []string{
		"get_jobs vcf-salt-operator-test-ping", "route_cmd job-test.ping",
		"get_jobs vcf-salt-operator-saltutil-refresh-pillar", "route_cmd job-saltutil.refresh_pillar",
		"get_jobs vcf-salt-operator-state-highstate", "route_cmd job-state.highstate",
	}
	if !slices.Equal(raas.calls, want) {
		t.Fatalf("calls\n got: %v\nwant: %v", raas.calls, want)
	}
	want = []string{"jid-job-test.ping", "jid-job-saltutil.refresh_pillar", "jid-job-state.highstate"}
	if !slices.Equal(jids, want) {
		t.Fatalf("JIDs\n got: %v\nwant: %v", jids, want)
	}
}

func TestMinionJobs_SavedPerDispatchWhenNoJobIsNamed(t *testing.T) {
	raas := &minionJobRaaS{}
	server := raas.serve(t)
	defer server.Close()

	jids := runMinionJobs(t, loggedIn(t, server.URL, logr.Discard()))
	want := []string{
		"get_jobs vcf-salt-operator-test-ping", "save_job test.ping", "route_cmd saved-test.ping",
		"get_jobs vcf-salt-operator-saltutil-refresh-pillar", "save_job saltutil.refresh_pillar",
		"route_cmd saved-saltutil.refresh_pillar",
		"get_jobs vcf-salt-operator-state-highstate", "save_job state.highstate", "route_cmd saved-state.highstate",
	}
	if !slices.Equal(raas.calls, want) {
		t.Fatalf("calls\n got: %v\nwant: %v", raas.calls, want)
	}
	if jids[0] != "jid-saved-test.ping" {
		t.Fatalf("want the ping JID returned, got %v", jids)
	}
}

func TestMinionJobs_WrongOrDuplicateJobIsRefusedWithoutRunning(t *testing.T) {
	name := salt.OperatorJobName("test.ping")
	changed := func(key string, value any) map[string][]map[string]any {
		job := operatorJob("test.ping")
		job[key] = value
		return map[string][]map[string]any{name: {job}}
	}
	cases := []struct {
		label string
		jobs  map[string][]map[string]any
		want  string
	}{
		{"runner command", changed("cmd", "runner"), `runs cmd "runner", not local`},
		{"other function", changed("fun", "cmd.run"), `runs "cmd.run", not "test.ping"`},
		{"arguments", changed("arg", map[string]any{"arg": []any{"rm -rf /"}, "kwarg": map[string]any{}}), "has arguments"},
		{"keyword arguments", changed("arg", map[string]any{"arg": []any{}, "kwarg": map[string]any{"x": 1}}),
			"has arguments"},
		{"fixed target", changed("tgt_uuid", "tg-1"), "has a fixed target"},
		{"two jobs with the name", map[string][]map[string]any{name: {operatorJob("test.ping"), operatorJob("test.ping")}},
			`2 RaaS jobs are named "vcf-salt-operator-test-ping", keep one`},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			raas := &minionJobRaaS{jobs: tc.jobs}
			server := raas.serve(t)
			defer server.Close()

			_, _, err := loggedIn(t, server.URL, logr.Discard()).TestPing(context.Background(), "vm-a")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error with %q, got %v", tc.want, err)
			}
			if want := []string{"get_jobs " + name}; !slices.Equal(raas.calls, want) {
				t.Fatalf("calls\n got: %v\nwant: %v", raas.calls, want)
			}
		})
	}
}

func TestMinionJobs_FailuresNameTheJobAndTheFix(t *testing.T) {
	cases := []struct {
		label string
		raas  *minionJobRaaS
		want  string
	}{
		{"no job and no right to save one", &minionJobRaaS{saveErr: true},
			`no RaaS job "vcf-salt-operator-test-ping" is readable by this account and saving one failed, ` +
				"create it with raas-setup: save_job(test.ping): API error: Permission denied"},
		{"a found job the account may not run", &minionJobRaaS{jobs: allOperatorJobs(), routeErr: true},
			`run RaaS job "vcf-salt-operator-test-ping", raas-setup grants the operator's role run access`},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			server := tc.raas.serve(t)
			defer server.Close()

			_, _, err := loggedIn(t, server.URL, logr.Discard()).TestPing(context.Background(), "vm-a")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error with %q, got %v", tc.want, err)
			}
		})
	}
}

func TestRaaSSetupCalls_SendTheArgumentsRaaSAccepts(t *testing.T) {
	var sent []map[string]any
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		sent = append(sent, kwarg)
		return map[string]any{"ret": "job-1"}
	})
	defer server.Close()
	c := loggedIn(t, server.URL, logr.Discard())
	ctx := context.Background()

	if _, err := c.SaveOperatorJob(ctx, "", "test.ping"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveOperatorJob(ctx, "job-1", "test.ping"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveOperatorJob(ctx, "", "state.highstate"); err != nil {
		t.Fatal(err)
	}
	access := map[string]map[string]bool{"op": {"run": true, "read": true}}
	if err := c.SaveJobAccess(ctx, "job-1", access); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(sent)
	want := `[{"arg":{"arg":[],"kwarg":{}},"cmd":"local","desc":"` + salt.OperatorJobDesc + `",` +
		`"fun":"test.ping","name":"vcf-salt-operator-test-ping"},` +
		`{"arg":{"arg":[],"kwarg":{}},"cmd":"local","desc":"` + salt.OperatorJobDesc + `",` +
		`"fun":"test.ping","job_uuid":"job-1","name":"vcf-salt-operator-test-ping"},` +
		`{"arg":{"arg":[{"default":null,"display_name":"test","help":null,"hidden":true,"input_type":"bool",` +
		`"required":false}],"kwarg":{"pillar":{"operator_intent_hash":{"default":null,` +
		`"display_name":"operator_intent_hash","help":null,"hidden":false,"input_type":"string","required":false}}}},` +
		`"cmd":"local","desc":"` + salt.OperatorJobDesc + `",` +
		`"fun":"state.highstate","name":"vcf-salt-operator-state-highstate"},` +
		`{"access_payload":{"op":{"read":true,"run":true}},"job_uuid":"job-1"}]`
	if string(got) != want {
		t.Fatalf("sent\n got: %s\nwant: %s", got, want)
	}
}

func TestKeyStateChanges_ReturnTheirJIDs(t *testing.T) {
	var routed []map[string]any
	server := wheelServer(t, map[string]any{"key.accept": map[string]any{}, "key.delete": map[string]any{}}, &routed)
	defer server.Close()

	c := loggedIn(t, server.URL, logr.Discard())
	acceptJID, err := c.AcceptKey(context.Background(), "vm-a")
	if err != nil || acceptJID != "jid-key.accept" {
		t.Fatalf("AcceptKey JID %q, %v", acceptJID, err)
	}
	deleteJID, err := c.DeleteKey(context.Background(), "vm-a")
	if err != nil || deleteJID != "jid-key.delete" {
		t.Fatalf("DeleteKey JID %q, %v", deleteJID, err)
	}
}

func TestWheel_UnlistedMasterIsAnError(t *testing.T) {
	server := mockRPCServer(t, func(string, map[string]any) any {
		t.Error("no command may be routed when the master is not listed")
		return nil
	})
	defer server.Close()

	c := salt.NewRaaSClient(server.URL, "admin", "password", "other-master",
		true, "", logr.Discard())
	if err := c.Login(context.Background()); err != nil {
		t.Fatalf("login failed: %v", err)
	}
	if _, err := c.DeleteKey(context.Background(), "vm-a"); err == nil || !strings.Contains(err.Error(), "other-master") {
		t.Fatalf("expected an error naming the unlisted master, got %v", err)
	}
}

func TestOperatorJobMismatch_RequiresTheHiddenInputs(t *testing.T) {
	job := func(fun string, args ...any) *salt.Job {
		j := &salt.Job{Cmd: "local", Fun: fun}
		j.Arg.Arg = args
		j.Arg.Kwarg = salt.OperatorJobKwarg(fun)
		return j
	}
	visible := map[string]any{"hidden": false, "default": nil}
	cases := []struct {
		label string
		job   *salt.Job
		fun   string
		want  string
	}{
		{"highstate as saved", job("state.highstate", salt.OperatorJobArgs("state.highstate")...), "state.highstate", ""},
		{"refresh as saved", job("saltutil.refresh_pillar", salt.OperatorJobArgs("saltutil.refresh_pillar")...),
			"saltutil.refresh_pillar", ""},
		{"ping as saved", job("test.ping"), "test.ping", ""},
		{"highstate without inputs", job("state.highstate"), "state.highstate", "passes a caller's arguments through"},
		{"refresh without inputs", job("saltutil.refresh_pillar"), "saltutil.refresh_pillar",
			"passes a caller's arguments through"},
		{"highstate with a visible input", job("state.highstate", visible), "state.highstate", "has arguments"},
		{"refresh with another default", job("saltutil.refresh_pillar", map[string]any{"hidden": true, "default": true}),
			"saltutil.refresh_pillar", "has arguments"},
		{"highstate with a literal argument", job("state.highstate", "pillar={}"), "state.highstate", "has arguments"},
	}
	for _, tc := range cases {
		if got := tc.job.Mismatch(tc.fun); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.label, got, tc.want)
		}
	}
}

func TestSchedules_RefusesATruncatedList(t *testing.T) {
	for _, tc := range []struct {
		count   int
		wantErr bool
	}{{1, false}, {2, true}} {
		server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
			if method != "get" || kwarg["limit"] == nil {
				return map[string]any{"error": map[string]any{"message": "unexpected " + method}}
			}
			return map[string]any{"ret": map[string]any{"count": tc.count, "results": []any{
				map[string]any{"uuid": "s1", "name": "nightly", "job_name": "vcf-salt-operator-test-ping"},
			}}}
		})
		got, err := loggedIn(t, server.URL, logr.Discard()).Schedules(context.Background())
		server.Close()
		if (err != nil) != tc.wantErr {
			t.Fatalf("count %d: err %v", tc.count, err)
		}
		if !tc.wantErr && (len(got) != 1 || got[0].JobName != "vcf-salt-operator-test-ping" || got[0].Name != "nightly") {
			t.Fatalf("count %d: got %+v", tc.count, got)
		}
	}
}
