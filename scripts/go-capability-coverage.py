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


def measure(caps: set[str], rows: list[tuple[str, bool, bool, str]]) -> int:
    p9 = {c for c, a, _, _ in rows if a}
    p10 = {c for c, _, b, _ in rows if b}
    covered = caps | ABSENT_MARKERS | BRIDGE_ONLY
    print(f"announced (dump): {len(caps)} (+{len(BRIDGE_ONLY)} bridge-only, "
          f"+{len(ABSENT_MARKERS)} absent markers)")
    for name, proposed in (("p9 ", p9), ("p10", p10)):
        hit = proposed & covered
        missing = sorted(proposed - covered)
        pct = 100.0 * len(hit) / len(proposed) if proposed else 0.0
        print(f"{name}: {len(hit)}/{len(proposed)} = {pct:.1f}%  missing {len(missing)}")
        if name == "p10":
            print("missing:", ", ".join(missing))
    extras = sorted(caps - p10)
    print(f"extras (not proposed at p10): {len(extras)}")
    return 0


def main() -> int:
    if len(sys.argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    caps = {line.strip() for line in Path(sys.argv[1]).read_text().splitlines() if line.strip()}
    doc = Path(__file__).resolve().parent.parent / "docs" / "bun-proposed-capabilities.md"
    return measure(caps, load_proposed(doc))


if __name__ == "__main__":
    raise SystemExit(main())
