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


for count in (53306, 106612):
    metric(f"BenchmarkQueueLookup/{count}", "allocs/op")

small = metric("BenchmarkSessionHistoryLatestPage/53306", "B/op")
large = metric("BenchmarkSessionHistoryLatestPage/106612", "B/op")
if large > small * 1.5:
    sys.exit(f"History allocations grew from {small} to {large} B/op for one exchange")

full = metric("BenchmarkSessionListArtifacts/summary=false", "bytes/response")
summary = metric("BenchmarkSessionListArtifacts/summary=true", "bytes/response")
if summary >= 500_000 or summary >= full:
    sys.exit(f"Session list too large: {summary} summary bytes, {full} full bytes")
