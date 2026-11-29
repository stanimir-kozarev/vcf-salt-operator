/*
SPDX-License-Identifier: MIT-0
*/

package salt_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	"github.com/stanimir-kozarev/vcf-salt-operator/pkg/salt"
)

func TestOperatorJobMismatch_HighstateTakesOnlyTheIntentHash(t *testing.T) {
	const fun = "state.highstate"
	job := func(kwarg map[string]any) *salt.Job {
		j := &salt.Job{Cmd: "local", Fun: fun}
		j.Arg.Arg = salt.OperatorJobArgs(fun)
		j.Arg.Kwarg = kwarg
		return j
	}
	input := func(edit func(map[string]any)) map[string]any {
		def := map[string]any{"display_name": salt.IntentHashPillarKey, "input_type": "string", "required": false,
			"hidden": false, "default": nil, "help": nil}
		edit(def)
		return map[string]any{"pillar": map[string]any{salt.IntentHashPillarKey: def}}
	}
	exactly := "does not take exactly the pillar input " + salt.IntentHashPillarKey
	cases := []struct {
		label string
		job   *salt.Job
		want  string
	}{
		{"as saved", job(salt.OperatorJobKwarg(fun)), ""},
		{"no intent hash input", job(map[string]any{}), exactly},
		{"an extra pillar input", job(func() map[string]any {
			k := input(func(map[string]any) {})
			k["pillar"].(map[string]any)["vm"] = map[string]any{"input_type": "string"}
			return k
		}()), exactly},
		{"another keyword input", job(func() map[string]any {
			k := input(func(map[string]any) {})
			k["test"] = map[string]any{"input_type": "bool"}
			return k
		}()), exactly},
		{"a fixed pillar value",
			job(map[string]any{"pillar": map[string]any{salt.IntentHashPillarKey: "v2:0000000000000000"}}),
			"has no pillar input " + salt.IntentHashPillarKey},
		{"a whole pillar input", job(map[string]any{"pillar": map[string]any{"input_type": "string"}}), exactly},
		{"required", job(input(func(d map[string]any) { d["required"] = true })),
			"pillar input " + salt.IntentHashPillarKey + " is not an optional string"},
		{"hidden", job(input(func(d map[string]any) { d["hidden"] = true })),
			"pillar input " + salt.IntentHashPillarKey + " is not an optional string"},
		{"a number", job(input(func(d map[string]any) { d["input_type"] = "number" })),
			"pillar input " + salt.IntentHashPillarKey + " is not an optional string"},
		{"a default", job(input(func(d map[string]any) { d["default"] = "v2:0000000000000000" })),
			"pillar input " + salt.IntentHashPillarKey + " has a default value"},
	}
	for _, tc := range cases {
		if got := tc.job.Mismatch(fun); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.label, got, tc.want)
		}
	}
	ping := job(salt.OperatorJobKwarg(fun))
	ping.Fun = "test.ping"
	ping.Arg.Arg = []any{}
	if got := ping.Mismatch("test.ping"); got != "has arguments" {
		t.Errorf("test.ping with the intent hash input: got %q, want %q", got, "has arguments")
	}
}

func TestDispatchHighstate_RefusesAJobWithoutTheIntentHashInput(t *testing.T) {
	bare := operatorJob("state.highstate")
	bare["arg"].(map[string]any)["kwarg"] = map[string]any{}
	routed := 0
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		switch method {
		case "get_jobs":
			return map[string]any{"ret": map[string]any{"results": []any{bare}}}
		case "route_cmd":
			routed++
			return map[string]any{"ret": "jid-1"}
		}
		return map[string]any{"ret": nil}
	})
	defer server.Close()
	c := loggedIn(t, server.URL, logr.Discard())

	for _, hash := range []string{"", "v2:608d99144d11f85d"} {
		_, err := c.DispatchHighstate(context.Background(), "vm-a", hash)
		if err == nil || !strings.Contains(err.Error(), "raas-setup") {
			t.Fatalf("hash %q: got %v, want an error naming raas-setup", hash, err)
		}
	}
	if routed != 0 {
		t.Fatalf("route_cmd ran %d times, want 0", routed)
	}
}

func TestDispatchHighstate_SendsTheIntentHashOnlyWhenGiven(t *testing.T) {
	var routed []map[string]any
	server := mockRPCServer(t, func(method string, kwarg map[string]any) any {
		switch method {
		case "get_jobs":
			return map[string]any{"ret": map[string]any{"results": []any{operatorJob("state.highstate")}}}
		case "route_cmd":
			routed = append(routed, kwarg)
			return map[string]any{"ret": "jid-1"}
		}
		return map[string]any{"ret": nil}
	})
	defer server.Close()
	c := loggedIn(t, server.URL, logr.Discard())

	if _, err := c.DispatchHighstate(context.Background(), "vm-a", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DispatchHighstate(context.Background(), "vm-a", "v2:608d99144d11f85d"); err != nil {
		t.Fatal(err)
	}
	if len(routed) != 2 {
		t.Fatalf("want 2 route_cmd calls, got %d", len(routed))
	}
	plain, _ := json.Marshal(routed[0])
	target := `"tgt":{"test-cluster":{"tgt":"L@vm-a","tgt_type":"compound"}}}`
	if want := `{"job_uuid":"job-state.highstate",` + target; string(plain) != want {
		t.Errorf("without a hash\n got: %s\nwant: %s", plain, want)
	}
	hashed, _ := json.Marshal(routed[1])
	if want := `{"arg":{"arg":[],"kwarg":{"pillar":{"operator_intent_hash":"v2:608d99144d11f85d"}}},` +
		`"job_uuid":"job-state.highstate",` + target; string(hashed) != want {
		t.Errorf("with a hash\n got: %s\nwant: %s", hashed, want)
	}
}
