/*
SPDX-License-Identifier: MIT-0
*/

package raasconn

import (
	"context"
	"maps"
	"testing"

	saltv1alpha1 "github.com/stanimir-kozarev/vcf-salt-operator/api/v1alpha1"
)

func TestIntentHashSetting(t *testing.T) {
	def := Default{Namespace: opNS, SecretName: "raas-connection", TenantSecrets: []string{"raas-connection-acme"}}
	base := map[string]string{KeyURL: "https://raas.platform", KeyMasterID: "master-01", KeyUsername: "u", KeyPassword: "p"}
	defaultWith := func(v string) map[string]string {
		m := maps.Clone(base)
		if v != "-" {
			m[KeyIntentHash] = v
		}
		return m
	}
	cases := []struct {
		name      string
		defaultIH string
		tenantIH  string
		namespace string
		want      string
		reason    string
	}{
		{"unset sends v2", "-", "-", "team-delta", "v2", ""},
		{"empty sends v2", "", "-", "team-delta", "v2", ""},
		{"v2 sends v2", "v2", "-", "team-delta", "v2", ""},
		{"off sends nothing", "off", "-", "team-delta", "", ""},
		{"a tenant set off sends nothing while the default sends v2", "v2", "off", "team-alpha", "", ""},
		{"a tenant without the setting sends v2 while the default is off", "off", "-", "team-alpha", "v2", ""},
		{"an unknown version on the default is refused", "v3", "-", "team-delta", "", ReasonSecretInvalid},
		{"a switch value is refused", "true", "-", "team-delta", "", ReasonSecretInvalid},
		{"an unknown version on a tenant fails its namespace", "-", "V2", "team-alpha", "", ReasonSecretInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenant := map[string]string{}
			if tc.tenantIH != "-" {
				tenant[KeyIntentHash] = tc.tenantIH
			}
			c := cfg(saltv1alpha1.SaltKeyConfigSpec{})
			c.Namespace = tc.namespace
			r := newReader(t, secret(opNS, "raas-connection", defaultWith(tc.defaultIH)),
				tenantSecret("acme", "team-alpha", tenant)).Build()
			conn, err := Resolve(context.Background(), r, c, def)
			if tc.reason != "" {
				if err == nil {
					t.Fatalf("got intentHash %q, want reason %q", conn.IntentHash, tc.reason)
				}
				if got := reason(t, err); got != tc.reason {
					t.Fatalf("reason %q, want %q", got, tc.reason)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if conn.IntentHash != tc.want {
				t.Fatalf("intentHash %q, want %q", conn.IntentHash, tc.want)
			}
		})
	}
}

func TestKeyProofSetting(t *testing.T) {
	def := Default{Namespace: opNS, SecretName: "raas-connection"}
	for _, tc := range []struct {
		value  string
		want   bool
		reason string
	}{{"-", true, ""}, {"", true, ""}, {"on", true, ""}, {"off", false, ""}, {"false", false, ReasonSecretInvalid}} {
		data := map[string]string{KeyURL: "https://raas.platform", KeyMasterID: "master-01", KeyUsername: "u", KeyPassword: "p"}
		if tc.value != "-" {
			data[KeyKeyProof] = tc.value
		}
		conn, err := Resolve(context.Background(), newReader(t, secret(opNS, "raas-connection", data)).Build(),
			cfg(saltv1alpha1.SaltKeyConfigSpec{}), def)
		if tc.reason != "" {
			if err == nil || reason(t, err) != tc.reason {
				t.Errorf("keyProof %q: got %v, want reason %s", tc.value, err, tc.reason)
			}
			continue
		}
		if err != nil || conn.KeyProof != tc.want {
			t.Errorf("keyProof %q: got %v, %v, want %v", tc.value, conn, err, tc.want)
		}
	}
}
