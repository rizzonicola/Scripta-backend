#!/usr/bin/env python3
"""Fail on any reachable vulnerability. There is no allowlist.

Usage: govulncheck -json ./... > govulncheck.json; check-govulncheck.py $?
govulncheck -json writes a stream of JSON objects, not JSONL.

The JSON is parsed even when govulncheck exits non-zero (it exits 3 when it
finds vulnerabilities): the reachable IDs are printed before failing, so CI
logs say *which* vulnerabilities blocked the build. Unreadable or truncated
JSON fails closed instead of silently passing.
"""

import json
import sys


def reachable_ids(path: str) -> set[str]:
    ids = set()
    with open(path, encoding="utf-8") as fh:
        data = fh.read()
    decoder = json.JSONDecoder()
    pos = 0
    while pos < len(data):
        while pos < len(data) and data[pos].isspace():
            pos += 1
        if pos >= len(data):
            break
        event, pos = decoder.raw_decode(data, pos)
        if not isinstance(event, dict):
            continue
        finding = event.get("finding")
        if not finding or not finding.get("osv"):
            continue
        # A trace entry with "function" means the vulnerable symbol is reached;
        # module-only traces are merely present in the dependency graph.
        if any("function" in step for step in finding.get("trace") or []):
            ids.add(finding["osv"])
    return ids


def main() -> int:
    try:
        status = int(sys.argv[1]) if len(sys.argv) > 1 else 0
    except ValueError:
        print(f"invalid govulncheck exit status argument: {sys.argv[1]!r}", file=sys.stderr)
        return 2

    # Parse first, whatever the exit code: exit 3 is how govulncheck reports
    # findings, and the IDs must reach the log. Unreadable JSON (missing
    # file, truncated stream, garbage) fails closed.
    try:
        ids = reachable_ids("govulncheck.json")
    except (OSError, ValueError) as exc:
        print(f"cannot parse govulncheck.json (fail-closed): {exc}", file=sys.stderr)
        if status != 0:
            print(f"govulncheck also failed with exit code {status}", file=sys.stderr)
        return 1

    if ids:
        print("Reachable vulnerabilities: " + ", ".join(sorted(ids)), file=sys.stderr)
    else:
        print("No reachable vulnerabilities reported.")

    if ids:
        return 1
    if status != 0:
        # govulncheck failed without reporting reachable findings (build
        # error, bad flags, ...): do not mask that as a clean scan.
        print(f"govulncheck failed with exit code {status}", file=sys.stderr)
        return status
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
