#!/usr/bin/env python3
"""Measure Go capability coverage against the ruler the owner set.

Ruler: the capabilities the Bun headless host proposes (see
docs/bun-proposed-capabilities.md), at protocol 9 (phone WebRTC ceiling)
and protocol 10.

Usage:
  openbot-go-hostd --dump-capabilities > /tmp/caps.txt
  python3 scripts/go-capability-coverage.py /tmp/caps.txt

The dump runs the real daemon wiring with a throwaway userData and no
account, so `sync-v1` (announced only with the signed-in remote bridge)
is reported separately. Absent markers count as covered: they are an
explicit honest claim, not a missing surface.
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

ABSENT_MARKERS = {"mac-apps-limit-v1", "workspace-only-process-limit-v1"}
BRIDGE_ONLY = {"sync-v1"}
ROW = re.compile(r"^\| `([^`]+)` \| (yes|—) \| (yes|—) \| ([^|]+) \|")


def load_proposed(doc: Path) -> list[tuple[str, bool, bool, str]]:
    rows = []
    for line in doc.read_text(encoding="utf-8").splitlines():
        m = ROW.match(line)
        if m:
            rows.append((m.group(1), m.group(2) == "yes", m.group(3) == "yes", m.group(4).strip()))
    return rows


def measure(caps: set[str], rows: list[tuple[str, bool, bool, str]]) -> tuple[int, int, int, int]:
    p9 = {c for c, a, _, _ in rows if a}
    p10 = {c for c, _, b, _ in rows if b}
    covered = caps | ABSENT_MARKERS | BRIDGE_ONLY
    print(f"announced (dump): {len(caps)} (+{len(BRIDGE_ONLY)} bridge-only, "
          f"+{len(ABSENT_MARKERS)} absent markers)")
    hits: dict[str, int] = {}
    totals: dict[str, int] = {}
    for name, proposed in (("p9", p9), ("p10", p10)):
        hit = proposed & covered
        missing = sorted(proposed - covered)
        pct = 100.0 * len(hit) / len(proposed) if proposed else 0.0
        hits[name] = len(hit)
        totals[name] = len(proposed)
        print(f"{name}: {len(hit)}/{len(proposed)} = {pct:.1f}%  missing {len(missing)}")
        if name == "p10":
            print("missing:", ", ".join(missing))
    extras = sorted(caps - p10)
    print(f"extras (not proposed at p10): {len(extras)}")
    return hits["p9"], hits["p10"], totals["p9"], totals["p10"]


def main() -> int:
    parser = argparse.ArgumentParser(description="Go capability coverage against the Bun-proposed ruler.")
    parser.add_argument("caps", help="capability dump (one name per line)")
    parser.add_argument("--min-p9", type=int, default=None, help="fail if p9 coverage drops below N")
    parser.add_argument("--min-p10", type=int, default=None, help="fail if p10 coverage drops below N")
    parser.add_argument("--doc", default=None, help="ruler doc (default docs/bun-proposed-capabilities.md)")
    parser.add_argument("--expect-p9-total", type=int, default=None, help="fail if the p9 ruler has a different denominator")
    parser.add_argument("--expect-p10-total", type=int, default=None, help="fail if the p10 ruler has a different denominator")
    args = parser.parse_args()

    caps = {line.strip() for line in Path(args.caps).read_text().splitlines() if line.strip()}
    doc = Path(args.doc) if args.doc else Path(__file__).resolve().parent.parent / "docs" / "bun-proposed-capabilities.md"
    p9, p10, p9_total, p10_total = measure(caps, load_proposed(doc))
    failed = False
    if args.expect_p9_total is not None and p9_total != args.expect_p9_total:
        print(f"FAIL: p9 ruler has {p9_total} rows, want {args.expect_p9_total}", file=sys.stderr)
        failed = True
    if args.expect_p10_total is not None and p10_total != args.expect_p10_total:
        print(f"FAIL: p10 ruler has {p10_total} rows, want {args.expect_p10_total}", file=sys.stderr)
        failed = True
    if args.min_p9 is not None and p9 < args.min_p9:
        print(f"FAIL: p9 coverage {p9} < --min-p9 {args.min_p9}", file=sys.stderr)
        failed = True
    if args.min_p10 is not None and p10 < args.min_p10:
        print(f"FAIL: p10 coverage {p10} < --min-p10 {args.min_p10}", file=sys.stderr)
        failed = True
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
