#!/usr/bin/env bash
# Validate highly available Operator failover on the Proxmox lab.
# Requires at least 2 Operator replicas with leader election enabled.
set -euo pipefail

NAMESPACE="${NAMESPACE:-arca-lb-system}"
LEASE_NAME="${LEASE_NAME:-arca-lb-operator.arca.io}"
VIP_NAME="${VIP_NAME:-web-vip-gre4}"
VIP_ADDRESS="${VIP_ADDRESS:-10.80.0.102}"
SSH_USER="${SSH_USER:-ubuntu}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
SSH_OPTS=("${SSH_OPTS[@]}")

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start
  start=$(date +%s)
  while true; do
    if "$@"; then
      echo "    PASS: $description ($(( $(date +%s) - start ))s)"
      return 0
    fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then
      echo "error: timeout waiting for $description (${timeout}s)" >&2
      return 1
    fi
    sleep 1
  done
}

operator_available() {
  local avail desired
  avail=$(kubectl get deployment arca-lb-operator -n "$NAMESPACE" -o jsonpath='{.status.availableReplicas}' 2>/dev/null || echo 0)
  desired=$(kubectl get deployment arca-lb-operator -n "$NAMESPACE" -o jsonpath='{.spec.replicas}' 2>/dev/null || echo 0)
  [ -n "$avail" ] && [ "$avail" = "$desired" ] && [ "$avail" -ge 2 ]
}

lease_holder() {
  kubectl get lease "$LEASE_NAME" -n "$NAMESPACE" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true
}

holder_changed() {
  local current
  current="$(lease_holder)"
  [ -n "$current" ] && [ "${current%%_*}" != "$LEADER_POD" ]
}

vip_status_current() {
  local gen obs
  gen=$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.metadata.generation}' 2>/dev/null || true)
  obs=$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.observedGeneration}' 2>/dev/null || true)
  [ -n "$gen" ] && [ "$gen" = "$obs" ]
}

vip_healthy() {
  [ "$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.healthyBackends}' 2>/dev/null)" = "2" ]
}

echo "==> checking HA Operator baseline"
wait_until "Operator deployment has 2 available replicas" 60 operator_available
LEADER="$(lease_holder)"
if [ -z "$LEADER" ]; then
  echo "error: leader election lease $LEASE_NAME has no holder" >&2
  exit 1
fi
LEADER_POD="${LEADER%%_*}"
echo "    leader pod: $LEADER_POD (holder $LEADER)"
wait_until "VIP healthy before failover" 30 vip_healthy
if ! ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"; then
  echo "error: baseline VIP traffic failed" >&2
  exit 1
fi
echo "    PASS: baseline VIP traffic works"

echo "==> 1. delete leader Operator pod and verify standby takes over"
start=$(date +%s)
kubectl delete pod -n "$NAMESPACE" "$LEADER_POD" --grace-period=0 --force >/dev/null 2>&1 || true
wait_until "Operator deployment returns to 2 available replicas" 90 operator_available
wait_until "leader election lease moves to another Operator pod" 60 holder_changed
new_leader="$(lease_holder)"
if [ "${new_leader%%_*}" = "$LEADER_POD" ]; then
  echo "error: lease holder did not change" >&2
  exit 1
fi
echo "    new leader pod: ${new_leader%%_*} (holder $new_leader)"
if ! ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"; then
  echo "error: VIP traffic failed during Operator failover" >&2
  exit 1
fi
echo "    PASS: VIP traffic continued during Operator failover"

echo "==> 2. status reconciliation works after failover"
kubectl patch virtualip "$VIP_NAME" --type=json -p='[{"op":"replace","path":"/spec/backends/0/weight","value":2}]' >/dev/null
wait_until "VIP observedGeneration catches up after failover update" 60 vip_status_current
kubectl patch virtualip "$VIP_NAME" --type=json -p='[{"op":"replace","path":"/spec/backends/0/weight","value":1}]' >/dev/null
wait_until "VIP observedGeneration catches up after restore update" 60 vip_status_current
wait_until "VIP healthy after failover updates" 30 vip_healthy
if ! ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"; then
  echo "error: VIP traffic failed after failover updates" >&2
  exit 1
fi
elapsed=$(( $(date +%s) - start ))
echo "    PASS: HA Operator failover and status recovery completed in ${elapsed}s"

echo "all Proxmox HA Operator tests passed"
