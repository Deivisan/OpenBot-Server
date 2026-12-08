#!/usr/bin/env python3
"""Guard advertised capabilities against missing HTTP routes.

The host advertises a capability in the `capabilities` array of
`GET /v1/compatibility`.  If that capability ships route codecs in the app's
protocol contracts but the Rust `dispatch_http` match has no arm for one of
those routes, the app shows a button that always fails.  This check compares
the two sides:

  advertised  capabilities parsed from the `"capabilities": [...]` array
              inside the `GET /v1/compatibility` handler of rpc.rs;
  served      route arms parsed only from the body of `async fn dispatch_http`
              (tests are never parsed);
  contracts   every `*.ts` under the protocol directory.  For each file with a
              single `_CAPABILITY = "name"`, string routes (`"/v1/..."`) and
              regex literals (`/^\\/v1\\/...$/u`, with `[^/]+` treated as a
              dynamic segment) are attributed to that capability.  Files with
              several capabilities are reported but not attributed, because a
              route cannot be assigned to one of them without guessing.

A capability with no routes in the contracts is a marker and passes.  Any
attributed route that does not match an arm of the same length (literal equal
or dynamic segment) is a failure.

Capabilities that have routes and are actually served but are not advertised
are reported as informational only.  `pending-prompts-v1` is excluded on
purpose: the host has the route (`{prompts: []}`) but cannot advertise it while
ACP exposes no pending prompt source (documented in AGENTS.md).

stdlib only; Python 3.
"""

import argparse
import re
import sys
import tempfile
from pathlib import Path

DEFAULT_RPC = "rust/openbot-headlessd/src/rpc.rs"
DEFAULT_PROTOCOL = "packages/contracts/src"
INFORMATIONAL_EXCEPTIONS = {"pending-prompts-v1"}
MAX_EXPANSIONS = 64

CAPABILITY_RE = re.compile(r'_CAPABILITY\s*=\s*"([^"]+)"')
STRING_ROUTE_RE = re.compile(r'"(\/v1\/[^"\n]*)"' + r"|'(\/v1\/[^'\n]*)'")
ARM_UNIT = r'\(\s*"[A-Z]+"(?:\s*\|\s*"[A-Z]+")*\s*,\s*\[[^\]]*\]\s*\)'
ARM_HEAD_RE = re.compile(
    r'(?m)^ {8}(?:' + ARM_UNIT + r'(?:\s*\|\s*' + ARM_UNIT + r')*)\s*=>'
)
ARM_BODY_RE = re.compile(
    r'\(\s*"[A-Z]+"(?:\s*\|\s*"[A-Z]+")*\s*,\s*\[([^\]]*)\]\s*\)'
)


def _skip_rust_string(text, i):
    """Return the index just past the double-quoted Rust string at `i`."""
    i += 1
    while i < len(text):
        if text[i] == "\\":
            i += 2
            continue
        if text[i] == '"':
            return i + 1
        i += 1
    return i


def parse_capabilities(text):
    """Parse the capabilities array of the GET /v1/compatibility handler."""
    compat = re.search(r'\("GET",\s*\["v1",\s*"compatibility"\]\)', text)
    if compat is None:
        raise ValueError('GET /v1/compatibility handler not found in rpc.rs')
    start = text.find('"capabilities": [', compat.end())
    if start < 0:
        raise ValueError('"capabilities": [ not found after the compatibility route')
    bracket = text.find("[", start)
    depth = 0
    i = bracket
    end = -1
    while i < len(text):
        c = text[i]
        if c == '"':
            i = _skip_rust_string(text, i)
            continue
        if c == "[":
            depth += 1
        elif c == "]":
            depth -= 1
            if depth == 0:
                end = i
                break
        i += 1
    if end < 0:
        raise ValueError("unterminated capabilities array")
    return re.findall(r'"([^"]+)"', text[bracket:end + 1])


def parse_segments(raw):
    """Turn the contents of an arm's `[...]` into literal/dynamic segments."""
    segments = []
    for part in raw.split(","):
        part = part.strip()
        if not part:
            continue
        if part.startswith('"') and part.endswith('"') and len(part) >= 2:
            segments.append(
                part[1:-1].replace('\\"', '"').replace("\\\\", "\\")
            )
        elif re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", part):
            segments.append(None)  # dynamic segment (identifier or `_`)
        else:
            return None
    return segments


def parse_served_arms(text):
    """Parse route match arms that live only inside async fn dispatch_http."""
    marker = re.search(r"async fn dispatch_http\s*\(", text)
    if marker is None:
        raise ValueError("async fn dispatch_http not found in rpc.rs")
    start = marker.start()
    following = re.search(r"(?m)^(?:pub )?(?:async )?fn ", text[start + 1:])
    end = start + 1 + following.start() if following else len(text)
    body = text[start:end]

    arms = []
    for head in ARM_HEAD_RE.finditer(body):
        for unit in ARM_BODY_RE.finditer(head.group(0)):
            segments = parse_segments(unit.group(1))
            if segments is not None:
                arms.append(segments)
    return arms


def _find_close(text, i):
    """Index of the `)` matching the `(?:` whose content starts at `i`."""
    depth = 1
    in_class = False
    escaped = False
    while i < len(text):
        c = text[i]
        if escaped:
            escaped = False
        elif c == "\\":
            escaped = True
        elif in_class:
            if c == "]":
                in_class = False
        elif c == "[":
            in_class = True
        elif c == "(":
            depth += 1
        elif c == ")":
            depth -= 1
            if depth == 0:
                return i
        i += 1
    return -1


def _split_top(text, sep="|"):
    parts = []
    depth = 0
    in_class = False
    escaped = False
    last = 0
    for i, c in enumerate(text):
        if escaped:
            escaped = False
        elif c == "\\":
            escaped = True
        elif in_class:
            if c == "]":
                in_class = False
        elif c == "[":
            in_class = True
        elif c == "(":
            depth += 1
        elif c == ")":
            depth -= 1
        elif c == sep and depth == 0:
            parts.append(text[last:i])
            last = i + 1
    parts.append(text[last:])
    return parts


def _expand_groups(pattern):
    """Expand simple `(?:a|b)` and `(?:x)?` groups into concrete alternatives."""
    results = [""]
    i = 0
    while i < len(pattern):
        if pattern.startswith("(?:", i):
            close = _find_close(pattern, i + 3)
            if close < 0:
                return None
            content = pattern[i + 3:close]
            after = close + 1
            optional = False
            if after < len(pattern) and pattern[after] == "?":
                optional = True
                after += 1
            elif after < len(pattern) and pattern[after] in "*+{":
                return None  # unsupported quantifier
            alternatives = []
            for alt in _split_top(content):
                expanded = _expand_groups(alt)
                if expanded is None:
                    return None
                alternatives.extend(expanded)
            combined = []
            for prefix in results:
                for alt in alternatives:
                    combined.append(prefix + alt)
                    if optional:
                        combined.append(prefix)
            if len(combined) > MAX_EXPANSIONS:
                return None
            results = combined
            i = after
        else:
            c = pattern[i]
            if c == ")":
                return None
            results = [prefix + c for prefix in results]
            i += 1
    return results


def _regex_literals(text):
    """Yield the source bodies of `/^\\/v1...$/` literal regexes."""
    bodies = []
    pos = 0
    start_re = re.compile(r"/\^\\/v1")
    while True:
        match = start_re.search(text, pos)
        if match is None:
            break
        i = match.start() + 1  # just after the opening delimiter
        in_class = False
        escaped = False
        body_start = i
        body_end = -1
        while i < len(text):
            c = text[i]
            if escaped:
                escaped = False
            elif c == "\\":
                escaped = True
            elif in_class:
                if c == "]":
                    in_class = False
            elif c == "[":
                in_class = True
            elif c == "/":
                body_end = i
                break
            i += 1
        if body_end < 0:
            break
        bodies.append(text[body_start:body_end])
        pos = body_end + 1
    return bodies


def _regex_body_to_routes(body):
    expanded = _expand_groups(body)
    if expanded is None:
        return []
    routes = []
    for candidate in expanded:
        path = candidate
        if path.startswith("^"):
            path = path[1:]
        if path.endswith("$"):
            path = path[:-1]
        path = path.replace("\\/", "/")
        path = re.sub(r"\[\^?[^\]]*\][+*?]?", "\x00", path)
        if not path.startswith("/v1/"):
            continue
        segments = []
        valid = True
        for raw in path.split("/")[1:]:
            if raw == "":
                continue
            if "\x00" in raw:
                if raw != "\x00":
                    valid = False
                    break
                segments.append(None)
                continue
            if re.search(r"[(){}[\]*+?|^$\\]", raw):
                valid = False
                break
            segments.append(raw)
        if valid and segments:
            routes.append(segments)
    return routes


def _string_route_segments(path):
    return [part for part in path.split("/") if part]


def collect_contracts(protocol_dir):
    """Return {capability: [route segments]} and notes about ambiguous files."""
    routes_by_capability = {}
    notes = []
    for ts_file in sorted(Path(protocol_dir).rglob("*.ts")):
        try:
            text = ts_file.read_text(encoding="utf-8")
        except OSError:
            continue
        capabilities = CAPABILITY_RE.findall(text)
        if not capabilities:
            continue

        routes = []
        for match in STRING_ROUTE_RE.finditer(text):
            value = match.group(1) or match.group(2)
            segments = _string_route_segments(value)
            if segments:
                routes.append(segments)
        for body in _regex_literals(text):
            routes.extend(_regex_body_to_routes(body))

        if len(capabilities) > 1:
            notes.append(
                "NOTE %s: %d capabilities, %d route(s) not attributed"
                % (ts_file, len(capabilities), len(routes))
            )
            continue
        bucket = routes_by_capability.setdefault(capabilities[0], [])
        for route in routes:
            if route not in bucket:
                bucket.append(route)
    return routes_by_capability, notes


def route_matches(route, arm):
    if len(route) != len(arm):
        return False
    for want, got in zip(route, arm):
        if want is not None and got is not None and want != got:
            return False
    return True


def run_check(rpc_path, protocol_dir):
    """Return (failures, notes, advertised_count, checked_route_count)."""
    text = Path(rpc_path).read_text(encoding="utf-8")
    advertised = parse_capabilities(text)
    arms = parse_served_arms(text)
    routes_by_capability, notes = collect_contracts(protocol_dir)

    advertised_set = set(advertised)
    failures = []
    checked = 0
    for capability in advertised:
        routes = routes_by_capability.get(capability, [])
        for route in routes:
            checked += 1
            if not any(route_matches(route, arm) for arm in arms):
                failures.append(capability + ": " + "/" + "/".join(
                    "*" if segment is None else segment for segment in route
                ))

    for capability, routes in sorted(routes_by_capability.items()):
        if capability in advertised_set or capability in INFORMATIONAL_EXCEPTIONS:
            continue
        if routes and all(
            any(route_matches(route, arm) for arm in arms) for route in routes
        ):
            notes.append(
                "INFO capability served but not advertised: %s (%d route(s))"
                % (capability, len(routes))
            )

    return failures, notes, len(advertised), checked


def _write_fixture(directory, rpc_text, contracts):
    root = Path(directory)
    rpc = root / "rpc.rs"
    rpc.write_text(rpc_text, encoding="utf-8")
    protocol = root / "contracts"
    protocol.mkdir()
    for name, body in contracts.items():
        (protocol / name).write_text(body, encoding="utf-8")
    return rpc, protocol


GOOD_RPC = """
async fn dispatch_http(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("GET", ["v1", "served"]) | ("POST", ["v1", "served", "item"]) => Ok(()),
        ("POST", ["v1", "regex", item]) => Ok(()),
        _ => Err(()),
    }
}
"""

GOOD_PROTOCOL = """
export const SERVED_CAPABILITY = "served-cap";
export const SERVED_ROUTES = {
  list: "/v1/served",
  item: "/v1/served/item",
};
export function isRegex(path: string): boolean {
  return /^\\/v1\\/regex\\/[^/]+$/u.test(path);
}
"""

BAD_RPC = """
async fn dispatch_http(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("GET", ["v1", "served"]) => Ok(()),
        _ => Err(()),
    }
}
"""

BAD_PROTOCOL = """
export const MISSING_CAPABILITY = "missing-cap";
export const MISSING_ROUTE = "/v1/missing";
"""

ANNOUNCE_WRAPPER = """
fn compatibility() -> Value {
    ("GET", ["v1", "compatibility"]) => json!({
        "capabilities": [ %s ],
    })
}
"""


def _fixture_rpc(announced):
    quoted = ", ".join('"%s"' % name for name in announced)
    return GOOD_RPC + ANNOUNCE_WRAPPER % quoted


def self_test():
    passed = True
    with tempfile.TemporaryDirectory(prefix="capability-routes-") as tmp:
        root = Path(tmp)
        good_dir = root / "good"
        good_dir.mkdir()
        good_rpc, good_protocol = _write_fixture(
            good_dir,
            _fixture_rpc(["served-cap"]),
            {"good.ts": GOOD_PROTOCOL},
        )
        good_failures, _, _, good_checked = run_check(good_rpc, good_protocol)
        if not good_failures and good_checked >= 3:
            print("PASS self-test: accepts served route (combined arm and regex literal)")
        else:
            passed = False
            print("FAIL self-test: expected served routes to pass, got %r" % good_failures)

        bad_dir = root / "bad"
        bad_dir.mkdir()
        bad_rpc, bad_protocol = _write_fixture(
            bad_dir,
            GOOD_RPC + ANNOUNCE_WRAPPER % '"missing-cap"',
            {"bad.ts": BAD_PROTOCOL},
        )
        bad_failures, _, _, _ = run_check(bad_rpc, bad_protocol)
        expected = ["missing-cap: /v1/missing"]
        if bad_failures == expected:
            print("PASS self-test: detects missing route")
        else:
            passed = False
            print("FAIL self-test: expected %r, got %r" % (expected, bad_failures))
    return 0 if passed else 1


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Check that advertised capabilities have dispatch_http routes."
    )
    parser.add_argument("--rpc", default=DEFAULT_RPC, help="path to rpc.rs")
    parser.add_argument(
        "--protocol", default=DEFAULT_PROTOCOL, help="protocol contracts directory"
    )
    parser.add_argument(
        "--self-test", action="store_true", help="run the built-in fixture tests"
    )
    args = parser.parse_args(argv)

    if args.self_test:
        return self_test()

    try:
        failures, notes, capabilities, routes = run_check(args.rpc, args.protocol)
    except (OSError, ValueError) as error:
        print("FAIL capability routes: %s" % error, file=sys.stderr)
        return 2

    for note in notes:
        print(note)
    if failures:
        for failure in failures:
            print("FAIL " + failure)
        return 1
    print(
        "PASS capability routes (%d capabilities, %d routes)"
        % (capabilities, routes)
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
