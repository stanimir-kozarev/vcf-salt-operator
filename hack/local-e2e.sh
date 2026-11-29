#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=vso-e2e
CTX=kind-$CLUSTER
REGISTRY=vso-e2e-registry
REGISTRY_HOST_PORT=5051
KAPP_CONTROLLER_VERSION=v0.60.9
MINION_IMAGE=localhost/vso-e2e-minion:3008.3
PKG_NS=vmware-system-supervisor-services
WORK=dist/local-e2e
export KIND_EXPERIMENTAL_PROVIDER=podman

k() { kubectl --context "$CTX" "$@"; }
log() { printf '\n== %s\n' "$*"; }
FAILS=0
pass() { printf 'ok   %s\n' "$*"; }
fail() { printf 'FAIL %s\n' "$*"; FAILS=$((FAILS + 1)); }

wait_for() {
  local timeout=$1 desc=$2; shift 2
  local start=$SECONDS
  until "$@" >/dev/null 2>&1; do
    if ((SECONDS - start >= timeout)); then return 1; fi
    sleep 5
  done
  echo "   $desc after $((SECONDS - start))s"
}

up() {
  mkdir -p "$WORK/certs"
  if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
    cat > "$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: $CLUSTER
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
EOF
    kind create cluster --config "$WORK/kind.yaml"
  fi

  if [ ! -f "$WORK/certs/tls.crt" ]; then
    openssl req -x509 -newkey rsa:2048 -nodes -days 30 -keyout "$WORK/certs/tls.key" \
      -out "$WORK/certs/tls.crt" -subj "/CN=$REGISTRY" \
      -addext "subjectAltName=DNS:$REGISTRY,DNS:localhost,IP:127.0.0.1" 2>/dev/null
  fi
  podman rm -f "$REGISTRY" >/dev/null 2>&1 || true
  podman create --name "$REGISTRY" --network kind -p "$REGISTRY_HOST_PORT:5000" \
    -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/tls.crt \
    -e REGISTRY_HTTP_TLS_KEY=/certs/tls.key docker.io/library/registry:2 >/dev/null
  podman cp "$WORK/certs" "$REGISTRY:/certs"
  podman start "$REGISTRY" >/dev/null
  podman exec "$CLUSTER-control-plane" sh -c "mkdir -p /etc/containerd/certs.d/$REGISTRY:5000 && \
    printf '[host.\"https://$REGISTRY:5000\"]\n  skip_verify = true\n' > /etc/containerd/certs.d/$REGISTRY:5000/hosts.toml"

  k apply -f "https://github.com/carvel-dev/kapp-controller/releases/download/$KAPP_CONTROLLER_VERSION/release.yml" >/dev/null
  k -n kapp-controller create secret generic kapp-controller-config \
    --from-literal=dangerousSkipTLSVerify="$REGISTRY:5000" --dry-run=client -o yaml | k apply -f - >/dev/null
  k -n kapp-controller rollout restart deploy/kapp-controller >/dev/null
  k -n kapp-controller rollout status deploy/kapp-controller --timeout=300s
  k apply -f config/test/virtualmachine-crd.yaml >/dev/null
  k create namespace "$PKG_NS" --dry-run=client -o yaml | k apply -f - >/dev/null
  cat <<EOF | k apply -f - >/dev/null
apiVersion: v1
kind: ServiceAccount
metadata: {name: vso-e2e-installer, namespace: $PKG_NS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: vso-e2e-installer}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: cluster-admin}
subjects: [{kind: ServiceAccount, name: vso-e2e-installer, namespace: $PKG_NS}]
EOF

  podman build -q -t "$MINION_IMAGE" -f hack/local-e2e/Containerfile.minion hack/local-e2e >/dev/null
  echo "Local e2e rig is up: cluster $CLUSTER, registry localhost:$REGISTRY_HOST_PORT"
}

down() {
  podman ps -a --format '{{.Names}}' | grep '^vso-e2e-vm-' | xargs -r podman rm -f >/dev/null
  podman rm -f "$REGISTRY" >/dev/null 2>&1 || true
  kind delete cluster --name "$CLUSTER"
}

load_package() {
  local tar="dist/vcf-salt-operator-payload-$VERSION.tar"
  [ -f "$tar" ] || { echo "missing $tar, run make lab-build VERSION=$VERSION first" >&2; exit 1; }
  make -s vcf-service-deps VERSION="$VERSION" >/dev/null
  imgpkg copy --tar "$tar" --to-repo "localhost:$REGISTRY_HOST_PORT/vcf-salt-operator-bundle" \
    --registry-verify-certs=false >/dev/null
  local digest
  digest=$(awk '/image:/ {print $2}' dist/supervisor-bundle.lock.yml | sed 's/.*@//')
  sed -e "s#image: .*vcf-salt-operator-bundle[@:].*#image: $REGISTRY:5000/vcf-salt-operator-bundle@$digest#" \
    dist/ss-package/package.yaml | k apply -f - >/dev/null
  k apply -f dist/ss-package/package-metadata.yaml >/dev/null
}

install_payload() {
  local values_file=$1 values_secret
  values_secret="vso-e2e-values-$(shasum -a 256 "$values_file" | cut -c1-10)"
  k -n "$PKG_NS" create secret generic "$values_secret" --from-file=values.yaml="$values_file" \
    --dry-run=client -o yaml | k apply -f - >/dev/null
  cat <<EOF | k apply -f - >/dev/null
apiVersion: packaging.carvel.dev/v1alpha1
kind: PackageInstall
metadata: {name: vcf-salt-operator, namespace: $PKG_NS}
spec:
  serviceAccountName: vso-e2e-installer
  packageRef:
    refName: vcf-salt-operator.salt.vcf.io
    versionSelection: {constraints: "$VERSION", prereleases: {}}
  values:
  - secretRef: {name: $values_secret}
EOF
  if k -n "$PKG_NS" wait pkgi/vcf-salt-operator --for=condition=ReconcileSucceeded --timeout=300s >/dev/null; then
    pass "payload installs through kapp-controller"
  else
    fail "payload installs through kapp-controller"
    k -n "$PKG_NS" get app vcf-salt-operator -o jsonpath='{.status.usefulErrorMessage}' | tail -20
    return 1
  fi
}

plant_live_record() {
  local ns=$1 name=e2e-uninstall uid
  python3 -c '
import json, sys
print(json.dumps({"apiVersion": "vmoperator.vmware.com/v1alpha4", "kind": "VirtualMachine",
    "metadata": {"name": sys.argv[2], "namespace": sys.argv[1]},
    "spec": {"className": "best-effort-small", "imageName": "vmi-e2e", "powerState": "PoweredOff"}}))' \
    "$ns" "$name" | k apply -f - >/dev/null
  uid=$(k -n "$ns" get virtualmachines.vmoperator.vmware.com "$name" -o jsonpath='{.metadata.uid}')
  python3 -c '
import json, sys
print(json.dumps({"apiVersion": "salt.vcf.io/v1alpha1", "kind": "SaltMinion",
    "metadata": {"name": sys.argv[2], "namespace": sys.argv[1], "labels": {"salt.vcf.io/vm-uid": sys.argv[3]}}}))' \
    "$ns" "$name" "$uid" | k apply -f - >/dev/null
}

uninstall_payload() {
  plant_live_record "$PKG_NS"
  k -n "$PKG_NS" delete pkgi vcf-salt-operator --wait=true --timeout=300s >/dev/null
  if k get crd saltkeyconfigs.salt.vcf.io >/dev/null 2>&1; then
    fail "uninstall removes the SaltKeyConfig CRD"
  else
    pass "uninstall removes the SaltKeyConfig CRD and with it every SaltKeyConfig"
  fi
  if wait_for 60 "SaltMinion CRD removed" sh -c "! kubectl --context '$CTX' get crd saltminions.salt.vcf.io >/dev/null 2>&1"; then
    pass "uninstall removes the SaltMinion CRD although a live VM still has its record"
  else
    fail "uninstall removes the SaltMinion CRD although a live VM still has its record"
  fi
  k -n "$PKG_NS" delete virtualmachines.vmoperator.vmware.com e2e-uninstall --ignore-not-found >/dev/null
}

skc_reason() {
  k -n "$1" get saltkeyconfig salt-config -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}' 2>/dev/null
}

skc_message() {
  k -n "$1" get saltkeyconfig salt-config -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}' 2>/dev/null
}
reason_is() { [ "$(skc_reason "$1")" = "$2" ]; }
skc_gone() { ! k -n "$1" get saltkeyconfig "$2" >/dev/null 2>&1; }

expect_reason() {
  local ns=$1 want=$2 desc=$3
  if wait_for 90 "$ns $want" reason_is "$ns" "$want"; then pass "$desc"
  else fail "$desc (reason $(skc_reason "$ns"))"; fi
}

legacy_namespace() {
  local ns=$1
  k create namespace "$ns" --dry-run=client -o yaml | k apply -f - >/dev/null
  cat <<EOF | k apply -f - >/dev/null
apiVersion: v1
kind: Secret
metadata: {name: raas-credentials, namespace: $ns}
stringData: {username: "$RAAS_USERNAME", password: "$RAAS_PASSWORD", caBundle: $CA_BUNDLE}
---
apiVersion: salt.vcf.io/v1alpha1
kind: SaltKeyConfig
metadata: {name: salt-config, namespace: $ns}
spec:
  raasURL: "$RAAS_URL"
  masterID: "$RAAS_MASTER_ID"
  credentialsSecret: raas-credentials
  skipTLSVerify: $RAAS_INSECURE
EOF
}

vm_annotation() {
  k -n "$1" get saltminions.salt.vcf.io "$VM_NAME" -o json 2>/dev/null | python3 -c '
import json, sys
key = sys.argv[1]
try:
    s = json.load(sys.stdin).get("status", {})
except ValueError:
    sys.exit(0)
h = s.get("highstate", {})
value = {"key-status": s.get("keyStatus"), "minion-id": s.get("minionID"), "match-method": s.get("matchMethod"),
         "salt-status": s.get("saltStatus"), "key-cleared": "true" if s.get("keyCleared") else None,
         "minion-public-keys": json.dumps(s["publicKeys"]) if s.get("publicKeys") else None,
         "highstate-failed-states": h.get("failedStates"), "health": s.get("health")}.get(key)
print(value or "", end="")' "$2"
}

vm_evidence_free() {
  k -n "$1" get virtualmachines.vmoperator.vmware.com "$VM_NAME" -o json | python3 -c '
import json, sys
allowed = {"salt.vcf.io/managed", "salt.vcf.io/health", "salt.vcf.io/retry-request"}
ann = json.load(sys.stdin)["metadata"].get("annotations", {})
sys.exit(1 if [k for k in ann if k.startswith("salt.vcf.io/") and k not in allowed] else 0)'
}

minion_record_check() {
  local ns=$1 vm_uid owner health
  vm_uid=$(k -n "$ns" get virtualmachines.vmoperator.vmware.com "$VM_NAME" -o jsonpath='{.metadata.uid}')
  owner=$(k -n "$ns" get saltminions.salt.vcf.io "$VM_NAME" -o jsonpath='{.metadata.labels.salt\.vcf\.io/vm-uid}')
  health=$(k -n "$ns" get virtualmachines.vmoperator.vmware.com "$VM_NAME" -o jsonpath='{.metadata.annotations.salt\.vcf\.io/health}')
  if [ -n "$vm_uid" ] && [ "$owner" = "$vm_uid" ] && vm_evidence_free "$ns" \
     && [ -n "$health" ] && [ "$health" = "$(vm_annotation "$ns" health)" ]; then
    pass "$ns: the evidence is in a SaltMinion labelled with the VM UID, the VM carries only its health ($health)"
  else
    fail "$ns: the evidence is in a SaltMinion labelled with the VM UID, the VM carries only its health (owner $owner, health $health)"
  fi
}

minion_record_gone() {
  local ns=$1
  if wait_for 60 "SaltMinion removed" sh -c "! kubectl --context '$CTX' -n '$ns' get saltminions.salt.vcf.io '$VM_NAME' >/dev/null 2>&1"; then
    pass "$ns: the SaltMinion is removed with the VM"
  else
    fail "$ns: the SaltMinion is removed with the VM"
  fi
}

vm_is() { [ "$(vm_annotation "$1" "$2")" = "$3" ]; }
vm_chain_done() { vm_annotation "$1" salt-status | grep -qE '^(Ready|Failed/Highstate)$'; }

event_jids() {
  local ns=$1 reason jid; shift
  for reason in "$@"; do
    jid=$(k -n "$ns" get events --field-selector "reason=$reason" -o jsonpath='{.items[0].message}' |
      sed -nE 's/.*\(JID: ([0-9]{20})\)$/\1/p')
    [ -n "$jid" ] || return 1
    printf '%s=%s ' "$reason" "$jid"
  done
}

vm_flow() {
  local ns=$1 container="vso-e2e-vm-$1"
  podman rm -f "$container" >/dev/null 2>&1 || true
  podman run -d --name "$container" --hostname "$VM_NAME" --privileged --systemd=always \
    "$MINION_IMAGE" >/dev/null
  podman exec "$container" sh -c "printf 'master: $SALT_MASTER\nid: $ns.$VM_NAME\n' > /etc/salt/minion.d/e2e.conf && systemctl restart salt-minion"
  local ip
  ip=$(podman inspect "$container" --format '{{.NetworkSettings.IPAddress}}')
  cat <<EOF | k apply -f - >/dev/null
apiVersion: vmoperator.vmware.com/v1alpha4
kind: VirtualMachine
metadata:
  name: $VM_NAME
  namespace: $ns
  annotations:
    salt.vcf.io/managed: "true"
spec: {className: best-effort-small, imageName: vmi-e2e, powerState: PoweredOn}
EOF
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
    -p "{\"status\":{\"phase\":\"Created\",\"powerState\":\"PoweredOn\",\"network\":{\"primaryIP4\":\"$ip\"}}}" >/dev/null

  if wait_for 300 "key accepted" vm_is "$ns" key-status Accepted; then
    pass "$ns: the minion key is accepted through RaaS"
  else
    fail "$ns: the minion key is accepted through RaaS"
  fi
  if wait_for 900 "chain finished" vm_chain_done "$ns"; then
    pass "$ns: ping, refresh_pillar and highstate run, status $(vm_annotation "$ns" salt-status)"
    if [ "$(vm_annotation "$ns" salt-status)" != Ready ]; then
      echo "   highstate failed states: $(vm_annotation "$ns" highstate-failed-states | cut -c1-300)"
    fi
    if jids=$(event_jids "$ns" SaltKeyAccepted SaltPingSucceeded SaltPillarRefreshed SaltHighstateDispatched); then
      pass "$ns: each RaaS command's Event carries its JID: $jids"
    else
      fail "$ns: each RaaS command's Event carries its JID"
    fi
  else
    fail "$ns: ping, refresh_pillar and highstate run, stopped at $(vm_annotation "$ns" salt-status)"
  fi

  k -n "$ns" delete virtualmachines.vmoperator.vmware.com "$VM_NAME" --timeout=180s >/dev/null
  if jids=$(event_jids "$ns" SaltKeyDeleted); then
    pass "$ns: the key is deleted when the VM is deleted, $jids"
  else
    fail "$ns: the key is deleted when the VM is deleted"
  fi
  podman rm -f "$container" >/dev/null
}

vm_flow_preseed() {
  local ns=$1 container="vso-e2e-vm-$1" secret="$VM_NAME-salt-bootstrap"
  local trigger="the first ping" signal=""
  if [ "${2:-}" = signal ]; then
    trigger="the guest signal" signal=1
  fi
  podman rm -f "$container" >/dev/null 2>&1 || true
  podman run -d --name "$container" --hostname "$VM_NAME" --privileged --systemd=always \
    "$MINION_IMAGE" >/dev/null
  wait_for 60 "container booted" podman exec "$container" systemctl is-active salt-minion || true
  podman exec "$container" sh -c "systemctl stop salt-minion && rm -rf /etc/salt/pki /var/cache/salt/minion /etc/salt/minion_id"
  cat <<EOF | k apply -f - >/dev/null
apiVersion: vmoperator.vmware.com/v1alpha4
kind: VirtualMachine
metadata:
  name: $VM_NAME
  namespace: $ns
  annotations:
    salt.vcf.io/managed: "true"
spec: {className: best-effort-small, imageName: vmi-e2e, powerState: PoweredOn, readinessProbe: {guestInfo: [{key: salt-key-written}]}}
EOF

  if wait_for 180 "key preseeded" vm_is "$ns" key-status Preseeded; then
    pass "$ns: the key is generated and accepted before the VM runs"
  else
    fail "$ns: the key is generated and accepted before the VM runs (key-status $(vm_annotation "$ns" key-status))"
    return 0
  fi
  local entry file mode dest preseeded_pub master_pub
  preseeded_pub=$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion\.pub}' | base64 -d)
  if [ "$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion_id}' | base64 -d)" = "$ns.$VM_NAME" ] \
     && vm_is "$ns" minion-id "$ns.$VM_NAME"; then
    pass "$ns: the minion ID is $ns.$VM_NAME"
  else
    fail "$ns: the minion ID is $ns.$VM_NAME (minion-id $(vm_annotation "$ns" minion-id))"
  fi
  master_pub=$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion_master\.pub}')
  for entry in minion.pem:0400 minion.pub:0644 minion_master.pub:0644 minion_id:0644; do
    file=${entry%%:*} mode=${entry#*:} dest=/etc/salt/pki/minion/${entry%%:*}
    [ "$file" = minion_id ] && dest=/etc/salt/minion_id
    k -n "$ns" get secret "$secret" -o jsonpath="{.data.${file//./\\.}}" | base64 -d \
      | podman exec -i "$container" sh -c "mkdir -p /etc/salt/pki/minion && cat > $dest && chmod $mode $dest"
  done
  if [ -n "$signal" ]; then
    k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
      -p '{"status":{"conditions":[{"type":"Ready","status":"True"}]}}' >/dev/null
    if wait_for 60 "key cleared" vm_is "$ns" key-cleared true && vm_is "$ns" key-status Preseeded; then
      pass "$ns: the guest signal clears the private key before the VM has an IP"
    else
      fail "$ns: the guest signal clears the private key before the VM has an IP (key-cleared $(vm_annotation "$ns" key-cleared))"
    fi
  fi
  podman exec "$container" sh -c "printf 'master: $SALT_MASTER\n' > /etc/salt/minion.d/e2e.conf && systemctl start salt-minion"
  if [ "${2:-}" = noip ]; then
    k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
      -p "{\"status\":{\"powerState\":\"PoweredOn\",\"conditions\":[{\"type\":\"VirtualMachineCreated\",\"status\":\"True\",\"reason\":\"True\",\"lastTransitionTime\":\"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"}]}}" >/dev/null
    if wait_for 420 "key accepted" vm_is "$ns" key-status Accepted \
       && k -n "$ns" get events --field-selector reason=SaltKeyAccepted -o jsonpath='{.items[*].message}' \
          | grep -q "answered test.ping with the preseeded key before the VM status showed an IP"; then
      pass "$ns: the key is accepted on the minion's answer while the VM status shows no IP"
    else
      fail "$ns: the key is accepted on the minion's answer while the VM status shows no IP (key-status $(vm_annotation "$ns" key-status))"
      return 0
    fi
  else
    local ip
    ip=$(podman inspect "$container" --format '{{.NetworkSettings.IPAddress}}')
    k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
      -p "{\"status\":{\"phase\":\"Created\",\"powerState\":\"PoweredOn\",\"network\":{\"primaryIP4\":\"$ip\"}}}" >/dev/null
  fi

  if wait_for 900 "chain finished" vm_chain_done "$ns"; then
    pass "$ns: ping, refresh_pillar and highstate run on the preseeded key, status $(vm_annotation "$ns" salt-status)"
  else
    fail "$ns: ping, refresh_pillar and highstate run on the preseeded key, stopped at $(vm_annotation "$ns" salt-status)"
  fi
  if [ "$preseeded_pub" = "$(podman exec "$container" cat /etc/salt/pki/minion/minion.pub)" ]; then
    pass "$ns: the minion kept the operator's key"
  else
    fail "$ns: the minion kept the operator's key"
  fi
  if [ "$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion\.pem}' | base64 -d)" = cleared ] \
     && [ "$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion\.pub}' | base64 -d)" = cleared ] \
     && vm_is "$ns" key-cleared true \
     && [ "$(k -n "$ns" get events --field-selector reason=SaltKeyCleared \
          -o jsonpath='{range .items[*]}{.count} {.message}{"\n"}{end}' | grep -c "^1 .*after $trigger")" = 1 ] \
     && [ "$(k -n "$ns" get events --field-selector reason=SaltKeyCleared -o name | wc -l | tr -d ' ')" = 1 ]; then
    pass "$ns: the private key is cleared from the Secret once, after $trigger"
  else
    fail "$ns: the private key is cleared from the Secret once, after $trigger (key-cleared $(vm_annotation "$ns" key-cleared))"
  fi
  if [ -n "$master_pub" ] && [ "$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion_master\.pub}')" = "$master_pub" ]; then
    pass "$ns: the clear keeps the master public key in the Secret"
  else
    fail "$ns: the clear keeps the master public key in the Secret"
  fi
  if vm_is "$ns" match-method preseed; then
    pass "$ns: the key was never matched from the pending list"
  else
    fail "$ns: the key was never matched from the pending list (match-method $(vm_annotation "$ns" match-method))"
  fi

  minion_record_check "$ns"
  if [ -n "${VM_HOOK:-}" ]; then "$VM_HOOK" "$ns"; fi
  if [ -n "${VM_KEEP:-}" ]; then return 0; fi
  k -n "$ns" delete virtualmachines.vmoperator.vmware.com "$VM_NAME" --cascade=foreground --timeout=180s >/dev/null
  if k -n "$ns" get events --field-selector reason=SaltKeyDeleted -o name | grep -q .; then
    pass "$ns: the preseeded key is deleted when the VM is deleted"
  else
    fail "$ns: the preseeded key is deleted when the VM is deleted"
  fi
  minion_record_gone "$ns"
  podman rm -f "$container" >/dev/null
}

test_supervisor_service() {
  log "Supervisor Service mode"
  local opns=svc-vcf-salt-operator-e2e
  cat > "$WORK/values-ss.yaml" <<EOF
namespace: $opns
raas:
  connection:
    url: "$RAAS_URL"
    masterID: "$RAAS_MASTER_ID"
    username: "$RAAS_USERNAME"
    password: "$RAAS_PASSWORD"
    insecureSkipVerify: $RAAS_INSECURE
    caBundle: $CA_BUNDLE
    masterPublicKey: $(master_pub_json)
enrolment:
  namespaces: [e2e-alpha, e2e-beta]
  keyAcceptance: discovery
scavenger:
  excludeMinions: "$SCAVENGER_EXCLUDE"
rbac:
  preseedKeys: true
EOF
  install_payload "$WORK/values-ss.yaml" || return 0
  k create namespace e2e-alpha --dry-run=client -o yaml | k apply -f - >/dev/null
  expect_reason e2e-alpha Ready "automatic enrolment on the default connection"
  k create namespace e2e-beta --dry-run=client -o yaml | k apply -f - >/dev/null
  expect_reason e2e-beta Ready "a second namespace is enrolled"
  legacy_namespace e2e-legacy-ss
  expect_reason e2e-legacy-ss Ready "a namespace with its own credentials Secret"
  k create namespace e2e-redirect --dry-run=client -o yaml | k apply -f - >/dev/null
  printf 'apiVersion: salt.vcf.io/v1alpha1\nkind: SaltKeyConfig\nmetadata: {name: salt-config, namespace: e2e-redirect}\nspec: {raasURL: "https://redirect.invalid"}\n' | k apply -f - >/dev/null
  expect_reason e2e-redirect ConnectionMismatch "a namespace pointing at another RaaS is refused"
  vm_flow e2e-alpha
  k create namespace e2e-preseed --dry-run=client -o yaml | k apply -f - >/dev/null
  printf 'apiVersion: salt.vcf.io/v1alpha1\nkind: SaltKeyConfig\nmetadata: {name: salt-config, namespace: e2e-preseed}\nspec: {keyAcceptance: preseed}\n' \
    | k apply -f - >/dev/null
  expect_reason e2e-preseed Ready "a namespace with keyAcceptance preseed"
  vm_flow_preseed e2e-preseed noip

  printf 'apiVersion: salt.vcf.io/v1alpha1\nkind: SaltKeyConfig\nmetadata: {name: team-own, namespace: e2e-beta}\nspec: {}\n' \
    | k apply -f - >/dev/null
  if wait_for 90 "enrolled config removed" skc_gone e2e-beta salt-config; then
    pass "a team's own config in an enrolled namespace replaces the operator's"
  else
    fail "a team's own config in an enrolled namespace replaces the operator's"
  fi

  grep -v -e '^enrolment:' -e '^  namespaces: \[e2e-alpha, e2e-beta\]' -e '^  keyAcceptance: discovery' "$WORK/values-ss.yaml" > "$WORK/values-ss-off.yaml"
  install_payload "$WORK/values-ss-off.yaml" || return 0
  if wait_for 180 "enrolled config released" skc_gone e2e-alpha salt-config; then
    pass "turning enrolment off removes the configs it created"
  else
    fail "turning enrolment off removes the configs it created"
  fi
  if skc_gone e2e-legacy-ss salt-config || skc_gone e2e-beta team-own; then
    fail "turning enrolment off leaves the teams' own configs"
  else
    pass "turning enrolment off leaves the teams' own configs"
  fi
  uninstall_payload
}

test_vcf_service() {
  log "VCF Service mode"
  cat > "$WORK/vcf-service-input.yaml" <<EOF
regions:
- name: e2e-region
  supervisors: [e2e-supervisor]
  configuration:
    raasURL: "$RAAS_URL"
    raasMasterID: "$RAAS_MASTER_ID"
    raasUsername: "$RAAS_USERNAME"
    raasPassword: "$RAAS_PASSWORD"
    raasInsecureSkipVerify: $RAAS_INSECURE
    raasCABundle: $CA_BUNDLE
    raasMasterPublicKey: $(master_pub_json)
    enrolNamespaces: [e2e-gamma]
    enrolKeyAcceptance: preseed
    scavengerExcludeMinions: "$SCAVENGER_EXCLUDE"
EOF
  ytt -f config/vcf-service/config --data-values-file "$WORK/vcf-service-input.yaml" -f dist/deps.yml \
    > "$WORK/vcf-service-rendered.yaml"
  python3 - "$WORK/vcf-service-rendered.yaml" > "$WORK/values-vs.yaml" <<'PY'
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if d and d.get("kind") == "Secret":
        print(d["stringData"]["values"]); break
PY
  install_payload "$WORK/values-vs.yaml" || return 0
  local opns
  opns=$(k get deploy -A --field-selector metadata.name=controller-manager -o jsonpath='{.items[0].metadata.namespace}')
  k create namespace e2e-gamma --dry-run=client -o yaml | k apply -f - >/dev/null
  expect_reason e2e-gamma Ready "automatic enrolment on the default connection"
  if [ "$(k -n e2e-gamma get saltkeyconfig salt-config -o jsonpath='{.spec.keyAcceptance}')" = preseed ] \
     && [ "$(k auth can-i create secrets -n e2e-gamma --as="system:serviceaccount:$opns:controller-manager")" = yes ] \
     && [ "$(k auth can-i patch secrets -n e2e-gamma --as="system:serviceaccount:$opns:controller-manager")" = yes ] \
     && [ "$(k auth can-i get secrets -n e2e-gamma --as="system:serviceaccount:$opns:controller-manager")" = no ]; then
    pass "the enrolled namespace uses preseed and the operator may write Secrets"
  else
    fail "the enrolled namespace uses preseed and the operator may write Secrets"
  fi
  legacy_namespace e2e-legacy-vs
  expect_reason e2e-legacy-vs GetSecretFailed "a namespace with its own credentials Secret is refused"
  if [ "$(k auth can-i get secrets -n e2e-legacy-vs --as="system:serviceaccount:$opns:controller-manager")" = no ]; then
    pass "the operator cannot read Secrets in tenant namespaces"
  else
    fail "the operator cannot read Secrets in tenant namespaces"
  fi
  if [ "$(k get cm -n "$opns" vcf-salt-operator-ready -o jsonpath='{.data.ready}')" = true ]; then
    pass "the ready ConfigMap the VCF Service waits on is present"
  else
    fail "the ready ConfigMap the VCF Service waits on is present"
  fi

  k -n "$opns" create job vso-e2e-scavenger --from=cronjob/vcf-salt-scavenger >/dev/null
  if k -n "$opns" wait job/vso-e2e-scavenger --for=condition=complete --timeout=300s >/dev/null; then
    pass "the scavenger completes a dry run on the default connection"
    local excluded_hit=""
    for pattern in ${SCAVENGER_EXCLUDE//,/ }; do
      if k -n "$opns" logs job/vso-e2e-scavenger | grep 'no correlated VM' | grep -q "\"minionID\": \"$pattern\""; then
        excluded_hit=$pattern
      fi
    done
    if [ -z "$excluded_hit" ]; then pass "the scavenger leaves excluded minions alone"
    else fail "the scavenger leaves excluded minions alone ($excluded_hit was reported)"; fi
  else
    fail "the scavenger completes a dry run on the default connection"
  fi

  local saved_password refused_logs
  saved_password=$(k -n "$opns" get secret raas-connection -o jsonpath='{.data.password}')
  k -n "$opns" patch secret raas-connection --type merge -p '{"stringData":{"password":"vso-e2e-wrong"}}' >/dev/null
  k -n "$opns" create job vso-e2e-scavenger-refused --from=cronjob/vcf-salt-scavenger >/dev/null
  k -n "$opns" wait job/vso-e2e-scavenger-refused --for=condition=failed --timeout=300s >/dev/null || true
  refused_logs=$(k -n "$opns" logs -l job-name=vso-e2e-scavenger-refused -c scavenger --tail=-1 2>&1)
  if [ "$(k -n "$opns" get job vso-e2e-scavenger-refused -o jsonpath='{.status.failed}')" = 2 ] \
     && [ "$(k -n "$opns" get pods -l job-name=vso-e2e-scavenger-refused -o name | wc -l | tr -d ' ')" = 2 ] \
     && [ "$(grep -c 'Scavenge run failed' <<< "$refused_logs")" = 2 ]; then
    pass "a refused RaaS login fails the scavenger Job, which keeps both tries' logs"
  else
    fail "a refused RaaS login fails the scavenger Job, which keeps both tries' logs"
    k -n "$opns" get job,pods -l job-name=vso-e2e-scavenger-refused || true
    tail -5 <<< "$refused_logs"
  fi
  k -n "$opns" patch secret raas-connection --type merge -p "{\"data\":{\"password\":\"$saved_password\"}}" >/dev/null

  vm_flow_preseed e2e-gamma signal
  uninstall_payload
}

mirror_image() {
  local src=$1 ref dest
  ref=${src#docker.io/}
  dest="localhost:$REGISTRY_HOST_PORT/$ref"
  podman pull -q "$src" >/dev/null
  podman tag "$src" "$dest"
  podman push --tls-verify=false --digestfile "$PWD/$WORK/digest" "$dest" >/dev/null 2>&1
  [ -s "$WORK/digest" ] || { echo "no digest for $dest" >&2; exit 1; }
  echo "$REGISTRY:5000/${ref%%:*}@$(cat "$WORK/digest")"
}

sa_issuer() { k get --raw /.well-known/openid-configuration | python3 -c 'import sys, json; print(json.load(sys.stdin)["issuer"])'; }

vault_cmd() { k -n e2e-vault exec -i deploy/vault -- env VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN=root vault "$@"; }

vault_set_password() { vault_cmd kv put secret/vcf/raas username="$RAAS_USERNAME" password="$1" >/dev/null; }

vault_up() {
  local image=$1
  k create namespace e2e-vault --dry-run=client -o yaml | k apply -f - >/dev/null
  cat <<EOF | k apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata: {name: vault, namespace: e2e-vault}
spec:
  selector: {matchLabels: {app: vault}}
  template:
    metadata: {labels: {app: vault}}
    spec:
      containers:
      - name: vault
        image: $image
        args: [server, -dev, -dev-root-token-id=root, -dev-listen-address=0.0.0.0:8200]
        env: [{name: SKIP_SETCAP, value: "true"}]
        ports: [{containerPort: 8200}]
---
apiVersion: v1
kind: Service
metadata: {name: vault, namespace: e2e-vault}
spec: {selector: {app: vault}, ports: [{port: 8200}]}
EOF
  k -n e2e-vault rollout status deploy/vault --timeout=180s >/dev/null
  wait_for 60 "vault answers" vault_cmd status || true
  local signing_key
  signing_key=$(podman exec "$CLUSTER-control-plane" cat /etc/kubernetes/pki/sa.pub)
  vault_cmd auth enable jwt >/dev/null 2>&1 || true
  vault_cmd write auth/jwt/config jwt_validation_pubkeys="$signing_key" bound_issuer="$(sa_issuer)" >/dev/null
  printf 'path "secret/data/vcf/raas" { capabilities = ["read"] }\npath "secret/data/vcf/raas-tenant" { capabilities = ["read"] }\n' \
    | vault_cmd policy write vcf-salt-operator - >/dev/null
  printf '{"role_type": "jwt", "bound_audiences": ["vcf-salt-operator"], "user_claim": "sub",
    "bound_claims": {"sub": ["system:serviceaccount:%s:controller-manager", "system:serviceaccount:%s:vcf-salt-scavenger"]},
    "token_policies": ["vcf-salt-operator"], "token_ttl": "10m"}' "$OPNS" "$OPNS" \
    | vault_cmd write auth/jwt/role/vcf-salt-operator - >/dev/null
  vault_set_password "$RAAS_PASSWORD"
  vault_cmd kv put secret/vcf/raas-tenant username="$RAAS_USERNAME" password="$RAAS_PASSWORD" >/dev/null
}

conjur_exec() { k -n e2e-cyberark exec -i deploy/conjur -c conjur -- "$@"; }

conjur_api() {
  local method=$1 path=$2 body=${3:-} key token
  key=$(conjur_exec conjurctl role retrieve-key e2e:user:admin | tr -d '\r\n')
  token=$(conjur_exec curl -sf -X POST -H 'Accept-Encoding: base64' --data-binary "$key" \
    http://127.0.0.1/authn/e2e/admin/authenticate)
  printf %s "$body" | conjur_exec curl -sf -X "$method" -H "Authorization: Token token=\"$token\"" \
    --data-binary @- "http://127.0.0.1$path" >/dev/null
}

conjur_set() { conjur_api POST "/secrets/e2e/variable/$1" "$2"; }

cyberark_set_password() {
  conjur_set vcf/raas/username "$RAAS_USERNAME"
  conjur_set vcf/raas/password "$1"
}

conjur_up() {
  local server=$1 db=$2 proxy=$3 key
  k create namespace e2e-cyberark --dry-run=client -o yaml | k apply -f - >/dev/null
  openssl req -x509 -newkey rsa:2048 -nodes -days 7 -keyout "$WORK/conjur.key" -out "$WORK/conjur.crt" \
    -subj "/CN=conjur.e2e-cyberark.svc" \
    -addext "subjectAltName=DNS:conjur.e2e-cyberark.svc,DNS:conjur.e2e-cyberark.svc.cluster.local" 2>/dev/null
  k -n e2e-cyberark create secret tls conjur-tls --cert="$WORK/conjur.crt" --key="$WORK/conjur.key" \
    --dry-run=client -o yaml | k apply -f - >/dev/null
  key=$(openssl rand -base64 32)
  cat <<EOF | k apply -f - >/dev/null
apiVersion: v1
kind: ConfigMap
metadata: {name: conjur-proxy, namespace: e2e-cyberark}
data:
  default.conf: |
    server {
      listen 443 ssl;
      ssl_certificate /tls/tls.crt;
      ssl_certificate_key /tls/tls.key;
      location / { proxy_pass http://127.0.0.1:80; proxy_set_header Host \$host; }
    }
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: conjur, namespace: e2e-cyberark}
spec:
  selector: {matchLabels: {app: conjur}}
  template:
    metadata: {labels: {app: conjur}}
    spec:
      containers:
      - name: postgres
        image: $db
        env: [{name: POSTGRES_HOST_AUTH_METHOD, value: trust}]
      - name: conjur
        image: $server
        args: [server, -a, e2e]
        env:
        - {name: DATABASE_URL, value: "postgres://postgres@127.0.0.1/postgres"}
        - {name: CONJUR_DATA_KEY, value: "$key"}
        - {name: CONJUR_AUTHENTICATORS, value: authn-jwt/kind}
      - name: proxy
        image: $proxy
        ports: [{containerPort: 443}]
        volumeMounts:
        - {name: tls, mountPath: /tls, readOnly: true}
        - {name: proxy, mountPath: /etc/nginx/conf.d, readOnly: true}
      volumes:
      - {name: tls, secret: {secretName: conjur-tls}}
      - {name: proxy, configMap: {name: conjur-proxy}}
---
apiVersion: v1
kind: Service
metadata: {name: conjur, namespace: e2e-cyberark}
spec: {selector: {app: conjur}, ports: [{port: 443}]}
EOF
  k -n e2e-cyberark rollout status deploy/conjur --timeout=300s >/dev/null
  wait_for 180 "conjur answers" conjur_exec curl -sf http://127.0.0.1/ || true
  sed "s/__NS__/$OPNS/g" <<'EOF' | conjur_exec sh -c 'cat > /tmp/policy.yml'
- !policy
  id: conjur/authn-jwt/kind
  body:
  - !webservice
  - !variable public-keys
  - !variable issuer
  - !variable token-app-property
  - !variable identity-path
  - !variable audience
  - !group apps
  - !permit
    role: !group apps
    privilege: [read, authenticate]
    resource: !webservice
- !policy
  id: apps
  body:
  - !host
    id: system:serviceaccount:__NS__:controller-manager
    annotations:
      authn-jwt/kind/kubernetes.io/namespace: __NS__
      authn-jwt/kind/kubernetes.io/serviceaccount/name: controller-manager
  - !host
    id: system:serviceaccount:__NS__:vcf-salt-scavenger
    annotations:
      authn-jwt/kind/kubernetes.io/namespace: __NS__
      authn-jwt/kind/kubernetes.io/serviceaccount/name: vcf-salt-scavenger
- !policy
  id: vcf
  body:
  - !variable raas/username
  - !variable raas/password
  - !variable raas-tenant/username
  - !variable raas-tenant/password
- !grant
  role: !group conjur/authn-jwt/kind/apps
  members:
  - !host apps/system:serviceaccount:__NS__:controller-manager
  - !host apps/system:serviceaccount:__NS__:vcf-salt-scavenger
- !permit
  role: !host apps/system:serviceaccount:__NS__:controller-manager
  privileges: [read, execute]
  resources: [!variable vcf/raas/username, !variable vcf/raas/password]
- !permit
  role: !host apps/system:serviceaccount:__NS__:vcf-salt-scavenger
  privileges: [read, execute]
  resources: [!variable vcf/raas/username, !variable vcf/raas/password]
- !permit
  role: !host apps/system:serviceaccount:__NS__:controller-manager
  privileges: [read, execute]
  resources: [!variable vcf/raas-tenant/username, !variable vcf/raas-tenant/password]
- !permit
  role: !host apps/system:serviceaccount:__NS__:vcf-salt-scavenger
  privileges: [read, execute]
  resources: [!variable vcf/raas-tenant/username, !variable vcf/raas-tenant/password]
EOF
  conjur_exec conjurctl policy load e2e /tmp/policy.yml >/dev/null
  conjur_set conjur/authn-jwt/kind/public-keys "{\"type\": \"jwks\", \"value\": $(k get --raw /openid/v1/jwks)}"
  conjur_set conjur/authn-jwt/kind/issuer "$(sa_issuer)"
  conjur_set conjur/authn-jwt/kind/token-app-property sub
  conjur_set conjur/authn-jwt/kind/identity-path apps
  conjur_set conjur/authn-jwt/kind/audience vcf-salt-operator
  cyberark_set_password "$RAAS_PASSWORD"
  conjur_set vcf/raas-tenant/username "$RAAS_USERNAME"
  conjur_set vcf/raas-tenant/password "$RAAS_PASSWORD"
}

provider_values() {
  local agent=$1
  cat <<EOF
namespace: $OPNS
raas:
  connection:
    url: "$RAAS_URL"
    masterID: "$RAAS_MASTER_ID"
    insecureSkipVerify: $RAAS_INSECURE
    masterPublicKey: $(master_pub_json)
  tenantConnections:
  - name: e2e-t
    url: "$RAAS_URL"
    masterID: "$RAAS_MASTER_ID"
    insecureSkipVerify: $RAAS_INSECURE
    masterPublicKey: $(master_pub_json)
    namespaces: [e2e-zeta]
    vaultSecretPath: "$([ "$PROVIDER" = vault ] && echo secret/data/vcf/raas-tenant)"
    cyberarkUsernamePath: "$([ "$PROVIDER" = cyberark ] && echo vcf/raas-tenant/username)"
    cyberarkPasswordPath: "$([ "$PROVIDER" = cyberark ] && echo vcf/raas-tenant/password)"
  credentialProvider:
    type: $PROVIDER
    image: $agent
    refreshInterval: 15s
EOF
  case $PROVIDER in
    vault) cat <<EOF
    vault:
      address: http://vault.e2e-vault.svc:8200
      role: vcf-salt-operator
      secretPath: secret/data/vcf/raas
EOF
    ;;
    cyberark) cat <<EOF
    cyberark:
      applianceURL: https://conjur.e2e-cyberark.svc
      account: e2e
      authnJWTServiceID: kind
      usernamePath: vcf/raas/username
      passwordPath: vcf/raas/password
      sslCertificate: |
$(sed 's/^/        /' "$WORK/conjur.crt")
EOF
    ;;
  esac
  cat <<EOF
enrolment:
  namespaces: [e2e-delta, e2e-zeta]
  keyAcceptance: preseed
scavenger:
  excludeMinions: "$SCAVENGER_EXCLUDE"
rbac:
  tenantCredentialSecrets: false
EOF
}

agent_container() { if [ "$PROVIDER" = vault ]; then echo vault-agent; else echo cyberark-secrets-provider-for-k8s; fi; }
agent_file() { if [ "$PROVIDER" = vault ]; then echo /var/run/raas/credential.json; else echo /conjur/secrets/credential.json; fi; }
agent_read() { k -n "$OPNS" exec deploy/controller-manager -c "$(agent_container)" -- cat "$(agent_file)" 2>/dev/null; }
file_has_wrong() { agent_read | grep -q wrong-; }
file_restored() { agent_read | grep -q '"password"' && ! agent_read | grep -q wrong-; }
login_rejected() { k -n "$1" get events --field-selector reason=SaltLoginRejected -o name | grep -q .; }

vault_revoke() { vault_cmd policy delete vcf-salt-operator >/dev/null; }
vault_restore() {
  printf 'path "secret/data/vcf/raas" { capabilities = ["read"] }\npath "secret/data/vcf/raas-tenant" { capabilities = ["read"] }\n' \
    | vault_cmd policy write vcf-salt-operator - >/dev/null
}
conjur_grants() {
  local verb=$1 sa
  for sa in controller-manager vcf-salt-scavenger; do
    printf -- '- !%s\n  role: !host apps/system:serviceaccount:%s:%s\n  privileges: [read, execute]\n  resources: [!variable vcf/raas/username, !variable vcf/raas/password]\n' \
      "$verb" "$OPNS" "$sa"
  done
}
cyberark_revoke() { conjur_api PATCH /policies/e2e/policy/root "$(conjur_grants deny)"; }
cyberark_restore() { conjur_api POST /policies/e2e/policy/root "$(conjur_grants permit)"; }
agent_restarted() {
  [ "$(k -n "$OPNS" get pods -l control-plane=controller-manager \
    -o jsonpath="{.items[0].status.containerStatuses[?(@.name==\"$(agent_container)\")].restartCount}")" -ge 1 ]
}
agent_ready() {
  [ "$(k -n "$OPNS" get pods -l control-plane=controller-manager \
    -o jsonpath="{.items[0].status.containerStatuses[?(@.name==\"$(agent_container)\")].ready}")" = true ]
}
file_gone() {
  local listing
  listing=$(k -n "$OPNS" exec deploy/controller-manager -c "$(agent_container)" -- ls "$(dirname "$(agent_file)")") || return 1
  ! printf '%s\n' "$listing" | grep -qx "$(basename "$(agent_file)")"
}
agent_restarts() {
  k -n "$OPNS" get pods -l control-plane=controller-manager \
    -o jsonpath="{.items[0].status.containerStatuses[?(@.name==\"$(agent_container)\")].restartCount}"
}
touch_vm() { k -n "$1" annotate virtualmachines.vmoperator.vmware.com "$VM_NAME" e2e.vcf.io/touch="$(date +%s)" --overwrite >/dev/null; }
manager_log_since() { k -n "$OPNS" logs deploy/controller-manager -c manager --since-time="$1"; }

revocation_check() {
  local ns=$1 since
  log "Access withdrawn in the vault"
  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  "${PROVIDER}_revoke"
  if [ "$PROVIDER" = vault ]; then
    if wait_for 900 "vault-agent stopped on the failing render" agent_restarted; then
      pass "vault: the agent stops visibly when its policy is withdrawn"
    else
      fail "vault: the agent stops visibly when its policy is withdrawn"
    fi
    sleep 35
  else
    if wait_for 120 "agent deleted the file" file_gone; then
      pass "cyberark: the agent deletes the file when access is withdrawn (agent restarts $(agent_restarts))"
    else
      fail "cyberark: the agent deletes the file when access is withdrawn (agent restarts $(agent_restarts))"
    fi
    sleep 35
    touch_vm "$ns"
    sleep 20
    local logs
    logs=$(manager_log_since "$since")
    if printf '%s\n' "$logs" | grep -q CredentialFileMissing; then
      pass "cyberark: the operator stops using the credential, CredentialFileMissing"
    else
      fail "cyberark: the operator stops using the credential, CredentialFileMissing"
      printf '%s\n' "$logs" | tail -5
    fi
    "${PROVIDER}_restore"
    if wait_for 120 "agent wrote the file again" file_restored; then
      pass "cyberark: the file returns once access is back"
    else
      fail "cyberark: the file returns once access is back"
    fi
    sleep 35
  fi
}

rotation_check() {
  local ns=$1 restarts
  log "Rotation in the vault"
  "${PROVIDER}_set_password" "wrong-$RANDOM-not-the-raas-password"
  if wait_for 120 "agent wrote the rotated password" file_has_wrong; then
    pass "$PROVIDER: the agent writes a password rotated in the vault"
  else
    fail "$PROVIDER: the agent writes a password rotated in the vault"
  fi
  sleep 35
  k -n "$ns" annotate virtualmachines.vmoperator.vmware.com "$VM_NAME" e2e.vcf.io/touch="$(date +%s)" --overwrite >/dev/null
  if wait_for 180 "SaltLoginRejected" login_rejected "$ns"; then
    pass "$PROVIDER: the operator uses the rotated password without a restart, RaaS rejects the wrong one"
  else
    fail "$PROVIDER: the operator uses the rotated password without a restart, RaaS rejects the wrong one"
  fi
  "${PROVIDER}_set_password" "$RAAS_PASSWORD"
  wait_for 120 "agent wrote the right password again" file_restored || true
  sleep 35
  restarts=$(k -n "$OPNS" get pods -l control-plane=controller-manager \
    -o jsonpath='{range .items[*].status.containerStatuses[*]}{.restartCount}{" "}{end}')
  if [ -z "$(echo "$restarts" | tr -d ' 0')" ]; then pass "$PROVIDER: no container restarted"
  else fail "$PROVIDER: no container restarted (restart counts $restarts)"; fi
  revocation_check "$ns"
}

test_provider() {
  : "${PROVIDER:?set PROVIDER to vault or cyberark}"
  log "Credential provider $PROVIDER"
  OPNS=svc-vcf-salt-operator-e2e
  local agent mode stale
  stale=$(k -n "$PKG_NS" get secrets -o name | grep '/vso-e2e-values-' || true)
  if [ -n "$stale" ]; then k -n "$PKG_NS" delete $stale >/dev/null; fi
  case $PROVIDER in
    vault)
      agent=$(mirror_image docker.io/hashicorp/vault:2.2.1)
      vault_up "$agent"
      ;;
    cyberark)
      agent=$(mirror_image docker.io/cyberark/secrets-provider-for-k8s:1.11.1)
      conjur_up "$(mirror_image docker.io/cyberark/conjur:1.24.0)" \
        "$(mirror_image docker.io/library/postgres:16.15)" "$(mirror_image docker.io/library/nginx:1.29-alpine)"
      ;;
    *) echo "unknown PROVIDER $PROVIDER" >&2; exit 2 ;;
  esac
  provider_values "$agent" > "$WORK/values-provider.yaml"
  install_payload "$WORK/values-provider.yaml" || return 0
  k create namespace e2e-delta --dry-run=client -o yaml | k apply -f - >/dev/null
  expect_reason e2e-delta Ready "$PROVIDER: the enrolled namespace is Ready on the credential from the vault"
  if [ "$(k -n "$OPNS" get secret raas-connection -o go-template='{{range $k, $v := .data}}{{$k}} {{end}}')" = "masterID masterPublicKey skipTLSVerify url " ]; then
    pass "$PROVIDER: raas-connection holds no username or password"
  else
    fail "$PROVIDER: raas-connection holds no username or password"
  fi
  k create namespace e2e-zeta --dry-run=client -o yaml | k apply -f - >/dev/null
  expect_reason e2e-zeta Ready "$PROVIDER: the tenant namespace is Ready on its own credential from the vault"
  if skc_message e2e-zeta | grep -q "^Using the platform connection raas-connection-e2e-t, TLS" \
     && [ "$(k -n "$OPNS" get secret raas-connection-e2e-t -o go-template='{{range $k, $v := .data}}{{$k}} {{end}}')" \
          = "credentialFile masterID masterPublicKey namespaces skipTLSVerify url " ] \
     && k -n "$OPNS" exec deploy/controller-manager -c "$(agent_container)" -- cat \
          "$(dirname "$(agent_file)")/tenant-e2e-t.json" 2>/dev/null | grep -q '"password"'; then
    pass "$PROVIDER: the agent writes the tenant's credential file, and its Secret holds no username or password"
  else
    fail "$PROVIDER: the agent writes the tenant's credential file, and its Secret holds no username or password ($(skc_message e2e-zeta))"
  fi
  if k get secrets -A -o json | RAAS_PASSWORD="$RAAS_PASSWORD" python3 -c 'import sys, json, os, base64
pw = os.environ["RAAS_PASSWORD"].encode()
sys.exit(0 if any(pw in base64.b64decode(v) for s in json.load(sys.stdin)["items"] for v in (s.get("data") or {}).values()) else 1)'; then
    fail "$PROVIDER: no Secret on the cluster holds the RaaS password"
  else
    pass "$PROVIDER: no Secret on the cluster holds the RaaS password"
  fi
  mode=$(k -n "$OPNS" exec deploy/controller-manager -c "$(agent_container)" -- stat -c '%a %u %g' "$(agent_file)" 2>/dev/null || true)
  case $mode in
    "440 65532 65532"|"640 65532 65532") pass "$PROVIDER: the credential file is mode ${mode%% *}, owned by the pod user" ;;
    *) fail "$PROVIDER: the credential file is readable by owner and group only (got '$mode')" ;;
  esac
  if agent_read >/dev/null && ! k -n "$OPNS" exec deploy/controller-manager -c "$(agent_container)" -- \
      cat /var/run/secrets/kubernetes.io/serviceaccount/token >/dev/null 2>&1; then
    pass "$PROVIDER: the agent reads its credential file but holds no Kubernetes API token"
  else
    fail "$PROVIDER: the agent reads its credential file but holds no Kubernetes API token"
  fi
  k -n "$OPNS" create job vso-e2e-scavenger --from=cronjob/vcf-salt-scavenger >/dev/null
  if k -n "$OPNS" wait job/vso-e2e-scavenger --for=condition=complete --timeout=300s >/dev/null; then
    pass "$PROVIDER: the scavenger completes on the credential its init agent fetched"
  else
    fail "$PROVIDER: the scavenger completes on the credential its init agent fetched"
    k -n "$OPNS" logs job/vso-e2e-scavenger --all-containers --tail=20 || true
  fi
  VM_HOOK=rotation_check vm_flow_preseed e2e-delta signal
  if [ "$PROVIDER" = vault ]; then
    if [ "$(agent_restarts)" -ge 1 ] && k -n e2e-delta get events --field-selector reason=SaltKeyDeleted -o name | grep -q .; then
      pass "vault: with the policy withdrawn, the operator deleted the VM's key on the last file"
    else
      fail "vault: with the policy withdrawn, the operator deleted the VM's key on the last file (agent restarts $(agent_restarts))"
    fi
    vault_restore
    if wait_for 900 "vault-agent running again" agent_ready; then
      pass "vault: the agent recovers once the policy is back"
    else
      fail "vault: the agent recovers once the policy is back"
    fi
  fi
  uninstall_payload
  k delete namespace e2e-delta e2e-zeta "e2e-$PROVIDER" --wait=false >/dev/null 2>&1 || true
}

lease_check() {
  local spec
  spec=$(k -n "$1" get lease 21b3ab69.vcf.io -o jsonpath='{.spec.leaseDurationSeconds}' 2>/dev/null || true)
  if [ "$spec" = 137 ]; then
    pass "the manager holds its leader lease for 137 s, so a Supervisor API gap of about a minute causes no restart"
  else
    fail "the manager holds its leader lease for 137 s, so a Supervisor API gap of about a minute causes no restart (lease ${spec:-missing})"
  fi
}

test_restricted() {
  log "Preseed with a RaaS account holding only job-run"
  local opns=svc-vcf-salt-operator-e2e ns=e2e-restricted
  cat > "$WORK/values-restricted.yaml" <<EOF
namespace: $opns
raas:
  connection:
    url: "$RAAS_URL"
    masterID: "$RAAS_MASTER_ID"
    username: "$RAAS_USERNAME"
    password: "$RAAS_PASSWORD"
    insecureSkipVerify: $RAAS_INSECURE
    caBundle: $CA_BUNDLE
    masterPublicKey: $(master_pub_json)
  tenantConnections:
  - name: e2e-b
    url: "$RAAS_URL"
    masterID: "$RAAS_MASTER_ID"
    username: "$RAAS_USERNAME"
    password: "$RAAS_PASSWORD"
    insecureSkipVerify: $RAAS_INSECURE
    masterPublicKey: $(master_pub_json)
    namespaces: [$ns-b]
enrolment:
  namespaces: [$ns, $ns-b]
  keyAcceptance: preseed
rbac:
  preseedKeys: true
  restrictWrites: true
EOF
  install_payload "$WORK/values-restricted.yaml" || return 0
  k create namespace "$ns" --dry-run=client -o yaml | k apply -f - >/dev/null
  expect_reason "$ns" Ready "an enrolled preseed namespace on the restricted account"
  write_policy_check "$ns" "$opns"
  lease_check "$opns"
  probe_required_check "$ns"
  name_rule_check "$ns"
  VM_HOOK=restricted_check VM_KEEP=1 vm_flow_preseed "$ns"
  same_name_check "$ns" "$ns-b"
  readopt_check "$ns"
  hidden_input_check "$ns"
  intent_input_check "$ns"
  stale_key_check "$ns"
  late_minion_check "$ns"
  cleared_guest_check "$ns"
  preseed_outage_check "$ns"
  key_not_held_check "$ns"
  uninstall_payload
  k delete namespace "$ns" --wait=false >/dev/null 2>&1 || true
}

answers_as() { lab_ssh "salt '$1' test.ping -t 10 --out=txt" 2>/dev/null | grep -q True; }

booted_minion() {
  podman rm -f "$1" >/dev/null 2>&1 || true
  podman run -d --name "$1" --hostname "$2" --privileged --systemd=always "$MINION_IMAGE" >/dev/null
  wait_for 60 "$1 booted" podman exec "$1" systemctl is-active salt-minion || true
  podman exec "$1" sh -c "systemctl stop salt-minion && rm -rf /etc/salt/pki /var/cache/salt/minion /etc/salt/minion_id"
}

key_not_held_check() {
  local ns=$1 vm=virtualmachines.vmoperator.vmware.com id="$1.$VM_NAME" ours="vso-e2e-vm-$1" foreign="vso-e2e-foreign-$1"
  local secret="$VM_NAME-salt-bootstrap" entry file mode dest fpub ip msg
  k -n "$ns" delete events --field-selector involvedObject.name="$VM_NAME" >/dev/null 2>&1 || true
  booted_minion "$ours" "$VM_NAME"
  apply_bare_vm "$ns"
  if ! wait_for 180 "key preseeded" vm_is "$ns" key-status Preseeded; then
    fail "$ns: key proof setup, key-status $(vm_annotation "$ns" key-status)"
    return 0
  fi
  booted_minion "$foreign" foreign
  podman exec "$foreign" sh -c "printf 'id: $id\nmaster: $SALT_MASTER\n' > /etc/salt/minion.d/e2e.conf && systemctl start salt-minion"
  wait_for 60 "foreign key" podman exec "$foreign" test -s /etc/salt/pki/minion/minion.pub || true
  fpub=$(podman exec "$foreign" cat /etc/salt/pki/minion/minion.pub)
  printf '%s\n' "$fpub" | lab_ssh "cat > /etc/salt/pki/master/minions/$id && rm -f /etc/salt/pki/master/minions_denied/$id"
  podman exec "$foreign" systemctl restart salt-minion
  if ! wait_for 120 "foreign minion answers" answers_as "$id"; then
    fail "$ns: key proof setup, the foreign minion holding the accepted key does not answer"
  fi
  for entry in minion.pem:0400 minion.pub:0644 minion_master.pub:0644 minion_id:0644; do
    file=${entry%%:*} mode=${entry#*:} dest=/etc/salt/pki/minion/${entry%%:*}
    [ "$file" = minion_id ] && dest=/etc/salt/minion_id
    k -n "$ns" get secret "$secret" -o jsonpath="{.data.${file//./\\.}}" | base64 -d \
      | podman exec -i "$ours" sh -c "mkdir -p /etc/salt/pki/minion && cat > $dest && chmod $mode $dest"
  done
  podman exec "$ours" sh -c "printf 'master: $SALT_MASTER\n' > /etc/salt/minion.d/e2e.conf && systemctl start salt-minion"
  ip=$(podman inspect "$ours" --format '{{.NetworkSettings.IPAddress}}')
  k -n "$ns" patch "$vm" "$VM_NAME" --subresource=status --type merge \
    -p "{\"status\":{\"phase\":\"Created\",\"powerState\":\"PoweredOn\",\"network\":{\"primaryIP4\":\"$ip\"}}}" >/dev/null
  if wait_for 600 "key proof failed" vm_is "$ns" salt-status Failed/KeyProof && vm_is "$ns" key-status Failed \
     && ! k -n "$ns" get events --field-selector reason=SaltPillarRefreshed,involvedObject.name="$VM_NAME" -o name | grep -q . \
     && k -n "$ns" get events --field-selector reason=SaltKeyNotHeld -o jsonpath='{.items[*].message}' \
        | grep -q "does not hold the operator's key"; then
    pass "$ns: a foreign minion holding the accepted key answers the ping, and the VM fails with SaltKeyNotHeld before any pillar refresh"
  else
    fail "$ns: a foreign minion holding the accepted key answers the ping, and the VM fails with SaltKeyNotHeld before any pillar refresh (salt-status $(vm_annotation "$ns" salt-status))"
  fi
  msg=$(k -n "$ns" get events --field-selector reason=SaltKeyNotHeld -o jsonpath='{.items[*].message}')
  if printf '%s' "$msg" | grep -q "denied key" && printf '%s' "$msg" | grep -q "salt-key -d $id"; then
    pass "$ns: SaltKeyNotHeld names the denied key and the fix"
  else
    fail "$ns: SaltKeyNotHeld names the denied key and the fix ($msg)"
  fi
  k -n "$ns" patch "$vm" "$VM_NAME" --type merge \
    -p '{"metadata":{"annotations":{"salt.vcf.io/managed":"false"},"finalizers":null}}' >/dev/null
  k -n "$ns" delete "$vm" "$VM_NAME" --timeout=60s >/dev/null 2>&1 || true
  podman rm -f "$ours" "$foreign" >/dev/null 2>&1 || true
  lab_ssh "salt-key -y -d '$id' >/dev/null 2>&1; rm -f /etc/salt/pki/master/minions_denied/$id" || true
}

lab_ssh() { ssh -i "$HOME/.ssh/salt_test" -o BatchMode=yes -o ConnectTimeout=5 "root@$SALT_MASTER" "$@"; }

master_lacks_key() { lab_ssh salt-key -l acc >"$WORK/acc" && ! grep -qx "$1" "$WORK/acc"; }

preseed_outage_check() {
  local ns=$1 VM_NAME=e2e-outage container=vso-e2e-vm-outage secret=e2e-outage-salt-bootstrap booted entry file mode dest ip
  log "A preseed VM that boots while RaaS is down"
  wait_for 120 "earlier key deletes done" sh -c "! ssh -i '$HOME/.ssh/salt_test' -o BatchMode=yes root@$SALT_MASTER salt-key -l acc | grep -q '^e2e-'" \
    || { fail "$ns: the earlier VMs' keys are deleted before RaaS is stopped"; return 0; }
  lab_ssh systemctl stop raas || { fail "$ns: stop RaaS on $SALT_MASTER over ssh"; return 0; }
  podman rm -f "$container" >/dev/null 2>&1 || true
  podman run -d --name "$container" --hostname "$VM_NAME" --privileged --systemd=always "$MINION_IMAGE" >/dev/null
  wait_for 60 "container booted" podman exec "$container" systemctl is-active salt-minion || true
  podman exec "$container" sh -c "systemctl stop salt-minion && rm -rf /etc/salt/pki /var/cache/salt/minion /etc/salt/minion_id"
  apply_bare_vm "$ns"
  if ! wait_for 120 "bootstrap Secret written" k -n "$ns" get secret "$secret"; then
    lab_ssh systemctl start raas
    fail "$ns: the bootstrap Secret is written while RaaS is down"
    return 0
  fi
  booted=$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion\.pub}' | base64 -d)
  for entry in minion.pem:0400 minion.pub:0644 minion_master.pub:0644 minion_id:0644; do
    file=${entry%%:*} mode=${entry#*:} dest=/etc/salt/pki/minion/${entry%%:*}
    [ "$file" = minion_id ] && dest=/etc/salt/minion_id
    k -n "$ns" get secret "$secret" -o jsonpath="{.data.${file//./\\.}}" | base64 -d \
      | podman exec -i "$container" sh -c "mkdir -p /etc/salt/pki/minion && cat > $dest && chmod $mode $dest"
  done
  sleep 60
  if [ "$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion\.pub}' | base64 -d)" = "$booted" ] \
     && [ -z "$(vm_annotation "$ns" key-status)" ]; then
    pass "$ns: failed key jobs during the outage keep the key the guest booted with"
  else
    fail "$ns: failed key jobs during the outage keep the key the guest booted with (key-status $(vm_annotation "$ns" key-status))"
  fi
  lab_ssh systemctl start raas
  podman exec "$container" sh -c "printf 'master: $SALT_MASTER\n' > /etc/salt/minion.d/e2e.conf && systemctl start salt-minion"
  ip=$(podman inspect "$container" --format '{{.NetworkSettings.IPAddress}}')
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
    -p "{\"status\":{\"phase\":\"Created\",\"powerState\":\"PoweredOn\",\"network\":{\"primaryIP4\":\"$ip\"}}}" >/dev/null
  if wait_for 900 "chain finished" vm_chain_done "$ns" \
     && [ "$(podman exec "$container" cat /etc/salt/pki/minion/minion.pub)" = "$booted" ]; then
    pass "$ns: once RaaS is back the VM is accepted on its boot key, status $(vm_annotation "$ns" salt-status)"
  else
    fail "$ns: once RaaS is back the VM is accepted on its boot key, stopped at $(vm_annotation "$ns" salt-status) key-status $(vm_annotation "$ns" key-status)"
  fi
  k -n "$ns" delete virtualmachines.vmoperator.vmware.com "$VM_NAME" --timeout=180s >/dev/null
  podman rm -f "$container" >/dev/null
}

restricted_check() {
  local ns=$1 container="vso-e2e-vm-$1"
  if vm_annotation "$ns" minion-public-keys | python3 -c '
import json, sys
sent = json.load(sys.stdin)
on_vm = open(sys.argv[1]).read()
sys.exit(0 if len(sent) == 1 and sent[0].split() == on_vm.split() else 1)' \
      <(podman exec "$container" cat /etc/salt/pki/minion/minion.pub); then
    pass "$ns: the VM records the one public key it sent to the key runner"
  else
    fail "$ns: the VM records the one public key it sent to the key runner"
  fi
  if [ "$(podman exec "$container" cat /etc/salt/pki/minion/minion_master.pub)" = "$(cat "$RAAS_MASTER_PUBKEY")" ]; then
    pass "$ns: the minion pins the masterPublicKey from the connection"
  else
    fail "$ns: the minion pins the masterPublicKey from the connection"
  fi
  if k -n "$ns" get events --field-selector reason=SaltKeyPreseeded -o jsonpath='{.items[*].message}' | grep -q "(JID: "; then
    pass "$ns: SaltKeyPreseeded names the key runner job"
  else
    fail "$ns: SaltKeyPreseeded names the key runner job"
  fi
}

master_pub_json() { python3 -c 'import json, sys; print(json.dumps(open(sys.argv[1]).read()))' "$RAAS_MASTER_PUBKEY"; }

no_probe_refused() {
  k -n "$1" get events --field-selector "reason=SaltGuestProbeMissing,involvedObject.name=$2" -o name | grep -q .
}

probe_required_check() {
  local ns=$1 name=e2e-no-probe
  cat <<EOF | k apply -f - >/dev/null
apiVersion: vmoperator.vmware.com/v1alpha4
kind: VirtualMachine
metadata:
  name: $name
  namespace: $ns
  annotations:
    salt.vcf.io/managed: "true"
spec: {className: best-effort-small, imageName: vmi-e2e, powerState: PoweredOn}
EOF
  if wait_for 60 "probe refusal" no_probe_refused "$ns" "$name" \
     && ! k -n "$ns" get secret "$name-salt-bootstrap" >/dev/null 2>&1; then
    pass "$ns: a VM without the salt-key-written readinessProbe gets no key"
  else
    fail "$ns: a VM without the salt-key-written readinessProbe gets no key"
  fi
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$name" --type merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1
  k -n "$ns" delete virtualmachines.vmoperator.vmware.com "$name" --wait=false >/dev/null 2>&1
}

name_refused() {
  k -n "$1" get events --field-selector "reason=SaltVMNameInvalid,involvedObject.name=$2" -o name | grep -q .
}

name_rule_check() {
  local ns=$1 name=e2e.dotted
  cat <<EOF | k apply -f - >/dev/null
apiVersion: vmoperator.vmware.com/v1alpha4
kind: VirtualMachine
metadata:
  name: $name
  namespace: $ns
  annotations:
    salt.vcf.io/managed: "true"
spec: {className: best-effort-small, imageName: vmi-e2e, powerState: PoweredOn, readinessProbe: {guestInfo: [{key: salt-key-written}]}}
EOF
  if wait_for 60 "name refusal" name_refused "$ns" "$name" \
     && ! k -n "$ns" get secret "$name-salt-bootstrap" >/dev/null 2>&1; then
    pass "$ns: a VM whose name is not a DNS label gets no key"
  else
    fail "$ns: a VM whose name is not a DNS label gets no key"
  fi
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$name" --type merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1
  k -n "$ns" delete virtualmachines.vmoperator.vmware.com "$name" --wait=false >/dev/null 2>&1
}

same_name_check() {
  local ns=$1 other=$2 leaked
  k create namespace "$other" --dry-run=client -o yaml | k apply -f - >/dev/null
  expect_reason "$other" Ready "a second enrolled namespace"
  if skc_message "$other" | grep -q "^Using the platform connection raas-connection-e2e-b, TLS" \
     && skc_message "$ns" | grep -q "^Using the operator's default RaaS connection"; then
    pass "$other: the namespace listed in a tenant connection uses it, and $ns keeps the default"
  else
    fail "$other: the namespace listed in a tenant connection uses it, and $ns keeps the default ($(skc_message "$other"))"
  fi
  vm_flow_preseed "$other"
  leaked=$(k -n "$other" get events -o jsonpath='{range .items[*]}{.message}{"\n"}{end}' | grep -F "$ns" | grep -vF "$other" || true)
  if vm_is "$ns" key-status Accepted && [ -z "$leaked" ] \
     && [ -z "$(k -n "$other" get events --field-selector reason=SaltMinionIDInUse -o name)" ]; then
    pass "$other: a VM of the same name as one in $ns is managed under its own ID, and no Event names $ns"
  else
    fail "$other: a VM of the same name as one in $ns is managed under its own ID, and no Event names $ns ($leaked)"
  fi
  k delete namespace "$other" --wait=false >/dev/null 2>&1 || true
}

policy_refuses_patch() {
  local out
  out=$(k -n "$1" patch secret e2e-other-team --as="system:serviceaccount:$2:controller-manager" \
    --type merge -p '{}' -o jsonpath='{.data.value}' 2>&1) && return 1
  echo "$out" | grep -q "may write only Secrets named"
}

write_policy_check() {
  local ns=$1 opns=$2
  k -n "$ns" create secret generic e2e-other-team --from-literal=value=other-team >/dev/null
  if wait_for 60 "write policy active" policy_refuses_patch "$ns" "$opns"; then
    pass "$ns: the write policy refuses the operator a patch of another team's Secret and returns none of it"
  else
    fail "$ns: the write policy refuses the operator a patch of another team's Secret and returns none of it"
  fi
  k -n "$ns" delete secret e2e-other-team >/dev/null
}

late_minion_check() {
  local ns=$1 VM_NAME=e2e-late container=vso-e2e-vm-late secret=e2e-late-salt-bootstrap booted entry file mode dest ip created
  log "A preseed VM whose minion starts after acceptTimeout"
  podman rm -f "$container" >/dev/null 2>&1 || true
  podman run -d --name "$container" --hostname "$VM_NAME" --privileged --systemd=always "$MINION_IMAGE" >/dev/null
  wait_for 60 "container booted" podman exec "$container" systemctl is-active salt-minion || true
  podman exec "$container" sh -c "systemctl stop salt-minion && rm -rf /etc/salt/pki /var/cache/salt/minion /etc/salt/minion_id"
  apply_bare_vm "$ns"
  if ! wait_for 180 "key preseeded" vm_is "$ns" key-status Preseeded; then
    fail "$ns: the late VM's key is preseeded (key-status $(vm_annotation "$ns" key-status))"
    return 0
  fi
  booted=$(k -n "$ns" get secret "$secret" -o jsonpath='{.data.minion\.pub}' | base64 -d)
  for entry in minion.pem:0400 minion.pub:0644 minion_master.pub:0644 minion_id:0644; do
    file=${entry%%:*} mode=${entry#*:} dest=/etc/salt/pki/minion/${entry%%:*}
    [ "$file" = minion_id ] && dest=/etc/salt/minion_id
    k -n "$ns" get secret "$secret" -o jsonpath="{.data.${file//./\\.}}" | base64 -d \
      | podman exec -i "$container" sh -c "mkdir -p /etc/salt/pki/minion && cat > $dest && chmod $mode $dest"
  done
  created=$(python3 -c 'import datetime; print((datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(minutes=11)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
    -p "{\"status\":{\"powerState\":\"PoweredOn\",\"conditions\":[{\"type\":\"VirtualMachineCreated\",\"status\":\"True\",\"reason\":\"True\",\"lastTransitionTime\":\"$created\"}]}}" >/dev/null
  if wait_for 120 "key cleared at the timeout" vm_is "$ns" key-cleared true \
     && k -n "$ns" get events --field-selector reason=SaltKeyTimeout,involvedObject.name="$VM_NAME" -o name | grep -q .; then
    pass "$ns: a preseed VM whose minion has not answered by acceptTimeout gets its key cleared and SaltKeyTimeout"
  else
    fail "$ns: a preseed VM whose minion has not answered by acceptTimeout gets its key cleared and SaltKeyTimeout (key-cleared $(vm_annotation "$ns" key-cleared))"
  fi
  podman exec "$container" sh -c "printf 'master: $SALT_MASTER\n' > /etc/salt/minion.d/e2e.conf && systemctl start salt-minion"
  ip=$(podman inspect "$container" --format '{{.NetworkSettings.IPAddress}}')
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
    -p "{\"status\":{\"phase\":\"Created\",\"network\":{\"primaryIP4\":\"$ip\"}}}" >/dev/null
  if wait_for 900 "late minion accepted" vm_chain_done "$ns" && vm_is "$ns" key-status Accepted \
     && [ "$(podman exec "$container" cat /etc/salt/pki/minion/minion.pub)" = "$booted" ]; then
    pass "$ns: the VM is accepted on its boot key once its late minion answers, status $(vm_annotation "$ns" salt-status)"
  else
    fail "$ns: the VM is accepted on its boot key once its late minion answers (key-status $(vm_annotation "$ns" key-status), salt-status $(vm_annotation "$ns" salt-status))"
  fi
  k -n "$ns" delete virtualmachines.vmoperator.vmware.com "$VM_NAME" --timeout=180s >/dev/null
  podman rm -f "$container" >/dev/null
}

cleared_guest_check() {
  local ns=$1 VM_NAME=e2e-cleared container=vso-e2e-vm-cleared secret=e2e-cleared-salt-bootstrap entry file mode dest ip created
  log "A preseed VM whose guest reads its key only after acceptTimeout cleared it"
  podman rm -f "$container" >/dev/null 2>&1 || true
  podman run -d --name "$container" --hostname "$VM_NAME" --privileged --systemd=always "$MINION_IMAGE" >/dev/null
  wait_for 60 "container booted" podman exec "$container" systemctl is-active salt-minion || true
  podman exec "$container" sh -c "systemctl stop salt-minion && rm -rf /etc/salt/pki /var/cache/salt/minion /etc/salt/minion_id"
  apply_bare_vm "$ns"
  if ! wait_for 180 "key preseeded" vm_is "$ns" key-status Preseeded; then
    fail "$ns: the cleared-guest VM's key is preseeded (key-status $(vm_annotation "$ns" key-status))"
    return 0
  fi
  created=$(python3 -c 'import datetime; print((datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(minutes=11)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
    -p "{\"status\":{\"powerState\":\"PoweredOn\",\"conditions\":[{\"type\":\"VirtualMachineCreated\",\"status\":\"True\",\"reason\":\"True\",\"lastTransitionTime\":\"$created\"}]}}" >/dev/null
  wait_for 120 "key cleared at the timeout" vm_is "$ns" key-cleared true || true
  for entry in minion.pem:0400 minion.pub:0644 minion_master.pub:0644 minion_id:0644; do
    file=${entry%%:*} mode=${entry#*:} dest=/etc/salt/pki/minion/${entry%%:*}
    [ "$file" = minion_id ] && dest=/etc/salt/minion_id
    k -n "$ns" get secret "$secret" -o jsonpath="{.data.${file//./\\.}}" | base64 -d \
      | podman exec -i "$container" sh -c "mkdir -p /etc/salt/pki/minion && cat > $dest && chmod $mode $dest"
  done
  podman exec "$container" sh -c "printf 'master: $SALT_MASTER\n' > /etc/salt/minion.d/e2e.conf && systemctl start salt-minion" || true
  ip=$(podman inspect "$container" --format '{{.NetworkSettings.IPAddress}}')
  k -n "$ns" patch virtualmachines.vmoperator.vmware.com "$VM_NAME" --subresource=status --type merge \
    -p "{\"status\":{\"phase\":\"Created\",\"network\":{\"primaryIP4\":\"$ip\"}}}" >/dev/null
  sleep 300
  if [ "$(vm_annotation "$ns" key-status)" != Accepted ] \
     && ! k -n "$ns" get events --field-selector reason=SaltKeyAccepted,involvedObject.name="$VM_NAME" -o name | grep -q .; then
    pass "$ns: a guest that read only the cleared placeholder is not accepted, key-status $(vm_annotation "$ns" key-status)"
  else
    fail "$ns: a guest that read only the cleared placeholder is not accepted (key-status $(vm_annotation "$ns" key-status))"
  fi
  k -n "$ns" delete virtualmachines.vmoperator.vmware.com "$VM_NAME" --timeout=180s >/dev/null
  if wait_for 120 "key gone from the master" master_lacks_key "$ns.$VM_NAME"; then
    pass "$ns: deleting the timed-out VM deletes its preseeded key on the master"
  else
    fail "$ns: deleting the timed-out VM deletes its preseeded key on the master"
  fi
  podman rm -f "$container" >/dev/null
}

readopt_check() {
  local ns=$1 container="vso-e2e-vm-$1" pub events
  STALE_PUBS=$(vm_annotation "$ns" minion-public-keys)
  pub=$(podman exec "$container" cat /etc/salt/pki/minion/minion.pub)
  k -n "$ns" delete events --field-selector involvedObject.name="$VM_NAME" >/dev/null 2>&1 || true
  k -n "$ns" delete saltminions.salt.vcf.io "$VM_NAME" >/dev/null
  if wait_for 600 "minion taken over" vm_chain_done "$ns" \
     && vm_is "$ns" key-status Accepted && vm_is "$ns" match-method preseed \
     && [ "$(podman exec "$container" cat /etc/salt/pki/minion/minion.pub)" = "$pub" ]; then
    events=$(k -n "$ns" get events --field-selector involvedObject.name="$VM_NAME" -o jsonpath='{range .items[*]}{.reason}{"\n"}{end}')
    if echo "$events" | grep -qx SaltMinionReadopted && ! echo "$events" | grep -qxE 'SaltKeyPreseeded|SaltKeyConflict'; then
      pass "$ns: a running VM whose SaltMinion record was deleted is taken over again on its own key, status $(vm_annotation "$ns" salt-status)"
      return 0
    fi
  fi
  fail "$ns: a running VM whose SaltMinion record was deleted is taken over again on its own key (key-status $(vm_annotation "$ns" key-status), salt-status $(vm_annotation "$ns" salt-status))"
}

hidden_input_check() {
  local ns=$1 out
  if out=$(RAAS_URL="$RAAS_URL" RAAS_MASTER_ID="$RAAS_MASTER_ID" RAAS_USERNAME="$RAAS_USERNAME" \
      RAAS_PASSWORD="$RAAS_PASSWORD" RAAS_INSECURE="$RAAS_INSECURE" \
      python3 -I hack/raas-hidden-input-check.py "$(vm_annotation "$ns" minion-id)" 2>&1); then
    pass "$ns: RaaS drops a caller's pillar argument to the saved highstate job, $out"
  else
    fail "$ns: RaaS drops a caller's pillar argument to the saved highstate job, $out"
  fi
}

intent_input_check() {
  local ns=$1 out
  if out=$(RAAS_URL="$RAAS_URL" RAAS_MASTER_ID="$RAAS_MASTER_ID" RAAS_USERNAME="$RAAS_USERNAME" \
      RAAS_PASSWORD="$RAAS_PASSWORD" RAAS_INSECURE="$RAAS_INSECURE" \
      python3 -I hack/raas-intent-input-check.py "$(vm_annotation "$ns" minion-id)" 2>&1); then
    pass "$ns: the saved highstate job passes only operator_intent_hash, as a string, $out"
  else
    fail "$ns: the saved highstate job passes only operator_intent_hash, as a string, $out"
  fi
}

apply_bare_vm() {
  cat <<EOF | k apply -f - >/dev/null
apiVersion: vmoperator.vmware.com/v1alpha4
kind: VirtualMachine
metadata:
  name: $VM_NAME
  namespace: $1
  annotations:
    salt.vcf.io/managed: "true"
spec: {className: best-effort-small, imageName: vmi-e2e, powerState: PoweredOn, readinessProbe: {guestInfo: [{key: salt-key-written}]}}
EOF
}

delete_key_through_operator() {
  local ns=$1 id=$2 pubs=$3 vm=virtualmachines.vmoperator.vmware.com helper uid
  helper=${id#*.}-key-delete
  python3 -c '
import json, sys
ns, name = sys.argv[1:3]
print(json.dumps({"apiVersion": "vmoperator.vmware.com/v1alpha4", "kind": "VirtualMachine",
    "metadata": {"name": name, "namespace": ns, "finalizers": ["salt.vcf.io/cleanup"],
        "annotations": {"salt.vcf.io/managed": "false"}},
    "spec": {"className": "best-effort-small", "imageName": "vmi-e2e", "powerState": "PoweredOff"}}))' \
    "$ns" "$helper" | k apply -f - >/dev/null
  uid=$(k -n "$ns" get "$vm" "$helper" -o jsonpath='{.metadata.uid}')
  python3 -c '
import json, sys
ns, name, uid = sys.argv[1:4]
print(json.dumps({"apiVersion": "salt.vcf.io/v1alpha1", "kind": "SaltMinion",
    "metadata": {"name": name, "namespace": ns, "labels": {"salt.vcf.io/vm-uid": uid}}}))' \
    "$ns" "$helper" "$uid" | k apply -f - >/dev/null
  k -n "$ns" patch saltminions.salt.vcf.io "$helper" --subresource=status --type merge -p "$(python3 -c '
import json, sys
print(json.dumps({"status": {"minionID": sys.argv[1], "matchMethod": "preseed", "keyStatus": "Accepted",
    "publicKeys": json.loads(sys.argv[2])}}))' "$id" "$pubs")" >/dev/null
  k -n "$ns" delete "$vm" "$helper" --wait=false >/dev/null
  if k -n "$ns" wait --for=delete "$vm/$helper" --timeout=120s >/dev/null 2>&1; then
    pass "$ns: a VM unmanaged before its delete has its key deleted and its finalizer removed"
  else
    fail "$ns: a VM unmanaged before its delete has its key deleted and its finalizer removed"
  fi
}

stale_key_check() {
  local ns=$1 vm=virtualmachines.vmoperator.vmware.com stale
  stale=${STALE_PUBS:-$(vm_annotation "$ns" minion-public-keys)}
  k -n "$ns" patch "$vm" "$VM_NAME" --type merge \
    -p '{"metadata":{"annotations":{"salt.vcf.io/managed":"false"},"finalizers":null}}' >/dev/null
  k -n "$ns" delete "$vm" "$VM_NAME" --timeout=60s >/dev/null
  podman rm -f "vso-e2e-vm-$ns" >/dev/null
  k -n "$ns" delete events --field-selector involvedObject.name="$VM_NAME" >/dev/null 2>&1 || true
  apply_bare_vm "$ns"
  if wait_for 240 "key conflict" vm_is "$ns" key-status Failed \
     && [ -z "$(vm_annotation "$ns" minion-id)" ] && [ -z "$(vm_annotation "$ns" minion-public-keys)" ] \
     && k -n "$ns" get events --field-selector reason=SaltKeyConflict -o jsonpath='{.items[*].message}' \
        | grep -q "salt-key -d $ns.$VM_NAME"; then
    pass "$ns: a recreated VM whose minion ID has another accepted key fails with SaltKeyConflict and sends no key"
  else
    fail "$ns: a recreated VM whose minion ID has another accepted key fails with SaltKeyConflict and sends no key (key-status $(vm_annotation "$ns" key-status))"
  fi
  delete_key_through_operator "$ns" "$ns.$VM_NAME" "$stale"
  if wait_for 240 "conflict resolved" vm_is "$ns" key-status Preseeded \
     && k -n "$ns" get events --field-selector reason=SaltKeyConflictResolved,involvedObject.name="$VM_NAME" -o name | grep -q .; then
    pass "$ns: the VM continues by itself once the stale key is deleted"
  else
    fail "$ns: the VM continues by itself once the stale key is deleted (key-status $(vm_annotation "$ns" key-status))"
  fi
  k -n "$ns" delete "$vm" "$VM_NAME" --timeout=180s >/dev/null
  if k -n "$ns" get events --field-selector reason=SaltKeyDeleted,involvedObject.name="$VM_NAME" -o name | grep -q .; then
    pass "$ns: the preseeded key is deleted when the VM is deleted"
  else
    fail "$ns: the preseeded key is deleted when the VM is deleted"
  fi
  if wait_for 120 "key gone from the master" master_lacks_key "$ns.$VM_NAME" && sleep 30 && master_lacks_key "$ns.$VM_NAME"; then
    pass "$ns: a VM deleted right after Preseeded leaves no key on the master"
  else
    fail "$ns: a VM deleted right after Preseeded leaves no key on the master"
  fi
  minion_record_gone "$ns"
}

run_restricted() {
  : "${VERSION:?set VERSION to the lab build version}"
  : "${RAAS_URL:?}" "${RAAS_MASTER_ID:?}" "${RAAS_USERNAME:?}" "${RAAS_PASSWORD:?}"
  : "${RAAS_MASTER_PUBKEY:?set RAAS_MASTER_PUBKEY to a file holding the master public key}"
  RAAS_INSECURE=${RAAS_INSECURE:-true}
  CA_BUNDLE='""'
  VM_NAME=${VM_NAME:-e2e-vm-01}
  SALT_MASTER=${SALT_MASTER:-$(echo "$RAAS_URL" | sed -E 's#^[a-z]+://##; s#[:/].*$##')}
  mkdir -p "$WORK"
  k apply -f config/test/virtualmachine-crd.yaml >/dev/null
  load_package
  test_restricted
  log "Result"
  if ((FAILS > 0)); then echo "$FAILS check(s) failed"; exit 1; fi
  echo "All checks passed"
}

run_provider() {
  : "${VERSION:?set VERSION to the lab build version}"
  : "${RAAS_URL:?}" "${RAAS_MASTER_ID:?}" "${RAAS_USERNAME:?}" "${RAAS_PASSWORD:?}"
  : "${RAAS_MASTER_PUBKEY:?set RAAS_MASTER_PUBKEY to a file holding the master public key}"
  RAAS_INSECURE=${RAAS_INSECURE:-true}
  VM_NAME=${VM_NAME:-e2e-vm-01}
  SCAVENGER_EXCLUDE=${SCAVENGER_EXCLUDE:-}
  SALT_MASTER=${SALT_MASTER:-$(echo "$RAAS_URL" | sed -E 's#^[a-z]+://##; s#[:/].*$##')}
  mkdir -p "$WORK"
  k apply -f config/test/virtualmachine-crd.yaml >/dev/null
  load_package
  test_provider
  log "Result"
  if ((FAILS > 0)); then echo "$FAILS check(s) failed"; exit 1; fi
  echo "All checks passed"
}

run_test() {
  : "${VERSION:?set VERSION to the lab build version}"
  : "${RAAS_URL:?}" "${RAAS_MASTER_ID:?}" "${RAAS_USERNAME:?}" "${RAAS_PASSWORD:?}"
  : "${RAAS_MASTER_PUBKEY:?set RAAS_MASTER_PUBKEY to a file holding the master public key}"
  RAAS_INSECURE=${RAAS_INSECURE:-true}
  CA_BUNDLE='""'
  if [ -n "${RAAS_CA_BUNDLE:-}" ]; then
    RAAS_INSECURE=false
    CA_BUNDLE=$(python3 -c 'import json, sys; print(json.dumps(open(sys.argv[1]).read()))' "$RAAS_CA_BUNDLE")
  fi
  VM_NAME=${VM_NAME:-e2e-vm-01}
  SCAVENGER_EXCLUDE=${SCAVENGER_EXCLUDE:-}
  SALT_MASTER=${SALT_MASTER:-$(echo "$RAAS_URL" | sed -E 's#^[a-z]+://##; s#[:/].*$##')}
  mkdir -p "$WORK"
  k apply -f config/test/virtualmachine-crd.yaml >/dev/null
  load_package
  test_supervisor_service
  for ns in e2e-alpha e2e-beta e2e-legacy-ss e2e-redirect e2e-preseed; do k delete namespace "$ns" --wait=false >/dev/null 2>&1 || true; done
  test_vcf_service
  for ns in e2e-gamma e2e-legacy-vs; do k delete namespace "$ns" --wait=false >/dev/null 2>&1 || true; done
  log "Result"
  if ((FAILS > 0)); then echo "$FAILS check(s) failed"; exit 1; fi
  echo "All checks passed"
}

case "${1:-}" in
  up) up ;;
  test) run_test ;;
  provider) run_provider ;;
  restricted) run_restricted ;;
  down) down ;;
  *) echo "usage: $0 up|test|provider|restricted|down" >&2; exit 2 ;;
esac
