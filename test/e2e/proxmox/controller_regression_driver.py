#!/usr/bin/env python3
"""Controller regression traffic and change driver.

Runs on the lab client VM. It creates the representative VirtualIP set through
the authenticated Controller REST API, streams HTTP traffic through a dedicated
GRE4 VIP, and periodically toggles the VIP between one and two backends while
measuring commit latency, each Agent's ACK latency and the observed traffic
change separately. All timestamps use one monotonic clock.
"""

import argparse
import csv
import http.client
import json
import math
import random
import socket
import ssl
import sys
import threading
import time
import urllib.parse


class RESTClient:
    def __init__(self, endpoint, ca_file, cert_file, key_file, timeout=10.0):
        parsed = urllib.parse.urlparse(endpoint)
        if parsed.scheme != "https":
            raise ValueError("endpoint must be https")
        self.host = parsed.hostname
        self.port = parsed.port or 443
        self.timeout = timeout
        self.context = ssl.create_default_context(cafile=ca_file)
        self.context.load_cert_chain(certfile=cert_file, keyfile=key_file)
        self.conn = None

    def _connect(self):
        if self.conn is not None:
            try:
                self.conn.close()
            except Exception:
                pass
        self.conn = http.client.HTTPSConnection(
            self.host, self.port, context=self.context, timeout=self.timeout
        )

    def request(self, method, path, body=None):
        data = None
        headers = {"Accept": "application/json"}
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        for attempt in range(2):
            if self.conn is None:
                self._connect()
            start = time.monotonic_ns()
            try:
                self.conn.request(method, path, body=data, headers=headers)
                response = self.conn.getresponse()
                raw = response.read()
                end = time.monotonic_ns()
                payload = None
                if raw:
                    try:
                        payload = json.loads(raw.decode("utf-8"))
                    except ValueError:
                        payload = raw.decode("utf-8", "replace")
                return response.status, payload, (end - start) / 1e6
            except (http.client.HTTPException, OSError):
                try:
                    if self.conn is not None:
                        self.conn.close()
                except Exception:
                    pass
                self.conn = None
                if attempt == 1:
                    raise
        raise RuntimeError("unreachable")

    def close(self):
        if self.conn is not None:
            try:
                self.conn.close()
            except Exception:
                pass
            self.conn = None


class UniquePortHTTPConnection(http.client.HTTPConnection):
    """HTTP connection bound to a caller-selected local port.

    VPP's LB flow table keeps per-5-tuple backend affinity, so reusing a
    source port within its flow timeout would keep traffic on the previous
    backend even after the Controller removes it. The regression probe uses a
    fresh source port for every request so a stale backend response always
    indicates stale configuration rather than an intentional flow-table hit.
    """

    def __init__(self, host, port, timeout, local_port):
        super().__init__(host, port, timeout=timeout)
        self.local_port = local_port
        self.actual_local_port = 0

    def connect(self):
        last_error = None
        for _ in range(64):
            sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            sock.settimeout(self.timeout)
            try:
                sock.bind(("", self.local_port))
            except OSError as exc:
                sock.close()
                last_error = exc
                self.local_port = next_probe_port()
                continue
            try:
                sock.connect((self.host, self.port))
            except OSError:
                sock.close()
                raise
            self.sock = sock
            self.actual_local_port = sock.getsockname()[1]
            return
        raise last_error if last_error is not None else OSError("no local port")


_port_cursor = random.randint(40000, 46000)


def next_probe_port():
    global _port_cursor
    port = _port_cursor
    _port_cursor += 1
    if _port_cursor > 60999:
        _port_cursor = 40000
    return port


class TrafficProbe:
    def __init__(self, host, port, interval=0.1, timeout=5.0):
        self.host = host
        self.port = port
        self.interval = interval
        self.timeout = timeout
        self.records = []
        self.lock = threading.Lock()
        self.stop_event = threading.Event()
        self.thread = None
        self.failures = 0

    def start(self):
        self.thread = threading.Thread(target=self._loop, daemon=True)
        self.thread.start()

    def stop(self):
        self.stop_event.set()
        if self.thread is not None:
            self.thread.join(timeout=5)

    def snapshot(self):
        with self.lock:
            return list(self.records)

    def _loop(self):
        while not self.stop_event.is_set():
            start = time.monotonic_ns()
            status = 0
            backend = "error"
            error = ""
            local_port = 0
            conn = None
            try:
                conn = UniquePortHTTPConnection(
                    self.host, self.port, self.timeout, next_probe_port()
                )
                conn.connect()
                local_port = conn.actual_local_port
                conn.request("GET", "/", headers={"Connection": "close"})
                response = conn.getresponse()
                body = response.read().decode("utf-8", "replace")
                status = response.status
                if "backend02" in body:
                    backend = "b2"
                elif "backend01" in body:
                    backend = "b1"
                else:
                    backend = "unknown"
                    error = body[:120]
                if status != 200:
                    error = f"status={status}"
            except Exception as exc:  # noqa: BLE001 - probe records failures
                error = f"{type(exc).__name__}: {exc}"
                backend = "error"
            finally:
                if conn is not None:
                    try:
                        conn.close()
                    except Exception:
                        pass
            end = time.monotonic_ns()
            ok = status == 200 and backend in ("b1", "b2")
            record = {
                "start_ns": start,
                "end_ns": end,
                "ok": ok,
                "backend": backend,
                "status": status,
                "error": error,
                "local_port": local_port,
            }
            with self.lock:
                self.records.append(record)
                if not ok:
                    self.failures += 1
            elapsed = (end - start) / 1e9
            delay = self.interval - elapsed
            if delay > 0:
                self.stop_event.wait(delay)


def percentile(values, pct):
    if not values:
        return None
    ordered = sorted(values)
    index = max(0, min(len(ordered) - 1, math.ceil(pct / 100.0 * len(ordered)) - 1))
    return ordered[index]


def stats(values):
    values = [v for v in values if v is not None]
    if not values:
        return {"count": 0, "avg_ms": None, "p95_ms": None, "max_ms": None}
    return {
        "count": len(values),
        "avg_ms": round(sum(values) / len(values), 3),
        "p95_ms": round(percentile(values, 95), 3),
        "max_ms": round(max(values), 3),
    }


def steady_vip(namespace, index, cluster_ref, backend1, backend2):
    address = f"10.90.0.{index + 1}"
    return {
        "apiVersion": "arca.io/v1alpha1",
        "kind": "VirtualIP",
        "metadata": {
            "name": f"reg-steady-{index:03d}",
            "namespace": namespace,
        },
        "spec": {
            "clusterRef": cluster_ref,
            "address": address,
            "port": 80,
            "protocol": "TCP",
            "encapType": "GRE4",
            "backends": [
                {"address": backend1, "weight": 1},
                {"address": backend2, "weight": 1},
            ],
            "healthCheck": {
                "type": "tcp",
                "intervalSeconds": 5,
                "timeoutSeconds": 1,
                "riseCount": 1,
                "fallCount": 2,
                "tcp": {"port": 80},
            },
        },
    }


def toggle_vip(namespace, cluster_ref, address, backend1, backend2, include_backend2):
    backends = [{"address": backend1, "weight": 1}]
    if include_backend2:
        backends.append({"address": backend2, "weight": 1})
    return {
        "apiVersion": "arca.io/v1alpha1",
        "kind": "VirtualIP",
        "metadata": {"name": "reg-toggle", "namespace": namespace},
        "spec": {
            "clusterRef": cluster_ref,
            "address": address,
            "port": 80,
            "protocol": "TCP",
            "encapType": "GRE4",
            "backends": backends,
        },
    }


def setup_vips(args, client):
    namespace = args.namespace
    last_revision = None
    for index in range(args.vip_count):
        body = steady_vip(
            namespace, index, args.cluster_ref, args.backend1, args.backend2
        )
        status, payload, _ = client.request(
            "POST",
            f"/api/v1/vips",
            body,
        )
        if status not in (200, 201):
            raise RuntimeError(f"create steady VIP {index} failed: {status} {payload}")
        last_revision = payload.get("revision")
    status, payload, _ = client.request(
        "POST",
        "/api/v1/vips",
        toggle_vip(
            namespace, args.cluster_ref, args.toggle_address, args.backend1, args.backend2, False
        ),
    )
    if status not in (200, 201):
        raise RuntimeError(f"create toggle VIP failed: {status} {payload}")
    last_revision = payload.get("revision")
    result = {
        "vip_count": args.vip_count,
        "steady_vips": args.vip_count,
        "toggle_vip": "reg-toggle",
        "toggle_address": args.toggle_address,
        "revision": last_revision,
    }
    print(json.dumps(result))


def get_agents_status(client, namespace, toggle_name):
    status, payload, _ = client.request(
        "GET", f"/api/v1/vips/{namespace}/{toggle_name}/status"
    )
    if status != 200 or not isinstance(payload, dict):
        return None
    return payload.get("status", {}).get("agents", [])


def wait_initial_agents(args, client, target_revision):
    deadline = time.monotonic() + args.initial_timeout
    last = None
    while time.monotonic() < deadline:
        agents = get_agents_status(client, args.namespace, "reg-toggle")
        last = agents
        if agents and len(agents) >= 2 and all(
            int(a.get("revision", 0)) >= target_revision
            and a.get("status") == "APPLY_STATUS_APPLIED"
            and a.get("fresh") is True
            for a in agents
        ):
            return agents
        time.sleep(0.1)
    raise RuntimeError(
        f"initial Agent convergence timed out at revision {target_revision}: {last}"
    )


def wait_ack(args, client, target_revision, commit_end_ns, timeout_s):
    deadline = time.monotonic_ns() + int(timeout_s * 1e9)
    ack = {}
    last = None
    while time.monotonic_ns() < deadline:
        agents = get_agents_status(client, args.namespace, "reg-toggle")
        last = agents
        now = time.monotonic_ns()
        if agents:
            for agent in agents:
                node = agent.get("nodeName")
                if node in ack:
                    continue
                if (
                    int(agent.get("revision", 0)) >= target_revision
                    and agent.get("status") == "APPLY_STATUS_APPLIED"
                    and agent.get("fresh") is True
                ):
                    ack[node] = (now - commit_end_ns) / 1e6
            if "lb03" in ack and "lb04" in ack:
                return ack, now
        time.sleep(0.01)
    raise RuntimeError(
        f"Agent ACK timeout at revision {target_revision}: ack={ack} last={last}"
    )


def observe_traffic_change(probe, commit_end_ns, include_backend2, timeout_s):
    deadline = time.monotonic_ns() + int(timeout_s * 1e9)
    while time.monotonic_ns() < deadline:
        records = [
            r for r in probe.snapshot() if r["start_ns"] >= commit_end_ns
        ]
        if include_backend2:
            for record in records:
                if record["ok"] and record["backend"] == "b2":
                    return (record["end_ns"] - commit_end_ns) / 1e6
        else:
            consecutive = 0
            for record in records:
                if record["ok"] and record["backend"] == "b1":
                    consecutive += 1
                    if consecutive >= 10:
                        return (record["end_ns"] - commit_end_ns) / 1e6
                else:
                    consecutive = 0
        time.sleep(0.02)
    raise RuntimeError(
        f"observed traffic change timeout (include_b2={include_backend2})"
    )


def collect_misdeliveries(probe, start_ns, end_ns):
    items = []
    for record in probe.snapshot():
        if record["start_ns"] < start_ns or record["start_ns"] > end_ns:
            continue
        if record["ok"] and record["backend"] == "b2":
            items.append(record)
    return items


def run_measurement(args, client):
    status, vip, _ = client.request(
        "GET", f"/api/v1/vips/{args.namespace}/reg-toggle"
    )
    if status != 200 or not isinstance(vip, dict):
        raise RuntimeError(f"toggle VIP missing: {status} {vip}")
    current_revision = int(vip["metadata"]["resourceVersion"])
    wait_initial_agents(args, client, current_revision)

    probe = TrafficProbe(args.toggle_address, 80, interval=args.probe_interval)
    probe.start()
    # Require a stable traffic window before measuring: this lets the client
    # resolve both ECMP next hops and avoids counting startup transients.
    warmup_deadline = time.monotonic() + 20.0
    stable_window_ns = 3_000_000_000
    while time.monotonic() < warmup_deadline:
        now_ns = time.monotonic_ns()
        records = probe.snapshot()
        recent = [
            r for r in records if r["start_ns"] >= now_ns - stable_window_ns
        ]
        if (
            len(recent) >= 10
            and all(r["ok"] for r in recent)
            and recent[0]["start_ns"] <= now_ns - stable_window_ns + 500_000_000
        ):
            break
        time.sleep(0.05)
    else:
        probe.stop()
        raise RuntimeError("traffic probe did not stabilize before measurement start")
    events = []
    commit_latencies = []
    traffic_latencies = []
    ack_latencies = {"lb03": [], "lb04": []}
    missing = []
    misdeliveries = 0
    misdelivery_samples = []
    transition_windows = []
    pending_mis_check = None
    cycles = max(1, args.duration // args.change_interval)
    run_start = time.monotonic_ns()
    try:
        for cycle in range(1, cycles + 1):
            target_time = run_start + int(cycle * args.change_interval * 1e9)
            sleep_ns = target_time - time.monotonic_ns()
            if sleep_ns > 0:
                time.sleep(sleep_ns / 1e9)
            if pending_mis_check is not None:
                now_ns = time.monotonic_ns()
                bad = collect_misdeliveries(probe, pending_mis_check[0], now_ns)
                misdeliveries += len(bad)
                earlier_ports = {
                    r.get("local_port") for r in probe.snapshot()
                    if r["start_ns"] < pending_mis_check[0] and r["ok"]
                }
                for record in bad[:5]:
                    if len(misdelivery_samples) < 20:
                        misdelivery_samples.append({
                            "cycle": pending_mis_check[1],
                            "at_ms": round((record["start_ns"] - run_start) / 1e6, 1),
                            "after_ack_ms": round(
                                (record["start_ns"] - pending_mis_check[2]) / 1e6, 1
                            ),
                            "local_port": record.get("local_port"),
                            "port_used_before": record.get("local_port") in earlier_ports,
                        })
                pending_mis_check = None
            include_backend2 = cycle % 2 == 1
            body = toggle_vip(
                args.namespace,
                args.cluster_ref,
                args.toggle_address,
                args.backend1,
                args.backend2,
                include_backend2,
            )
            body["metadata"]["resourceVersion"] = str(current_revision)
            put_start = time.monotonic_ns()
            status, payload, _ = client.request(
                "PUT", f"/api/v1/vips/{args.namespace}/reg-toggle", body
            )
            commit_end = time.monotonic_ns()
            if status != 200 or not isinstance(payload, dict):
                raise RuntimeError(f"cycle {cycle} update failed: {status} {payload}")
            new_revision = int(payload["revision"])
            commit_ms = (commit_end - put_start) / 1e6
            commit_latencies.append(commit_ms)
            current_revision = new_revision
            ack, ack_all_ns = wait_ack(
                args,
                client,
                new_revision,
                commit_end,
                args.ack_timeout,
            )
            for node in ("lb03", "lb04"):
                ack_latencies[node].append(ack[node])
            traffic_ms = observe_traffic_change(
                probe,
                commit_end,
                include_backend2,
                args.change_timeout,
            )
            traffic_latencies.append(traffic_ms)
            transition_windows.append(
                (put_start, ack_all_ns + int(args.misdelivery_grace_ms * 1e6))
            )
            if not include_backend2:
                pending_mis_check = (
                    ack_all_ns + int(args.misdelivery_grace_ms * 1e6),
                    cycle,
                    ack_all_ns,
                )
            events.append({
                "cycle": cycle,
                "desired_backends": "b1,b2" if include_backend2 else "b1",
                "revision": new_revision,
                "commit_ms": round(commit_ms, 3),
                "ack_lb03_ms": round(ack["lb03"], 3),
                "ack_lb04_ms": round(ack["lb04"], 3),
                "traffic_change_ms": round(traffic_ms, 3),
            })
        if pending_mis_check is not None:
            time.sleep(0.2)
            now_ns = time.monotonic_ns()
            bad = collect_misdeliveries(probe, pending_mis_check[0], now_ns)
            misdeliveries += len(bad)
            earlier_ports = {
                r.get("local_port") for r in probe.snapshot()
                if r["start_ns"] < pending_mis_check[0] and r["ok"]
            }
            for record in bad[:5]:
                if len(misdelivery_samples) < 20:
                    misdelivery_samples.append({
                        "cycle": pending_mis_check[1],
                        "at_ms": round((record["start_ns"] - run_start) / 1e6, 1),
                        "after_ack_ms": round(
                            (record["start_ns"] - pending_mis_check[2]) / 1e6, 1
                        ),
                        "local_port": record.get("local_port"),
                        "port_used_before": record.get("local_port") in earlier_ports,
                    })
        if time.monotonic_ns() < run_start + int(args.duration * 1e9):
            time.sleep(
                (run_start + int(args.duration * 1e9) - time.monotonic_ns()) / 1e9
            )
    finally:
        probe.stop()
    elapsed = (time.monotonic_ns() - run_start) / 1e9
    records = probe.snapshot()
    by_backend = {"b1": 0, "b2": 0, "unknown": 0, "error": 0}
    transition_failures = 0
    steady_failures = 0
    failure_samples = []
    for record in records:
        key = record["backend"] if record["backend"] in by_backend else "error"
        by_backend[key] += 1
        if not record["ok"]:
            if record["start_ns"] < run_start:
                continue
            in_transition = any(
                start_ns <= record["start_ns"] <= end_ns
                for start_ns, end_ns in transition_windows
            )
            if in_transition:
                transition_failures += 1
            else:
                steady_failures += 1
                if len(failure_samples) < 20:
                    failure_samples.append({
                        "at_ms": round((record["start_ns"] - run_start) / 1e6, 1),
                        "backend": record["backend"],
                        "status": record["status"],
                        "error": record["error"],
                    })
    if len(events) != cycles:
        missing.append(f"cycles={len(events)} expected={cycles}")
    for node in ("lb03", "lb04"):
        if len(ack_latencies[node]) != cycles:
            missing.append(f"ack_{node}={len(ack_latencies[node])} expected={cycles}")
    if len(traffic_latencies) != cycles:
        missing.append(
            f"traffic_change={len(traffic_latencies)} expected={cycles}"
        )
    if steady_failures != 0:
        missing.append(f"steady_traffic_failures={steady_failures}")
    if misdeliveries != 0:
        missing.append(f"misdeliveries={misdeliveries}")
    summary = {
        "duration_s": round(elapsed, 3),
        "cycles": cycles,
        "commit_latency_ms": stats(commit_latencies),
        "ack_latency_ms": {
            "lb03": stats(ack_latencies["lb03"]),
            "lb04": stats(ack_latencies["lb04"]),
        },
        "traffic_change_latency_ms": stats(traffic_latencies),
        "traffic": {
            "requests": len(records),
            "failures": probe.failures,
            "transition_failures": transition_failures,
            "steady_failures": steady_failures,
            "misdeliveries": misdeliveries,
            "misdelivery_samples": misdelivery_samples,
            "by_backend": by_backend,
            "failure_samples": failure_samples,
        },
        "missing_measurements": missing,
    }
    with open(args.events_csv, "w", newline="") as handle:
        writer = csv.DictWriter(
            handle,
            fieldnames=[
                "cycle",
                "desired_backends",
                "revision",
                "commit_ms",
                "ack_lb03_ms",
                "ack_lb04_ms",
                "traffic_change_ms",
            ],
        )
        writer.writeheader()
        writer.writerows(events)
    with open(args.summary_json, "w") as handle:
        json.dump(summary, handle, indent=2, sort_keys=True)
        handle.write("\n")
    print(json.dumps(summary, sort_keys=True))
    if missing:
        raise RuntimeError("missing measurements: " + ", ".join(missing))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--mode", choices=["setup", "run"], required=True)
    parser.add_argument("--endpoint", required=True)
    parser.add_argument("--ca", required=True)
    parser.add_argument("--cert", required=True)
    parser.add_argument("--key", required=True)
    parser.add_argument("--namespace", default="default")
    parser.add_argument("--cluster-ref", default="vm-edge")
    parser.add_argument("--vip-count", type=int, default=100)
    parser.add_argument("--toggle-name", default="reg-toggle")
    parser.add_argument("--toggle-address", default="10.82.0.102")
    parser.add_argument("--backend1", default="10.80.0.11")
    parser.add_argument("--backend2", default="10.80.0.12")
    parser.add_argument("--duration", type=int, default=600)
    parser.add_argument("--change-interval", type=int, default=5)
    parser.add_argument("--probe-interval", type=float, default=0.1)
    parser.add_argument("--initial-timeout", type=float, default=180.0)
    parser.add_argument("--ack-timeout", type=float, default=4.5)
    parser.add_argument("--change-timeout", type=float, default=4.5)
    parser.add_argument("--misdelivery-grace-ms", type=float, default=500.0)
    parser.add_argument("--events-csv", default="/tmp/arcalb-v024/events.csv")
    parser.add_argument("--summary-json", default="/tmp/arcalb-v024/summary.json")
    args = parser.parse_args()
    client = RESTClient(args.endpoint, args.ca, args.cert, args.key)
    try:
        if args.mode == "setup":
            setup_vips(args, client)
        else:
            run_measurement(args, client)
    finally:
        client.close()


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:  # noqa: BLE001 - CLI prints failure
        print(f"error: {exc}", file=sys.stderr)
        sys.exit(1)
