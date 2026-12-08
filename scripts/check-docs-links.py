#!/usr/bin/env python3
"""Check that every relative link/asset referenced by the docs exists.

Sources scanned (all relative to --root):

  * ``docs/index.html`` and ``docs/pt-br.html``: every ``src="..."`` /
    ``href="..."`` attribute;
  * every ``*.md`` under the root (recursive; this covers root ``*.md``,
    ``docs/*.md`` and ``docs/test-gates/*.md``): every inline Markdown
    link/image ``[text](target)`` / ``![alt](target)``.  Links inside
    fenced code blocks are ignored, because they are examples, not links.

A target is skipped (never reported broken) when it is:

  * external or non-file: ``http(s)://``, any other ``scheme:`` such as
    ``mailto:``/``tel:``/``data:``, or protocol-relative ``//host/...``;
  * a pure anchor/query (``#section``); for ``page.md#section`` or
    ``page.md?query`` the fragment/query is stripped and ``page.md`` is
    checked;
  * site-absolute (``/v1/...``) -- there is no repo-relative file to check;
  * web-relative escaping the repo root, e.g. ``../../issues/7`` in
    ``docs/auditoria-acp-host-2026-12-07.md``: on GitHub that resolves
    against the web UI (``.../<repo>/issues/7``), not the filesystem, so a
    target whose resolved path lies outside --root is skipped rather than
    reported broken.  This is a deliberate, documented skip.

Remaining targets are percent-decoded (``unquote``), resolved relative to
the directory of the file containing the link, and must exist (file or
directory).  Broken targets are reported as ``file:line: target`` and the
script exits 1.  Offline, stdlib only.

Usage: check-docs-links.py [--root DIR]   (default root: parent of scripts/)
"""

import argparse
import re
import sys
from pathlib import Path
from urllib.parse import unquote

HTML_FILES = ("docs/index.html", "docs/pt-br.html")
HTML_ATTR_RE = re.compile(r"""\b(?:src|href)\s*=\s*(?:"([^"]*)"|'([^']*)')""", re.I)
SCHEME_RE = re.compile(r"^[A-Za-z][A-Za-z0-9+.-]*:")
FENCE_RE = re.compile(r"^\s*(```+|~~~+)")


def extract_markdown_targets(line):
    """Yield inline-link destinations from one Markdown line.

    Parses ``](`` and then scans the destination respecting the angle
    form ``(<dest>)``, escaped characters and balanced parentheses, so a
    title after the destination (``(dest "title")``) is not included.
    """
    targets = []
    pos = 0
    while True:
        start = line.find("](", pos)
        if start < 0:
            return targets
        i = start + 2
        while i < len(line) and line[i] in " \t":
            i += 1
        if i < len(line) and line[i] == "<":
            end = line.find(">", i + 1)
            if end < 0:
                return targets
            targets.append(line[i + 1:end].strip())
            pos = end + 1
            continue
        depth = 0
        dest_start = i
        while i < len(line):
            ch = line[i]
            if ch == "\\" and i + 1 < len(line):
                i += 2
                continue
            if ch == "(":
                depth += 1
            elif ch == ")":
                if depth == 0:
                    break
                depth -= 1
            elif ch in " \t" and depth == 0:
                break
            i += 1
        if i > dest_start:
            targets.append(line[dest_start:i])
        pos = i + 1


def extract_html_targets(line):
    """Yield src=/href= attribute values from one HTML line."""
    return [
        match.group(1) if match.group(1) is not None else match.group(2)
        for match in HTML_ATTR_RE.finditer(line)
    ]


def collect_sources(root):
    """Return [(path, extractor)] for the HTML pages and Markdown files."""
    sources = []
    for name in HTML_FILES:
        path = root / name
        if path.is_file():
            sources.append((path, extract_html_targets))
    for path in sorted(root.rglob("*.md")):
        if ".git" in path.relative_to(root).parts:
            continue
        if path.is_file():
            sources.append((path, extract_markdown_targets))
    return sources


def check_target(root, source, raw):
    """Classify one raw target.

    Returns "ok", "broken", or "skip".  See the module docstring for the
    skip rules, including the web-relative escape rule.
    """
    target = raw.strip()
    if not target or target.startswith("#"):
        return "skip"  # empty or pure anchor
    if target.startswith("//") or SCHEME_RE.match(target):
        return "skip"  # protocol-relative, http(s), mailto:, data:, ...
    # Strip fragment/query before decoding, so %23/%3F stay data.
    target = re.split(r"[#?]", target, maxsplit=1)[0]
    if not target:
        return "skip"  # pure anchor/query after stripping
    target = unquote(target)
    if target.startswith("/"):
        return "skip"  # site-absolute; no repo-relative file to check
    resolved = (source.parent / target).resolve()
    try:
        resolved.relative_to(root)
    except ValueError:
        # Web-relative link escaping the repo root (e.g. ../../issues/7,
        # resolved by GitHub against the web UI): documented skip.
        return "skip"
    return "ok" if resolved.exists() else "broken"


def run_check(root):
    """Return (broken, checked, skipped); broken is [(path, lineno, raw)]."""
    broken = []
    checked = skipped = 0
    for source, extractor in collect_sources(root):
        try:
            lines = source.read_text(encoding="utf-8", errors="replace").splitlines()
        except OSError as error:
            raise ValueError("%s: %s" % (source, error)) from error
        fence = None  # active fence marker ("```" or "~~~"); Markdown only
        for lineno, line in enumerate(lines, 1):
            if extractor is extract_markdown_targets:
                marker = FENCE_RE.match(line)
                if marker:
                    token = marker.group(1)[:3]
                    fence = None if fence == token else (token if fence is None else fence)
                    continue
                if fence is not None:
                    continue
            for raw in extractor(line):
                verdict = check_target(root, source, raw)
                if verdict == "skip":
                    skipped += 1
                else:
                    checked += 1
                    if verdict == "broken":
                        broken.append((source, lineno, raw))
    return broken, checked, skipped


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Fail if a relative link/asset in the docs does not exist."
    )
    parser.add_argument(
        "--root",
        default=str(Path(__file__).resolve().parent.parent),
        help="repository root to scan (default: parent of this script's dir)",
    )
    args = parser.parse_args(argv)
    root = Path(args.root).resolve()
    if not root.is_dir():
        print("FAIL docs links: --root %s is not a directory" % root, file=sys.stderr)
        return 2
    try:
        broken, checked, skipped = run_check(root)
    except ValueError as error:
        print("FAIL docs links: %s" % error, file=sys.stderr)
        return 2
    if broken:
        for source, lineno, raw in broken:
            try:
                shown = source.relative_to(root)
            except ValueError:
                shown = source
            print("%s:%d: broken link '%s'" % (shown, lineno, raw))
        return 1
    print("docs links ok (%d checked, %d skipped)" % (checked, skipped))
    return 0


if __name__ == "__main__":
    sys.exit(main())
