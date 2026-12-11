#!/usr/bin/env python3
"""Guard advertised capabilities against missing HTTP routes.

The host advertises a capability in the `capabilities` array of
`GET /v1/compatibility`.  If that capability ships route codecs in the app's
protocol contracts but the Rust `dispatch_http` match has no arm for one of
those routes, the app shows a button that always fails.  This check compares
the two sides:

  advertised  capabilities parsed from the `"capabilities": [...]` array
              inside the `GET /v1/compatibility` handler of rpc.rs;
  served      route arms parsed from the bodies of `async fn dispatch_part1`
              through `dispatch_part4` (`dispatch_http` only delegates to
              them; tests are never parsed);
  contracts   every `*.ts` under the protocol directory.  For each file with a
              single `_CAPABILITY = "name"`, string routes (`"/v1/..."`) and
              regex literals (`/^\\/v1\\/...$/u`, with `[^/]+` treated as a
              dynamic segment) are attributed to that capability.  Files with
              several capabilities are reported but not attributed, because a
              route cannot be assigned to one of them without guessing.

Routes are method-aware.  `adminRoute(...)` codecs are POST; helpers with a
`method` parameter (`isXRoute(method, path)`) give the method through
`method === "GET"` / `method !== "POST"` in the same function body; a call like
`decode(..., "GET", "/v1/...")` gives the method for that literal.  When no
method can be inferred, any method is accepted and a NOTE is printed rather
than failing the check.

`EXTRA_ROUTES` below documents legacy routes that live outside the codec map
(e.g. `DELETE /v1/agents/{id}/memories` in the team API).  A `{name}` segment in
the template is dynamic.  Missing legacy routes are reported as NOTE: they are
tracked here so an audit cannot miss them, but they do not change the gate's
fail count for this HEAD.

A capability with no routes in the contracts is a marker (or a host-only
capability not declared in the contracts) and passes with a NOTE.  A capability
declared in a contract file with no routes and no marker hint fails.  Any
attributed route that does not match an arm of the same method and length
(literal equal or dynamic segment) is a failure.

Capabilities that have routes and are actually served but are not advertised
are reported as informational only.

The contracts live in the app fork, not in this repo, so `--protocol` must
point at the fork's `packages/contracts/src` (the default only resolves when
run from inside the fork).  A missing contracts directory, or one that yields
zero attributed contract routes, fails loudly instead of passing vacuously on
the hardcoded `EXTRA_ROUTES` alone.

stdlib only; Python 3.
"""

import argparse
import re
import sys
import tempfile
from pathlib import Path

DEFAULT_RPC = "rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs"
DEFAULT_PROTOCOL = "packages/contracts/src"
# Served-but-unadvertised capabilities the gate reports as informational
# only (empty: every served capability is advertised).
INFORMATIONAL_EXCEPTIONS = set()
MAX_EXPANSIONS = 64
HTTP_METHODS = ("GET", "POST", "PUT", "PATCH", "DELETE")

# Legacy team-API routes that are not part of the capability's codec map, but
# still belong to the capability.  See
# `src/main/team-api/route-agent-memories.ts` (clear-all branch) and
# `packages/contracts/src/team-api-routes.ts` (`agent.memories`) in the fork.
# Format: capability -> [(method, "/v1/...")]; `{name}` matches any segment.
EXTRA_ROUTES = {
    "agent-memories-v1": [
        ("DELETE", "/v1/agents/{id}/memories"),
    ],
}

CAPABILITY_RE = re.compile(r'_CAPABILITY\s*=\s*"([^"]+)"')
STRING_ROUTE_RE = re.compile(r'"(\/v1\/[^"\n]*)"' + r"|'(\/v1\/[^'\n]*)'")
METHOD_LIST = (
    r'"(?:GET|POST|PUT|PATCH|DELETE)"'
    r'(?:\s*\|\s*"(?:GET|POST|PUT|PATCH|DELETE)")*'
)
ARM_UNIT = r'\(\s*' + METHOD_LIST + r'\s*,\s*\[[^\]]*\]\s*\)'
ARM_HEAD_RE = re.compile(
    r'(?m)^ {8}(?:' + ARM_UNIT + r'(?:\s*\|\s*' + ARM_UNIT + r')*)\s*=>'
)
ARM_BODY_RE = re.compile(r'\(\s*(' + METHOD_LIST + r')\s*,\s*\[([^\]]*)\]\s*\)')
METHOD_COMPARE_RE = re.compile(
    r'\bmethod\s*(?:===|!==)\s*("(?:GET|POST|PUT|PATCH|DELETE)")'
)
METHOD_CALL_ROUTE_RE = re.compile(
    r'\(\s*"(GET|POST|PUT|PATCH|DELETE)"\s*,\s*[\'"](\/v1\/[^\'"\n]*)[\'"]'
)
METHOD_FUNCTION_RE = re.compile(
    r'\bfunction\s+\w+\s*\([^)]*\)\s*(?::\s*[^\{]+\)?\s*)?\{'
)
ROUTE_DECLARATION_RE = re.compile(
    r'adminRoute\s*\(|\bCODECS\s*:|\b[A-Z][A-Z0-9_]*_ROUTES\b'
    r'|\bfunction\s+\w*[Rr]oute\s*\('
    r'|decode\w*Http\w*\s*\(\s*"(?:GET|POST|PUT|PATCH|DELETE)"'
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
    """Parse route match arms inside dispatch_part1..4 (dispatch_http only delegates)."""
    arms = []
    for part in (
        "dispatch_part1",
        "dispatch_part2",
        "dispatch_part3",
        "dispatch_part4",
    ):
        marker = re.search(r"async fn %s\s*\(" % part, text)
        if marker is None:
            raise ValueError(part + " not found in rpc.rs")
        start = marker.start()
        following = re.search(r"(?m)^(?:pub )?(?:async )?fn ", text[start + 1:])
        end = start + 1 + following.start() if following else len(text)
        body = text[start:end]
        for head in ARM_HEAD_RE.finditer(body):
            for unit in ARM_BODY_RE.finditer(head.group(0)):
                segments = parse_segments(unit.group(2))
                if segments is None:
                    continue
                for method in re.findall(
                    r'"(GET|POST|PUT|PATCH|DELETE)"', unit.group(1)
                ):
                    arms.append((method, segments))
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
    """Yield (source body, start index) of `/^\\/v1...$/` literal regexes."""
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
        bodies.append((text[body_start:body_end], body_start))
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


def _find_brace_close(text, i):
    """Index of the `}` closing the function body that starts at `i`."""
    depth = 0
    quote = None
    escaped = False
    while i < len(text):
        c = text[i]
        if quote is not None:
            if escaped:
                escaped = False
            elif c == "\\":
                escaped = True
            elif c == quote:
                quote = None
        elif c in "\"'`":
            quote = c
        elif c == "{":
            depth += 1
        elif c == "}":
            depth -= 1
            if depth == 0:
                return i
        i += 1
    return -1


def _method_functions(text):
    """Return (start, end, methods) for every function with a body."""
    spans = []
    for match in METHOD_FUNCTION_RE.finditer(text):
        opening = text.find("{", match.start())
        if opening < 0:
            continue
        close = _find_brace_close(text, opening)
        if close < 0:
            continue
        methods = {
            m.group(1).strip('"') for m in METHOD_COMPARE_RE.finditer(text[opening:close])
        }
        spans.append((match.start(), close, methods))
    return spans


def _method_calls(text):
    """Map a route literal's start index to the method of its call site."""
    positions = {}
    for match in METHOD_CALL_ROUTE_RE.finditer(text):
        positions[match.start(2)] = match.group(1)
    return positions


def _infer_contract_method(text, position, default, method_functions, method_calls):
    """Infer the method of a route literal, or None when it cannot be inferred."""
    if position in method_calls:
        return method_calls[position]
    for start, end, methods in method_functions:
        if start <= position <= end:
            # A path-only helper (no `method` check) does not promise a verb.
            return next(iter(methods)) if len(methods) == 1 else None
    return default


def _template_segments(template):
    """Parse `/v1/agents/{id}/memories`; `{id}` becomes a dynamic segment."""
    segments = []
    for part in template.split("/"):
        if not part:
            continue
        if re.fullmatch(r"\{[A-Za-z_][A-Za-z0-9_]*\}", part):
            segments.append(None)
        else:
            segments.append(part)
    return segments


def _is_marker(capability, text):
    """Marker capabilities carry no routes by design (baseline/lists/data)."""
    return bool(
        re.search(r"(?i)marker|baseline|capabilit", capability)
        or re.search(r"(?i)\bmarker\b|\bbaseline\b", text)
        # A contract with no method-aware route helper and no codec/route
        # constants is a data marker, e.g. `ipc-storage.ts` (`storage-v1`).
        or not re.search(
            r"\bfunction\s+\w+\s*\([^)]*\bmethod\b|\badminRoute\s*\(|_ROUTES\b",
            text,
        )
    )


def collect_contracts(protocol_dir):
    """Return (routes, markers, declared, suspect, notes) for contracts.

    `routes` maps a single-capability contract to (method, segments) pairs;
    method is None when it cannot be inferred.  `markers` are capabilities
    declared with no routes by design (or only in a multi-capability file);
    `declared` is every capability name seen anywhere; `suspect` is a
    single-capability declaration with no routes and no marker hint.
    """
    routes_by_capability = {}
    markers = set()
    suspect = set()
    declared = set()
    explicit_single = set()
    notes = []
    for ts_file in sorted(Path(protocol_dir).rglob("*.ts")):
        try:
            text = ts_file.read_text(encoding="utf-8")
        except OSError:
            continue
        capabilities = CAPABILITY_RE.findall(text)
        if not capabilities:
            continue
        declared.update(capabilities)
        # Capability names are also listed as bare strings in multi-capability
        # files (`current.ts`, `v1.ts`, ...), not only as `_CAPABILITY =`.
        declared.update(re.findall(r'"([a-z][a-z0-9]*(?:-[a-z0-9]+)+)"', text))

        method_functions = _method_functions(text)
        method_calls = _method_calls(text)
        default_method = "POST" if "adminRoute(" in text else None

        routes = []
        for match in STRING_ROUTE_RE.finditer(text):
            value = match.group(1) or match.group(2)
            segments = _string_route_segments(value)
            if segments:
                method = _infer_contract_method(
                    text, match.start(), default_method, method_functions, method_calls
                )
                routes.append((method, segments))
        for body, position in _regex_literals(text):
            for segments in _regex_body_to_routes(body):
                method = _infer_contract_method(
                    text, position, default_method, method_functions, method_calls
                )
                routes.append((method, segments))

        if len(capabilities) > 1:
            markers.update(capabilities)
            notes.append(
                "NOTE %s: %d capabilities, %d route(s) not attributed"
                % (ts_file, len(capabilities), len(routes))
            )
            continue
        capability = capabilities[0]
        explicit_single.add(capability)
        bucket = routes_by_capability.setdefault(capability, [])
        for route in routes:
            pair = (route[0], tuple(route[1]))
            if pair not in bucket:
                bucket.append(pair)
        if not routes:
            if ROUTE_DECLARATION_RE.search(text):
                notes.append(
                    "NOTE %s: capability %s declares routes but none were parsed "
                    "(e.g. all paths are built by helpers); skipping route check"
                    % (ts_file, capability)
                )
            elif _is_marker(capability, text):
                markers.add(capability)
            else:
                suspect.add(capability)
    # Capabilities only listed as bare strings (common in `current.ts`) are
    # markers/unattributed, not single-file route declarations.
    markers.update(declared - explicit_single)
    return routes_by_capability, markers, declared, suspect, notes


def route_matches(route, arm):
    """Match (method, segments) of a contract against an (method, segments) arm."""
    route_method, route_segments = route[:2]
    arm_method, arm_segments = arm[:2]
    if route_method is not None and route_method != arm_method:
        return False
    if len(route_segments) != len(arm_segments):
        return False
    for want, got in zip(route_segments, arm_segments):
        if want is not None and got is not None and want != got:
            return False
    return True


def _route_label(route):
    method = route[0] or "ANY"
    return "%s /%s" % (method, "/".join(
        "*" if segment is None else segment for segment in route[1]
    ))


def run_check(rpc_path, protocol_dir):
    """Return (failures, notes, advertised_count, checked_route_count)."""
    text = Path(rpc_path).read_text(encoding="utf-8")
    advertised = parse_capabilities(text)
    arms = parse_served_arms(text)
    routes_by_capability, markers, declared, suspect, notes = collect_contracts(protocol_dir)

    advertised_set = set(advertised)
    failures = []
    checked = 0
    for capability in advertised:
        # (method, segments, is_legacy) triples.
        routes = [
            (method, tuple(segments), False)
            for method, segments in routes_by_capability.get(capability, [])
        ]
        for method, template in EXTRA_ROUTES.get(capability, []):
            routes.append((method, tuple(_template_segments(template)), True))
        if not routes:
            if capability not in declared:
                # Host-only marker (e.g. `agent-routines-v1`): the app does not
                # ship a codec for it, so there is no route to check.
                notes.append("NOTE %s: host-only capability, no contract routes" % capability)
            elif capability in suspect:
                failures.append(capability + ": no routes and no marker declaration")
            continue

        unknown = sum(1 for route in routes if not route[2] and route[0] is None)
        if unknown:
            notes.append(
                "NOTE %s: %d route(s) with unknown HTTP method; any method accepted"
                % (capability, unknown)
            )
        for route in routes:
            checked += 1
            if not any(route_matches(route, arm) for arm in arms):
                label = "%s: %s" % (capability, _route_label(route))
                if route[2]:
                    notes.append("NOTE legacy route not served: " + label)
                else:
                    failures.append(label)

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


# Fixture dispatch shape (mirrors the real rpc.rs after the split):
# `dispatch_http` only delegates to `dispatch_part1..4`; the route arms live
# in the parts, and the parts not holding arms fall through.
DISPATCH_STUB = """
async fn dispatch_http(method: &str, seg: &[&str]) -> Result<(), ()> {
    dispatch_part1(method, seg)
}
async fn dispatch_part2(method: &str, seg: &[&str]) -> Result<(), ()> {
    Err(())
}
async fn dispatch_part3(method: &str, seg: &[&str]) -> Result<(), ()> {
    Err(())
}
async fn dispatch_part4(method: &str, seg: &[&str]) -> Result<(), ()> {
    Err(())
}
"""

GOOD_RPC = DISPATCH_STUB + """
async fn dispatch_part1(method: &str, seg: &[&str]) -> Result<(), ()> {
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

BAD_RPC = DISPATCH_STUB + """
async fn dispatch_part1(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("GET", ["v1", "served"]) => Ok(()),
        _ => Err(()),
    }
}
"""

BAD_PROTOCOL = """
import { adminRoute } from "./admin-wire";
export const MISSING_CAPABILITY = "missing-cap";
export const MISSING_CODECS = new Map([["/v1/missing", adminRoute(empty, empty)]]);
"""

POST_PROTOCOL = """
import { adminRoute } from "./admin-wire";
export const POST_CAPABILITY = "post-cap";
export const POST_CODECS = new Map([["/v1/post-only", adminRoute(empty, empty)]]);
"""

POST_BAD_RPC = DISPATCH_STUB + """
async fn dispatch_part1(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("GET", ["v1", "post-only"]) => Ok(()),
        _ => Err(()),
    }
}
"""

LEGACY_PROTOCOL = """
export const LEGACY_CAPABILITY = "legacy-cap";
"""

LEGACY_RPC = DISPATCH_STUB + """
async fn dispatch_part1(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("DELETE", ["v1", "agents", agent_id, "memories"]) => Ok(()),
        _ => Err(()),
    }
}
"""

PARTED_RPC = """
async fn dispatch_http(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("GET", ["v1", "only-here"]) => dispatch_part1(method, seg),
        _ => Err(()),
    }
}
async fn dispatch_part1(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("GET", ["v1", "served"]) => Ok(()),
        _ => Err(()),
    }
}
async fn dispatch_part2(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        ("POST", ["v1", "served", "item"]) => Ok(()),
        _ => Err(()),
    }
}
async fn dispatch_part3(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        _ => Err(()),
    }
}
async fn dispatch_part4(method: &str, seg: &[&str]) -> Result<(), ()> {
    match (method, seg) {
        // Multi-method unit, mirroring real round-2 part4 arms such as
        // ("GET" | "POST", ["v1", "server", "safe-mode"]) and
        // ("GET" | "POST", ["v1", "sidebar-layout"]): one arm, two pairs.
        ("GET" | "POST", ["v1", "regex", item]) => Ok(()),
        _ => Err(()),
    }
}
"""

ONLY_HERE_PROTOCOL = """
export const ONLY_HERE_CAPABILITY = "only-here-cap";
export const ONLY_HERE_ROUTES = {
  list: "/v1/only-here",
};
"""

UNPARSED_PROTOCOL = """
import { adminRoute } from "./admin-wire";
export const UNPARSED_CAPABILITY = "unparsed-cap";
export const ROUTE_FROM_ELSEWHERE = OTHER_ROUTES.somewhere;
export const UNPARSED_CODECS = new Map([[ROUTE_FROM_ELSEWHERE, adminRoute(empty, empty)]]);
"""

ORPHAN_PROTOCOL = """
export const ORPHAN_CAPABILITY = "orphan-cap";
export function decodeOrphan(method: string): boolean { return method === "GET"; }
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

    def report(ok, message, detail=""):
        nonlocal passed
        if ok:
            print("PASS self-test: " + message)
        else:
            passed = False
            print("FAIL self-test: %s%s" % (message, detail))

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
        report(
            not good_failures and good_checked >= 3,
            "accepts served route (combined arm and regex literal)",
            " got %r" % good_failures,
        )

        bad_dir = root / "bad"
        bad_dir.mkdir()
        bad_rpc, bad_protocol = _write_fixture(
            bad_dir,
            GOOD_RPC + ANNOUNCE_WRAPPER % '"missing-cap"',
            {"bad.ts": BAD_PROTOCOL},
        )
        bad_failures, _, _, _ = run_check(bad_rpc, bad_protocol)
        expected = ["missing-cap: POST /v1/missing"]
        report(
            bad_failures == expected,
            "detects missing route with its method",
            " expected %r, got %r" % (expected, bad_failures),
        )

        method_dir = root / "method"
        method_dir.mkdir()
        method_rpc, method_protocol = _write_fixture(
            method_dir,
            POST_BAD_RPC + ANNOUNCE_WRAPPER % '"post-cap"',
            {"method.ts": POST_PROTOCOL},
        )
        method_failures, _, _, _ = run_check(method_rpc, method_protocol)
        expected = ["post-cap: POST /v1/post-only"]
        report(
            method_failures == expected,
            "GET arm does not satisfy a POST route",
            " expected %r, got %r" % (expected, method_failures),
        )

        legacy_dir = root / "legacy"
        legacy_dir.mkdir()
        legacy_rpc, legacy_protocol = _write_fixture(
            legacy_dir,
            LEGACY_RPC + ANNOUNCE_WRAPPER % '"legacy-cap"',
            {"legacy.ts": LEGACY_PROTOCOL},
        )
        original_extra = {key: list(value) for key, value in EXTRA_ROUTES.items()}
        EXTRA_ROUTES.clear()
        EXTRA_ROUTES["legacy-cap"] = [("DELETE", "/v1/agents/{id}/memories")]
        try:
            legacy_failures, legacy_notes, _, _ = run_check(legacy_rpc, legacy_protocol)
        finally:
            EXTRA_ROUTES.clear()
            EXTRA_ROUTES.update(original_extra)
        report(
            not legacy_failures
            and not any("legacy route not served" in note for note in legacy_notes),
            "legacy DELETE route with dynamic segment is satisfied",
            " failures=%r notes=%r" % (legacy_failures, legacy_notes),
        )

        unparsed_dir = root / "unparsed"
        unparsed_dir.mkdir()
        unparsed_rpc, unparsed_protocol = _write_fixture(
            unparsed_dir,
            _fixture_rpc(["unparsed-cap"]),
            {"unparsed.ts": UNPARSED_PROTOCOL},
        )
        unparsed_failures, unparsed_notes, _, _ = run_check(
            unparsed_rpc, unparsed_protocol
        )
        report(
            not unparsed_failures
            and any("declares routes but none were parsed" in note for note in unparsed_notes),
            "unparsed routes emit NOTE instead of passing silently",
            " failures=%r notes=%r" % (unparsed_failures, unparsed_notes),
        )

        orphan_dir = root / "orphan"
        orphan_dir.mkdir()
        orphan_rpc, orphan_protocol = _write_fixture(
            orphan_dir,
            _fixture_rpc(["orphan-cap"]),
            {"orphan.ts": ORPHAN_PROTOCOL},
        )
        orphan_failures, _, _, _ = run_check(orphan_rpc, orphan_protocol)
        expected = ["orphan-cap: no routes and no marker declaration"]
        report(
            orphan_failures == expected,
            "declared capability with no routes and no marker fails",
            " expected %r, got %r" % (expected, orphan_failures),
        )

        # Regression: dispatch_http only delegates (rpc.rs split).  Arms must
        # be collected from dispatch_part1..4, and an arm that lives only in
        # dispatch_http must not count as served.  The part4 arm is a
        # multi-method unit, so it contributes two pairs; if parse_served_arms
        # ever stops reading dispatch_part4, the count drops to 2 and this
        # fails (part4 is where round-2 routes live, e.g. sidebar-layout,
        # safe-mode, dashboard, events).
        parted_arms = parse_served_arms(PARTED_RPC)
        report(
            ("GET", ["v1", "served"]) in parted_arms
            and ("POST", ["v1", "served", "item"]) in parted_arms
            and ("GET", ["v1", "regex", None]) in parted_arms
            and ("POST", ["v1", "regex", None]) in parted_arms
            and len(parted_arms) == 4,
            "parse_served_arms collects arms from dispatch_part1..4",
            " got %r" % (parted_arms,),
        )
        report(
            ("GET", ["v1", "only-here"]) not in parted_arms,
            "arms inside dispatch_http itself are not counted",
            " got %r" % (parted_arms,),
        )

        parted_dir = root / "parted"
        parted_dir.mkdir()
        parted_rpc, parted_protocol = _write_fixture(
            parted_dir,
            PARTED_RPC + ANNOUNCE_WRAPPER % '"served-cap"',
            {"parted.ts": GOOD_PROTOCOL},
        )
        parted_failures, _, _, parted_checked = run_check(
            parted_rpc, parted_protocol
        )
        report(
            not parted_failures and parted_checked >= 3,
            "delegating dispatch_http does not zero the served count",
            " failures=%r checked=%d" % (parted_failures, parted_checked),
        )

        only_here_dir = root / "only-here"
        only_here_dir.mkdir()
        only_here_rpc, only_here_protocol = _write_fixture(
            only_here_dir,
            PARTED_RPC + ANNOUNCE_WRAPPER % '"only-here-cap"',
            {"only-here.ts": ONLY_HERE_PROTOCOL},
        )
        only_here_failures, _, _, _ = run_check(
            only_here_rpc, only_here_protocol
        )
        expected = ["only-here-cap: ANY /v1/only-here"]
        report(
            only_here_failures == expected,
            "route served only by dispatch_http delegation still fails",
            " expected %r, got %r" % (expected, only_here_failures),
        )
    return 0 if passed else 1


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Check that advertised capabilities have dispatch routes."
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

    # Fail loud on absent input: without contracts every advertised
    # capability degrades to a "host-only" NOTE and the gate PASSes having
    # checked only the hardcoded EXTRA_ROUTES.  That vacuous PASS is worse
    # than no gate, so refuse to run instead.
    protocol_dir = Path(args.protocol)
    if not protocol_dir.is_dir():
        print(
            "FAIL capability routes: protocol contracts directory not found: %s\n"
            "The contracts live in the app fork, not in this repo; point "
            "--protocol at the fork, e.g.:\n"
            "  python3 scripts/check-capability-routes.py "
            "--protocol <fork>/packages/contracts/src\n"
            "or run the gate via: scripts/verify-headless.sh --fork <fork>"
            % args.protocol,
            file=sys.stderr,
        )
        return 2
    contract_routes, _, _, _, _ = collect_contracts(protocol_dir)
    if not any(contract_routes.values()):
        print(
            "FAIL capability routes: no contract routes loaded from %s\n"
            "The directory exists but yielded zero attributed routes, so "
            "there is nothing to check; refusing a vacuous PASS. Point "
            "--protocol at the fork's contracts, e.g.:\n"
            "  python3 scripts/check-capability-routes.py "
            "--protocol <fork>/packages/contracts/src"
            % args.protocol,
            file=sys.stderr,
        )
        return 2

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
