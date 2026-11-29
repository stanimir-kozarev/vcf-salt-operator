package salt

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
)

const loginTimeout = 60 * time.Second

var ErrLoginRejected = errors.New("RaaS rejected the username or password")

var ErrPermissionDenied = errors.New("the RaaS account lacks the permission")

const raasPermissionDeniedCode = 3005

type JIDResult struct {
	MinionID string
	JID      string
	Fun      string
	Return   json.RawMessage
	Retcode  int
	Success  bool
}

func (r *JIDResult) BoolReturn() (bool, bool) {
	var b bool
	if err := json.Unmarshal(r.Return, &b); err != nil {
		return false, false
	}
	return b, true
}

func (r *JIDResult) HighstateOK() bool {
	return r.Success && r.Retcode == 0
}

func (r *JIDResult) FailedStateIDs() []string {
	var states map[string]struct {
		Result bool `json:"result"`
	}
	if err := json.Unmarshal(r.Return, &states); err != nil {
		return nil
	}
	var failed []string
	for id, s := range states {
		if !s.Result {
			failed = append(failed, id)
		}
	}
	sort.Strings(failed)
	return failed
}

type Client interface {
	Login(ctx context.Context) error
	ListPendingKeys(ctx context.Context) ([]string, error)
	ListAcceptedKeys(ctx context.Context) ([]string, error)
	AcceptKey(ctx context.Context, minionID string) (string, error)
	DeleteKey(ctx context.Context, minionID string) (string, error)
	TestPing(ctx context.Context, minionID string) (string, bool, error)
	DispatchPing(ctx context.Context, minionID string) (string, error)
	DispatchRefreshPillar(ctx context.Context, minionID string) (string, error)
	RefreshPillar(ctx context.Context, minionID string) (string, bool, error)
	DispatchHighstate(ctx context.Context, minionID, intentHash string) (string, error)
	PollJID(ctx context.Context, minionID, jid string) (*JIDResult, bool, error)
	MasterLastSeen(ctx context.Context) (string, error)
	KeyStates(ctx context.Context, minionID string) ([]string, error)
	MinionIPs(ctx context.Context, minionID string) ([]string, error)
	PreacceptKey(ctx context.Context, minionID, pub string) (string, error)
	DeleteKeyWithPub(ctx context.Context, minionID, pub string) (string, error)
	DispatchSyncModules(ctx context.Context, minionID string) (string, error)
	DispatchKeyProof(ctx context.Context, minionID, challenge string) (string, error)
}

type jobArg struct {
	Arg   []any          `json:"arg"`
	Kwarg map[string]any `json:"kwarg"`
}

var OperatorJobFuns = []string{"test.ping", "saltutil.refresh_pillar", "state.highstate", SyncModulesFun, KeyProofFun}

var jobNameReplacer = strings.NewReplacer(".", "-", "_", "-")

const OperatorJobPrefix = "vcf-salt-operator-"

func OperatorJobName(fun string) string {
	return OperatorJobPrefix + jobNameReplacer.Replace(fun)
}

type Schedule struct {
	UUID    string `json:"uuid"`
	Name    string `json:"name"`
	JobName string `json:"job_name"`
}

const scheduleLimit = 1000

func (c *RaaSClient) Schedules(ctx context.Context) ([]Schedule, error) {
	var ret struct {
		Count   int        `json:"count"`
		Results []Schedule `json:"results"`
	}
	if err := c.callRet(ctx, "schedule", "get", map[string]any{rpcLimit: scheduleLimit}, &ret); err != nil {
		return nil, err
	}
	if ret.Count > len(ret.Results) {
		return nil, fmt.Errorf("schedule.get: got %d of %d schedules", len(ret.Results), ret.Count)
	}
	return ret.Results, nil
}

const OperatorJobDesc = "Run by vcf-salt-operator for each VM. Do not delete: raas-setup recreates it."

type Job struct {
	UUID     string   `json:"uuid"`
	Name     string   `json:"name"`
	Desc     string   `json:"desc"`
	Cmd      string   `json:"cmd"`
	Fun      string   `json:"fun"`
	TgtUUID  *string  `json:"tgt_uuid"`
	Masters  []string `json:"masters"`
	Arg      jobArg   `json:"arg"`
	Metadata struct {
		Auth struct {
			Access map[string]map[string]bool `json:"access"`
		} `json:"auth"`
	} `json:"metadata"`
}

func hiddenInput(name string, value any) map[string]any {
	return map[string]any{
		"display_name": name,
		"input_type":   "bool",
		"required":     false,
		"hidden":       true,
		"default":      value,
		"help":         nil,
	}
}

func OperatorJobArgs(fun string) []any {
	switch fun {
	case "state.highstate":
		return []any{hiddenInput("test", nil)}
	case "saltutil.refresh_pillar":
		return []any{hiddenInput("wait", false)}
	}
	return []any{}
}

func sameHiddenInputs(got, want []any) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		g, ok := got[i].(map[string]any)
		if !ok || g["hidden"] != true || g["default"] != want[i].(map[string]any)["default"] {
			return false
		}
	}
	return true
}

func (j *Job) Mismatch(fun string) string {
	want := OperatorJobArgs(fun)
	switch {
	case j.Cmd != "local":
		return fmt.Sprintf("runs cmd %q, not local", j.Cmd)
	case j.Fun != fun:
		return fmt.Sprintf("runs %q, not %q", j.Fun, fun)
	case fun != KeyProofFun && fun != highstateFun && len(j.Arg.Kwarg) > 0:
		return "has arguments"
	case len(j.Arg.Arg) == 0 && len(want) > 0:
		return "passes a caller's arguments through"
	case !sameHiddenInputs(j.Arg.Arg, want):
		return "has arguments"
	case j.TgtUUID != nil:
		return "has a fixed target"
	}
	switch fun {
	case KeyProofFun:
		return inputsMismatch(j.Arg.Kwarg, []string{inputChallenge})
	case highstateFun:
		return intentHashInputMismatch(j.Arg.Kwarg)
	}
	return ""
}

func intentHashInputMismatch(kwarg map[string]any) string {
	exactly := "does not take exactly the pillar input " + IntentHashPillarKey
	pillar, ok := kwarg[kwargPillar].(map[string]any)
	if len(kwarg) != 1 || !ok || len(pillar) != 1 {
		return exactly
	}
	def, ok := pillar[IntentHashPillarKey].(map[string]any)
	if !ok {
		if _, literal := pillar[IntentHashPillarKey]; literal {
			return "has no pillar input " + IntentHashPillarKey
		}
		return exactly
	}
	if def["input_type"] != inputTypeString || def["required"] != false || def["hidden"] != false {
		return fmt.Sprintf("pillar input %s is not an optional string", IntentHashPillarKey)
	}
	if d, set := def["default"]; set && d != nil && d != "" {
		return fmt.Sprintf("pillar input %s has a default value", IntentHashPillarKey)
	}
	return ""
}

func OperatorJobKwarg(fun string) map[string]any {
	switch fun {
	case KeyProofFun:
		return map[string]any{inputChallenge: stringInput(inputChallenge)}
	case highstateFun:
		input := stringInput(IntentHashPillarKey)
		input["required"] = false
		return map[string]any{kwargPillar: map[string]any{IntentHashPillarKey: input}}
	}
	return map[string]any{}
}

const (
	KeyRunnerPreaccept = "vcf_keys.preaccept"
	KeyRunnerDelete    = "vcf_keys.delete"
)

const (
	cmdRunner           = "runner"
	inputMinionID       = "id_"
	inputPub            = "pub"
	inputChallenge      = "challenge"
	IntentHashPillarKey = "operator_intent_hash"
	kwargPillar         = "pillar"
	inputTypeString     = "string"
	highstateFun        = "state.highstate"
	rpcName             = "name"
	rpcLimit            = "limit"
	rpcCmd              = "cmd"
	rpcFun              = "fun"
	rpcMasters          = "masters"
	rpcArg              = "arg"
	rpcJobUUID          = "job_uuid"
)

var KeyRunnerFuns = []string{KeyRunnerPreaccept, KeyRunnerDelete}

var keyRunnerInputs = []string{inputMinionID, inputPub}

func KeyRunnerInputs() map[string]any {
	inputs := map[string]any{}
	for _, name := range keyRunnerInputs {
		inputs[name] = stringInput(name)
	}
	return inputs
}

func stringInput(name string) map[string]any {
	return map[string]any{
		"display_name": name,
		"input_type":   inputTypeString,
		"required":     true,
		"hidden":       false,
		"default":      nil,
		"help":         nil,
	}
}

func inputsMismatch(kwarg map[string]any, names []string) string {
	if len(kwarg) != len(names) {
		if len(names) == 1 {
			return "does not take exactly the input " + names[0]
		}
		return "does not take exactly the inputs " + strings.Join(names, " and ")
	}
	for _, name := range names {
		def, ok := kwarg[name].(map[string]any)
		if !ok {
			return fmt.Sprintf("has no input %s", name)
		}
		if def["input_type"] != inputTypeString || def["required"] != true {
			return fmt.Sprintf("input %s is not a required string", name)
		}
		if d, set := def["default"]; set && d != nil && d != "" {
			return fmt.Sprintf("input %s has a default value", name)
		}
	}
	return ""
}

func KeyRunnerJobName(fun, cluster string) string {
	return OperatorJobName(fun) + "-" + jobNameReplacer.Replace(cluster)
}

func (j *Job) RunnerMismatch(fun, cluster string) string {
	switch {
	case len(j.Masters) != 1 || j.Masters[0] != cluster:
		return fmt.Sprintf("runs on masters %v, not [%s]", j.Masters, cluster)
	case j.Cmd != cmdRunner:
		return fmt.Sprintf("runs cmd %q, not runner", j.Cmd)
	case j.Fun != fun:
		return fmt.Sprintf("runs %q, not %q", j.Fun, fun)
	case len(j.Arg.Arg) > 0:
		return "has positional arguments"
	case j.TgtUUID != nil:
		return "has a fixed target"
	}
	return inputsMismatch(j.Arg.Kwarg, keyRunnerInputs)
}

type KeyPair struct {
	Pub  string `json:"pub"`
	Priv string `json:"priv"`
}

type RaaSClient struct {
	baseURL    string
	username   string
	password   string
	masterID   string
	httpClient *http.Client
	log        logr.Logger
	mu         sync.RWMutex
	jwt        string
	masterPub  string
	clusterID  string
}

func NewRaaSClient(
	baseURL, username, password, masterID string, skipTLSVerify bool, caBundle string, log logr.Logger,
) *RaaSClient {
	tlsConfig := &tls.Config{InsecureSkipVerify: skipTLSVerify} //nolint:gosec
	if caBundle != "" {
		tlsConfig.RootCAs = x509.NewCertPool()
		tlsConfig.RootCAs.AppendCertsFromPEM([]byte(caBundle))
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig}
	jar, _ := cookiejar.New(nil)
	return &RaaSClient{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
		masterID: masterID,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			Jar:       jar,
		},
		log: log,
	}
}

func (c *RaaSClient) Login(ctx context.Context) error {
	c.log.V(1).Info("Fetching _xsrf cookie", "url", c.baseURL+"/account/login")

	status, err := c.fetchCookies(ctx, "/account/login")
	if err != nil {
		return fmt.Errorf("login failed: %w", err)
	}

	xsrf := c.xsrfToken()
	if xsrf == "" {
		return fmt.Errorf("login failed: no _xsrf cookie returned by %s/account/login "+
			"(HTTP %d, check that the URL is the RaaS API)", c.baseURL, status)
	}

	loginPayload := map[string]string{
		"username":    c.username,
		"password":    c.password,
		"config_name": "internal",
		"token_type":  "jwt",
	}
	encoded, err := json.Marshal(loginPayload)
	if err != nil {
		return fmt.Errorf("login: encode payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/account/login", bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("login: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Xsrftoken", xsrf)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")

	c.log.V(1).Info("POST /account/login", "username", c.username)

	loginClient := *c.httpClient
	loginClient.Timeout = loginTimeout
	resp, err := loginClient.Do(req)
	if err != nil {
		return fmt.Errorf("login: POST /account/login: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("login: read response: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("login failed: HTTP 401: %w", ErrLoginRejected)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("login failed: HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var loginResp map[string]any
	if err := json.Unmarshal(respBody, &loginResp); err != nil {
		return fmt.Errorf("login: parse response: %w", err)
	}
	jwt, ok := loginResp["jwt"].(string)
	if !ok || jwt == "" {
		return fmt.Errorf("login failed: no JWT in response: %s", string(respBody))
	}
	c.mu.Lock()
	c.jwt = jwt
	c.mu.Unlock()
	c.log.V(1).Info("Login successful")
	return nil
}

func (c *RaaSClient) ListPendingKeys(ctx context.Context) ([]string, error) {
	respBody, statusCode, err := c.rawPost(ctx, rpc("minions", "get_minion_key_state",
		map[string]any{rpcLimit: 0, "page": 0, "key_state": "pending"}))
	if err != nil {
		return nil, fmt.Errorf("list_pending: %w", err)
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("list_pending: HTTP %d: %s", statusCode, string(respBody))
	}
	c.log.V(1).Info("list_pending response", "body", string(respBody))
	return extractMinions(respBody)
}

func (c *RaaSClient) ListAcceptedKeys(ctx context.Context) ([]string, error) {
	respBody, statusCode, err := c.rawPost(ctx, rpc("minions", "get_minion_key_state",
		map[string]any{rpcLimit: 0, "page": 0, "key_state": "accepted"}))
	if err != nil {
		return nil, fmt.Errorf("list_accepted: %w", err)
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("list_accepted: HTTP %d: %s", statusCode, string(respBody))
	}
	c.log.V(1).Info("list_accepted response", "body", string(respBody))
	return extractMinions(respBody)
}

func (c *RaaSClient) AcceptKey(ctx context.Context, minionID string) (string, error) {
	kwarg := map[string]any{"include_rejected": true, "include_denied": true}
	_, jid, err := c.wheel(ctx, "key.accept", []any{minionID}, kwarg)
	if err != nil {
		return jid, fmt.Errorf("accept key for %q: %w", minionID, err)
	}
	return jid, nil
}

func rpc(resource, method string, kwarg map[string]any) map[string]any {
	return map[string]any{"resource": resource, "method": method, "kwarg": kwarg}
}

func (c *RaaSClient) Call(ctx context.Context, resource, method string, kwarg map[string]any) ([]byte, error) {
	body, status, err := c.rawPost(ctx, rpc(resource, method, kwarg))
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", status, body)
	}
	return body, nil
}

func (c *RaaSClient) TestPing(ctx context.Context, minionID string) (string, bool, error) {
	jid, err := c.dispatch(ctx, minionID, "test.ping")
	if err != nil {
		return "", false, err
	}
	ok, err := c.waitBoolResult(ctx, minionID, jid, "test.ping")
	return jid, ok, err
}

func (c *RaaSClient) DispatchPing(ctx context.Context, minionID string) (string, error) {
	return c.dispatch(ctx, minionID, "test.ping")
}

func (c *RaaSClient) DispatchRefreshPillar(ctx context.Context, minionID string) (string, error) {
	return c.dispatch(ctx, minionID, "saltutil.refresh_pillar")
}

func (c *RaaSClient) RefreshPillar(ctx context.Context, minionID string) (string, bool, error) {
	jid, err := c.dispatch(ctx, minionID, "saltutil.refresh_pillar")
	if err != nil {
		return "", false, err
	}
	ok, err := c.waitBoolResult(ctx, minionID, jid, "saltutil.refresh_pillar")
	return jid, ok, err
}

func (c *RaaSClient) DispatchHighstate(ctx context.Context, minionID, intentHash string) (string, error) {
	if intentHash == "" {
		return c.dispatch(ctx, minionID, highstateFun)
	}
	return c.dispatchWith(ctx, minionID, highstateFun,
		map[string]any{kwargPillar: map[string]any{IntentHashPillarKey: intentHash}})
}

func (c *RaaSClient) DispatchSyncModules(ctx context.Context, minionID string) (string, error) {
	return c.dispatch(ctx, minionID, SyncModulesFun)
}

func (c *RaaSClient) DispatchKeyProof(ctx context.Context, minionID, challenge string) (string, error) {
	return c.dispatchWith(ctx, minionID, KeyProofFun, map[string]any{inputChallenge: challenge})
}

func (c *RaaSClient) PollJID(ctx context.Context, minionID, jid string) (*JIDResult, bool, error) {
	body, status, err := c.rawPost(ctx, rpc("ret", "get_jid", map[string]any{"jid": jid}))
	if err != nil {
		return nil, false, fmt.Errorf("poll_jid(%s): %w", jid, err)
	}
	if status < 200 || status >= 300 {
		return nil, false, fmt.Errorf("poll_jid(%s): HTTP %d: %s", jid, status, body)
	}
	c.log.V(1).Info("poll_jid response", "jid", jid, "minionID", minionID, "body", string(body))

	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, false, fmt.Errorf("poll_jid(%s): parse response: %w", jid, err)
	}
	if errObj, ok := resp["error"]; ok && errObj != nil {
		if m, ok := errObj.(map[string]any); ok {
			if msg, ok := m["message"].(string); ok && msg != "" {
				return nil, false, fmt.Errorf("poll_jid(%s): API error: %s", jid, msg)
			}
		}
		return nil, false, fmt.Errorf("poll_jid(%s): API error: %v", jid, errObj)
	}
	ret, ok := resp["ret"].(map[string]any)
	if !ok || len(ret) == 0 {
		return nil, false, nil
	}
	minionData, ok := ret[minionID]
	if !ok {
		return nil, false, nil
	}
	minionMap, ok := minionData.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("poll_jid(%s): unexpected result shape for %s", jid, minionID)
	}
	returnBytes, _ := json.Marshal(minionMap["return"])
	retcode := 0
	if rc, ok := minionMap["retcode"].(float64); ok {
		retcode = int(rc)
	}
	success, _ := minionMap["success"].(bool)
	fun, _ := minionMap["fun"].(string)

	return &JIDResult{
		MinionID: minionID,
		JID:      jid,
		Fun:      fun,
		Return:   json.RawMessage(returnBytes),
		Retcode:  retcode,
		Success:  success,
	}, true, nil
}

func (c *RaaSClient) dispatch(ctx context.Context, minionID, fun string) (string, error) {
	return c.dispatchWith(ctx, minionID, fun, nil)
}

func (c *RaaSClient) dispatchWith(ctx context.Context, minionID, fun string, input map[string]any) (string, error) {
	name := OperatorJobName(fun)
	job, err := c.FindJob(ctx, name)
	if err != nil {
		return "", err
	}
	var jobUUID string
	if job != nil {
		if m := job.Mismatch(fun); m != "" {
			return "", fmt.Errorf("RaaS job %q %s, repair it with raas-setup", name, m)
		}
		jobUUID = job.UUID
	} else {
		saved, err := c.saveJob(ctx, "op-"+jobNameReplacer.Replace(fun), fun, OperatorJobKwarg(fun))
		if err != nil {
			return "", fmt.Errorf(
				"no RaaS job %q is readable by this account and saving one failed, create it with raas-setup: %w", name, err)
		}
		c.log.V(1).Info("saved job", "fun", fun, "jobUUID", saved)
		jobUUID = saved
	}
	jid, err := c.routeCmd(ctx, jobUUID, minionID, input)
	if err != nil {
		if job != nil {
			return "", fmt.Errorf("run RaaS job %q, raas-setup grants the operator's role run access: %w", name, err)
		}
		return "", err
	}
	c.log.V(1).Info("dispatched job", "fun", fun, "minionID", minionID, "jid", jid)
	return jid, nil
}

func (c *RaaSClient) callRet(ctx context.Context, resource, method string, kwarg map[string]any, out any) error {
	body, err := c.Call(ctx, resource, method, kwarg)
	if err != nil {
		return fmt.Errorf("%s.%s: %w", resource, method, err)
	}
	if err := checkBodyError(body); err != nil {
		return fmt.Errorf("%s.%s: %w", resource, method, err)
	}
	var resp struct {
		Ret json.RawMessage `json:"ret"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("%s.%s: parse response: %w", resource, method, err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Ret, out); err != nil {
		return fmt.Errorf("%s.%s: parse result: %w", resource, method, err)
	}
	return nil
}

func (c *RaaSClient) FindJob(ctx context.Context, name string) (*Job, error) {
	var ret struct {
		Results []Job `json:"results"`
	}
	if err := c.callRet(ctx, "job", "get_jobs", map[string]any{rpcName: name}, &ret); err != nil {
		return nil, err
	}
	var found []Job
	for _, j := range ret.Results {
		if j.Name == name {
			found = append(found, j)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	return nil, fmt.Errorf("%d RaaS jobs are named %q, keep one", len(found), name)
}

func (c *RaaSClient) SaveOperatorJob(ctx context.Context, jobUUID, fun string) (string, error) {
	kwarg := jobFields(OperatorJobName(fun), fun, OperatorJobKwarg(fun))
	kwarg["desc"] = OperatorJobDesc
	if jobUUID != "" {
		kwarg[rpcJobUUID] = jobUUID
	}
	var saved string
	if err := c.callRet(ctx, "job", "save_job", kwarg, &saved); err != nil {
		return "", err
	}
	return saved, nil
}

func (c *RaaSClient) SaveKeyRunnerJob(ctx context.Context, jobUUID, fun, cluster string) (string, error) {
	kwarg := map[string]any{
		rpcName:    KeyRunnerJobName(fun, cluster),
		"desc":     OperatorJobDesc,
		rpcCmd:     cmdRunner,
		rpcFun:     fun,
		rpcMasters: []string{cluster},
		rpcArg:     jobArg{Arg: []any{}, Kwarg: KeyRunnerInputs()},
	}
	if jobUUID != "" {
		kwarg[rpcJobUUID] = jobUUID
	}
	var saved string
	if err := c.callRet(ctx, "job", "save_job", kwarg, &saved); err != nil {
		return "", err
	}
	return saved, nil
}

func (c *RaaSClient) Cluster(ctx context.Context) (string, error) {
	return c.cluster(ctx)
}

var KeyRunnerProbeTimeout = time.Minute

func (c *RaaSClient) ProbeKeyRunner(ctx context.Context, fun string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, KeyRunnerProbeTimeout)
	defer cancel()
	ret, _, _, err := c.masterCmd(probeCtx, cmdRunner, fun, []any{}, map[string]any{inputMinionID: "*", inputPub: "probe"})
	if err != nil && ctx.Err() == nil && errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var text string
	if json.Unmarshal(ret, &text) != nil {
		text = string(ret)
	}
	return text, nil
}

func (c *RaaSClient) LoadedKeyRunnerDigest(ctx context.Context) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 2*KeyRunnerProbeTimeout)
	defer cancel()
	ext, err := c.masterString(runCtx, "config.get", "extension_modules")
	if err != nil {
		return "", err
	}
	if ext == "" {
		return "", errors.New("config.get: the master reports no extension_modules")
	}
	path := strings.TrimRight(ext, "/") + "/runners/vcf_keys.py"
	digest, err := c.masterString(runCtx, "salt.cmd", "file.get_hash", path, "sha256")
	if err != nil {
		return "", err
	}
	if len(digest) != 64 {
		return "", fmt.Errorf("salt.cmd file.get_hash %s: %q", path, digest)
	}
	return digest, nil
}

func (c *RaaSClient) masterString(ctx context.Context, fun string, args ...any) (string, error) {
	ret, ok, jid, err := c.masterCmd(ctx, cmdRunner, fun, args, map[string]any{})
	if err != nil {
		return "", err
	}
	var text string
	if !ok || json.Unmarshal(ret, &text) != nil {
		return "", fmt.Errorf("%s (jid=%s): %s", fun, jid, ret)
	}
	return text, nil
}

func (c *RaaSClient) FileContents(ctx context.Context, saltenv, path string) (string, bool, error) {
	body, err := c.Call(ctx, "fs", "get_file", map[string]any{"saltenv": saltenv, "path": path})
	if err != nil {
		return "", false, fmt.Errorf("fs.get_file(%s:%s): %w", saltenv, path, err)
	}
	var resp struct {
		Ret *struct {
			Contents string `json:"contents"`
		} `json:"ret"`
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", false, fmt.Errorf("fs.get_file(%s:%s): parse response: %w", saltenv, path, err)
	}
	if resp.Error != nil || resp.Ret == nil {
		return "", false, nil
	}
	return resp.Ret.Contents, true, nil
}

func (c *RaaSClient) SaveFile(ctx context.Context, saltenv, path, contents string, exists bool) error {
	method := "save_file"
	if exists {
		method = "update_file"
	}
	return c.callRet(ctx, "fs", method, map[string]any{
		"saltenv": saltenv, "path": path, "contents": contents, "content_type": "text/x-python",
	}, nil)
}

func (c *RaaSClient) RolePerms(ctx context.Context, role string) ([]string, error) {
	var ret map[string]struct {
		Perms []string `json:"perms"`
	}
	if err := c.callRet(ctx, "auth", "get_role", map[string]any{"role_name": role}, &ret); err != nil {
		return nil, err
	}
	r, ok := ret[role]
	if !ok {
		return nil, fmt.Errorf("auth.get_role: role %q not in the response", role)
	}
	return r.Perms, nil
}

func (c *RaaSClient) SaveJobAccess(ctx context.Context, jobUUID string, access map[string]map[string]bool) error {
	return c.callRet(ctx, "job", "save_job_access", map[string]any{rpcJobUUID: jobUUID, "access_payload": access}, nil)
}

func jobFields(name, fun string, kwarg map[string]any) map[string]any {
	return map[string]any{
		rpcName: name, rpcCmd: "local", rpcFun: fun,
		rpcArg: jobArg{Arg: OperatorJobArgs(fun), Kwarg: kwarg},
	}
}

func (c *RaaSClient) saveJob(ctx context.Context, name, fun string, kwarg map[string]any) (string, error) {
	body, status, err := c.rawPost(ctx, rpc("job", "save_job", jobFields(name, fun, kwarg)))
	if err != nil {
		return "", fmt.Errorf("save_job(%s): %w", fun, err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("save_job(%s): HTTP %d: %s", fun, status, body)
	}
	var resp struct {
		Ret   string         `json:"ret"`
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("save_job(%s): parse response: %w", fun, err)
	}
	if resp.Error != nil {
		if msg, ok := resp.Error["message"].(string); ok && msg != "" {
			return "", fmt.Errorf("save_job(%s): API error: %s", fun, msg)
		}
		return "", fmt.Errorf("save_job(%s): API error: %v", fun, resp.Error)
	}
	if resp.Ret == "" {
		return "", fmt.Errorf("save_job(%s): empty job UUID in response: %s", fun, body)
	}
	return resp.Ret, nil
}

func (c *RaaSClient) routeCmd(ctx context.Context, jobUUID, minionID string, input map[string]any) (string, error) {
	cluster, err := c.cluster(ctx)
	if err != nil {
		return "", fmt.Errorf("route_cmd(%s): %w", minionID, err)
	}
	fields := map[string]any{
		rpcJobUUID: jobUUID,
		"tgt": map[string]any{
			cluster: map[string]any{
				"tgt":      "L@" + minionID,
				"tgt_type": "compound",
			},
		},
	}
	if input != nil {
		fields[rpcArg] = jobArg{Arg: []any{}, Kwarg: input}
	}
	body, status, err := c.rawPost(ctx, rpc("cmd", "route_cmd", fields))
	if err != nil {
		return "", fmt.Errorf("route_cmd(%s): %w", minionID, err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("route_cmd(%s): HTTP %d: %s", minionID, status, body)
	}
	var resp struct {
		Ret   string         `json:"ret"`
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("route_cmd(%s): parse response: %w", minionID, err)
	}
	if resp.Error != nil {
		if msg, ok := resp.Error["message"].(string); ok && msg != "" {
			return "", fmt.Errorf("route_cmd(%s): API error: %s", minionID, msg)
		}
		return "", fmt.Errorf("route_cmd(%s): API error: %v", minionID, resp.Error)
	}
	if resp.Ret == "" {
		return "", fmt.Errorf("route_cmd(%s): empty JID in response: %s", minionID, body)
	}
	return resp.Ret, nil
}

func (c *RaaSClient) waitBoolResult(ctx context.Context, minionID, jid, fun string) (bool, error) {
	for {
		result, done, err := c.PollJID(ctx, minionID, jid)
		if err != nil {
			return false, err
		}
		if done {
			b, ok := result.BoolReturn()
			if !ok {
				return false, fmt.Errorf("%s: unexpected non-boolean return for %s (raw: %s)", fun, minionID, result.Return)
			}
			return b, nil
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("%s: timed out waiting for result (jid=%s): %w", fun, jid, ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}

type masterPresence struct {
	MasterID  string `json:"master_id"`
	ClusterID string `json:"cluster_id"`
	LastSeen  string `json:"last_seen"`
}

func (c *RaaSClient) presence(ctx context.Context) (*masterPresence, error) {
	body, statusCode, err := c.rawPost(ctx, rpc("master", "get_master_presence", map[string]any{}))
	if err != nil {
		return nil, fmt.Errorf("get_master_presence: %w", err)
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("get_master_presence: HTTP %d: %s", statusCode, string(body))
	}
	if err := checkBodyError(body); err != nil {
		return nil, fmt.Errorf("get_master_presence: %w", err)
	}
	var resp struct {
		Ret struct {
			Results []masterPresence `json:"results"`
		} `json:"ret"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("get_master_presence: %w", err)
	}
	for _, m := range resp.Ret.Results {
		if m.MasterID == c.masterID {
			return &m, nil
		}
	}
	return nil, nil
}

func (c *RaaSClient) MasterLastSeen(ctx context.Context) (string, error) {
	m, err := c.presence(ctx)
	if err != nil || m == nil {
		return "", err
	}
	return m.LastSeen, nil
}

func (c *RaaSClient) cluster(ctx context.Context) (string, error) {
	c.mu.RLock()
	cached := c.clusterID
	c.mu.RUnlock()
	if cached != "" {
		return cached, nil
	}
	m, err := c.presence(ctx)
	if err != nil {
		return "", err
	}
	if m == nil || m.ClusterID == "" {
		return "", fmt.Errorf("master %q is not listed by RaaS with a cluster ID", c.masterID)
	}
	c.mu.Lock()
	c.clusterID = m.ClusterID
	c.mu.Unlock()
	return m.ClusterID, nil
}

func (c *RaaSClient) DeleteKey(ctx context.Context, minionID string) (string, error) {
	_, jid, err := c.wheel(ctx, "key.delete", []any{minionID}, map[string]any{})
	if err != nil {
		return jid, fmt.Errorf("delete key for %q: %w", minionID, err)
	}
	return jid, nil
}

func (c *RaaSClient) KeyStates(ctx context.Context, minionID string) ([]string, error) {
	body, status, err := c.rawPost(ctx, rpc("minions", "get_minion_key_state",
		map[string]any{"minion_id": minionID}))
	if err != nil {
		return nil, fmt.Errorf("key_state(%s): %w", minionID, err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("key_state(%s): HTTP %d: %s", minionID, status, body)
	}
	if err := checkBodyError(body); err != nil {
		return nil, fmt.Errorf("key_state(%s): %w", minionID, err)
	}
	var resp struct {
		Ret struct {
			Results []struct {
				Minion   string   `json:"minion"`
				KeyState []string `json:"key_state"`
			} `json:"results"`
		} `json:"ret"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("key_state(%s): parse response: %w", minionID, err)
	}
	var states []string
	for _, r := range resp.Ret.Results {
		if r.Minion == minionID {
			states = append(states, r.KeyState...)
		}
	}
	return states, nil
}

func (c *RaaSClient) MinionIPs(ctx context.Context, minionID string) ([]string, error) {
	body, status, err := c.rawPost(ctx, rpc("minions", "get_minion_cache",
		map[string]any{"minion_id": minionID}))
	if err != nil {
		return nil, fmt.Errorf("minion_cache(%s): %w", minionID, err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("minion_cache(%s): HTTP %d: %s", minionID, status, body)
	}
	if err := checkBodyError(body); err != nil {
		return nil, fmt.Errorf("minion_cache(%s): %w", minionID, err)
	}
	var resp struct {
		Ret struct {
			Results []struct {
				Minion string `json:"minion"`
				Grains struct {
					IPv4 []string `json:"ipv4"`
				} `json:"grains"`
			} `json:"results"`
		} `json:"ret"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("minion_cache(%s): parse response: %w", minionID, err)
	}
	var ips []string
	for _, r := range resp.Ret.Results {
		if r.Minion == minionID {
			ips = append(ips, r.Grains.IPv4...)
		}
	}
	return ips, nil
}

func (c *RaaSClient) PreacceptKey(ctx context.Context, minionID, pub string) (string, error) {
	return c.runKeyJob(ctx, KeyRunnerPreaccept, minionID, pub)
}

func (c *RaaSClient) DeleteKeyWithPub(ctx context.Context, minionID, pub string) (string, error) {
	return c.runKeyJob(ctx, KeyRunnerDelete, minionID, pub)
}

func (c *RaaSClient) runKeyJob(ctx context.Context, fun, minionID, pub string) (string, error) {
	cluster, err := c.cluster(ctx)
	if err != nil {
		return "", fmt.Errorf("%s(%s): %w", fun, minionID, err)
	}
	name := KeyRunnerJobName(fun, cluster)
	job, err := c.FindJob(ctx, name)
	if err != nil {
		return "", err
	}
	if job == nil {
		return "", fmt.Errorf("no RaaS job %q is readable by this account, create it with raas-setup", name)
	}
	if m := job.RunnerMismatch(fun, cluster); m != "" {
		return "", fmt.Errorf("RaaS job %q %s, repair it with raas-setup", name, m)
	}
	var routed struct {
		Ret string `json:"ret"`
	}
	raw, err := c.Call(ctx, "cmd", "route_cmd", map[string]any{
		rpcJobUUID: job.UUID,
		rpcCmd:     cmdRunner,
		rpcMasters: []any{cluster},
		rpcArg:     jobArg{Arg: []any{}, Kwarg: map[string]any{inputMinionID: minionID, inputPub: pub}},
	})
	if err == nil {
		err = checkBodyError(raw)
	}
	if err == nil {
		err = json.Unmarshal(raw, &routed)
	}
	if err != nil {
		return "", fmt.Errorf("run RaaS job %q for %s, raas-setup grants the operator's role run access: %w",
			name, minionID, err)
	}
	if routed.Ret == "" {
		return "", fmt.Errorf("run RaaS job %q for %s: empty JID in response: %s", name, minionID, raw)
	}
	c.log.V(1).Info("dispatched key runner job", "fun", fun, "minionID", minionID, "jid", routed.Ret)
	return routed.Ret, nil
}

func (c *RaaSClient) MasterPublicKey(ctx context.Context) (string, error) {
	c.mu.RLock()
	cached := c.masterPub
	c.mu.RUnlock()
	if cached != "" {
		return cached, nil
	}
	ret, _, err := c.wheel(ctx, "key.master_key_str", []any{}, map[string]any{})
	if err != nil {
		return "", err
	}
	var resp struct {
		Local map[string]string `json:"local"`
	}
	if err := json.Unmarshal(ret, &resp); err != nil {
		return "", fmt.Errorf("key.master_key_str: parse return: %w", err)
	}
	if len(resp.Local) != 1 {
		return "", fmt.Errorf("key.master_key_str: expected one master key, got %d", len(resp.Local))
	}
	var pub string
	for _, v := range resp.Local {
		pub = v
	}
	if !strings.Contains(pub, "PUBLIC KEY") {
		return "", fmt.Errorf("key.master_key_str: return is not a public key")
	}
	c.mu.Lock()
	c.masterPub = pub
	c.mu.Unlock()
	return pub, nil
}

func (c *RaaSClient) wheel(
	ctx context.Context, fun string, args []any, kwarg map[string]any,
) (json.RawMessage, string, error) {
	ret, success, jid, err := c.masterCmd(ctx, "wheel", fun, args, kwarg)
	if err != nil {
		return nil, jid, err
	}
	if !success {
		return nil, jid, fmt.Errorf("%s: failed on master %s (jid %s)", fun, c.masterID, jid)
	}
	return ret, jid, nil
}

func (c *RaaSClient) masterCmd(
	ctx context.Context, cmd, fun string, args []any, kwarg map[string]any,
) (json.RawMessage, bool, string, error) {
	cluster, err := c.cluster(ctx)
	if err != nil {
		return nil, false, "", fmt.Errorf("%s: %w", fun, err)
	}
	body, status, err := c.rawPost(ctx, rpc("cmd", "route_cmd", map[string]any{
		rpcCmd:     cmd,
		rpcFun:     fun,
		rpcMasters: []any{cluster},
		rpcArg:     jobArg{Arg: args, Kwarg: kwarg},
	}))
	if err != nil {
		return nil, false, "", fmt.Errorf("%s: route_cmd: %w", fun, err)
	}
	if status < 200 || status >= 300 {
		return nil, false, "", fmt.Errorf("%s: route_cmd: HTTP %d: %s", fun, status, body)
	}
	var routed struct {
		Ret   string         `json:"ret"`
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(body, &routed); err != nil {
		return nil, false, "", fmt.Errorf("%s: route_cmd: parse response: %w", fun, err)
	}
	if code, _ := routed.Error["code"].(float64); code == raasPermissionDeniedCode {
		return nil, false, "", fmt.Errorf("%s: route_cmd: %w: %s", fun, ErrPermissionDenied, body)
	}
	if routed.Error != nil || routed.Ret == "" {
		return nil, false, "", fmt.Errorf("%s: route_cmd: %s", fun, body)
	}
	jid := routed.Ret
	c.log.V(1).Info("dispatched master job", "cmd", cmd, "fun", fun, "jid", jid)

	for {
		body, status, err := c.rawPost(ctx, rpc("ret", "get_jid", map[string]any{"jid": jid}))
		if err != nil {
			return nil, false, jid, fmt.Errorf("%s: get_jid(%s): %w", fun, jid, err)
		}
		if status < 200 || status >= 300 {
			return nil, false, jid, fmt.Errorf("%s: get_jid(%s): HTTP %d", fun, jid, status)
		}
		var resp struct {
			Ret   map[string]json.RawMessage `json:"ret"`
			Error map[string]any             `json:"error"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, jid, fmt.Errorf("%s: get_jid(%s): parse response: %w", fun, jid, err)
		}
		if resp.Error != nil {
			return nil, false, jid, fmt.Errorf("%s: get_jid(%s): API error: %v", fun, jid, resp.Error["message"])
		}
		if raw, ok := resp.Ret[c.masterID]; ok {
			var result struct {
				Return  json.RawMessage `json:"return"`
				Success bool            `json:"success"`
			}
			if err := json.Unmarshal(raw, &result); err != nil {
				return nil, false, jid, fmt.Errorf("%s: get_jid(%s): parse result: %w", fun, jid, err)
			}
			return result.Return, result.Success, jid, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, jid, fmt.Errorf("%s: timed out waiting for result (jid=%s): %w", fun, jid, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *RaaSClient) xsrfToken() string {
	if c.httpClient.Jar == nil {
		return ""
	}
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	for _, cookie := range c.httpClient.Jar.Cookies(u) {
		if cookie.Name == "_xsrf" {
			return cookie.Value
		}
	}
	return ""
}

func (c *RaaSClient) fetchCookies(ctx context.Context, path string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return 0, fmt.Errorf("build GET %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func (c *RaaSClient) rawPost(ctx context.Context, fields map[string]any) ([]byte, int, error) {
	body, status, err := c.doPost(ctx, fields)
	if err != nil || status != http.StatusUnauthorized {
		return body, status, err
	}
	if loginErr := c.Login(ctx); loginErr != nil {
		return nil, status, fmt.Errorf("JWT expired; re-login failed: %w", loginErr)
	}
	return c.doPost(ctx, fields)
}

func (c *RaaSClient) doPost(ctx context.Context, fields map[string]any) ([]byte, int, error) {
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, 0, fmt.Errorf("encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/rpc", bytes.NewReader(encoded))
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if xsrf := c.xsrfToken(); xsrf != "" {
		req.Header.Set("X-Xsrftoken", xsrf)
	}
	c.mu.RLock()
	jwtVal := c.jwt
	c.mu.RUnlock()
	if jwtVal != "" {
		req.Header.Set("Authorization", "Bearer "+jwtVal)
	}
	c.log.V(1).Info("POST /rpc", "payload", string(encoded))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("POST /rpc: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response body: %w", err)
	}
	return respBody, resp.StatusCode, nil
}

func checkBodyError(body []byte) error {
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil
	}
	errObj, ok := resp["error"]
	if !ok || errObj == nil {
		return nil
	}
	if m, ok := errObj.(map[string]any); ok {
		if msg, ok := m["message"].(string); ok && msg != "" {
			return fmt.Errorf("API error: %s", msg)
		}
	}
	return fmt.Errorf("API error: %v", errObj)
}

func extractMinions(body []byte) ([]string, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("response is not valid JSON: %w", err)
	}

	if errObj, ok := raw["error"]; ok && errObj != nil {
		if m, ok := errObj.(map[string]any); ok {
			if msg, ok := m["message"].(string); ok && msg != "" {
				return nil, fmt.Errorf("RaaS API error: %s", msg)
			}
		}
		return nil, fmt.Errorf("RaaS API error: %v", errObj)
	}

	ret, ok := raw["ret"].(map[string]any)
	if !ok {
		return nil, nil
	}
	results, ok := ret["results"].([]any)
	if !ok {
		return nil, nil
	}

	out := make([]string, 0, len(results))
	for _, item := range results {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if minion, ok := m["minion"].(string); ok && minion != "" {
			out = append(out, minion)
		}
	}
	return out, nil
}
