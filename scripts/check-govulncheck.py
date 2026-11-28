#!/usr/bin/env python3
"""Fail on reachable vulnerabilities, except the documented Go 1.26.10 exception.

GO-2026-6859 is fixed in Go 1.26.11, but the official go-libsql prebuilt archive
does not link with Go 1.26.11+ (upstream issue #93). Remove the allowlist entry
as soon as go-libsql supports a patched toolchain.

Usage: govulncheck -json ./... > govulncheck.json; check-govulncheck.py $?
govulncheck -json writes a stream of JSON objects, not JSONL.
"""

import json
import sys

ALLOWED = {"GO-2026-6859"}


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
    status = int(sys.argv[1]) if len(sys.argv) > 1 else 0
    if status != 0:
        print(f"govulncheck failed with exit code {status}", file=sys.stderr)
        return status

    ids = reachable_ids("govulncheck.json")
    if ids:
        print("Reachable vulnerabilities: " + ", ".join(sorted(ids)))
    else:
        print("No reachable vulnerabilities reported.")

    unexpected = ids - ALLOWED
    if unexpected:
        print("Unaccepted vulnerabilities: " + ", ".join(sorted(unexpected)), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
