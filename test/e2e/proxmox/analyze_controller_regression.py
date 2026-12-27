#!/usr/bin/env python3
"""Validate and summarize a v0.24 Controller regression run."""

import argparse
import glob
import json
import math
import os
import re
import sys

BUCKET_RE = re.compile(
    r'^arca_controller_storage_commit_duration_seconds_bucket\{le="([^"]+)"\}\s+(\S+)$'
)


def parse_metrics(path):
    values = {}
    buckets = {}
    if not path or not os.path.exists(path):
        return values, buckets
    with open(path, encoding="utf-8", errors="replace") as handle:
        for line in handle:
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            match = BUCKET_RE.match(line)
            if match:
                try:
                    buckets[float(match.group(1))] = float(match.group(2))
                except ValueError:
                    pass
                continue
            parts = line.rsplit(" ", 1)
            if len(parts) != 2:
                continue
            name = parts[0]
            try:
                values[name] = float(parts[1])
            except ValueError:
                continue
    return values, buckets


def metric(values, name, default=0.0):
    return values.get(name, default)


def histogram_delta(before, after, before_buckets, after_buckets):
    count = metric(after, "arca_controller_storage_commit_duration_seconds_count") - metric(
        before, "arca_controller_storage_commit_duration_seconds_count"
    )
    total = metric(after, "arca_controller_storage_commit_duration_seconds_sum") - metric(
        before, "arca_controller_storage_commit_duration_seconds_sum"
    )
    buckets = {}
    for bound, value in after_buckets.items():
        buckets[bound] = value - before_buckets.get(bound, 0.0)
    return count, total, buckets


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
            return bound * 1000.0
    return ordered[-1][0] * 1000.0


def percentile(values, pct):
    if not values:
        return None
    ordered = sorted(values)
    index = max(0, min(len(ordered) - 1, math.ceil(pct / 100.0 * len(ordered)) - 1))
    return ordered[index]


def load_samples(samples_dir):
    files = sorted(glob.glob(os.path.join(samples_dir, "*-*.metrics")))
    by_process = {
        "controller1": [],
        "controller2": [],
        "agent-lb03": [],
        "agent-lb04": [],
    }
    for path in files:
        base = os.path.basename(path)
        parts = base.split("-", 1)
        if len(parts) != 2:
            continue
        try:
            ts = int(parts[0])
        except ValueError:
            continue
        process = parts[1][: -len(".metrics")]
        if process not in by_process:
            continue
        values, _ = parse_metrics(path)
        cpu = values.get("process_cpu_seconds_total")
        rss = values.get("process_resident_memory_bytes")
        if cpu is None or rss is None:
            continue
        by_process[process].append({
            "ts": ts,
            "cpu": cpu,
            "rss": rss,
            "goroutines": values.get("go_goroutines", 0.0),
            "fds": values.get("process_open_fds", 0.0),
        })
    for process in by_process:
        by_process[process].sort(key=lambda item: item["ts"])
    return by_process


def process_summary(samples):
    if len(samples) < 2:
        return None
    first, last = samples[0], samples[-1]
    elapsed = (last["ts"] - first["ts"]) / 1e9
    if elapsed <= 0:
        return None
    rss_mb = [item["rss"] / (1024 * 1024) for item in samples]
    goroutines = [item["goroutines"] for item in samples]
    fds = [item["fds"] for item in samples]
    return {
        "samples": len(samples),
        "cpu_cores": round((last["cpu"] - first["cpu"]) / elapsed, 4),
        "rss_start_mb": round(rss_mb[0], 2),
        "rss_end_mb": round(rss_mb[-1], 2),
        "rss_max_mb": round(max(rss_mb), 2),
        "goroutines_max": int(max(goroutines)),
        "fds_max": int(max(fds)),
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--backend", required=True)
    parser.add_argument("--driver-summary", required=True)
    parser.add_argument("--samples-dir", required=True)
    parser.add_argument("--controller1-before", required=True)
    parser.add_argument("--controller1-after", required=True)
    parser.add_argument("--controller2-before", required=True)
    parser.add_argument("--controller2-after", required=True)
    parser.add_argument("--checks-json", required=True)
    parser.add_argument("--cycles", type=int, required=True)
    parser.add_argument("--min-samples", type=int, default=5)
    parser.add_argument("--summary-file", required=True)
    args = parser.parse_args()

    errors = []
    lines = []
    backend = args.backend
    with open(args.driver_summary) as handle:
        driver = json.load(handle)
    with open(args.checks_json) as handle:
        checks = json.load(handle)

    cycles = args.cycles
    if driver.get("cycles") != cycles:
        errors.append(f"driver cycles={driver.get('cycles')} expected={cycles}")
    if driver.get("missing_measurements") or driver.get("missing_measurements"):
        errors.append("driver reported missing measurements")
    traffic = driver.get("traffic", {})
    if traffic.get("steady_failures") is None:
        errors.append("missing steady traffic failure measurement")
    elif traffic.get("steady_failures", 1) != 0:
        errors.append(f"steady traffic failures={traffic.get('steady_failures')}")
    if traffic.get("transition_failures") is None:
        errors.append("missing transition traffic failure measurement")
    if traffic.get("misdeliveries", 1) != 0:
        errors.append(f"misdeliveries={traffic.get('misdeliveries')}")
    for key, path in (
        ("commit_latency_ms", ("commit_latency_ms",)),
        ("ack_lb03_ms", ("ack_latency_ms", "lb03")),
        ("ack_lb04_ms", ("ack_latency_ms", "lb04")),
        ("traffic_change_ms", ("traffic_change_latency_ms",)),
    ):
        value = driver
        for part in path:
            value = value.get(part, {}) if isinstance(value, dict) else {}
        if not isinstance(value, dict) or value.get("count") != cycles or value.get("avg_ms") is None:
            errors.append(f"missing {key} measurement: {value}")
        else:
            lines.append(
                f"RESULT latency backend={backend} metric={key} count={value['count']} "
                f"avg_ms={value['avg_ms']} p95_ms={value['p95_ms']} max_ms={value['max_ms']}"
            )

    c1_before, c1_before_buckets = parse_metrics(args.controller1_before)
    c1_after, c1_after_buckets = parse_metrics(args.controller1_after)
    c2_before, _ = parse_metrics(args.controller2_before)
    c2_after, _ = parse_metrics(args.controller2_after)
    commit_count, commit_sum, commit_buckets = histogram_delta(
        c1_before, c1_after, c1_before_buckets, c1_after_buckets
    )
    commit_errors = metric(
        c1_after, "arca_controller_storage_commit_errors_total"
    ) - metric(c1_before, "arca_controller_storage_commit_errors_total")
    if commit_count < cycles:
        errors.append(f"db commit count delta={commit_count} expected>={cycles}")
    if commit_errors != 0:
        errors.append(f"db commit errors delta={commit_errors}")
    avg_commit_ms = (commit_sum / commit_count * 1000.0) if commit_count > 0 else None
    p95_commit_ms = histogram_p95(commit_buckets)
    if avg_commit_ms is None or p95_commit_ms is None:
        errors.append("missing database write latency histogram")
    nack_delta = 0.0
    applied_delta = 0.0
    for before, after in ((c1_before, c1_after), (c2_before, c2_after)):
        nack_delta += metric(after, 'arca_controller_apply_results_total{status="failed"}') - metric(
            before, 'arca_controller_apply_results_total{status="failed"}'
        )
        applied_delta += metric(after, 'arca_controller_apply_results_total{status="applied"}') - metric(
            before, 'arca_controller_apply_results_total{status="applied"}'
        )
    if nack_delta != 0:
        errors.append(f"NACK delta={nack_delta}")
    if applied_delta < 2 * cycles:
        errors.append(f"applied ACK delta={applied_delta} expected>={2 * cycles}")
    lines.append(
        f"RESULT db_write backend={backend} commit_count_delta={commit_count:.0f} "
        f"avg_ms={avg_commit_ms if avg_commit_ms is not None else 'missing'} "
        f"p95_ms={p95_commit_ms if p95_commit_ms is not None else 'missing'} "
        f"commit_errors_delta={commit_errors:.0f} nacks_delta={nack_delta:.0f} "
        f"applied_acks_delta={applied_delta:.0f}"
    )

    samples = load_samples(args.samples_dir)
    for process in ("controller1", "controller2", "agent-lb03", "agent-lb04"):
        summary = process_summary(samples[process])
        if summary is None or summary["samples"] < args.min_samples:
            errors.append(
                f"process {process} missing samples: {0 if summary is None else summary['samples']} < {args.min_samples}"
            )
            continue
        lines.append(
            f"RESULT process backend={backend} process={process} samples={summary['samples']} "
            f"cpu_cores={summary['cpu_cores']} rss_start_mb={summary['rss_start_mb']} "
            f"rss_end_mb={summary['rss_end_mb']} rss_max_mb={summary['rss_max_mb']} "
            f"goroutines_max={summary['goroutines_max']} fds_max={summary['fds_max']}"
        )

    lines.append(
        f"RESULT traffic backend={backend} requests={traffic.get('requests', 0)} "
        f"transition_failures={traffic.get('transition_failures', -1)} "
        f"steady_failures={traffic.get('steady_failures', -1)} "
        f"misdeliveries={traffic.get('misdeliveries', -1)} "
        f"b1={traffic.get('by_backend', {}).get('b1', 0)} b2={traffic.get('by_backend', {}).get('b2', 0)}"
    )

    required_checks = [
        "restarts_unchanged",
        "routes_present",
        "vpp_counts_ok",
        "toggle_removed",
        "toggle_route_removed",
    ]
    for name in required_checks:
        if checks.get(name) is not True:
            errors.append(f"check {name} failed: {checks.get(name)}")
    lines.append(
        "RESULT checks backend={backend} restarts_unchanged={restarts} routes_present={routes} "
        "vpp_counts_ok={vpp} toggle_removed={removed} toggle_route_removed={route_removed} "
        "initial_vpp_lb03={initial_lb03} initial_vpp_lb04={initial_lb04} "
        "final_vpp_lb03={final_lb03} final_vpp_lb04={final_lb04} "
        "steady_routes_lb03={steady_lb03} steady_routes_lb04={steady_lb04}".format(
            backend=backend,
            restarts=checks.get("restarts_unchanged"),
            routes=checks.get("routes_present"),
            vpp=checks.get("vpp_counts_ok"),
            removed=checks.get("toggle_removed"),
            route_removed=checks.get("toggle_route_removed"),
            initial_lb03=checks.get("initial_vpp_lb03"),
            initial_lb04=checks.get("initial_vpp_lb04"),
            final_lb03=checks.get("final_vpp_lb03"),
            final_lb04=checks.get("final_vpp_lb04"),
            steady_lb03=checks.get("steady_routes_lb03"),
            steady_lb04=checks.get("steady_routes_lb04"),
        )
    )
    result = "PASS" if not errors else "FAIL"
    lines.insert(
        0,
        f"RESULT controller_regression backend={backend} result={result} "
        f"cycles={cycles} duration_s={driver.get('duration_s')} vips={checks.get('vips', 0)}",
    )
    if errors:
        lines.append(f"RESULT errors backend={backend} " + " | ".join(errors))
    text = "\n".join(lines) + "\n"
    with open(args.summary_file, "a") as handle:
        handle.write(text)
    print(text, end="")
    sys.exit(0 if not errors else 1)


if __name__ == "__main__":
    main()
