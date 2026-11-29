#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

PAYLOAD=config/supervisor-service/bundle/config
OUT=$(mktemp -d)
trap 'rm -rf "$OUT"' EXIT

ytt -f "$PAYLOAD" > "$OUT/mode1.yaml"
ytt -f "$PAYLOAD" --data-value-yaml rbac.tenantCredentialSecrets=false \
    -v raas.connection.url=https://raas.example -v raas.connection.masterID=m \
    -v raas.connection.username=u -v raas.connection.password=p > "$OUT/mode2.yaml"
ytt -f "$PAYLOAD" --data-value-yaml rbac.tenantCredentialSecrets=false --data-value-yaml rbac.preseedKeys=true \
    -v raas.connection.url=https://raas.example -v raas.connection.masterID=m \
    -v raas.connection.username=u -v raas.connection.password=p > "$OUT/preseed.yaml"
ytt -f config/vcf-service/config --data-values-file config/vcf-service/.values/render.yml \
    -f dist/deps.yml > "$OUT/vcfservice.yaml"
python3 - "$OUT/vcfservice.yaml" > "$OUT/mode3-values.yaml" <<'PY'
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if d and d.get("kind") == "Secret":
        print(d["stringData"]["values"]); break
PY
ytt -f "$PAYLOAD" --data-values-file "$OUT/mode3-values.yaml" > "$OUT/mode3.yaml"
sed 's/preseedKeys: false/preseedKeys: true/' config/vcf-service/.values/render.yml > "$OUT/render-preseed.yml"
ytt -f config/vcf-service/config --data-values-file "$OUT/render-preseed.yml" -f dist/deps.yml \
  | python3 -c 'import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("kind") == "Secret": print(d["stringData"]["values"]); break' > "$OUT/mode3-preseed-values.yaml"
ytt -f "$PAYLOAD" --data-values-file "$OUT/mode3-preseed-values.yaml" > "$OUT/mode3-preseed.yaml"
sed 's/enrolKeyAcceptance: discovery/enrolKeyAcceptance: preseed/' config/vcf-service/.values/render.yml > "$OUT/render-enrol-preseed.yml"
ytt -f config/vcf-service/config --data-values-file "$OUT/render-enrol-preseed.yml" -f dist/deps.yml \
  | python3 -c 'import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("kind") == "Secret": print(d["stringData"]["values"]); break' > "$OUT/mode5-values.yaml"
ytt -f "$PAYLOAD" --data-values-file "$OUT/mode5-values.yaml" > "$OUT/mode5.yaml"
ytt -f "$PAYLOAD" -v enrolment.keyAcceptance=preseed > "$OUT/preseed-not-enrolled.yaml"
ytt -f "$PAYLOAD" --data-value-yaml rbac.restrictWrites=true -v namespace=svc-salt-x > "$OUT/restrict.yaml"
sed 's/restrictWrites: false/restrictWrites: true/; s/minionKeyBits: 3072/minionKeyBits: 4096/' config/vcf-service/.values/render.yml > "$OUT/render-restrict.yml"
ytt -f config/vcf-service/config --data-values-file "$OUT/render-restrict.yml" -f dist/deps.yml \
  | python3 -c 'import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("kind") == "Secret": print(d["stringData"]["values"]); break' > "$OUT/mode3-restrict-values.yaml"
ytt -f "$PAYLOAD" --data-values-file "$OUT/mode3-restrict-values.yaml" > "$OUT/mode3-restrict.yaml"
TRANSPILER=config/vcf-service/.values/transpiler.yml
printf 'regions:\n- name: r1\n  supervisors:\n  - name: s1\n' > "$OUT/inv-bare.yml"
printf 'inventory:\n  regions:\n  - name: r1\n    supervisors:\n    - name: s1\n' > "$OUT/inv-nested.yml"
ytt -f "$TRANSPILER" --data-values-file "$OUT/inv-bare.yml" > "$OUT/form-bare.yaml"
ytt -f "$TRANSPILER" --data-values-file "$OUT/inv-nested.yml" > "$OUT/form-nested.yaml"
ytt -f "$TRANSPILER" --data-values-file config/vcf-service/.values/render.yml > "$OUT/form-entered.yaml"
FORM='values:\n  regions:\n  - name: r1\n    supervisors:\n    - s1\n    configuration:\n      raasMasterID: from-form\n      enrolKeyAcceptance: preseed\n'
printf "regions:\n- name: r1\n  supervisors:\n  - name: s1\n$FORM" > "$OUT/form-values-inv.yml"
printf "regions:\n- name: r1\n  supervisors:\n  - s1\n$FORM" > "$OUT/form-values-tpl.yml"
ytt -f "$TRANSPILER" --data-values-file "$OUT/form-values-inv.yml" > "$OUT/form-values.yaml"
ytt -f config/vcf-service/config --data-values-file "$OUT/form-values-tpl.yml" -f dist/deps.yml > "$OUT/vcfservice-form.yaml"
FORM_T='values:\n  regions:\n  - name: r1\n    supervisors:\n    - s1\n    configuration:\n      raasMasterID: from-form\n      tenantConnections:\n      - {name: acme, url: "https://raas.fleet", masterID: master-acme, username: u-acme, password: p, namespaces: [ns-a]}\n'
printf "regions:\n- name: r1\n  supervisors:\n  - name: s1\n$FORM_T" > "$OUT/form-tenants-inv.yml"
printf "regions:\n- name: r1\n  supervisors:\n  - s1\n$FORM_T" > "$OUT/form-tenants-tpl.yml"
ytt -f "$TRANSPILER" --data-values-file "$OUT/form-tenants-inv.yml" > "$OUT/form-tenants.yaml"
ytt -f config/vcf-service/config --data-values-file "$OUT/form-tenants-tpl.yml" -f dist/deps.yml > "$OUT/vcfservice-form-tenants.yaml"
PROVIDER='    credentialProvider:\n      type: vault\n      image: registry.example/hashicorp/vault@sha256:2222\n      vault: {address: "https://vault.example:8200", role: vcf-salt, secretPath: kv/data/vcf/raas}\n'
printf "regions:\n- name: r1\n  supervisors:\n  - s1\n  configuration:\n    raasURL: https://raas.example\n    raasMasterID: m\n$PROVIDER" > "$OUT/api-provider.yml"
printf "values:\n  regions:\n  - name: r1\n    supervisors:\n    - s1\n    configuration:\n      raasURL: https://raas.example\n      raasMasterID: from-form\n" > "$OUT/api-provider-form.yml"
cat "$OUT/api-provider.yml" "$OUT/api-provider-form.yml" > "$OUT/api-provider-edited.yml"
for case in api-provider api-provider-edited; do
  ytt -f config/vcf-service/config --data-values-file "$OUT/$case.yml" -f dist/deps.yml \
    | python3 -c 'import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("kind") == "Secret": print(d["stringData"]["values"]); break' > "$OUT/$case-values.yaml"
  ytt -f "$PAYLOAD" --data-values-file "$OUT/$case-values.yaml" > "$OUT/$case.yaml"
done

CONN=(-v raas.connection.url=https://raas.example -v raas.connection.masterID=m --data-value-yaml rbac.tenantCredentialSecrets=false)
CYBERARK=(-v raas.credentialProvider.type=cyberark
  -v raas.credentialProvider.image=registry.example/cyberark/secrets-provider-for-k8s@sha256:1111
  -v raas.credentialProvider.cyberark.applianceURL=https://conjur.example/ -v raas.credentialProvider.cyberark.account=acme
  -v raas.credentialProvider.cyberark.authnJWTServiceID=vcf -v raas.credentialProvider.cyberark.usernamePath=vcf/raas/username
  -v raas.credentialProvider.cyberark.passwordPath=vcf/raas/password)
VAULT=(-v raas.credentialProvider.type=vault -v raas.credentialProvider.image=registry.example/hashicorp/vault@sha256:2222
  -v raas.credentialProvider.vault.address=https://vault.example:8200 -v raas.credentialProvider.vault.role=vcf-salt
  -v raas.credentialProvider.vault.secretPath=kv/data/vcf/raas -v raas.credentialProvider.vault.namespace=platform)
ytt -f "$PAYLOAD" "${CONN[@]}" "${CYBERARK[@]}" > "$OUT/cyberark.yaml"
ytt -f "$PAYLOAD" "${CONN[@]}" "${VAULT[@]}" > "$OUT/vault.yaml"
ytt -f "$PAYLOAD" "${CONN[@]}" "${VAULT[@]}" -v raas.credentialProvider.vault.authMethod=kubernetes \
  --data-value-yaml raas.credentialProvider.vault.kvVersion=1 -v raas.credentialProvider.vault.secretPath=secret/vcf/raas \
  -v "raas.credentialProvider.vault.caCert=-----BEGIN CERTIFICATE-----" \
  -v raas.credentialProvider.vault.tlsServerName=vault.internal > "$OUT/vault-k8s.yaml"
refused() {
  local label=$1 reason=$2; shift 2
  if ytt -f "$PAYLOAD" "$@" > /dev/null 2> "$OUT/refused.err"; then
    echo "FAIL $label is refused"; RENDER_FAILS=$((RENDER_FAILS + 1))
  elif grep -q -- "$reason" "$OUT/refused.err"; then
    echo "ok   $label is refused"
  else
    echo "FAIL $label is refused for another reason: $(grep -m1 -E 'fail|Error' "$OUT/refused.err")"
    RENDER_FAILS=$((RENDER_FAILS + 1))
  fi
}
RENDER_FAILS=0
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout /dev/null -subj /CN=render-ca \
  -days 1 -out "$OUT/ca.pem" 2> /dev/null
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 2> /dev/null | openssl pkey -pubout -out "$OUT/master.pub"
ytt -f "$PAYLOAD" "${CONN[@]}" -v raas.connection.username=u -v raas.connection.password=p -v raas.connection.intentHash=off -v raas.connection.keyProof=off \
  --data-value-file raas.connection.caBundle="$OUT/ca.pem" \
  --data-value-file raas.connection.masterPublicKey="$OUT/master.pub" > "$OUT/ca.yaml"
python3 - "$OUT/ca.pem" config/vcf-service/.values/render.yml "$OUT/master.pub" > "$OUT/render-ca.yml" <<'PY'
import sys, yaml
v = yaml.safe_load(open(sys.argv[2]))
v["regions"][0]["configuration"].update(raasInsecureSkipVerify=False, raasCABundle=open(sys.argv[1]).read(),
                                        raasMasterPublicKey=open(sys.argv[3]).read(), raasIntentHash="off",
                                        raasKeyProof="off")
print(yaml.safe_dump(v))
PY
ytt -f config/vcf-service/config --data-values-file "$OUT/render-ca.yml" -f dist/deps.yml \
  | python3 -c 'import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("kind") == "Secret": print(d["stringData"]["values"]); break' > "$OUT/vcfservice-ca-values.yaml"
ytt -f "$PAYLOAD" --data-values-file "$OUT/vcfservice-ca-values.yaml" > "$OUT/vcfservice-ca.yaml"
refused "CA bundle: a bundle together with insecureSkipVerify" "caBundle or raas.connection.insecureSkipVerify, not both" \
  "${CONN[@]}" --data-value-file raas.connection.caBundle="$OUT/ca.pem" --data-value-yaml raas.connection.insecureSkipVerify=true
refused "CA bundle: a bundle that is no PEM" "caBundle must hold PEM certificates" "${CONN[@]}" -v raas.connection.caBundle=MIIBcert
refused "an install value the operator does not have" "found: defaultInsecureSkipVerify" --data-value-yaml raas.defaultInsecureSkipVerify=false
refused "master key: a value that is no PEM public key" "masterPublicKey must hold one PEM public key" "${CONN[@]}" -v raas.connection.masterPublicKey=master.pub
cat "$OUT/master.pub" "$OUT/master.pub" > "$OUT/two.pub"
refused "master key: two keys" "masterPublicKey must hold one PEM public key" "${CONN[@]}" --data-value-file raas.connection.masterPublicKey="$OUT/two.pub"
refused "master key: a certificate instead" "masterPublicKey must hold one PEM public key" "${CONN[@]}" --data-value-file raas.connection.masterPublicKey="$OUT/ca.pem"
refused "intent hash: an unknown version" "intentHash must be v2 or off" "${CONN[@]}" -v raas.connection.intentHash=v3
refused "key proof: a value other than on or off" "keyProof must be on or off" "${CONN[@]}" -v raas.connection.keyProof=false
refused "credential provider: a password in the values as well" "username and raas.connection.password must be empty" "${CONN[@]}" "${CYBERARK[@]}" -v raas.connection.username=u -v raas.connection.password=p
refused "credential provider: an image without a digest" "image must name the agent image by digest" "${CONN[@]}" "${VAULT[@]}" -v raas.credentialProvider.image=registry.example/hashicorp/vault:1.21
refused "credential provider: a missing master ID" "url and raas.connection.masterID are required" -v raas.connection.url=https://raas.example "${VAULT[@]}"
refused "credential provider: a missing Vault role" "vault.role is required" "${CONN[@]}" "${VAULT[@]}" -v raas.credentialProvider.vault.role=
refused "credential provider: a missing CyberArk password path" "cyberark.passwordPath is required" "${CONN[@]}" "${CYBERARK[@]}" -v raas.credentialProvider.cyberark.passwordPath=
refused "credential provider: an unknown provider" "one of" "${CONN[@]}" -v raas.credentialProvider.type=thales
tenant() {
  printf '  - name: %s\n    url: https://raas.fleet\n    masterID: master-%s\n    username: u-%s\n    password: p\n    namespaces: [%s]\n' "$1" "$1" "$1" "$2"
}
{ echo 'raas:'; echo '  tenantConnections:'; tenant acme 'ns-a, ns-b'; echo '    intentHash: "off"'; echo '    keyProof: "off"'; tenant globex ns-c; } > "$OUT/tenants.yml"
ytt -f "$PAYLOAD" "${CONN[@]}" -v raas.connection.username=u -v raas.connection.password=p \
  --data-values-file "$OUT/tenants.yml" > "$OUT/tenants.yaml"
{ echo 'raas:'; echo '  tenantConnections:'; tenant acme 'ns-a, ns-b'; tenant globex 'ns-c, ns-b'; } > "$OUT/tenants-twice.yml"
refused "tenant connections: a namespace in two tenants" "is listed in more than one tenant connection" \
  "${CONN[@]}" --data-values-file "$OUT/tenants-twice.yml"
{ echo 'raas:'; echo '  tenantConnections:'; tenant acme ns-a; tenant acme ns-c; } > "$OUT/tenants-dup.yml"
refused "tenant connections: a name used twice" "names must be unique" "${CONN[@]}" --data-values-file "$OUT/tenants-dup.yml"
{ echo 'raas:'; echo '  tenantConnections:'; tenant acme 'ns-a ns-b'; } > "$OUT/tenants-spaces.yml"
refused "tenant connections: namespaces split by spaces" "is not a namespace name" \
  "${CONN[@]}" --data-values-file "$OUT/tenants-spaces.yml"
{ echo 'raas:'; echo '  tenantConnections:'; tenant acme ns-a; echo '    intentHash: "true"'; } > "$OUT/tenants-ih.yml"
refused "intent hash: a tenant's switch value" "intentHash must be v2 or off" \
  "${CONN[@]}" --data-values-file "$OUT/tenants-ih.yml"
{ echo 'raas:'; echo '  tenantConnections:'; tenant acme 'Ns-A'; } > "$OUT/tenants-case.yml"
refused "tenant connections: a namespace in upper case" "is not a namespace name" \
  "${CONN[@]}" --data-values-file "$OUT/tenants-case.yml"
{ echo 'raas:'; echo '  tenantConnections:'; tenant acme ''; } > "$OUT/tenants-empty.yml"
refused "tenant connections: a tenant without namespaces" "needs url, masterID, username, password and namespaces" \
  "${CONN[@]}" --data-values-file "$OUT/tenants-empty.yml"
{ echo 'raas:'; echo '  tenantConnections:'; tenant Acme_1 ns-a; } > "$OUT/tenants-name.yml"
refused "tenant connections: a name that is no DNS label" "name must be a DNS label" "${CONN[@]}" --data-values-file "$OUT/tenants-name.yml"
printf 'regions:\n- name: r1\n  supervisors:\n  - s1\n  configuration:\n    raasURL: https://raas.example\n    raasMasterID: m\n    raasUsername: u\n    raasPassword: p\n    tenantConnections:\n' > "$OUT/api-tenants.yml"
tenant acme ns-a | sed 's/^/  /' >> "$OUT/api-tenants.yml"
ytt -f config/vcf-service/config --data-values-file "$OUT/api-tenants.yml" -f dist/deps.yml \
  | python3 -c 'import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("kind") == "Secret": print(d["stringData"]["values"]); break' > "$OUT/api-tenants-values.yaml"
ytt -f "$PAYLOAD" --data-values-file "$OUT/api-tenants-values.yaml" > "$OUT/api-tenants.yaml"
agent_tenant() {
  printf '  - name: %s\n    url: https://raas.fleet\n    masterID: master-%s\n    namespaces: [%s]\n' "$1" "$1" "$2"
  shift 2
  for kv in "$@"; do printf '    %s\n' "$kv"; done
}
{ echo 'raas:'; echo '  tenantConnections:'; agent_tenant acme ns-a 'vaultSecretPath: kv/data/tenants/acme'; } > "$OUT/vault-tenants.yml"
ytt -f "$PAYLOAD" "${CONN[@]}" "${VAULT[@]}" --data-values-file "$OUT/vault-tenants.yml" > "$OUT/vault-tenants.yaml"
{ echo 'raas:'; echo '  tenantConnections:'; agent_tenant acme ns-a 'cyberarkUsernamePath: tenants/acme/username' \
  'cyberarkPasswordPath: tenants/acme/password'; } > "$OUT/cyberark-tenants.yml"
ytt -f "$PAYLOAD" "${CONN[@]}" "${CYBERARK[@]}" --data-values-file "$OUT/cyberark-tenants.yml" > "$OUT/cyberark-tenants.yaml"
{ echo 'raas:'; echo '  tenantConnections:'; agent_tenant acme ns-a 'vaultSecretPath: kv/data/tenants/acme' 'username: u' 'password: p'; } > "$OUT/agent-tenant-pw.yml"
refused "tenant credentials: a password in the values beside the agent" "username and password must be empty" \
  "${CONN[@]}" "${VAULT[@]}" --data-values-file "$OUT/agent-tenant-pw.yml"
{ echo 'raas:'; echo '  tenantConnections:'; agent_tenant acme ns-a; } > "$OUT/agent-tenant-nopath.yml"
refused "tenant credentials: a Vault tenant without its secret path" "vaultSecretPath is required" \
  "${CONN[@]}" "${VAULT[@]}" --data-values-file "$OUT/agent-tenant-nopath.yml"
refused "tenant credentials: a CyberArk tenant without its paths" "cyberarkUsernamePath and cyberarkPasswordPath are required" \
  "${CONN[@]}" "${CYBERARK[@]}" --data-values-file "$OUT/agent-tenant-nopath.yml"
{ echo 'raas:'; echo '  tenantConnections:'; agent_tenant acme ns-a 'vaultSecretPath: kv/data/tenants/acme' 'username: u' 'password: p'; } > "$OUT/noagent-tenant-path.yml"
refused "tenant credentials: a vault path without an agent" "paths need raas.credentialProvider" \
  "${CONN[@]}" --data-values-file "$OUT/noagent-tenant-path.yml"

python3 - "$OUT" <<'PY'
import sys, yaml, os
out = sys.argv[1]
def load(name):
    return [d for d in yaml.safe_load_all(open(os.path.join(out, name))) if d]
def cluster_secret_rules(docs):
    return [r for d in docs if d["kind"] == "ClusterRole"
            for r in d["rules"] if "secrets" in r.get("resources", [])]
def find(docs, kind, name=None):
    return [d for d in docs if d["kind"] == kind and (name is None or d["metadata"]["name"] == name)]
def args(docs):
    return find(docs, "Deployment")[0]["spec"]["template"]["spec"]["containers"][0]["args"]
fails = []
def check(cond, msg):
    print(("ok   " if cond else "FAIL ") + msg)
    if not cond: fails.append(msg)

m1, m2, m3, vs = load("mode1.yaml"), load("mode2.yaml"), load("mode3.yaml"), load("vcfservice.yaml")
check(len(cluster_secret_rules(m1)) == 2, "mode 1: both ClusterRoles keep the tenant Secret read")
check(all(r["verbs"] == ["get"] for r in cluster_secret_rules(m1)), "mode 1: the tenant Secret read is get only")
check(not find(m1, "Secret", "raas-connection"), "mode 1: no connection Secret without install values")
for name, docs in (("mode 2", m2), ("mode 3", m3)):
    check(not cluster_secret_rules(docs), name + ": no ClusterRole grants any Secret access")
    check(bool(find(docs, "Secret", "raas-connection")), name + ": the connection Secret is rendered")
for name, docs in (("mode 1", m1), ("mode 2", m2), ("mode 3", m3)):
    role = find(docs, "Role", "vcf-salt-operator-connection-reader")
    check(bool(role) and role[0]["rules"][0].get("resourceNames") == ["raas-connection"],
          name + ": the own-namespace Role reads the connection Secret only")
    check(bool(find(docs, "ConfigMap", "vcf-salt-operator-ready")), name + ": the ready ConfigMap is rendered")
    check(not any("leases" in r.get("resources", []) for d in find(docs, "ClusterRole") for r in d["rules"]),
          name + ": no ClusterRole grants leases")
    lease = [d for d in find(docs, "Role") if any("leases" in r.get("resources", []) for r in d["rules"])]
    bound = [s["name"] for b in find(docs, "RoleBinding") if lease and b["roleRef"]["name"] == lease[0]["metadata"]["name"]
             for s in b["subjects"]]
    check(len(lease) == 1 and lease[0]["metadata"]["namespace"] == find(docs, "Deployment")[0]["metadata"]["namespace"]
          and bound == ["controller-manager"], name + ": the manager alone holds leases, in its own namespace")
    check("--default-connection-secret=raas-connection" in args(docs), name + ": the manager gets the connection flag")
pre = load("preseed.yaml")
pre_rules = [(d["metadata"]["name"], r["verbs"]) for d in find(pre, "ClusterRole")
             for r in d["rules"] if "secrets" in r.get("resources", [])]
check(pre_rules == [("vcf-salt-operator-manager", ["create", "update", "patch"])],
      "preseed: only the manager may create, update and patch Secrets, and nothing reads them")
check(not any(set(r["verbs"]) & {"create", "update", "patch"}
              for docs in (m1, m2, m3) for r in cluster_secret_rules(docs)),
      "modes 1 to 3: no Secret write without preseedKeys")
m3p = [(d["metadata"]["name"], r["verbs"]) for d in find(load("mode3-preseed.yaml"), "ClusterRole")
       for r in d["rules"] if "secrets" in r.get("resources", [])]
check(m3p == [("vcf-salt-operator-manager", ["create", "update", "patch"])],
      "mode 3: preseedKeys from the install form reaches the manager's Secret write, still no read")
check("--enrol-namespaces=team-alpha" in args(m3), "mode 3: enrolment reaches the manager")
check("--enrol-key-acceptance=preseed" in args(m1), "mode 1: enrolled namespaces default to preseed")
check("--enrol-key-acceptance=discovery" in args(m3), "mode 3: discovery stays selectable from the install form")
api = yaml.safe_load(open(os.path.join(out, "api-provider-values.yaml")))
check(api["enrolment"]["keyAcceptance"] == "preseed" and api["rbac"]["restrictWrites"] is True,
      "VCF Service: values left out default to preseed and the write policy")
bare = [d for d in yaml.safe_load_all(open(os.path.join(out, "form-bare.yaml"))) if d]
bare_text = yaml.safe_dump(bare)
check("enrolKeyAcceptance: preseed" in bare_text and "restrictWrites: true" in bare_text,
      "VCF Service form: a new install's form starts at preseed and the write policy")
m5 = load("mode5.yaml")
check("--enrol-key-acceptance=preseed" in args(m5), "mode 5: enrolKeyAcceptance from the install form reaches the manager")
m5r = [(d["metadata"]["name"], r["verbs"]) for d in find(m5, "ClusterRole")
       for r in d["rules"] if "secrets" in r.get("resources", [])]
check(m5r == [("vcf-salt-operator-manager", ["create", "update", "patch"])],
      "mode 5: preseed enrolment grants the manager's Secret write without preseedKeys, still no read")
check(not any(set(r["verbs"]) & {"create", "update", "patch"}
              for r in cluster_secret_rules(load("preseed-not-enrolled.yaml"))),
      "preseed key acceptance with no namespace enrolled grants no Secret write")
check(any("namespaces" in r.get("resources", []) for d in find(m3, "ClusterRole") for r in d["rules"]),
      "mode 3: enrolment adds the namespace read")
check(not any("namespaces" in r.get("resources", []) for d in find(m1, "ClusterRole") for r in d["rules"]),
      "mode 1: no namespace read without enrolment")
def scavenger_args(docs):
    return find(docs, "CronJob")[0]["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]["args"]
check(not any(a.startswith("--exclude-minions") for a in scavenger_args(m1)), "mode 1: no scavenger exclusion by default")
check("--exclude-minions=saltmaster" in scavenger_args(m3), "mode 3: the scavenger exclusion reaches the scavenger")
for label, docs in (("mode 1", m1), ("mode 3", m3)):
    job = find(docs, "CronJob")[0]["spec"]["jobTemplate"]["spec"]
    check(job.get("backoffLimit") == 1 and job["template"]["spec"]["restartPolicy"] == "Never",
          label + ": a failed scavenger run retries once and keeps its pods for the logs")
def role_verbs(docs, name, resource):
    return sorted({v for d in find(docs, "ClusterRole", name) for r in d["rules"]
                   if resource in r.get("resources", []) for v in r["verbs"]})
for label, docs in (("mode 1", m1), ("mode 3", m3)):
    check([d["metadata"]["name"] for d in find(docs, "CustomResourceDefinition")]
          == ["saltkeyconfigs.salt.vcf.io", "saltminions.salt.vcf.io"], label + ": both CRDs ship")
    check(role_verbs(docs, "vcf-salt-operator-manager", "saltminions") == ["create", "delete", "get", "list", "watch"]
          and role_verbs(docs, "vcf-salt-operator-manager", "saltminions/status") == ["get", "patch"],
          label + ": the operator manages SaltMinions and their status")
    check(role_verbs(docs, "vcf-salt-operator-scavenger", "saltminions") == ["get", "list", "watch"]
          and not role_verbs(docs, "vcf-salt-operator-scavenger", "virtualmachines"),
          label + ": the scavenger reads SaltMinions, not VirtualMachines")
ss = find(vs, "SupervisorService")
check(len(ss) == 1 and ss[0]["spec"]["package"] is not None, "VCF Service: one SupervisorService with its Package")
check(ss and ss[0]["spec"]["readyConditions"][0]["supervisorSelector"]["name"] == "vcf-salt-operator-ready",
      "VCF Service: the ready condition reads the payload's ConfigMap")
pkg = [d for d in yaml.safe_load_all(open("config/vcf-service/package.yml")) if d and d["kind"] == "Package"][0]
fields = set(pkg["spec"]["valuesSchema"]["openAPIv3"]["properties"]["regions"]["items"]
             ["properties"]["configuration"]["properties"])
for shape in ("bare", "nested"):
    form = load("form-" + shape + ".yaml")[0]["regions"]
    check(len(form) == 1 and form[0]["supervisors"] == ["s1"],
          "install form, " + shape + " inventory: the region and its Supervisor carry over")
    check(bool(form) and set(form[0]["configuration"]) == fields,
          "install form, " + shape + " inventory: every schema field is offered")
entered = yaml.safe_load(open("config/vcf-service/.values/render.yml"))["regions"][0]["configuration"]
kept = load("form-entered.yaml")[0]["regions"][0]["configuration"]
check(kept == entered, "install form: the values the provider entered are kept")
typed = load("form-values.yaml")[0]["regions"][0]["configuration"]
check(typed["raasMasterID"] == "from-form" and typed["enrolKeyAcceptance"] == "preseed",
      "install form: values typed into the form under data.values.values are kept")
sent = yaml.safe_load(find(load("vcfservice-form.yaml"), "Secret")[0]["stringData"]["values"])
check(sent["raas"]["connection"]["masterID"] == "from-form" and sent["enrolment"]["keyAcceptance"] == "preseed",
      "VCF Service: values typed into the form reach the Supervisor values Secret")
tenant_form = pkg["spec"]["valuesSchema"]["openAPIv3"]["properties"]["regions"]["items"]["properties"]["configuration"][
    "properties"].get("tenantConnections", {})
tprops = tenant_form.get("items", {}).get("properties", {})
check(tenant_form.get("type") == "array" and tprops.get("password", {}).get("format") == "password"
      and tprops.get("namespaces", {}).get("type") == "array"
      and {"name", "url", "masterID", "username", "masterPublicKey", "intentHash", "keyProof", "vaultSecretPath",
           "cyberarkUsernamePath", "cyberarkPasswordPath"} <= set(tprops),
      "install form: tenant connections are a list with every field, the password masked")
tkept = load("form-tenants.yaml")[0]["regions"][0]["configuration"]["tenantConnections"]
check(len(tkept) == 1 and tkept[0]["name"] == "acme" and tkept[0]["namespaces"] == ["ns-a"],
      "install form: tenant connections typed into the form are kept")
tsent = yaml.safe_load(find(load("vcfservice-form-tenants.yaml"), "Secret")[0]["stringData"]["values"])
check([t["masterID"] for t in tsent["raas"]["tenantConnections"]] == ["master-acme"],
      "VCF Service: tenant connections typed into the form reach the Supervisor values Secret")

def pod(docs, kind):
    d = find(docs, kind)[0]["spec"]
    return d["template"] if kind == "Deployment" else d["jobTemplate"]["spec"]["template"]
def mounts_of(container, volume):
    return [m for m in container.get("volumeMounts", []) if m["name"] == volume]
check(not any(len(pod(docs, "Deployment")["spec"]["containers"]) > 1 or pod(docs, "CronJob")["spec"].get("initContainers")
              for docs in (m1, m2, m3)), "modes 1 to 3: no credential agent without a provider")
check(not any("automountServiceAccountToken" in pod(docs, k)["spec"] for docs in (m1, m2, m3) for k in ("Deployment", "CronJob")),
      "modes 1 to 3: the API token is mounted as before without a provider")
check(not any(a.startswith("--default-credential-file") for docs in (m1, m2, m3) for a in args(docs)),
      "modes 1 to 3: no credential file flag without a provider")
schema_cp = set(pkg_ss_cp := [x for x in yaml.safe_load_all(open("config/supervisor-service/package/package.yaml")) if x][0]
               ["spec"]["valuesSchema"]["openAPIv3"]["properties"]["raas"]["properties"]["credentialProvider"]["properties"])
bundle_cp = yaml.safe_load(open("config/supervisor-service/bundle/config/values.yaml"))["raas"]["credentialProvider"]
check(schema_cp == set(bundle_cp), "credential provider: the package schema offers every bundle value")
for name in ("cyberark", "vault", "vault-k8s"):
    docs = load(name + ".yaml")
    label = "credential provider " + name + ": "
    conn = find(docs, "Secret", "raas-connection")
    check(bool(conn) and set(conn[0]["stringData"]) == {"url", "masterID", "skipTLSVerify", "intentHash", "keyProof"},
          label + "the connection Secret holds no username or password")
    for kind, flag_list, agents_key in (("Deployment", args(docs), "containers"),
                                       ("CronJob", scavenger_args(docs), "initContainers")):
        spec = pod(docs, kind)["spec"]
        main = spec["containers"][0]
        agents = spec["containers"][1:] if kind == "Deployment" else spec.get("initContainers", [])
        where = label + kind + ": "
        check("--default-credential-file=/var/run/raas/credential.json" in flag_list, where + "the credential file flag is set")
        check(len(agents) == 1 and "@sha256:" in agents[0]["image"], where + "one agent, its image pinned by digest")
        vols = {v["name"]: v for v in spec["volumes"]}
        cred = vols.get("raas-credential", {}).get("emptyDir", {})
        check(cred.get("medium") == "Memory" and cred.get("sizeLimit"), where + "the credential volume is memory only with a size limit")
        check(mounts_of(main, "raas-credential") and all(m.get("readOnly") for m in mounts_of(main, "raas-credential")),
              where + main["name"] + " mounts the credential read-only")
        check(not mounts_of(main, "agent-token") and not mounts_of(main, "agent-state") and not mounts_of(main, "agent-status"),
              where + main["name"] + " sees neither the agent token nor the agent state")
        tok = vols.get("agent-token", {}).get("projected", {}).get("sources", [{}])[0].get("serviceAccountToken", {})
        check(tok.get("audience") == "vcf-salt-operator" and tok.get("expirationSeconds") == 600,
              where + "the agent token has its own audience and lasts 10 minutes")
        check(spec.get("automountServiceAccountToken") is False
              and mounts_of(main, "kube-api-access") and all(m.get("readOnly") for m in mounts_of(main, "kube-api-access"))
              and not any(mounts_of(a, "kube-api-access") for a in agents),
              where + "only " + main["name"] + " gets a Kubernetes API token, the agent gets none")
        check(all(a["resources"]["limits"]["memory"] == "128Mi" for a in agents), where + "the agent has the injector's 128Mi memory limit")
        sc = spec["securityContext"]
        check(sc.get("runAsUser") == 65532 and sc.get("fsGroup") == 65532, where + "both containers share one non-root user")
        for c in [main] + agents:
            csc = c["securityContext"]
            check(csc.get("readOnlyRootFilesystem") and csc.get("allowPrivilegeEscalation") is False
                  and csc.get("capabilities", {}).get("drop") == ["ALL"],
                  where + c["name"] + " keeps the hardened container settings")
    cms = find(docs, "ConfigMap", "vcf-salt-operator-vault-agent")
    if name == "cyberark":
        ann = pod(docs, "Deployment")["metadata"]["annotations"]
        check(ann.get("conjur.org/secret-file-permissions.raas") == "-rw-r-----" and ann.get("conjur.org/secret-file-format.raas") == "json",
              label + "the file is JSON and readable by owner and group only")
        check(ann.get("conjur.org/container-mode") == "sidecar" and ann.get("conjur.org/secrets-refresh-enabled") == "true",
              label + "the operator's agent is a sidecar that refreshes")
        check(pod(docs, "CronJob")["metadata"]["annotations"].get("conjur.org/container-mode") == "init",
              label + "the scavenger's agent fetches once")
        env = {e["name"]: e.get("value") for e in pod(docs, "Deployment")["spec"]["containers"][1]["env"]}
        check(env.get("CONJUR_AUTHN_URL") == "https://conjur.example/authn-jwt/vcf", label + "the JWT authenticator URL is built from the values")
        check(not cms, label + "no Vault configuration")
    else:
        hcl, once = cms[0]["data"]["agent.hcl"], cms[0]["data"]["agent-init.hcl"]
        check("sink" not in hcl and "sink" not in once, label + "no token sink, the Vault token stays in the agent's memory")
        check('perms = "0440"' in hcl and "error_on_missing_key = true" in hcl, label + "the file is read-only for owner and group")
        check("exit_after_auth = true" in once and "exit_after_auth" not in hcl, label + "the scavenger's agent fetches once, the operator's keeps running")
        check("exit_on_retry_failure = true" in hcl and "exit_on_retry_failure = true" in once,
              label + "a failing render stops the agent, as the Vault injector defaults")
        if name == "vault":
            check('type = "jwt"' in hcl and "remove_jwt_after_reading = false" in hcl and 'namespace = "platform"' in hcl,
                  label + "JWT auth keeps the projected token and uses the Enterprise namespace")
            check("index .Data.data" in hcl and "ca_cert" not in hcl, label + "KV version 2 and the image trust store")
            check("tls_server_name" not in hcl and "tls_server_name" not in once, label + "no TLS server name unless given")
        else:
            check('type = "kubernetes"' in hcl and "token_path" in hcl, label + "Kubernetes auth reads the projected token")
            check("index .Data \\\"username\\\"" in hcl and "ca.crt" in cms[0]["data"]
                  and 'ca_cert = "/vault/config/ca.crt"' in hcl and 'ca_cert = "/vault/config/ca.crt"' in once,
                  label + "KV version 1 and the given CA, used by both agents")
            check('tls_server_name = "vault.internal"' in hcl and 'tls_server_name = "vault.internal"' in once,
                  label + "the given TLS server name, used by both agents")
for case, label in (("api-provider", "the API values"), ("api-provider-edited", "the API values after a form Edit")):
    docs = load(case + ".yaml")
    hcl = find(docs, "ConfigMap", "vcf-salt-operator-vault-agent")
    check(bool(hcl) and 'role = "vcf-salt"' in hcl[0]["data"]["agent.hcl"]
          and "--default-credential-file=/var/run/raas/credential.json" in args(docs),
          "VCF Service: a credentialProvider in " + label + " reaches the operator")
check(yaml.safe_load(open(os.path.join(out, "api-provider-edited-values.yaml")))["raas"]["connection"]["masterID"] == "from-form",
      "VCF Service: the form Edit still wins for the form's own fields")
check(not any("credentialProvider" in yaml.safe_load(open(os.path.join(out, f)))["raas"]
              for f in ("mode3-values.yaml", "mode5-values.yaml")),
      "VCF Service: no credentialProvider is sent when none was given")
ca = open(os.path.join(out, "ca.pem")).read()
for name, docs in (("install values", load("ca.yaml")), ("VCF Service form", load("vcfservice-ca.yaml"))):
    conn = find(docs, "Secret", "raas-connection")
    check(bool(conn) and conn[0]["stringData"].get("caBundle") == ca and conn[0]["stringData"]["skipTLSVerify"] == "false",
          "CA bundle from the " + name + ": the connection Secret carries it with TLS verification on")
check(not any("caBundle" in find(docs, "Secret", "raas-connection")[0]["stringData"] for docs in (m2, m3)),
      "CA bundle: no caBundle key in the connection Secret when none was given")
mpub = open(os.path.join(out, "master.pub")).read()
for name, docs in (("install values", load("ca.yaml")), ("VCF Service form", load("vcfservice-ca.yaml"))):
    conn = find(docs, "Secret", "raas-connection")
    check(bool(conn) and conn[0]["stringData"].get("masterPublicKey") == mpub,
          "master key from the " + name + ": the connection Secret carries it unchanged")
check(not any("masterPublicKey" in find(docs, "Secret", "raas-connection")[0]["stringData"] for docs in (m2, m3)),
      "master key: no masterPublicKey key in the connection Secret when none was given")
check("raasMasterPublicKey" in fields, "master key: the VCF Service form schema offers raasMasterPublicKey")
for name, docs in (("install values", load("ca.yaml")), ("VCF Service form", load("vcfservice-ca.yaml"))):
    conn = find(docs, "Secret", "raas-connection")
    check(bool(conn) and conn[0]["stringData"].get("intentHash") == "off",
          "intent hash from the " + name + ": the connection Secret carries off when it is switched off")
check(all(find(docs, "Secret", "raas-connection")[0]["stringData"].get("intentHash") == "v2" for docs in (m2, m3)),
      "intent hash: the connection Secret carries v2 when none was given, so the check is on by default")
check("raasIntentHash" in fields, "intent hash: the VCF Service form schema offers raasIntentHash")
for name, docs in (("install values", load("ca.yaml")), ("VCF Service form", load("vcfservice-ca.yaml"))):
    conn = find(docs, "Secret", "raas-connection")
    check(bool(conn) and conn[0]["stringData"].get("keyProof") == "off",
          "key proof from the " + name + ": the connection Secret carries off when it is switched off")
check(all(find(docs, "Secret", "raas-connection")[0]["stringData"].get("keyProof") == "on" for docs in (m2, m3)),
      "key proof: the connection Secret carries on when none was given")
check("raasKeyProof" in fields, "key proof: the VCF Service form schema offers raasKeyProof")
schema_conn = set([x for x in yaml.safe_load_all(open("config/supervisor-service/package/package.yaml")) if x][0]
                  ["spec"]["valuesSchema"]["openAPIv3"]["properties"]["raas"]["properties"]["connection"]["properties"])
bundle_conn = yaml.safe_load(open("config/supervisor-service/bundle/config/values.yaml"))["raas"]["connection"]
check(schema_conn == set(bundle_conn), "connection: the package schema offers every bundle value")
policy = "ValidatingAdmissionPolicy"
check(all(find(docs, policy) and find(docs, policy + "Binding") for docs in (m1, m2)),
      "write policy: installed by default")
check(not any(find(docs, policy) or find(docs, policy + "Binding") for docs in (m3, vs)),
      "write policy: left out when the install form sets restrictWrites false")
rp = find(load("restrict.yaml"), policy, "vcf-salt-operator-writes")
rb = find(load("restrict.yaml"), policy + "Binding", "vcf-salt-operator-writes")
check(bool(rp) and rp[0]["spec"]["matchConditions"][0]["expression"]
      == "request.userInfo.username == 'system:serviceaccount:svc-salt-x:controller-manager'",
      "write policy: it binds to the operator's service account in the install namespace only")
check(bool(rb) and rb[0]["spec"]["validationActions"] == ["Deny"] and rp[0]["spec"]["failurePolicy"] == "Fail",
      "write policy: it denies, and fails closed")
check(bool(find(load("mode3-restrict.yaml"), policy, "vcf-salt-operator-writes")),
      "write policy: the VCF Service form's restrictWrites reaches the payload")
check(all("--minion-key-bits=3072" in args(d) for d in (m1, m2, m3)), "key size: every install mode defaults to 3072 bits")
check("--minion-key-bits=4096" in args(load("mode3-restrict.yaml")), "key size: the VCF Service form's minionKeyBits reaches the payload")
schema_rbac = set([x for x in yaml.safe_load_all(open("config/supervisor-service/package/package.yaml")) if x][0]
                  ["spec"]["valuesSchema"]["openAPIv3"]["properties"]["rbac"]["properties"])
check(schema_rbac == set(yaml.safe_load(open("config/supervisor-service/bundle/config/values.yaml"))["rbac"]),
      "rbac: the package schema offers every bundle value")
pkg = [x for x in yaml.safe_load_all(open("config/supervisor-service/package/package.yaml")) if x][0]["spec"]["valuesSchema"]["openAPIv3"]["properties"]
bundle = yaml.safe_load(open("config/supervisor-service/bundle/config/values.yaml"))
check(pkg["enrolment"]["properties"]["keyAcceptance"]["default"] == bundle["enrolment"]["keyAcceptance"] == "preseed"
      and pkg["rbac"]["properties"]["restrictWrites"]["default"] is bundle["rbac"]["restrictWrites"] is True,
      "defaults: the Supervisor Service package schema shows the bundle's preseed and write policy defaults")
tn = load("tenants.yaml")
acme = find(tn, "Secret", "raas-connection-acme")
check(bool(acme) and acme[0]["stringData"]["namespaces"] == "ns-a,ns-b" and acme[0]["stringData"]["masterID"] == "master-acme"
      and acme[0]["stringData"]["username"] == "u-acme" and bool(find(tn, "Secret", "raas-connection-globex")),
      "tenant connections: one Secret per tenant, with its namespaces and account")
check(bool(acme) and acme[0]["stringData"].get("intentHash") == "off"
      and find(tn, "Secret", "raas-connection-globex")[0]["stringData"].get("intentHash") == "v2",
      "tenant connections: each tenant Secret carries its own intentHash, v2 when not given")
check(bool(acme) and acme[0]["stringData"].get("keyProof") == "off"
      and find(tn, "Secret", "raas-connection-globex")[0]["stringData"].get("keyProof") == "on",
      "tenant connections: each tenant Secret carries its own keyProof, on when not given")
role = find(tn, "Role", "vcf-salt-operator-connection-reader")
check(bool(role) and role[0]["rules"][0]["resourceNames"]
      == ["raas-connection", "raas-connection-acme", "raas-connection-globex"],
      "tenant connections: the Role reads each tenant Secret by name, and nothing else")
flag = "--tenant-connection-secrets=raas-connection-acme,raas-connection-globex"
check(flag in args(tn) and flag in scavenger_args(tn), "tenant connections: the manager and the scavenger get the flag")
check(not any(a.startswith("--tenant-connection-secrets") for d in (m1, m2, m3) for a in args(d) + scavenger_args(d)),
      "tenant connections: no flag without tenants")
check(not any(find(d, "Secret", n) for d in (m1, m2, m3) for n in ("raas-connection-acme",)),
      "tenant connections: no tenant Secret without tenants")
at = load("api-tenants.yaml")
check(bool(find(at, "Secret", "raas-connection-acme")) and any(a.startswith("--tenant-connection-secrets=") for a in args(at)),
      "tenant connections: the VCF Service region configuration reaches the payload")
item = pkg["raas"]["properties"]["tenantConnections"]["items"]["properties"]
check(set(item) == {"name", "url", "masterID", "username", "password", "insecureSkipVerify", "caBundle",
                    "masterPublicKey", "intentHash", "keyProof", "namespaces", "vaultSecretPath", "cyberarkUsernamePath",
                    "cyberarkPasswordPath"}
      and bundle["raas"]["tenantConnections"] == [],
      "tenant connections: the package schema offers every field, and the bundle default is none")
for label, name in (("vault", "vault-tenants.yaml"), ("cyberark", "cyberark-tenants.yaml")):
    docs = load(name)
    sec = find(docs, "Secret", "raas-connection-acme")
    check(bool(sec) and sec[0]["stringData"].get("credentialFile") == "/var/run/raas/tenant-acme.json"
          and "username" not in sec[0]["stringData"] and "password" not in sec[0]["stringData"],
          "tenant credentials " + label + ": the tenant Secret names the agent's file and holds no username or password")
vcm = find(load("vault-tenants.yaml"), "ConfigMap", "vcf-salt-operator-vault-agent")
check(bool(vcm) and all('destination = "/var/run/raas/tenant-acme.json"' in vcm[0]["data"][f]
                        and "kv/data/tenants/acme" in vcm[0]["data"][f] for f in ("agent.hcl", "agent-init.hcl")),
      "tenant credentials vault: both agent configs render the tenant's file from its path")
ct = load("cyberark-tenants.yaml")
for kind in ("Deployment", "CronJob"):
    meta = pod(ct, kind)["metadata"].get("annotations", {})
    check(meta.get("conjur.org/secret-file-path.tenant-acme") == "./tenant-acme.json"
          and "tenants/acme/password" in meta.get("conjur.org/conjur-secrets.tenant-acme", ""),
          "tenant credentials cyberark: the " + kind + " agent writes the tenant's file from its paths")
item = pkg["raas"]["properties"]["tenantConnections"]["items"]["properties"]
check({"vaultSecretPath", "cyberarkUsernamePath", "cyberarkPasswordPath"} <= set(item),
      "tenant credentials: the package schema offers the agent paths")
form = open("config/vcf-service/package.yml").read()
check("enum: [discovery, preseed]\n                    default: preseed" in form
      and "Set false only where the Supervisor refuses the policy.\n                    default: true" in form,
      "defaults: the VCF Service form offers preseed and the write policy")
sys.exit(1 if fails else 0)
PY
exit $RENDER_FAILS
