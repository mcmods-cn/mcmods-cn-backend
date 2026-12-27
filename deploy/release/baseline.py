"""Derive the deployment and operator baseline from the database package."""
from pathlib import Path
import re
import sys
import functools
import json
import subprocess

ROOT = Path(__file__).resolve().parents[2]
DB = ROOT / "internal/database"
GENERATION = int(re.search(r"(?m)^const schemaGeneration = (\d+)$",
                          (DB / "initialize.go").read_text(encoding="utf8")).group(1))
switch = (DB / "p1_upgrade.go").read_text(encoding="utf8").split("switch generation {", 1)[1].split("default:", 1)[0]
SOURCES = sorted(map(int, re.findall(r"case (\d+):", switch)))
BASELINE = f"generation {GENERATION} (upgrade from {', '.join(map(str, SOURCES))})"
DOCS = [
    "README.md",
    "deploy/README.md",
    "docs/developer/configuration-and-deployment.md",
    "docs/developer/design-notes/COMPATIBILITY_BOUNDARIES.md",
    "docs/developer/design-notes/db-suite.md",
    "docs/developer/design-notes/governance.md",
    "docs/developer/design-notes/local-lab.md",
    "docs/developer/design-notes/testing-isolated-environment.md",
]


@functools.cache
def compiled():
    result = json.loads(subprocess.check_output(["go", "run", "./cmd/db-initialize", "-schema-info"], cwd=ROOT))
    if result["generation"] != GENERATION or not re.fullmatch("[0-9a-f]{64}", result["definition"]):
        raise SystemExit("Invalid compiled schema")
    return result


def check(update=False):
    for doc in DOCS:
        path = ROOT / doc
        text = path.read_text(encoding="utf8")
        new, n = re.subn(r"generation \d+ \(upgrade from [\d, ]+\)", BASELINE, text)
        if n != 1 or (not update and new != text):
            raise SystemExit("Missing or stale schema baseline in " + doc)
        if update and new != text:
            path.write_text(new, encoding="utf8", newline="\n")


if __name__ == "__main__":
    compiled()
    check("--write" in sys.argv)
    print(BASELINE)
