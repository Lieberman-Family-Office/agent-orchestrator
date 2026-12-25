"""Check session payload and allocation budgets without timing shared runners."""

import re
import sys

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
