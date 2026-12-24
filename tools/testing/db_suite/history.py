"""Refresh duration weights using complete successful db_suite shard logs."""
from pathlib import Path
import json
import math
import re
import sys


def update(logs):
    times = {}
    for log in logs:
        text = log.read_text(encoding="utf8")
        # Tests can run a nested suite for a temporary Go module. Only the
        # outer summary and this repository's top-level events are evidence.
        summaries = re.findall(
            r"(?m)^DB_SUITE discovered=(\d+) selected=(\d+) started=(\d+) passed=(\d+) "
            r"skipped=(\d+) failed=(\d+) batches=(\d+) failed_batches=(\d+)$", text)
        if not summaries:
            raise ValueError("Missing summary in " + log.name)
        found, selected, started, passed, skipped, failed, batches, broken = map(int, summaries[-1])
        events = re.findall(
            r"(?m)^DB_SUITE result=pass test=(mcmods-cn-backend/\S+) seconds=(\S+)$", text)
        if (failed or broken or not batches or not selected or found < selected
                or selected != started or selected != passed + skipped or len(events) != passed):
            raise ValueError("Incomplete or failed shard in " + log.name)
        for name, seconds in events:
            if name in times:
                raise ValueError("Overlapping shards " + name)
            elapsed = float(seconds)
            if not math.isfinite(elapsed) or elapsed < 0:
                raise ValueError("Invalid duration for " + name)
            times[name] = max(0.01, elapsed)
    if not times:
        raise ValueError("No pass events")
    return times


if __name__ == "__main__":
    history = Path(__file__).with_suffix(".json")
    weights = update(map(Path, sys.argv[1:]))
    history.write_text(json.dumps(weights, indent=2, sort_keys=True) + "\n", encoding="utf8")
