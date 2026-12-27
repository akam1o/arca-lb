#!/usr/bin/env bash
# v0.23.0 target authorization, certificate rotation/revocation and node
# retirement acceptance test (no Kubernetes required for the Controller/Agents).
#
# Requires ENABLE_MULTI_CLUSTER=1 lab and packages built with
# `make packages VERSION=v0.23.0-rc1`.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.23.0-rc1}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
SSH_USER="${SSH_USER:-ubuntu}"
TIMEOUT="${TIMEOUT:-180}"
KEEP_LAB="${KEEP_LAB:-0}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

CONTROLLER_ARCHIVE="$PACKAGES_DIR/arcalb-controller-${VERSION}-linux-amd64.tar.gz"
AGENT_ARCHIVE="$PACKAGES_DIR/arcalb-agent-${VERSION}-linux-amd64.tar.gz"
for archive in "$CONTROLLER_ARCHIVE" "$AGENT_ARCHIVE"; do
  [ -f "$archive" ] || { echo "error: missing $archive (run: make packages VERSION=${VERSION})" >&2; exit 1; }
done

WORK="$(mktemp -d)"
log() { echo "==> $*"; }
fail() { echo "error: $*" >&2; exit 1; }
ssh_vm() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
ssh_vm_root() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"; }
ssh_pve() { ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"; }
scp_to_pve() { scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:$2"; }

cleanup() {
  local code=$?
  set +e
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping test services and restoring k3s-agent on VM nodes"
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'sudo docker rm -f arcalb-etcd-v023-sec >/dev/null 2>&1 || true' >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start; start=$(date +%s)
  while true; do
    if "$@"; then
      echo "    PASS: $description ($(( $(date +%s) - start ))s)"
      return 0
    fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then fail "timeout waiting for $description (${timeout}s)"; fi
    sleep 1
  done
}

gen_certs() {
  local dir="$WORK/certs"; mkdir -p "$dir"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key" 2>/dev/null
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 -subj "/CN=arca-lb-v023-sec-ca" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -addext "subjectKeyIdentifier=hash" -addext "authorityKeyIdentifier=keyid:always" -out "$dir/ca.crt" >/dev/null 2>&1
  cat >"$dir/server.ext" <<'EXT'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=DNS:pve01,DNS:localhost,IP:192.168.1.11,IP:127.0.0.1
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  cat >"$dir/client.ext" <<'EXT'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/server.key" 2>/dev/null
  openssl req -new -key "$dir/server.key" -subj "/CN=server" -out "$dir/server.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/server.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/server.ext" -out "$dir/server.crt" >/dev/null 2>&1
  for name in operator tenant-a; do
    openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
    openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
    openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/client.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
  done
  gen_agent_cert "$dir" lb03 "URI:spiffe://vm-site/lb03"
  gen_agent_cert "$dir" lb04 "URI:spiffe://vm-site/lb04"
  gen_agent_cert "$dir" lb03-new "URI:spiffe://vm-site/lb03"
}
gen_agent_cert() {
  local dir="$1" name="$2" san="$3"
  cat >"$dir/agent.ext" <<EXT
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=${san}
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
  openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/agent.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
}

ctl_as() {
  local cert="$1"; shift
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/${cert}.crt --key /etc/arca-lb/${cert}.key --ca /etc/arca-lb/operator/ca.crt $*"
}
ctl() { ctl_as operator "$@"; }
ctl_tenant() { ctl_as tenant-a "$@"; }
agent_uuid() { ctl "agent list" | jq -r --arg node "$1" '.agents[] | select(.nodeName == $node) | .agentUuid'; }
agent_applied() {
  local uuid; uuid=$(agent_uuid "$1")
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  ctl "report get --uuid ${uuid}" | jq -e '.found == true and .report.status == "APPLY_STATUS_APPLIED"' >/dev/null
}
rest_call() {
  local method="$1" path="$2" cert="$3" data="${4:-}"
  local auth="--cacert /etc/arca-lb/operator/ca.crt --cert /etc/arca-lb/${cert}.crt --key /etc/arca-lb/${cert}.key"
  if [ -n "$data" ]; then
    ssh_pve "curl -sS -w '\n%{http_code}' -X '${method}' ${auth} -H 'Content-Type: application/json' --data-binary @- 'https://127.0.0.1:9444${path}'" <<<"$data"
  else
    ssh_pve "curl -sS -w '\n%{http_code}' -X '${method}' ${auth} 'https://127.0.0.1:9444${path}'"
  fi
}
rest_status() { printf '%s\n' "$1" | tail -n1; }
rest_body() { printf '%s\n' "$1" | sed '$d'; }

log "generating certificates"
gen_certs
cat >"$WORK/controller.yaml" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator, tenant-a]
rest:
  listenAddress: ":9444"
  allowedIdentities: [operator, tenant-a]
authorization:
  targetPolicies:
    - identity: operator
      targets: ["*"]
    - identity: tenant-a
      targets: [vm-site]
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v023-sec
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
statusFreshness: 8s
log:
  level: info
  format: text
YAML
tar -xzf "$AGENT_ARCHIVE" -C "$WORK" ./config/agent.yaml.example
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  node="${spec##*:}"
  sed -e 's/endpoint: controller.example.test:9443/endpoint: 192.168.1.11:9443/' \
      -e "s#/etc/arca-lb/agent/client.crt#/etc/arca-lb/agent/${node}.crt#" \
      -e "s#/etc/arca-lb/agent/client.key#/etc/arca-lb/agent/${node}.key#" \
      -e 's/targetRef: baremetal-site/targetRef: vm-site/' \
      -e 's/clusterRef: default/clusterRef: vm-edge/' \
      -e "s/nodeName: lb01/nodeName: ${node}/" -e "s/id: lb01/id: ${node}/" \
      -e 's/heartbeatInterval: 10s/heartbeatInterval: 2s/' -e 's/statusFreshness: 30s/statusFreshness: 8s/' \
      -e 's/format: json/format: text/' "$WORK/config/agent.yaml.example" >"$WORK/agent-${node}.yaml"
done
cat >"$WORK/old-agent.yaml" <<EOF
agent:
  id: old-lb03
  source: controller
  reconcileInterval: 30s
controller:
  endpoint: 192.168.1.11:9443
  certFile: /tmp/arcalb-v023/old-lb03.crt
  keyFile: /tmp/arcalb-v023/old-lb03.key
  caFile: /tmp/arcalb-v023/ca.crt
  targetRef: vm-site
  clusterRef: vm-edge
  nodeName: lb03
  heartbeatInterval: 2s
  statusFreshness: 8s
  reconnectMin: 1s
  reconnectMax: 2s
dataplane:
  type: noop
routing:
  enabled: false
  type: noop
metrics:
  enabled: false
  address: "127.0.0.1:19090"
log:
  level: info
  format: text
EOF

log "starting external etcd and Controller on pve01"
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "sudo docker rm -f arcalb-etcd-v023-sec >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-etcd-v023-sec --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v023-sec --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
wait_until "external etcd is ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null"
ssh_pve "rm -rf /tmp/arcalb-v023 && mkdir -p /tmp/arcalb-v023"
scp_to_pve "$CONTROLLER_ARCHIVE" /tmp/arcalb-v023/
scp_to_pve "$AGENT_ARCHIVE" /tmp/arcalb-v023/
ssh_pve "rm -rf /tmp/arcalb-controller-${VERSION} && mkdir -p /tmp/arcalb-controller-${VERSION} && tar -xzf /tmp/arcalb-v023/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION} && /tmp/arcalb-controller-${VERSION}/install.sh --no-start"
scp_to_pve "$WORK/controller.yaml" /tmp/arcalb-v023/controller.yaml
for name in ca server; do scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v023/${name}.crt"; done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v023/server.key
for name in operator tenant-a; do
  scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v023/${name}.crt"
  scp_to_pve "$WORK/certs/${name}.key" "/tmp/arcalb-v023/${name}.key"
done
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/controller.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/operator.crt /etc/arca-lb/operator.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/operator.key /etc/arca-lb/operator.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/ca.crt /etc/arca-lb/operator/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/tenant-a.crt /etc/arca-lb/tenant-a.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/tenant-a.key /etc/arca-lb/tenant-a.key; systemctl enable --now arcalb-controller"
wait_until "Controller active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller"

log "registering targets/clusters and starting VM Agents"
ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
ctl "target upsert --name bm-site --type BareMetal --region lab" >/dev/null
ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24" >/dev/null
ctl "cluster upsert --name bm-edge --target bm-site --nodes pve01 --allowed-namespaces default --vip-ranges 10.90.0.0/24" >/dev/null
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v023"
  scp "${SSH_OPTS[@]}" "$AGENT_ARCHIVE" "${SSH_USER}@${host}:/tmp/arcalb-v023/"
  scp "${SSH_OPTS[@]}" "$WORK/agent-${node}.yaml" "${SSH_USER}@${host}:/tmp/arcalb-v023/agent.yaml"
  scp "${SSH_OPTS[@]}" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v023/"
done
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm_root "$host" "$node" "$(basename "$AGENT_ARCHIVE")" "$VERSION" <<'INSTALL'
set -e
node=$1; archive=$2; version=$3
rm -rf "/tmp/arcalb-agent-${version}"; mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v023/${archive}" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
systemctl disable --now k3s-agent >/dev/null 2>&1 || systemctl disable --now k3s-agent
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ':9090 ' || break; sleep 1; done
install -m 0640 -o root -g arcalb /tmp/arcalb-v023/agent.yaml /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v023/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v023/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v023/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
systemctl restart arcalb-agent
INSTALL
done
wait_until "lb03 Agent applied" "$TIMEOUT" agent_applied lb03
wait_until "lb04 Agent applied" "$TIMEOUT" agent_applied lb04
echo "    PASS: VM Agents enrolled"

log "testing target-level authorization for management and REST identities"
ctl "vip upsert --namespace default --name bm-web --cluster bm-edge --address 10.90.0.10 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" >/dev/null
ctl "vip upsert --namespace default --name vm-web --cluster vm-edge --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" >/dev/null
if ctl_tenant "cluster upsert --name bm-edge2 --target bm-site --nodes pve01 --allowed-namespaces default --vip-ranges 10.90.0.0/24" >"$WORK/tenant-cluster.out" 2>&1; then fail "tenant-a created cluster on bm-site"; fi
grep -q "PermissionDenied" "$WORK/tenant-cluster.out" || { cat "$WORK/tenant-cluster.out" >&2; fail "tenant-a cluster denial not PermissionDenied"; }
if ctl_tenant "vip upsert --namespace default --name bm-web2 --cluster bm-edge --address 10.90.0.11 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" >"$WORK/tenant-vip.out" 2>&1; then fail "tenant-a created VIP on bm-site"; fi
grep -q "PermissionDenied" "$WORK/tenant-vip.out" || { cat "$WORK/tenant-vip.out" >&2; fail "tenant-a VIP denial not PermissionDenied"; }
if ctl_tenant "agent register --uuid 11111111-1111-4111-8111-111111111111 --target bm-site --cluster bm-edge --node pve01 --identity spiffe://bm-site/pve01" >"$WORK/tenant-agent.out" 2>&1; then fail "tenant-a registered Agent on bm-site"; fi
grep -q "PermissionDenied" "$WORK/tenant-agent.out" || { cat "$WORK/tenant-agent.out" >&2; fail "tenant-a Agent registration denial not PermissionDenied"; }
if ctl_tenant "vip delete --namespace default --name bm-web" >"$WORK/tenant-delete.out" 2>&1; then fail "tenant-a deleted bm-web"; fi
grep -q "PermissionDenied" "$WORK/tenant-delete.out" || { cat "$WORK/tenant-delete.out" >&2; fail "tenant-a delete denial not PermissionDenied"; }
ctl_tenant "vip upsert --namespace default --name tenant-web --cluster vm-edge --address 10.82.0.103 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" >/dev/null
ctl_tenant "cluster list" | jq -e '[.clusters[].name] | sort == ["vm-edge"]' >/dev/null
ctl_tenant "vip list" | jq -e '[.vips[].name] | sort == ["tenant-web", "vm-web"]' >/dev/null
rest_body_json='{"metadata":{"name":"tenant-rest","namespace":"default"},"spec":{"clusterRef":"vm-edge","address":"10.82.0.104","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}'
out=$(rest_call POST /api/v1/vips tenant-a "$rest_body_json"); status=$(rest_status "$out"); body=$(rest_body "$out")
[ "$status" = "201" ] || fail "tenant-a REST create on vm-site returned ${status}: ${body}"
out=$(rest_call POST /api/v1/vips tenant-a '{"metadata":{"name":"bm-rest","namespace":"default"},"spec":{"clusterRef":"bm-edge","address":"10.90.0.12","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}')
status=$(rest_status "$out"); [ "$status" = "403" ] || fail "tenant-a REST create on bm-site returned ${status}, want 403"
out=$(rest_call GET /api/v1/vips/default/bm-web tenant-a ""); status=$(rest_status "$out"); [ "$status" = "403" ] || fail "tenant-a REST get bm-web returned ${status}, want 403"
out=$(rest_call GET /api/v1/vips tenant-a ""); body=$(rest_body "$out")
printf '%s' "$body" | jq -e '[.items[].metadata.name] | index("bm-web") == null' >/dev/null
echo "    PASS: tenant-a was isolated to vm-site for gRPC and REST"

log "testing certificate rotation (same identity, new key/certificate)"
uuid_before=$(agent_uuid lb03)
fp_before=$(ctl "agent list" | jq -r '.agents[] | select(.nodeName == "lb03") | .certFingerprint')
ssh_vm_root "$LB3" <<'SAVE'
set -e
cp /etc/arca-lb/agent/lb03.crt /tmp/arcalb-v023/old-lb03.crt
cp /etc/arca-lb/agent/lb03.key /tmp/arcalb-v023/old-lb03.key
chown ubuntu:ubuntu /tmp/arcalb-v023/old-lb03.crt /tmp/arcalb-v023/old-lb03.key
chmod 0600 /tmp/arcalb-v023/old-lb03.crt /tmp/arcalb-v023/old-lb03.key
SAVE
scp "${SSH_OPTS[@]}" "${SSH_USER}@${LB3}:/tmp/arcalb-v023/old-lb03.crt" "$WORK/old-lb03.crt"
scp "${SSH_OPTS[@]}" "${SSH_USER}@${LB3}:/tmp/arcalb-v023/old-lb03.key" "$WORK/old-lb03.key"
scp "${SSH_OPTS[@]}" "$WORK/certs/lb03-new.crt" "$WORK/certs/lb03-new.key" "${SSH_USER}@${LB3}:/tmp/arcalb-v023/"
ssh_vm_root "$LB3" <<'ROTATE'
set -e
install -m 0640 -o root -g arcalb /tmp/arcalb-v023/lb03-new.crt /etc/arca-lb/agent/lb03.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v023/lb03-new.key /etc/arca-lb/agent/lb03.key
systemctl restart arcalb-agent
ROTATE
wait_until "lb03 Agent applied after rotation" "$TIMEOUT" agent_applied lb03
uuid_after=$(agent_uuid lb03)
fp_after=$(ctl "agent list" | jq -r '.agents[] | select(.nodeName == "lb03") | .certFingerprint')
[ "$uuid_before" = "$uuid_after" ] || fail "lb03 UUID changed across rotation"
[ "$fp_before" != "$fp_after" ] || fail "lb03 fingerprint did not change across rotation"
ctl "agent list" | jq -e --arg uuid "$uuid_before" '.agents[] | select(.agentUuid == $uuid) | (.revokedFingerprints | length) >= 1' >/dev/null
scp "${SSH_OPTS[@]}" "$WORK/old-agent.yaml" "${SSH_USER}@${LB3}:/tmp/arcalb-v023/old-agent.yaml"
ssh_vm "$LB3" "sudo timeout 6 /usr/local/bin/arcalb-agent --config=/tmp/arcalb-v023/old-agent.yaml > /tmp/arcalb-v023/old-agent.out 2>&1 || true"
ssh_vm "$LB3" "sudo cat /tmp/arcalb-v023/old-agent.out" >"$WORK/old-agent.out" 2>&1 || true
grep -q "revoked or rotated\|PermissionDenied" "$WORK/old-agent.out" || { cat "$WORK/old-agent.out" >&2; fail "old certificate was not rejected"; }
echo "    PASS: rotation preserved UUID, changed fingerprint and rejected old certificate"

log "testing revocation and node retirement"
uuid_lb04=$(agent_uuid lb04)
ctl "agent revoke --uuid ${uuid_lb04} --reason node-retired" >/dev/null
ctl "agent list" | jq -e --arg uuid "$uuid_lb04" '.agents[] | select(.agentUuid == $uuid) | .revoked == true and .revocationReason == "node-retired"' >/dev/null
ssh_vm_root "$LB4" 'systemctl restart arcalb-agent' >/dev/null 2>&1 || true
sleep 4
ssh_vm "$LB4" "sudo journalctl -u arcalb-agent --since '15 seconds ago' --no-pager" >"$WORK/lb04-revoked.log" 2>&1 || true
grep -q "registration is revoked\|PermissionDenied" "$WORK/lb04-revoked.log" || { cat "$WORK/lb04-revoked.log" >&2; fail "revoked lb04 reconnect was not rejected"; }
ssh_vm_root "$LB4" 'systemctl stop arcalb-agent' >/dev/null 2>&1 || true
wait_until "lb03 Agent remains applied after lb04 retirement" 30 agent_applied lb03
echo "    PASS: revoked Agent was rejected on reconnect and remaining Agent stayed healthy"

log "all v0.23.0 security acceptance checks passed"
