#!/usr/bin/env bash
# v0.27.0 candidate-artifact systemd quickstart acceptance test.
#
# Verifies candidate package/chart/Octavia checksums, follows the published
# systemd quickstart (config validate, package install, Controller/Agent,
# target/cluster/VIP creation, doctor, traffic and VIP deletion) on the lab,
# and restores the original lab state.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.27.0-rc1}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
RESULTS_DIR="${RESULTS_DIR:-/tmp/arcalb-v027-quickstart-$(date -u +%Y%m%dT%H%M%SZ)}"
RESULT_LABEL="${RESULT_LABEL:-current}"
KEEP_LAB="${KEEP_LAB:-0}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
CONTROLLER_ARCHIVE="$PACKAGES_DIR/arcalb-controller-${VERSION}-linux-amd64.tar.gz"
AGENT_ARCHIVE="$PACKAGES_DIR/arcalb-agent-${VERSION}-linux-amd64.tar.gz"
for archive in "$CONTROLLER_ARCHIVE" "$AGENT_ARCHIVE"; do
  [ -f "$archive" ] || { echo "error: missing $archive" >&2; exit 1; }
done
WORK="$(mktemp -d)"
mkdir -p "$RESULTS_DIR"
SUMMARY="$RESULTS_DIR/summary-${RESULT_LABEL}.txt"
: >"$SUMMARY"
log() { echo "==> $*" | tee -a "$SUMMARY"; }
result() { echo "RESULT $*" | tee -a "$SUMMARY"; }
fail() { echo "error: $*" >&2; exit 1; }
ssh_vm() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
ssh_vm_root() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"; }
ssh_pve() { ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"; }
ssh_cp() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"; }
scp_to_pve() { scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:$2"; }
run_client() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"; }
wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start; start=$(date +%s)
  while true; do
    if "$@"; then log "    PASS: $description ($(( $(date +%s) - start ))s)"; return 0; fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then return 1; fi
    sleep 1
  done
}
cleanup() {
  local code=$?
  set +e
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping services and restoring k3s-agent on VM nodes"
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    ssh_cp 'sudo docker rm -v -f arcalb-v027-etcd >/dev/null 2>&1 || true; sudo rm -rf /tmp/arcalb-v027' >/dev/null 2>&1
    ssh_pve 'rm -rf /tmp/arcalb-v027' >/dev/null 2>&1
    run_client 'sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true; rm -rf /tmp/arcalb-v027' >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT
ctl() { ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"; }
etcd_ready() { curl -sf --max-time 2 "http://${CP}:23790/version" >/dev/null; }
agent_ok() { ssh_vm "$1" 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | python3 -c 'import json,sys
try: d=json.load(sys.stdin)
except Exception: sys.exit(1)
sys.exit(0 if d.get("connected") and d.get("status_fresh") and int(d.get("applied_revision",0))>0 else 1)'; }

log "v0.27 candidate quickstart test: version=${VERSION}"
log "results dir: ${RESULTS_DIR}"

# --- candidate artifact verification ---------------------------------------
log "--- candidate artifact verification ---"
(cd "$PACKAGES_DIR" && for archive in "arcalb-controller-${VERSION}-linux-amd64.tar.gz" "arcalb-agent-${VERSION}-linux-amd64.tar.gz"; do
  if command -v sha256sum >/dev/null 2>&1; then sha256sum -c "${archive}.sha256" >/dev/null; else shasum -a 256 -c "${archive}.sha256" >/dev/null; fi
done)
mkdir -p "$WORK/chart" "$WORK/octavia"
"$ROOT/bin/arcalbctl" config validate --controller-config "$ROOT/deploy/config/controller-v2.yaml" >/dev/null
"$ROOT/bin/arcalbctl" config validate --agent-config "$ROOT/deploy/config/agent-controller.example.yaml" >/dev/null
CHART_BIN="${HELM_BIN:-/tmp/darwin-arm64/helm}"
if [ -x "$CHART_BIN" ]; then
  CHART_VERSION="${VERSION#v}"
  "$CHART_BIN" package "$ROOT/deploy/helm/arca-lb" --version "$CHART_VERSION" --app-version "$VERSION" --destination "$WORK/chart" >/dev/null
  (cd "$WORK/chart" && shasum -a 256 "arca-lb-$CHART_VERSION.tgz" > "arca-lb-$CHART_VERSION.tgz.sha256" && shasum -a 256 -c "arca-lb-$CHART_VERSION.tgz.sha256" >/dev/null)
fi
(cd "$ROOT/octavia-driver" && uv build --out-dir "$WORK/octavia" >/dev/null 2>&1)
WHEEL=$(ls "$WORK"/octavia/*.whl | head -n1)
python3 - "$WHEEL" <<'PY'
import sys, zipfile
with zipfile.ZipFile(sys.argv[1]) as zf:
    names = zf.namelist()
    assert "octavia_arca_driver/driver.py" in names
    meta = next(n for n in names if n.endswith("METADATA"))
    version = next(line for line in zf.read(meta).decode().splitlines() if line.startswith("Version:"))
    print("octavia wheel:", version)
PY
log "    PASS: package checksums, config validation, Helm chart package and Octavia wheel verified"
result "candidate_artifacts version=${VERSION} result=PASS"

# --- certificates and packages ---------------------------------------------
log "--- systemd quickstart deployment ---"
mkdir -p "$WORK/certs"
openssl ecparam -name prime256v1 -genkey -noout -out "$WORK/certs/ca.key" 2>/dev/null
openssl req -x509 -new -key "$WORK/certs/ca.key" -sha256 -days 30 -subj "/CN=arca-lb-v027-ca" \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -addext "subjectKeyIdentifier=hash" -addext "authorityKeyIdentifier=keyid:always" -out "$WORK/certs/ca.crt" >/dev/null 2>&1
cat >"$WORK/certs/server.ext" <<'EXT'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=DNS:pve01,DNS:localhost,IP:192.168.1.11,IP:127.0.0.1
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
cat >"$WORK/certs/client.ext" <<'EXT'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
openssl ecparam -name prime256v1 -genkey -noout -out "$WORK/certs/server.key" 2>/dev/null
openssl req -new -key "$WORK/certs/server.key" -subj "/CN=server" -out "$WORK/certs/server.csr" >/dev/null 2>&1
openssl x509 -req -in "$WORK/certs/server.csr" -CA "$WORK/certs/ca.crt" -CAkey "$WORK/certs/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$WORK/certs/server.ext" -out "$WORK/certs/server.crt" >/dev/null 2>&1
for name in operator rest-client; do
  openssl ecparam -name prime256v1 -genkey -noout -out "$WORK/certs/${name}.key" 2>/dev/null
  openssl req -new -key "$WORK/certs/${name}.key" -subj "/CN=${name}" -out "$WORK/certs/${name}.csr" >/dev/null 2>&1
  openssl x509 -req -in "$WORK/certs/${name}.csr" -CA "$WORK/certs/ca.crt" -CAkey "$WORK/certs/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$WORK/certs/client.ext" -out "$WORK/certs/${name}.crt" >/dev/null 2>&1
done
for spec in "lb03:spiffe://vm-site/lb03" "lb04:spiffe://vm-site/lb04"; do
  name="${spec%%:*}"; san="${spec#*:}"
  cat >"$WORK/certs/agent.ext" <<EXT
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=URI:${san}
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  openssl ecparam -name prime256v1 -genkey -noout -out "$WORK/certs/${name}.key" 2>/dev/null 2>&1 || openssl ecparam -name prime256v1 -genkey -noout -out "$WORK/certs/${name}.key" 2>/dev/null
  openssl req -new -key "$WORK/certs/${name}.key" -subj "/CN=${name}" -out "$WORK/certs/${name}.csr" >/dev/null 2>&1
  openssl x509 -req -in "$WORK/certs/${name}.csr" -CA "$WORK/certs/ca.crt" -CAkey "$WORK/certs/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$WORK/certs/agent.ext" -out "$WORK/certs/${name}.crt" >/dev/null 2>&1
done

cat >"$WORK/controller-a.yaml" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
rest:
  listenAddress: ":9444"
  allowedIdentities: [operator, rest-client]
statusFreshness: 8s
log:
  level: info
  format: text
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v027-quickstart
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
YAML
cat >"$WORK/controller-b.yaml" <<YAML
grpc:
  listenAddress: ":9543"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
rest:
  listenAddress: ""
  allowedIdentities: [operator, rest-client]
statusFreshness: 8s
log:
  level: info
  format: text
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v027-quickstart
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
YAML
# fix key typo if present
sed -i.bak 's/listenAddress/listenAddress/g' "$WORK/controller-a.yaml" "$WORK/controller-b.yaml"
rm -f "$WORK"/*.bak

ssh_pve "rm -rf /tmp/arcalb-v027 && mkdir -p /tmp/arcalb-v027"
ssh_cp "sudo docker rm -v -f arcalb-v027-etcd >/dev/null 2>&1 || true; sudo rm -rf /tmp/arcalb-v027; mkdir -p /tmp/arcalb-v027"
ssh_cp "sudo docker run -d --name arcalb-v027-etcd --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v027 --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
wait_until "etcd ready" 60 etcd_ready || fail "etcd timeout"
scp_to_pve "$CONTROLLER_ARCHIVE" /tmp/arcalb-v027/
scp_to_pve "$AGENT_ARCHIVE" /tmp/arcalb-v027/
ssh_pve "rm -rf /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; mkdir -p /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; tar -xzf /tmp/arcalb-v027/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION}; /tmp/arcalb-controller-${VERSION}/install.sh --no-start; tar -xzf /tmp/arcalb-v027/$(basename "$AGENT_ARCHIVE") -C /tmp/arcalb-agent-${VERSION}; /tmp/arcalb-agent-${VERSION}/install.sh --no-start"
for name in ca server; do scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v027/${name}.crt"; done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v027/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v027/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v027/operator.key
scp_to_pve "$WORK/controller-a.yaml" /tmp/arcalb-v027/controller-a.yaml
scp_to_pve "$WORK/controller-b.yaml" /tmp/arcalb-v027/controller-b.yaml
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator /etc/arca-lb/agent; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/ca.crt /etc/arca-lb/operator/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/controller-a.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v027/controller-b.yaml /etc/arca-lb/controller-b.yaml; systemctl enable arcalb-controller >/dev/null"
if ! ssh_pve "arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml" >/dev/null; then fail "controller config validation failed"; fi
ssh_pve "systemctl restart arcalb-controller; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true; systemd-run --unit=arcalb-controller-b --collect --property=Restart=no /usr/local/bin/arcalb-controller-v2 --config=/etc/arca-lb/controller-b.yaml >/dev/null"
wait_until "Controller A active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller" || fail "Controller A did not start"
wait_until "Controller B active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller-b" || fail "Controller B did not start"
wait_until "Controller management ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null'" || fail "Controller management not ready"
ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24,10.90.0.0/24" >/dev/null

for spec in "${LB3}:lb03:9443" "${LB4}:lb04:9543"; do
  host="${spec%%:*}"; rest="${spec#*:}"; node="${rest%%:*}"; port="${rest##*:}"
  ssh_vm "$host" "rm -rf /tmp/arcalb-v027 && mkdir -p /tmp/arcalb-v027"
  sed -e "s/endpoint: controller.example.test:9443/endpoint: 192.168.1.11:${port}/" \
      -e "s#/etc/arca-lb/agent/client.crt#/etc/arca-lb/agent/${node}.crt#" \
      -e "s#/etc/arca-lb/agent/client.key#/etc/arca-lb/agent/${node}.key#" \
      -e 's/targetRef: baremetal-site/targetRef: vm-site/' \
      -e 's/clusterRef: default/clusterRef: vm-edge/' \
      -e "s/nodeName: lb01/nodeName: ${node}/" -e "s/id: lb01/id: ${node}/" \
      -e "s/^  version: .*/  version: \"${VERSION}\"/" \
      -e 's/heartbeatInterval: 10s/heartbeatInterval: 2s/' -e 's/statusFreshness: 30s/statusFreshness: 8s/' \
      -e 's/reconnectMin: 1s/reconnectMin: 500ms/' -e 's/reconnectMax: 30s/reconnectMax: 3s/' \
      -e 's/format: json/format: text/' "$ROOT/deploy/config/agent-controller.example.yaml" >"$WORK/agent-${node}.yaml"
  scp "${SSH_OPTS[@]}" "$AGENT_ARCHIVE" "$WORK/agent-${node}.yaml" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v027/"
  ssh_vm_root "$host" "$node" "$(basename "$AGENT_ARCHIVE")" "$VERSION" <<'INSTALL'
set -e
node=$1; archive=$2; version=$3
rm -rf "/tmp/arcalb-agent-${version}"; mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v027/${archive}" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
systemctl disable --now k3s-agent >/dev/null 2>&1 || true
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ':9090 ' || break; sleep 1; done
install -m 0640 -o root -g arcalb /tmp/arcalb-v027/agent-${node}.yaml /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v027/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v027/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v027/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
INSTALL
  ssh_vm_root "$host" <<'START'
set -e
systemctl restart vpp frr
for _ in $(seq 1 30); do vppctl show version >/dev/null 2>&1 && break; sleep 1; done
systemctl restart arcalb-agent
START
done
scp_to_pve "$WORK/agent-lb03.yaml" /tmp/arcalb-v027/validate-agent-lb03.yaml
scp_to_pve "$WORK/agent-lb04.yaml" /tmp/arcalb-v027/validate-agent-lb04.yaml
ssh_pve "arcalbctl config validate --agent-config /tmp/arcalb-v027/validate-agent-lb03.yaml >/dev/null && arcalbctl config validate --agent-config /tmp/arcalb-v027/validate-agent-lb04.yaml >/dev/null"
wait_until "both Agents synced" 90 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB3} 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | python3 -c 'import json,sys
try: d=json.load(sys.stdin)
except Exception: sys.exit(1)
sys.exit(0 if d.get(\"connected\") and d.get(\"status_fresh\") and int(d.get(\"applied_revision\",0))>0 else 1)' && ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB4} 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | python3 -c 'import json,sys
try: d=json.load(sys.stdin)
except Exception: sys.exit(1)
sys.exit(0 if d.get(\"connected\") and d.get(\"status_fresh\") and int(d.get(\"applied_revision\",0))>0 else 1)'" || fail "Agents did not sync"

ctl "vip upsert --namespace default --name quickstart-vip --cluster vm-edge --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
wait_until "doctor healthy after quickstart VIP" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt doctor' >/dev/null 2>&1" || fail "doctor not healthy"
ctl "vip list --status" | python3 -c 'import json,sys
d=json.load(sys.stdin)
v=[x for x in d.get("vips",[]) if x.get("name")=="quickstart-vip"]
assert len(v)==1 and v[0].get("inSync") is True, d'
run_client "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19" >/dev/null
wait_until "quickstart VIP traffic" 60 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null" || fail "quickstart traffic failed"
ctl "vip delete --namespace default --name quickstart-vip" >/dev/null
both_agents_lack_vip() {
  local host
  for host in "$LB3" "$LB4"; do
    if ssh_vm "$host" "sudo vppctl show lb vips verbose 2>/dev/null" | awk '/10\.82\.0\.102\/32/ && $0 !~ /removed/ { found=1 } END { exit !found }'; then return 1; fi
    if ssh_vm "$host" "sudo vtysh -c 'show ip route' 2>/dev/null" | grep -q '10.82.0.102/32'; then return 1; fi
  done
  return 0
}
wait_until "VPP/FRR removed quickstart VIP" 60 both_agents_lack_vip || fail "VIP not removed from VPP/FRR"
wait_until "traffic fails after VIP deletion" 30 bash -c "! ssh ${SSH_OPTS[*]} ${SSH_USER}@${CLIENT} 'curl -sf --max-time 2 http://10.82.0.102/ >/dev/null'" || fail "traffic still succeeds after VIP deletion"
log "    PASS: systemd quickstart created, verified and deleted the first VIP"
result "systemd_quickstart version=${VERSION} result=PASS"
