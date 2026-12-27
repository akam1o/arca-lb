#!/usr/bin/env bash
# v0.23.0 backup/restore and reconciliation acceptance test for etcd, MySQL and
# PostgreSQL. Runs a Controller + noop systemd Agent on pve01 and storage
# containers on arcalb-cp. No Kubernetes is used.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.23.0-rc1}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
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
ssh_pve() { ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"; }
ssh_cp() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"; }
scp_to_pve() { scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:$2"; }

cleanup() {
  local code=$?
  set +e
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping test services and storage containers"
    ssh_pve 'systemctl disable --now arcalb-agent arcalb-controller >/dev/null 2>&1 || true' >/dev/null 2>&1
    ssh_cp 'for c in arcalb-etcd-v023-orig arcalb-etcd-v023-restore arcalb-mysql-v023-orig arcalb-mysql-v023-restore arcalb-postgres-v023-orig arcalb-postgres-v023-restore; do sudo docker rm -f "$c" >/dev/null 2>&1 || true; done; sudo rm -rf /tmp/arcalb-v023' >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start; start=$(date +%s)
  while true; do
    if "$@"; then echo "    PASS: $description ($(( $(date +%s) - start ))s)"; return 0; fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then fail "timeout waiting for $description (${timeout}s)"; fi
    sleep 1
  done
}

ctl() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"
}
ctl_quiet() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*" 2>/dev/null
}
agent_uuid() { ctl "agent list" | jq -r '.agents[] | select(.nodeName == "pve01") | .agentUuid' | head -n1; }
agent_report_applied_rev() {
  local uuid="$1" rev="$2"
  ctl "report get --uuid ${uuid}" | jq -e --argjson rev "$rev" '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) == $rev)' >/dev/null
}
agent_report_blocked() {
  local uuid="$1" rev="$2"
  ctl "report get --uuid ${uuid}" | jq -e --argjson rev "$rev" '.found == true and .report.status == "APPLY_STATUS_FAILED" and ((.report.revision | tonumber) == $rev) and (.report.error | contains("restore reconciliation required"))' >/dev/null
}
agent_initial_applied() {
  local uuid
  uuid=$(agent_uuid)
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  agent_report_applied_rev "$uuid" 4
}
controller_ready() { ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null 2>&1"; }
agent_status_rev() { ssh_pve "curl -sf http://127.0.0.1:19090/status" | jq -e --argjson rev "$1" '(.applied_revision | tonumber) == $rev' >/dev/null; }

gen_certs() {
  local dir="$WORK/certs"; mkdir -p "$dir"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key" 2>/dev/null
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 -subj "/CN=arca-lb-v023-restore-ca" \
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
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/operator.key" 2>/dev/null
  openssl req -new -key "$dir/operator.key" -subj "/CN=operator" -out "$dir/operator.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/operator.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/client.ext" -out "$dir/operator.crt" >/dev/null 2>&1
  cat >"$dir/agent.ext" <<'EXT'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=URI:spiffe://bm-site/pve01
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/pve01.key" 2>/dev/null
  openssl req -new -key "$dir/pve01.key" -subj "/CN=pve01" -out "$dir/pve01.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/pve01.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/agent.ext" -out "$dir/pve01.crt" >/dev/null 2>&1
}

write_controller_config() {
  local file="$1" storage="$2"
  case "$storage" in
    etcd)
      cat >"$file" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v023-restore-etcd
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
statusFreshness: 8s
log:
  level: info
  format: text
YAML
      ;;
    etcd-restored)
      cat >"$file" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23791]
    keyPrefix: /arca-lb/controller/v1-v023-restore-etcd
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
statusFreshness: 8s
log:
  level: info
  format: text
YAML
      ;;
    mysql)
      cat >"$file" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
storage:
  type: mysql
  mysql:
    host: ${CP}
    port: 13306
    user: root
    password: root
    database: arcalb
    watchPollInterval: 100ms
statusFreshness: 8s
log:
  level: info
  format: text
YAML
      ;;
    mysql-restored)
      cat >"$file" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
storage:
  type: mysql
  mysql:
    host: ${CP}
    port: 13307
    user: root
    password: root
    database: arcalb_restore
    watchPollInterval: 100ms
statusFreshness: 8s
log:
  level: info
  format: text
YAML
      ;;
    postgres)
      cat >"$file" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
storage:
  type: postgres
  postgres:
    host: ${CP}
    port: 15432
    user: arcalb
    password: arcalb
    database: arcalb
    sslMode: disable
    watchPollInterval: 100ms
statusFreshness: 8s
log:
  level: info
  format: text
YAML
      ;;
    postgres-restored)
      cat >"$file" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
storage:
  type: postgres
  postgres:
    host: ${CP}
    port: 15433
    user: arcalb
    password: arcalb
    database: arcalb_restore
    sslMode: disable
    watchPollInterval: 100ms
statusFreshness: 8s
log:
  level: info
  format: text
YAML
      ;;
  esac
}

install_controller_config() {
  local storage="$1"
  write_controller_config "$WORK/controller-${storage}.yaml" "$storage"
  scp_to_pve "$WORK/controller-${storage}.yaml" "/tmp/arcalb-v023/controller-${storage}.yaml"
  ssh_pve "install -m 0640 -o root -g arcalb /tmp/arcalb-v023/controller-${storage}.yaml /etc/arca-lb/controller.yaml; systemctl restart arcalb-controller"
}

start_storage() {
  local backend="$1"
  case "$backend" in
    etcd)
      ssh_cp "sudo docker rm -f arcalb-etcd-v023-orig arcalb-etcd-v023-restore >/dev/null 2>&1 || true; sudo rm -rf /tmp/arcalb-v023/etcd-orig /tmp/arcalb-v023/etcd-restore; mkdir -p /tmp/arcalb-v023/etcd-orig /tmp/arcalb-v023/etcd-restore; sudo docker run -d --name arcalb-etcd-v023-orig --restart unless-stopped -p 23790:2379 -v /tmp/arcalb-v023/etcd-orig:/etcd-data quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-orig --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
      wait_until "etcd original ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null"
      ;;
    mysql)
      ssh_cp "sudo docker rm -f arcalb-mysql-v023-orig arcalb-mysql-v023-restore >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-mysql-v023-orig --restart unless-stopped -p 13306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=arcalb mysql:8.0.32 >/dev/null"
      wait_until "mysql original ready" 120 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${CP} 'sudo docker exec arcalb-mysql-v023-orig mysql -uroot -proot -e \"SELECT 1\" >/dev/null 2>&1' >/dev/null 2>&1"
      ;;
    postgres)
      ssh_cp "sudo docker rm -f arcalb-postgres-v023-orig arcalb-postgres-v023-restore >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-postgres-v023-orig --restart unless-stopped -p 15432:5432 -e POSTGRES_USER=arcalb -e POSTGRES_PASSWORD=arcalb -e POSTGRES_DB=arcalb postgres:16-alpine >/dev/null"
      wait_until "postgres original ready" 120 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${CP} 'sudo docker exec arcalb-postgres-v023-orig pg_isready -U arcalb -d arcalb' >/dev/null 2>&1"
      ;;
  esac
}

backup_storage() {
  local backend="$1"
  case "$backend" in
    etcd)
      ssh_cp "sudo docker exec arcalb-etcd-v023-orig etcdctl --endpoints=http://127.0.0.1:2379 snapshot save /etcd-data/backup.db >/dev/null"
      ;;
    mysql)
      ssh_cp "sudo docker exec arcalb-mysql-v023-orig mysqldump -uroot -proot --single-transaction --routines arcalb" >"$WORK/mysql.sql"
      ;;
    postgres)
      ssh_cp "sudo docker exec arcalb-postgres-v023-orig pg_dump -U arcalb --clean --if-exists arcalb" >"$WORK/postgres.sql"
      ;;
  esac
}

restore_storage() {
  local backend="$1"
  case "$backend" in
    etcd)
      ssh_cp "sudo docker run --rm -v /tmp/arcalb-v023/etcd-orig:/backup -v /tmp/arcalb-v023/etcd-restore:/etcd-data quay.io/coreos/etcd:v3.5.17 etcdctl snapshot restore /backup/backup.db --name arcalb-restore --data-dir /etcd-data --initial-cluster arcalb-restore=http://127.0.0.1:2380 --initial-advertise-peer-urls http://127.0.0.1:2380 >/dev/null"
      ssh_cp "sudo docker run -d --name arcalb-etcd-v023-restore --restart unless-stopped -p 23791:2379 -v /tmp/arcalb-v023/etcd-restore:/etcd-data quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-restore --data-dir /etcd-data --initial-advertise-peer-urls http://127.0.0.1:2380 --initial-cluster arcalb-restore=http://127.0.0.1:2380 --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
      wait_until "etcd restored ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23791/version >/dev/null"
      ;;
    mysql)
      ssh_cp "sudo docker run -d --name arcalb-mysql-v023-restore --restart unless-stopped -p 13307:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=arcalb_restore mysql:8.0.32 >/dev/null"
      wait_until "mysql restored ready" 120 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${CP} 'sudo docker exec arcalb-mysql-v023-restore mysql -uroot -proot -e \"SELECT 1\" >/dev/null 2>&1' >/dev/null 2>&1"
      ssh_cp "sudo docker exec -i arcalb-mysql-v023-restore mysql -uroot -proot arcalb_restore" <"$WORK/mysql.sql"
      ;;
    postgres)
      ssh_cp "sudo docker run -d --name arcalb-postgres-v023-restore --restart unless-stopped -p 15433:5432 -e POSTGRES_USER=arcalb -e POSTGRES_PASSWORD=arcalb -e POSTGRES_DB=arcalb_restore postgres:16-alpine >/dev/null"
      wait_until "postgres restored ready" 120 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${CP} 'sudo docker exec arcalb-postgres-v023-restore pg_isready -U arcalb -d arcalb_restore' >/dev/null 2>&1"
      ssh_cp "sudo docker exec -i arcalb-postgres-v023-restore psql -U arcalb -d arcalb_restore -v ON_ERROR_STOP=1" <"$WORK/postgres.sql" >/dev/null
      ;;
  esac
}

stop_backend() {
  local backend="$1"
  ssh_pve 'systemctl stop arcalb-agent arcalb-controller >/dev/null 2>&1 || true' >/dev/null 2>&1
  case "$backend" in
    etcd) ssh_cp 'sudo docker rm -f arcalb-etcd-v023-orig arcalb-etcd-v023-restore >/dev/null 2>&1 || true' >/dev/null 2>&1 ;;
    mysql) ssh_cp 'sudo docker rm -f arcalb-mysql-v023-orig arcalb-mysql-v023-restore >/dev/null 2>&1 || true' >/dev/null 2>&1 ;;
    postgres) ssh_cp 'sudo docker rm -f arcalb-postgres-v023-orig arcalb-postgres-v023-restore >/dev/null 2>&1 || true' >/dev/null 2>&1 ;;
  esac
}

run_backend_test() {
  local backend="$1"
  log "=== backup/restore test: ${backend} ==="
  start_storage "$backend"
  install_controller_config "$backend"
  wait_until "${backend} Controller ready" 60 controller_ready
  ctl "target upsert --name bm-site --type BareMetal --region lab" >/dev/null
  ctl "cluster upsert --name bm-edge --target bm-site --nodes pve01 --allowed-namespaces default --vip-ranges 10.90.0.0/24" >/dev/null
  ctl "vip upsert --namespace default --name bm-web --cluster bm-edge --address 10.90.0.10 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" >/dev/null
  ctl "vip upsert --namespace default --name bm-rest --cluster bm-edge --address 10.90.0.11 --port 80 --protocol TCP --encap GRE4 --owner rest:rest-client --backends 10.80.0.12:1" >/dev/null
  ssh_pve 'systemctl restart arcalb-agent'
  wait_until "${backend} Agent enrolled and applied revision 4" "$TIMEOUT" agent_initial_applied
  local uuid; uuid=$(agent_uuid)
  backup_storage "$backend"

  # Commit a post-backup change and let the running Agent apply revision 5.
  ctl "vip upsert --namespace default --name bm-post --cluster bm-edge --address 10.90.0.12 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" >/dev/null
  wait_until "${backend} Agent applied post-backup revision 5" "$TIMEOUT" agent_report_applied_rev "$uuid" 5

  # Restore the backup into a separate storage environment and point the
  # Controller at it. The running Agent is ahead of restored revision 4.
  ssh_pve 'systemctl stop arcalb-controller'
  restore_storage "$backend"
  local recovery_start; recovery_start=$(date +%s)
  install_controller_config "${backend}-restored"
  wait_until "${backend} restored Controller ready" 60 controller_ready
  wait_until "${backend} stale snapshot blocked and reported" "$TIMEOUT" agent_report_blocked "$uuid" 5
  agent_status_rev 5 || fail "${backend} Agent applied a stale snapshot instead of keeping revision 5"
  echo "    PASS: ${backend} restored Controller blocked stale revision 4 snapshot while Agent stayed at revision 5"

  local reconcile; reconcile=$(ctl "restore reconcile")
  echo "    ${backend} reconcile: $(printf '%s' "$reconcile" | tr '\n' ' ')"
  printf '%s' "$reconcile" | jq -e '((.previousRevision | tonumber) == 4) and ((.maxObservedRevision | tonumber) == 5) and ((.newRevision | tonumber) == 6) and .forceSnapshot == true and (((.agentsRemoved // 0) | tonumber) == 0)' >/dev/null || fail "${backend} reconcile response unexpected: ${reconcile}"
  wait_until "${backend} Agent applied reconciled revision 6" "$TIMEOUT" agent_report_applied_rev "$uuid" 6
  wait_until "${backend} Agent status at revision 6" 30 agent_status_rev 6
  local recovery_seconds=$(( $(date +%s) - recovery_start ))
  [ "$(agent_uuid)" = "$uuid" ] || fail "${backend} Agent UUID changed across restore"
  ctl "vip list" | jq -e '[.vips[].name] | sort == ["bm-rest", "bm-web"]' >/dev/null || fail "${backend} restored VIP set unexpected (post-backup bm-post should be lost)"
  ctl "vip list" | jq -e '.vips[] | select(.name == "bm-rest") | .owner == "rest:rest-client"' >/dev/null || fail "${backend} ownership was not preserved"
  if ctl "vip delete --namespace default --name bm-rest" >"$WORK/${backend}-owner.out" 2>&1; then fail "${backend} cross-owner delete succeeded after restore"; fi
  grep -q "PermissionDenied" "$WORK/${backend}-owner.out" || fail "${backend} cross-owner delete denial missing"
  echo "    PASS: ${backend} restore reconciled to revision 6 in ${recovery_seconds}s; lost update window (4,5]; ownership and UUID preserved"
  stop_backend "$backend"
}

log "generating certificates and installing packages on pve01"
gen_certs
cat >"$WORK/agent.yaml" <<'YAML'
agent:
  id: pve01
  source: controller
  reconcileInterval: 30s
controller:
  endpoint: 192.168.1.11:9443
  certFile: /etc/arca-lb/agent/pve01.crt
  keyFile: /etc/arca-lb/agent/pve01.key
  caFile: /etc/arca-lb/agent/ca.crt
  targetRef: bm-site
  clusterRef: bm-edge
  nodeName: pve01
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
  enabled: true
  address: "127.0.0.1:19090"
log:
  level: info
  format: text
YAML
ssh_pve "rm -rf /tmp/arcalb-v023 && mkdir -p /tmp/arcalb-v023"
scp_to_pve "$CONTROLLER_ARCHIVE" /tmp/arcalb-v023/
scp_to_pve "$AGENT_ARCHIVE" /tmp/arcalb-v023/
scp_to_pve "$WORK/agent.yaml" /tmp/arcalb-v023/agent.yaml
for name in ca server; do scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v023/${name}.crt"; done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v023/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v023/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v023/operator.key
scp_to_pve "$WORK/certs/pve01.crt" /tmp/arcalb-v023/pve01.crt
scp_to_pve "$WORK/certs/pve01.key" /tmp/arcalb-v023/pve01.key
ssh_pve "rm -rf /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; mkdir -p /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; tar -xzf /tmp/arcalb-v023/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION}; /tmp/arcalb-controller-${VERSION}/install.sh --no-start; tar -xzf /tmp/arcalb-v023/$(basename "$AGENT_ARCHIVE") -C /tmp/arcalb-agent-${VERSION}; /tmp/arcalb-agent-${VERSION}/install.sh --no-start"
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator /etc/arca-lb/agent; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/ca.crt /etc/arca-lb/operator/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/agent.yaml /etc/arca-lb/agent.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/ca.crt /etc/arca-lb/agent/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/pve01.crt /etc/arca-lb/agent/pve01.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023/pve01.key /etc/arca-lb/agent/pve01.key; systemctl enable arcalb-controller arcalb-agent >/dev/null"

for backend in etcd mysql postgres; do
  run_backend_test "$backend"
done
log "all v0.23.0 backup/restore acceptance checks passed for etcd, MySQL and PostgreSQL"
