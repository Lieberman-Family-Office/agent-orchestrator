"""Check session benchmark budgets and synthetic retained-provider restarts."""

import json
import math
import re
import sys
from statistics import median


def read_restarts():
    runs = {1: [], 2: []}
    for line in sys.stdin:
        print(line, end="")
        if not line.startswith("AO_RECONNECT_SAMPLE "):
            continue
        sample = json.loads(line.split(" ", 1)[1])
        if sample["failures"] or sample["ready"] != 25:
            sys.exit("A restart lost a provider or failed a continuity check")
        if len(sample["summary_ms"]) != 10 or len(sample["send_ms"]) != 6:
            sys.exit("Missing interactive samples during reconnect")
        runs[sample["scale"]].append(sample)
    return runs


def check_latency(scale, name, measurements, limit):
    values = sorted(measurements)
    if not values or not all(math.isfinite(v) and v > 0 for v in values):
        sys.exit(f"Missing or invalid {name} at {scale}x")
    p95 = values[math.ceil(len(values) * 0.95) - 1]
    print(f"{scale}x {name}: n={len(values)} p95={p95:.2f} max={max(values):.2f}")
    if p95 > limit:
        sys.exit(f"Over-budget {name} at {scale}x")


def check_restart_growth(runs, key):
    small, large = (median(s[key] for s in group) for group in runs.values())
    print(f"Median {key} at 1x and 2x: {small}, {large}")
    if small <= 0 or large <= 0 or large > 1.2 * small:
        sys.exit(f"Invalid or over-budget reconnect {key}")


def check_restarts(expected):
    runs = read_restarts()
    for scale, samples in runs.items():
        if len(samples) != expected or expected < 1:
            sys.exit(f"Expected {expected} restarts at {scale}x, got {len(samples)}")
        if not all(0 < s["all_ready_ms"] <= 30_000 for s in samples):
            sys.exit(f"Not all providers reattached within 30 seconds at {scale}x")
        check_latency(scale, "selected_ms", (s["selected_ms"] for s in samples), 5000)
        check_latency(
            scale, "summary_ms", (v for s in samples for v in s["summary_ms"]), 500
        )
        check_latency(
            scale, "send_ms", (v for s in samples for v in s["send_ms"]), 1000
        )
    if expected >= 30:
        check_restart_growth(runs, "selected_ms")
        check_restart_growth(runs, "alloc_bytes")


if sys.argv[1:2] == ["--reconnect"]:
    check_restarts(int(sys.argv[2]))
    sys.exit(0)

results = {}
for line in sys.stdin:
    print(line, end="")
    if line.startswith("Benchmark"):
        name, iterations, *metrics = line.split()
        name = re.sub(r"-\d+$", "", name)
        results[name] = dict(zip(metrics[1::2], metrics[::2], strict=True))


def metric(case, unit):
    value = int(results.get(case, {}).get(unit, 0))
    if value <= 0:
        sys.exit(f"Missing or invalid {unit} for {case}")
    return value


def check_growth(benchmark, unit, ratio):
    small = metric(f"{benchmark}/53306", unit)
    large = metric(f"{benchmark}/106612", unit)
    if large > small * ratio:
        sys.exit(f"{benchmark} grew from {small} to {large} {unit}")


check_growth("BenchmarkQueueLookup", "allocs/op", 1.2)
check_growth("BenchmarkSessionHistoryLatestPage", "B/op", 1.5)

full = metric("BenchmarkSessionListArtifacts/summary=false", "bytes/response")
summary = metric("BenchmarkSessionListArtifacts/summary=true", "bytes/response")
if summary >= 500_000 or summary >= full:
    sys.exit(f"Session list too large: {summary} summary bytes, {full} full bytes")
