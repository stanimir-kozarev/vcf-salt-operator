package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
	saltcontent "github.com/stanimir-kozarev/vcf-salt-operator/salt"
)

type fakeRaaS struct {
	perms     []string
	jobs      map[string]*salt.Job
	saved     []string
	access    map[string]map[string]map[string]bool
	notLoaded bool
	file      *string
	module    *string
	stored    []string
	loaded    *string
	digestErr error
	digests   int
	schedules []salt.Schedule
}

func (f *fakeRaaS) Schedules(_ context.Context) ([]salt.Schedule, error) { return f.schedules, nil }

func (f *fakeRaaS) Cluster(_ context.Context) (string, error) { return "salt", nil }

func (f *fakeRaaS) SaveKeyRunnerJob(_ context.Context, jobUUID, fun, cluster string) (string, error) {
	f.saved = append(f.saved, fmt.Sprintf("%s@%s %q", fun, cluster, jobUUID))
	if jobUUID == "" {
		return "new-" + fun, nil
	}
	return jobUUID, nil
}

func (f *fakeRaaS) ProbeKeyRunner(_ context.Context, fun string) (string, error) {
	if f.notLoaded {
		return "'" + fun + "' is not available.", nil
	}
	return `{"id": "*", "changed": false, "refused": "invalid minion id"}`, nil
}

func (f *fakeRaaS) LoadedKeyRunnerDigest(_ context.Context) (string, error) {
	f.digests++
	if f.digestErr != nil {
		return "", f.digestErr
	}
	content := saltcontent.KeyRunner
	if f.loaded != nil {
		content = *f.loaded
	}
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:]), nil
}

func (f *fakeRaaS) FileContents(_ context.Context, _, path string) (string, bool, error) {
	file := f.file
	if path == saltcontent.KeyModulePath {
		file = f.module
	}
	if file == nil {
		return "", false, nil
	}
	return *file, true, nil
}

func (f *fakeRaaS) SaveFile(_ context.Context, saltenv, path, contents string, exists bool) error {
	want := saltcontent.KeyRunner
	if path == saltcontent.KeyModulePath {
		want = saltcontent.KeyModule
	}
	same := contents == want
	f.stored = append(f.stored, fmt.Sprintf("%s:%s exists=%t same=%t", saltenv, path, exists, same))
	return nil
}

func (f *fakeRaaS) MasterPublicKey(_ context.Context) (string, error) {
	return "-----BEGIN PUBLIC KEY-----\nMIIB\n-----END PUBLIC KEY-----", nil
}

func (f *fakeRaaS) RolePerms(_ context.Context, role string) ([]string, error) {
	if role != "op" {
		return nil, errors.New("API error: Role " + role + " does not exist")
	}
	return f.perms, nil
}

func (f *fakeRaaS) FindJob(_ context.Context, name string) (*salt.Job, error) {
	return f.jobs[name], nil
}

func (f *fakeRaaS) SaveOperatorJob(_ context.Context, jobUUID, fun string) (string, error) {
	f.saved = append(f.saved, fmt.Sprintf("%s %q", fun, jobUUID))
	if jobUUID == "" {
		return "new-" + fun, nil
	}
	return jobUUID, nil
}

func (f *fakeRaaS) SaveJobAccess(_ context.Context, jobUUID string, access map[string]map[string]bool) error {
	if f.access == nil {
		f.access = map[string]map[string]map[string]bool{}
	}
	f.access[jobUUID] = access
	return nil
}

func goodJob(fun string, access map[string]map[string]bool) *salt.Job {
	j := &salt.Job{UUID: "id-" + fun, Name: salt.OperatorJobName(fun), Cmd: "local", Fun: fun}
	j.Arg.Arg = salt.OperatorJobArgs(fun)
	j.Arg.Kwarg = salt.OperatorJobKwarg(fun)
	j.Metadata.Auth.Access = access
	return j
}

func readyRaaS() *fakeRaaS {
	f := &fakeRaaS{jobs: map[string]*salt.Job{}}
	for _, fun := range salt.OperatorJobFuns {
		f.jobs[salt.OperatorJobName(fun)] = goodJob(fun, map[string]map[string]bool{"op": {"run": true, "read": true}})
	}
	return f
}

func TestSetup_CreatesMissingJobsAndGrantsTheRole(t *testing.T) {
	f := &fakeRaaS{jobs: map[string]*salt.Job{}}
	var out strings.Builder
	if err := setup(context.Background(), f, options{role: "op", check: false}, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.saved) != len(salt.OperatorJobFuns) || f.saved[0] != `test.ping ""` {
		t.Fatalf("saved %v", f.saved)
	}
	for _, fun := range salt.OperatorJobFuns {
		got := f.access["new-"+fun]["op"]
		if !got["run"] || !got["read"] {
			t.Fatalf("access of %s: %v", fun, f.access["new-"+fun])
		}
	}
	if !strings.Contains(out.String(), "vcf-salt-operator-test-ping: created new-test.ping") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestSetup_ReadyRaaSChangesNothing(t *testing.T) {
	for _, check := range []bool{false, true} {
		f := readyRaaS()
		var out strings.Builder
		if err := setup(context.Background(), f, options{role: "op", check: check}, &out); err != nil {
			t.Fatalf("check=%t: %v", check, err)
		}
		if len(f.saved) != 0 || len(f.access) != 0 {
			t.Fatalf("check=%t changed RaaS: saved %v, access %v", check, f.saved, f.access)
		}
	}
}

func TestSetup_ReportsASchedulesThatRunsAnOperatorJobAndChangesNothing(t *testing.T) {
	for _, check := range []bool{false, true} {
		f := readyRaaS()
		f.schedules = []salt.Schedule{
			{UUID: "s1", Name: "nightly", JobName: "vcf-salt-operator-state-highstate"},
			{UUID: "s2", Name: "ops-backup", JobName: "backup-config"},
		}
		var out strings.Builder
		err := setup(context.Background(), f, options{role: "op", check: check}, &out)
		if !errors.Is(err, errProblems) {
			t.Fatalf("check=%t: err %v", check, err)
		}
		want := `schedule "nightly" (s1) runs the operator's job vcf-salt-operator-state-highstate`
		if !strings.Contains(out.String(), want) ||
			strings.Contains(out.String(), "ops-backup") {
			t.Fatalf("check=%t output:\n%s", check, out.String())
		}
		if len(f.saved) != 0 || len(f.access) != 0 {
			t.Fatalf("check=%t changed RaaS: saved %v, access %v", check, f.saved, f.access)
		}
	}
}

func TestSetup_RepairsAWrongJobInPlace(t *testing.T) {
	f := readyRaaS()
	f.jobs["vcf-salt-operator-test-ping"].Fun = "cmd.run"
	var out strings.Builder
	if err := setup(context.Background(), f, options{role: "op", check: false}, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.saved) != 1 || f.saved[0] != `test.ping "id-test.ping"` {
		t.Fatalf("saved %v", f.saved)
	}
	if !strings.Contains(out.String(), `repaired id-test.ping, it runs "cmd.run", not "test.ping"`) {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestSetup_RepairsAJobThatPassesCallerArgumentsThrough(t *testing.T) {
	f := readyRaaS()
	f.jobs["vcf-salt-operator-state-highstate"].Arg.Arg = []any{}
	var out strings.Builder
	if err := setup(context.Background(), f, options{role: "op", check: true}, &out); !errors.Is(err, errProblems) {
		t.Fatalf("check: want errProblems, got %v", err)
	}
	if !strings.Contains(out.String(), "vcf-salt-operator-state-highstate: WRONG, passes a caller's arguments through") {
		t.Fatalf("check output:\n%s", out.String())
	}
	if len(f.saved) != 0 {
		t.Fatalf("check saved %v", f.saved)
	}
	out.Reset()
	if err := setup(context.Background(), f, options{role: "op"}, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.saved) != 1 || f.saved[0] != `state.highstate "id-state.highstate"` {
		t.Fatalf("saved %v", f.saved)
	}
}

func TestSetup_GrantKeepsOtherRolesAndRights(t *testing.T) {
	f := readyRaaS()
	f.jobs["vcf-salt-operator-state-highstate"].Metadata.Auth.Access = map[string]map[string]bool{
		"other": {"run": true},
		"op":    {"write": true},
	}
	if err := setup(context.Background(), f, options{role: "op", check: false}, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	got := f.access["id-state.highstate"]
	if !got["other"]["run"] || !got["op"]["write"] || !got["op"]["run"] || !got["op"]["read"] {
		t.Fatalf("access %v", got)
	}
	if len(f.access) != 1 {
		t.Fatalf("only the highstate job needed a grant, got %v", f.access)
	}
}

func TestSetup_CheckReportsEveryProblemAndChangesNothing(t *testing.T) {
	f := readyRaaS()
	f.perms = []string{"cmd-wheel-run", "job-write"}
	delete(f.jobs, "vcf-salt-operator-test-ping")
	f.jobs["vcf-salt-operator-saltutil-refresh-pillar"].TgtUUID = new(string)
	f.jobs["vcf-salt-operator-state-highstate"].Metadata.Auth.Access = map[string]map[string]bool{"op": {"run": true}}
	var out strings.Builder
	err := setup(context.Background(), f, options{role: "op", check: true}, &out)
	if !errors.Is(err, errProblems) {
		t.Fatalf("want errProblems, got %v", err)
	}
	for _, want := range []string{
		"role op still holds job-write",
		"vcf-salt-operator-test-ping: MISSING",
		"vcf-salt-operator-saltutil-refresh-pillar: WRONG, has a fixed target",
		"vcf-salt-operator-state-highstate: role op lacks run and read access",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if len(f.saved) != 0 || len(f.access) != 0 {
		t.Fatalf("check changed RaaS: saved %v, access %v", f.saved, f.access)
	}
}

func TestSetup_UnknownRoleStopsBeforeAnyChange(t *testing.T) {
	f := &fakeRaaS{jobs: map[string]*salt.Job{}}
	err := setup(context.Background(), f, options{role: "typo", check: false}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), `role "typo"`) {
		t.Fatalf("want a role error, got %v", err)
	}
	if len(f.saved) != 0 {
		t.Fatalf("saved %v", f.saved)
	}
}

func runnerJob(fun string, access map[string]map[string]bool) *salt.Job {
	j := &salt.Job{UUID: "id-" + fun, Name: salt.KeyRunnerJobName(fun, "salt"), Cmd: "runner", Fun: fun,
		Masters: []string{"salt"}}
	j.Arg.Arg = []any{}
	j.Arg.Kwarg = salt.KeyRunnerInputs()
	j.Metadata.Auth.Access = access
	return j
}

func readyKeyRaaS() *fakeRaaS {
	f := readyRaaS()
	for _, fun := range salt.KeyRunnerFuns {
		access := map[string]map[string]bool{"op": {"run": true, "read": true}}
		f.jobs[salt.KeyRunnerJobName(fun, "salt")] = runnerJob(fun, access)
	}
	return f
}

func TestSetup_KeysCreatesRunnerJobsForTheMasterAndPrintsItsKey(t *testing.T) {
	f := readyRaaS()
	f.perms = []string{"cmd-runner-run"}
	var out strings.Builder
	if err := setup(context.Background(), f, options{role: "op", keys: true}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	want := []string{`vcf_keys.preaccept@salt ""`, `vcf_keys.delete@salt ""`}
	if strings.Join(f.saved, ",") != strings.Join(want, ",") {
		t.Fatalf("saved %v", f.saved)
	}
	for _, fun := range salt.KeyRunnerFuns {
		if got := f.access["new-"+fun]["op"]; !got["run"] || !got["read"] {
			t.Fatalf("access of %s: %v", fun, f.access["new-"+fun])
		}
	}
	for _, line := range []string{
		"vcf-salt-operator-vcf-keys-preaccept-salt: created new-vcf_keys.preaccept",
		"runner vcf_keys.preaccept: loaded on the master",
		"runner vcf_keys.delete: loaded on the master",
		"role op holds cmd-runner-run, which preseed no longer needs",
		"for raas.connection.masterPublicKey or raasMasterPublicKey:\n-----BEGIN PUBLIC KEY-----",
	} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output lacks %q:\n%s", line, out.String())
		}
	}
	if len(f.stored) != 0 {
		t.Fatalf("stored the runner without -upload-runner: %v", f.stored)
	}
}

func TestSetup_KeysReadyRaaSChangesNothing(t *testing.T) {
	for _, check := range []bool{false, true} {
		f := readyKeyRaaS()
		content, module := saltcontent.KeyRunner, saltcontent.KeyModule
		f.file, f.module = &content, &module
		opts := options{role: "op", check: check, keys: true, upload: true}
		if err := setup(context.Background(), f, opts, &strings.Builder{}); err != nil {
			t.Fatalf("check=%t: %v", check, err)
		}
		if len(f.saved) != 0 || len(f.access) != 0 || len(f.stored) != 0 {
			t.Fatalf("check=%t changed RaaS: saved %v, access %v, stored %v", check, f.saved, f.access, f.stored)
		}
	}
}

func TestSetup_KeysRunnerJobOnAnotherMasterIsWrongAndRepaired(t *testing.T) {
	for _, check := range []bool{true, false} {
		f := readyKeyRaaS()
		f.jobs["vcf-salt-operator-vcf-keys-delete-salt"].Masters = []string{"*"}
		var out strings.Builder
		err := setup(context.Background(), f, options{role: "op", check: check, keys: true}, &out)
		if check {
			want := "vcf-salt-operator-vcf-keys-delete-salt: WRONG, runs on masters [*], not [salt]"
			if !errors.Is(err, errProblems) || !strings.Contains(out.String(), want) {
				t.Fatalf("check: %v\n%s", err, out.String())
			}
			if len(f.saved) != 0 {
				t.Fatalf("check saved %v", f.saved)
			}
			continue
		}
		if err != nil || len(f.saved) != 1 || f.saved[0] != `vcf_keys.delete@salt "id-vcf_keys.delete"` {
			t.Fatalf("repair: %v, saved %v\n%s", err, f.saved, out.String())
		}
	}
}

func TestSetup_KeysRunnerNotLoadedIsAProblemWithTheFix(t *testing.T) {
	f := readyKeyRaaS()
	f.notLoaded = true
	var out strings.Builder
	err := setup(context.Background(), f, options{role: "op", keys: true}, &out)
	if !errors.Is(err, errProblems) {
		t.Fatalf("want errProblems, got %v", err)
	}
	if !strings.Contains(out.String(), "runner vcf_keys.preaccept: NOT LOADED") ||
		!strings.Contains(out.String(), "saltutil.sync_runners") ||
		!strings.Contains(out.String(), "the master answered: 'vcf_keys.preaccept' is not available.") ||
		!strings.Contains(out.String(), "needs Salt 3008 or later") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestSetup_UploadStoresMissingOrOutdatedRunnerAndCheckOnlyReports(t *testing.T) {
	old := "def preaccept(id_, pub):\n    pass\n"
	for name, tc := range map[string]struct {
		file   *string
		check  bool
		stored string
		line   string
	}{
		"missing":         {nil, false, "base:/_runners/vcf_keys.py exists=false same=true", "stored"},
		"outdated":        {&old, false, "base:/_runners/vcf_keys.py exists=true same=true", "stored"},
		"missing, check":  {nil, true, "", "MISSING"},
		"outdated, check": {&old, true, "", "OUTDATED"},
	} {
		f := readyKeyRaaS()
		f.file = tc.file
		module := saltcontent.KeyModule
		f.module = &module
		var out strings.Builder
		err := setup(context.Background(), f, options{role: "op", check: tc.check, keys: true, upload: true}, &out)
		if tc.check != errors.Is(err, errProblems) {
			t.Errorf("%s: error %v", name, err)
		}
		if strings.Join(f.stored, ",") != tc.stored {
			t.Errorf("%s: stored %v", name, f.stored)
		}
		if !strings.Contains(out.String(), "RaaS file base:/_runners/vcf_keys.py: "+tc.line) {
			t.Errorf("%s: output:\n%s", name, out.String())
		}
	}
}

func TestSetup_LoadedRunnerContentIsCompared(t *testing.T) {
	changed := saltcontent.KeyRunner + "\n_trust_all = True\n"
	for name, tc := range map[string]struct {
		loaded  *string
		err     error
		problem bool
		line    string
	}{
		"same":     {nil, nil, false, "runner vcf_keys.py on the master: same as this raas-setup's, sha256 "},
		"changed":  {&changed, nil, true, "runner vcf_keys.py on the master: DIFFERS, sha256 "},
		"upgrade":  {&changed, nil, true, "the master still runs the earlier release's runner until it syncs"},
		"tamper":   {&changed, nil, true, "follow \"Respond to a changed key runner\" in the README"},
		"not read": {nil, errors.New("salt.cmd: timed out"), true, "content not read: salt.cmd: timed out"},
	} {
		for _, check := range []bool{true, false} {
			f := readyKeyRaaS()
			f.loaded, f.digestErr = tc.loaded, tc.err
			var out strings.Builder
			err := setup(context.Background(), f, options{role: "op", check: check, keys: true}, &out)
			if tc.problem != errors.Is(err, errProblems) || (!tc.problem && err != nil) {
				t.Errorf("%s, check=%t: error %v", name, check, err)
			}
			if !strings.Contains(out.String(), tc.line) {
				t.Errorf("%s, check=%t: output lacks %q:\n%s", name, check, tc.line, out.String())
			}
		}
	}
}

func TestSetup_NotLoadedRunnerSkipsTheContentCheck(t *testing.T) {
	f := readyKeyRaaS()
	f.notLoaded = true
	err := setup(context.Background(), f, options{role: "op", keys: true}, &strings.Builder{})
	if !errors.Is(err, errProblems) {
		t.Fatalf("want errProblems, got %v", err)
	}
	if f.digests != 0 {
		t.Fatalf("read the content of a runner that is not loaded")
	}
}

func TestSetup_RaaSFileIsComparedWithoutUpload(t *testing.T) {
	old := "def preaccept(id_, pub):\n    pass\n"
	same := saltcontent.KeyRunner
	for name, tc := range map[string]struct {
		file    *string
		problem bool
	}{
		"absent":  {nil, false},
		"same":    {&same, false},
		"differs": {&old, true},
	} {
		f := readyKeyRaaS()
		f.file = tc.file
		var out strings.Builder
		err := setup(context.Background(), f, options{role: "op", check: true, keys: true}, &out)
		if tc.problem != errors.Is(err, errProblems) || (!tc.problem && err != nil) {
			t.Errorf("%s: error %v", name, err)
		}
		if tc.problem != strings.Contains(out.String(), "RaaS file base:/_runners/vcf_keys.py: DIFFERS") {
			t.Errorf("%s: output:\n%s", name, out.String())
		}
		if len(f.stored) != 0 {
			t.Errorf("%s: stored %v", name, f.stored)
		}
	}
}

func TestSetup_UploadStoresTheKeyProofModuleAndCheckReportsIt(t *testing.T) {
	old := "def prove(challenge):\n    pass\n"
	same := saltcontent.KeyModule
	for name, tc := range map[string]struct {
		module  *string
		check   bool
		upload  bool
		stored  string
		line    string
		problem bool
	}{
		"missing":            {nil, false, true, "base:/_modules/vcf_keys.py exists=false same=true", "stored", false},
		"outdated":           {&old, false, true, "base:/_modules/vcf_keys.py exists=true same=true", "stored", false},
		"same":               {&same, false, true, "", "ok", false},
		"missing, check":     {nil, true, true, "", "MISSING", true},
		"outdated, check":    {&old, true, true, "", "OUTDATED", true},
		"differs, no upload": {&old, true, false, "", "DIFFERS", true},
	} {
		f := readyKeyRaaS()
		runner := saltcontent.KeyRunner
		f.file, f.module = &runner, tc.module
		var out strings.Builder
		err := setup(context.Background(), f, options{role: "op", check: tc.check, keys: true, upload: tc.upload}, &out)
		if tc.problem != errors.Is(err, errProblems) || (!tc.problem && err != nil) {
			t.Errorf("%s: error %v", name, err)
		}
		if strings.Join(f.stored, ",") != tc.stored {
			t.Errorf("%s: stored %v", name, f.stored)
		}
		if !strings.Contains(out.String(), "RaaS file base:/_modules/vcf_keys.py: "+tc.line) {
			t.Errorf("%s: output:\n%s", name, out.String())
		}
	}
}
