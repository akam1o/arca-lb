#!/usr/bin/env python3
"""Evaluate v0.25 Controller alert conditions from scraped metrics.

This mirrors the PromQL conditions in deploy/observability/prometheus-rules.yaml
without requiring a Prometheus server in the lab. It identifies affected
Controller instances and Agent nodes from the metric labels.
"""

import argparse
import json
import re
import time

LABEL_RE = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="([^"]*)"')
BUCKET_RE = re.compile(
    r'^arca_controller_delivery_latency_seconds_bucket\{(.*)\}\s+(\S+)$'
)


def parse_labels(text):
    return {key: value for key, value in LABEL_RE.findall(text)}


def parse_metrics(path):
    scalars = {}
    labeled = {}
    buckets = {}
    with open(path, encoding="utf-8", errors="replace") as handle:
        for line in handle:
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            if line.startswith("arca_controller_delivery_latency_seconds_bucket{"):
                match = BUCKET_RE.match(line)
                if match:
                    labels = parse_labels(match.group(1))
                    try:
                        le = float(labels.get("le", "nan"))
                        value = float(match.group(2))
                    except ValueError:
                        continue
                    key = (labels.get("result", ""), labels.get("le", ""))
                    buckets.setdefault(labels.get("result", ""), {})[le] = value
                continue
            parts = line.rsplit(" ", 1)
            if len(parts) != 2:
                continue
            name, raw = parts
            try:
                value = float(raw)
            except ValueError:
                continue
            if "{" in name:
                metric, rest = name.split("{", 1)
                labels = parse_labels(rest)
                labeled.setdefault(metric, []).append((labels, value))
            else:
                scalars[name] = value
    return scalars, labeled, buckets


def histogram_p95(buckets):
    if not buckets:
        return None
    ordered = sorted(buckets.items())
    total = ordered[-1][1]
    if total <= 0:
        return None
    target = 0.95 * total
    for bound, cumulative in ordered:
        if cumulative >= target:
            return bound
    return ordered[-1][0]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--metrics", action="append", required=True,
                        help="NAME=PATH Controller metrics snapshot")
    parser.add_argument("--before", action="append", default=[],
                        help="NAME=PATH baseline snapshot for delta alerts")
    parser.add_argument("--agent-metrics", action="append", default=[],
                        help="NAME=PATH Agent metrics snapshot")
    parser.add_argument("--now", type=float, default=None)
    parser.add_argument("--stale-seconds", type=float, default=10.0)
    parser.add_argument("--delivery-slow-seconds", type=float, default=5.0)
    parser.add_argument("--output", required=True)
    args = parser.parse_args()

    now = args.now if args.now is not None else time.time()
    metrics = {}
    for spec in args.metrics:
        name, path = spec.split("=", 1)
        metrics[name] = parse_metrics(path)
    before = {}
    for spec in args.before:
        name, path = spec.split("=", 1)
        before[name] = parse_metrics(path)
    agent_metrics = {}
    for spec in args.agent_metrics:
        name, path = spec.split("=", 1)
        agent_metrics[name] = parse_metrics(path)

    alerts = []
    summary = {"now": now, "stale_nodes": [], "storage_down": [], "nacks": []}

    for name, (scalars, labeled, buckets) in metrics.items():
        before_scalars, before_labeled, _ = before.get(name, ({}, {}, {}))
        if scalars.get("arca_controller_storage_up", 1.0) == 0:
            summary["storage_down"].append(name)
            alerts.append({
                "alert": "ArcaLBControllerStorageDown",
                "labels": {"instance": name},
                "runbook": "docs/observability.md#arcalbcontrollerstoragedown",
            })
        if name in before:
            delta = (
                scalars.get("arca_controller_storage_commit_errors_total", 0.0)
                - before_scalars.get("arca_controller_storage_commit_errors_total", 0.0)
            )
            if delta > 0:
                alerts.append({
                    "alert": "ArcaLBControllerStorageCommitErrors",
                    "labels": {"instance": name, "delta": str(delta)},
                    "runbook": "docs/observability.md#arcalbcontrollerstoragecommiterrors",
                })
            before_ops = {}
            for labels, value in before_labeled.get("arca_controller_storage_errors_total", []):
                before_ops[labels.get("operation", "")] = value
            storage_error_delta = 0.0
            for labels, value in labeled.get("arca_controller_storage_errors_total", []):
                storage_error_delta += value - before_ops.get(labels.get("operation", ""), 0.0)
            if storage_error_delta > 0:
                alerts.append({
                    "alert": "ArcaLBControllerStorageErrors",
                    "labels": {"instance": name, "delta": str(storage_error_delta)},
                    "runbook": "docs/observability.md#arcalbcontrollerstorageerrors",
                })
        current_revision = scalars.get("arca_controller_revision")
        applied_by_labels = {
            tuple(sorted(l.items())): v
            for l, v in labeled.get("arca_controller_agent_applied_revision", [])
        }
        for labels, value in labeled.get(
            "arca_controller_agent_last_heartbeat_timestamp_seconds", []
        ):
            key = tuple(sorted(labels.items()))
            applied = applied_by_labels.get(key, 0.0)
            age = now - value
            behind = current_revision is not None and applied < current_revision
            stale = age > args.stale_seconds
            if behind or stale:
                node = labels.get("node_name", "")
                summary["stale_nodes"].append(node)
                alert_labels = dict(labels)
                alert_labels["instance"] = name
                alert_labels["age_seconds"] = f"{age:.1f}"
                alert_labels["applied_revision"] = str(int(applied))
                if current_revision is not None:
                    alert_labels["controller_revision"] = str(int(current_revision))
                alerts.append({
                    "alert": "ArcaLBControllerAgentSyncStale",
                    "labels": alert_labels,
                    "runbook": "docs/observability.md#arcalbcontrolleragentsyncstale",
                })
        for labels, value in labeled.get("arca_controller_agent_nacks_total", []):
            delta = value
            if name in before:
                before_map = {
                    tuple(sorted(l.items())): v
                    for l, v in before_labeled.get(
                        "arca_controller_agent_nacks_total", []
                    )
                }
                delta -= before_map.get(tuple(sorted(labels.items())), 0.0)
            if delta > 0:
                node = labels.get("node_name", "")
                summary["nacks"].append(node)
                alert_labels = dict(labels)
                alert_labels["instance"] = name
                alert_labels["delta"] = str(delta)
                alerts.append({
                    "alert": "ArcaLBAgentNACK",
                    "labels": alert_labels,
                    "runbook": "docs/observability.md#arcalbagentnack",
                })
        for result, result_buckets in buckets.items():
            p95 = histogram_p95(result_buckets)
            if p95 is not None and p95 > args.delivery_slow_seconds:
                alerts.append({
                    "alert": "ArcaLBControllerDeliverySlow",
                    "labels": {"instance": name, "result": result, "p95_seconds": str(p95)},
                    "runbook": "docs/observability.md#arcalbcontrollerdeliveryslow",
                })

    for name, (scalars, labeled, _) in agent_metrics.items():
        connected = scalars.get("arca_lb_controller_connected", 1.0)
        fresh = scalars.get("arca_lb_controller_status_fresh", 1.0)
        if connected == 0 or fresh == 0:
            summary.setdefault("disconnected_agents", []).append(name)
            alerts.append({
                "alert": "ArcaLBAgentControllerDisconnected",
                "labels": {
                    "instance": name,
                    "connected": str(int(connected)),
                    "status_fresh": str(int(fresh)),
                },
                "runbook": "docs/observability.md#arcalbagentcontrollerdisconnected",
            })
        last_contact = scalars.get("arca_lb_controller_last_contact_timestamp_seconds", 0.0)
        age = now - last_contact if last_contact > 0 else float("inf")
        if last_contact > 0 and age > args.stale_seconds:
            summary.setdefault("agent_stale_nodes", []).append(name)
            alerts.append({
                "alert": "ArcaLBAgentSyncStale",
                "labels": {"instance": name, "age_seconds": f"{age:.1f}"},
                "runbook": "docs/observability.md#arcalbagentsyncstale",
            })

    output = {"summary": summary, "alerts": alerts}
    with open(args.output, "w") as handle:
        json.dump(output, handle, indent=2, sort_keys=True)
        handle.write("\n")
    print(json.dumps(output, sort_keys=True))


if __name__ == "__main__":
    main()
