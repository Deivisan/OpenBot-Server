#!/usr/bin/env python3
"""Guard advertised capabilities against missing HTTP routes.

The host advertises a capability in the `capabilities` array of
`GET /v1/compatibility`.  If that capability ships route codecs in the app's
protocol contracts but the Rust `dispatch_http` match has no arm for one of
those routes, the app shows a button that always fails.  This check compares
the two sides:

  advertised  capabilities parsed from the `"capabilities": [...]` array
              inside the `GET /v1/compatibility` handler (in
              `rpc/dispatch_part1.rs` since the CR-004 module split);
  served      route arms parsed from the bodies of `async fn dispatch_part1`
              through `dispatch_part4` in `rpc/dispatch_part{1..4}.rs`
              (`dispatch_http` in rpc.rs only delegates to them; tests are
              never parsed);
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

`EXTRA_ROUTES` below attributes routes the parser cannot assign on its own:
legacy routes outside the codec map (e.g. `DELETE /v1/agents/{id}/memories`),
routes in multi-capability contract files (sidebar pins, backup models, side
questions, email templates/cards), routes reused from another contract
(`mcp-many-servers-v1` reuses `MCP_ROUTES`), and the host-only
`agent-routines-v1` CRUD the Bun serves without a capability gate.  A `{name}`
segment in the template is dynamic.  These are hard failures when unserved,
exactly like parser-attributed routes -- before 2026-12-11 they were NOTE-only
or unattributed, so 31 of 134 advertised capabilities escaped the route check
entirely (the review's "33/147").

A capability with no routes at all passes only if it is listed in
`NO_ROUTE_EXCEPTIONS` with the reason it has no HTTP surface (marker, event,
IPC/data shape).  Anything else with no routes fails, and a stale exception
(not advertised any more, or now carrying routes) also fails, so the table
cannot silently rot.  Any attributed route that does not match an arm of the
same method and length (literal equal or dynamic segment) is a failure.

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

# `--rpc` still points at rpc.rs (verify-headless.sh passes it); since the
# CR-004 split the dispatch slices and the capabilities table live in the
# sibling `rpc/` module directory, which load_rpc_text reads instead.  A
# directory path (the `rpc/` dir itself) is also accepted.
DEFAULT_RPC = "rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs"
DISPATCH_PARTS = (
    "dispatch_part1",
    "dispatch_part2",
    "dispatch_part3",
    "dispatch_part4",
)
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
    # Legacy team-API route outside the codec map (see header comment).
    "agent-memories-v1": [
        ("DELETE", "/v1/agents/{id}/memories"),
    ],
    # Multi-capability files: routes named by the file's *_ROUTES constant.
    # sidebar-pins-v1.ts also declares sidebar-folder-pins-v1 (not advertised).
    "sidebar-pins-v1": [
        ("POST", "/v1/sidebar-pins"),
        ("POST", "/v1/sidebar-pins/set"),
        ("POST", "/v1/sidebar-pins/seed"),
    ],
    # agent-backup-models-v1.ts: the effort capability is a field of the
    # same two codecs, so both names are gated on both routes.
    "agent-backup-models-v1": [
        ("POST", "/v1/admin/agents/backup-models"),
        ("POST", "/v1/admin/agents/backup-models/update"),
    ],
    "agent-backup-model-effort-v1": [
        ("POST", "/v1/admin/agents/backup-models"),
        ("POST", "/v1/admin/agents/backup-models/update"),
    ],
    # side-question-v1.ts: the threads capability is the optional taskId
    # field of the single ask codec.
    "side-question-v1": [("POST", "/v1/side-questions/ask")],
    "side-question-threads-v1": [("POST", "/v1/side-questions/ask")],
    # email-v1.ts: EMAIL_TEMPLATE_ROUTES / EMAIL_SIGNATURE_CARD_ROUTES.
    "email-templates-v1": [
        ("POST", "/v1/email/templates"),
        ("POST", "/v1/email/save-template"),
        ("POST", "/v1/email/remove-template"),
        ("POST", "/v1/email/save-signature"),
        ("POST", "/v1/email/remove-signature"),
        ("POST", "/v1/email/set-default-signature"),
        ("POST", "/v1/email/add-picture"),
        ("POST", "/v1/email/picture"),
    ],
    "email-signature-cards-v1": [
        ("POST", "/v1/email/signature-cards"),
        ("POST", "/v1/email/save-signature-card"),
    ],
    # mcp-many-servers-v1.ts declares no paths of its own; it widens the
    # list limit of the mcp-v1.ts MCP_ROUTES surface (isMcpRoute).
    "mcp-many-servers-v1": [
        ("GET", "/v1/mcp-servers"),
        ("POST", "/v1/mcp-servers/save"),
        ("POST", "/v1/mcp-servers/delete"),
        ("POST", "/v1/mcp-servers/toggle"),
        ("POST", "/v1/mcp-servers/test"),
    ],
    # Host-only name (no contract): the Bun serves routine CRUD with no
    # capability gate (route-agent-routines.ts); the advertised name must
    # still not outlive those arms.
    "agent-routines-v1": [
        ("GET", "/v1/agents/{id}/routines"),
        ("POST", "/v1/agents/{id}/routines"),
        ("PATCH", "/v1/agents/{id}/routines/{routine_id}"),
        ("DELETE", "/v1/agents/{id}/routines/{routine_id}"),
        ("POST", "/v1/agents/{id}/routines/{routine_id}/test"),
        ("GET", "/v1/agents/{id}/routines/{routine_id}/runs"),
    ],
}

# Advertised capabilities with no HTTP route by design.  Every entry needs
# the reason; run_check fails on an unlisted no-route capability and on a
# stale entry.  Measured 2026-12-11 against fork pin 7ca17a9b41: 22 of 134.
NO_ROUTE_EXCEPTIONS = {
    "capability-baseline-v1": "baseline marker in v10.ts; gates list shape, no routes",
    "long-capability-lists-v1": "baseline marker in v9.ts; gates list length, no routes",
    "media-attachments": "attachment-kind marker in current.ts; rides message routes",
    "eml-attachments": "attachment-kind marker in current.ts; rides message routes",
    "zip-attachments": "attachment-kind marker in current.ts; rides message routes",
    "mp4-attachments": "attachment-kind marker in current.ts; rides message routes",
    "svg-attachments": "attachment-kind marker in current.ts; rides message routes",
    "any-file-attachments": "attachment-kind marker in current.ts; rides message routes",
    "conversation-pagination": "bootstrap marker in current.ts; pages ride thread routes",
    "agent-runtime-snapshots": "bootstrap marker in current.ts; snapshot data shape only",
    "conversation-unread": "marker in current.ts; unread counts ride bootstrap/events",
    "agent-activity": "marker in current.ts; activity rides bootstrap/events",
    "storage-v1": "ipc-storage.ts data shapes; HTTP surface is storage-*-v1 codecs",
    "mcp-servers-v1": "ipc-mcp-servers.ts IPC shapes; HTTP surface checked via mcp-many-servers-v1/mcp-access-v1",
    "queue-hold-v1": "queue-hold-v1.ts event-hold helper; no codec routes",
    "agent-background-work-v1": "background-work entry shape in bootstrap data; no routes",
    "routine-quiet-answers-v1": "name-only marker file; field of routine payloads",
    "host-turn-limits-events-v1": "event-only: host-turn-limits-changed",
    "browser-profiles-events-v1": "event-only: browser-profiles-changed",
    "channel-chats-v1": "ipc-chat-channels.ts IPC commands, not HTTP routes",
    "channel-delete-v1": "ipc-chat-channels.ts IPC commands, not HTTP routes",
    "channel-task-cancel-v1": "ipc-chat-channels.ts IPC commands, not HTTP routes",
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


def load_rpc_text(rpc_path):
    """Read the dispatch source the guard parses.

    Post-CR-004 layout: `rpc.rs` only delegates; the arms and the
    capabilities table live in `rpc/dispatch_part{1..4}.rs` next to it.
    When that directory exists (or `--rpc` points at it directly), the
    four part files are concatenated in order.  A lone file with no
    sibling `rpc/` directory (the self-test fixtures) is read as-is.
    A partial split (some part files missing) fails loudly instead of
    silently checking a subset of the routes.
    """
    path = Path(rpc_path)
    module_dir = path if path.is_dir() else path.parent / "rpc"
    part_files = [module_dir / (part + ".rs") for part in DISPATCH_PARTS]
    if any(part_file.is_file() for part_file in part_files):
        missing = [str(p) for p in part_files if not p.is_file()]
        if missing:
            raise ValueError(
                "dispatch part file(s) missing: " + ", ".join(missing)
            )
        return "\n".join(
            part_file.read_text(encoding="utf-8") for part_file in part_files
        )
    if path.is_dir():
        raise ValueError("no dispatch_part{1..4}.rs found in %s" % path)
    return path.read_text(encoding="utf-8")


def parse_capabilities(text):
    """Parse the capabilities array of the GET /v1/compatibility handler."""
    compat = re.search(r'\("GET",\s*\["v1",\s*"compatibility"\]\)', text)
    if compat is None:
        raise ValueError("GET /v1/compatibility handler not found in dispatch source")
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
    for part in DISPATCH_PARTS:
        marker = re.search(r"async fn %s\s*\(" % part, text)
        if marker is None:
            raise ValueError(part + " not found in dispatch source")
        start = marker.start()
        # The split parts are `pub(super) async fn`; the visibility must
        # not hide the next function boundary (concatenated part files
        # would otherwise re-count later parts' arms in earlier bodies).
        following = re.search(
            r"(?m)^(?:pub(?:\([^)]*\))? )?(?:async )?fn ", text[start + 1:]
        )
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


def run_check(rpc_path, protocol_dir, extra_routes=None, exceptions=None):
    """Return (failures, notes, advertised_count, checked_route_count).

    `extra_routes`/`exceptions` default to the module tables; the self-test
    passes its own so fixture capabilities are judged by fixture tables.
    """
    if extra_routes is None:
        extra_routes = EXTRA_ROUTES
    if exceptions is None:
        exceptions = NO_ROUTE_EXCEPTIONS
    text = load_rpc_text(rpc_path)
    advertised = parse_capabilities(text)
    arms = parse_served_arms(text)
    routes_by_capability, markers, declared, suspect, notes = collect_contracts(protocol_dir)

    advertised_set = set(advertised)
    failures = []
    checked = 0
    route_checked = 0
    for capability in advertised:
        routes = [
            (method, tuple(segments))
            for method, segments in routes_by_capability.get(capability, [])
        ]
        for method, template in extra_routes.get(capability, []):
            routes.append((method, tuple(_template_segments(template))))
        if not routes:
            if capability in exceptions:
                notes.append(
                    "NOTE %s: no-route exception (%s)"
                    % (capability, exceptions[capability])
                )
            elif capability in suspect:
                failures.append(capability + ": no routes and no marker declaration")
            elif capability not in declared:
                failures.append(
                    capability + ": host-only capability with no routes and "
                    "no NO_ROUTE_EXCEPTIONS entry"
                )
            else:
                failures.append(
                    capability + ": advertised with no attributed routes and "
                    "no NO_ROUTE_EXCEPTIONS entry (attribute its routes in "
                    "EXTRA_ROUTES or document why it has none)"
                )
            continue
        if capability in exceptions:
            failures.append(
                capability + ": stale NO_ROUTE_EXCEPTIONS entry, it has routes now"
            )
        route_checked += 1
        unknown = sum(1 for route in routes if route[0] is None)
        if unknown:
            notes.append(
                "NOTE %s: %d route(s) with unknown HTTP method; any method accepted"
                % (capability, unknown)
            )
        for route in routes:
            checked += 1
            if not any(route_matches(route, arm) for arm in arms):
                failures.append("%s: %s" % (capability, _route_label(route)))
    for capability in sorted(set(exceptions) - advertised_set):
        failures.append(
            capability + ": stale NO_ROUTE_EXCEPTIONS entry, not advertised"
        )
    for capability in sorted(set(extra_routes) - advertised_set):
        failures.append(
            capability + ": EXTRA_ROUTES entry for a capability that is not advertised"
        )
    notes.append(
        "NOTE coverage: %d/%d advertised capabilities route-checked, "
        "%d documented no-route exceptions"
        % (route_checked, len(advertised), len(advertised) - route_checked)
    )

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
        good_failures, _, _, good_checked = run_check(
            good_rpc, good_protocol, extra_routes={}, exceptions={}
        )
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
        bad_failures, _, _, _ = run_check(
            bad_rpc, bad_protocol, extra_routes={}, exceptions={}
        )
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
        method_failures, _, _, _ = run_check(
            method_rpc, method_protocol, extra_routes={}, exceptions={}
        )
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
        legacy_extra = {"legacy-cap": [("DELETE", "/v1/agents/{id}/memories")]}
        legacy_failures, legacy_notes, _, _ = run_check(
            legacy_rpc, legacy_protocol, extra_routes=legacy_extra, exceptions={}
        )
        report(
            not legacy_failures,
            "legacy DELETE route with dynamic segment is satisfied",
            " failures=%r notes=%r" % (legacy_failures, legacy_notes),
        )
        # The same attribution against an rpc without the arm must FAIL
        # (EXTRA_ROUTES used to be NOTE-only and could not fail the gate).
        legacy_bad_dir = root / "legacy-bad"
        legacy_bad_dir.mkdir()
        legacy_bad_rpc, _ = _write_fixture(
            legacy_bad_dir,
            BAD_RPC + ANNOUNCE_WRAPPER % '"legacy-cap"',
            {"legacy.ts": LEGACY_PROTOCOL},
        )
        legacy_bad_failures, _, _, _ = run_check(
            legacy_bad_rpc, legacy_protocol, extra_routes=legacy_extra, exceptions={}
        )
        report(
            legacy_bad_failures
            == ["legacy-cap: DELETE /v1/agents/*/memories"],
            "unserved EXTRA_ROUTES attribution is a failure, not a NOTE",
            " failures=%r" % (legacy_bad_failures,),
        )

        unparsed_dir = root / "unparsed"
        unparsed_dir.mkdir()
        unparsed_rpc, unparsed_protocol = _write_fixture(
            unparsed_dir,
            _fixture_rpc(["unparsed-cap"]),
            {"unparsed.ts": UNPARSED_PROTOCOL},
        )
        unparsed_failures, unparsed_notes, _, _ = run_check(
            unparsed_rpc, unparsed_protocol, extra_routes={}, exceptions={}
        )
        report(
            any("unparsed-cap" in f for f in unparsed_failures)
            and any("declares routes but none were parsed" in note for note in unparsed_notes),
            "unparsed routes fail closed without an exception entry",
            " failures=%r notes=%r" % (unparsed_failures, unparsed_notes),
        )
        excused_failures, _, _, _ = run_check(
            unparsed_rpc,
            unparsed_protocol,
            extra_routes={},
            exceptions={"unparsed-cap": "fixture marker"},
        )
        report(
            not excused_failures,
            "documented no-route exception passes",
            " failures=%r" % (excused_failures,),
        )
        stale_failures, _, _, _ = run_check(
            unparsed_rpc,
            unparsed_protocol,
            extra_routes={},
            exceptions={"unparsed-cap": "fixture marker", "gone-cap": "stale"},
        )
        report(
            stale_failures == [
                "gone-cap: stale NO_ROUTE_EXCEPTIONS entry, not advertised"
            ],
            "stale no-route exception fails",
            " failures=%r" % (stale_failures,),
        )

        orphan_dir = root / "orphan"
        orphan_dir.mkdir()
        orphan_rpc, orphan_protocol = _write_fixture(
            orphan_dir,
            _fixture_rpc(["orphan-cap"]),
            {"orphan.ts": ORPHAN_PROTOCOL},
        )
        orphan_failures, _, _, _ = run_check(
            orphan_rpc, orphan_protocol, extra_routes={}, exceptions={}
        )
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
            parted_rpc, parted_protocol, extra_routes={}, exceptions={}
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
            only_here_rpc, only_here_protocol, extra_routes={}, exceptions={}
        )
        expected = ["only-here-cap: ANY /v1/only-here"]
        report(
            only_here_failures == expected,
            "route served only by dispatch_http delegation still fails",
            " expected %r, got %r" % (expected, only_here_failures),
        )

        # Regression: CR-004 split layout.  rpc.rs only delegates; the
        # arms and the capabilities table live in rpc/dispatch_part{1..4}.rs
        # (`pub(super) async fn` each).  Pointing --rpc at rpc.rs (what
        # verify-headless.sh does) or at the rpc/ directory must both
        # read the part files, not the delegating shell.
        split_dir = root / "split"
        split_dir.mkdir()
        split_rpc, split_protocol = _write_fixture(
            split_dir,
            "async fn dispatch_http() {}\n",
            {"split.ts": GOOD_PROTOCOL},
        )
        module_dir = split_dir / "rpc"
        module_dir.mkdir()
        (module_dir / "dispatch_part1.rs").write_text(
            "pub(super) async fn dispatch_part1(method: &str, seg: &[&str])"
            " -> Result<(), ()> {\n"
            "    match (method, seg) {\n"
            '        ("GET", ["v1", "served"]) | ("POST", ["v1", "served", "item"])'
            " => Ok(()),\n"
            '        ("POST", ["v1", "regex", item]) => Ok(()),\n'
            "        _ => Err(()),\n"
            "    }\n"
            "}\n" + ANNOUNCE_WRAPPER % '"served-cap"',
            encoding="utf-8",
        )
        for part in ("dispatch_part2", "dispatch_part3", "dispatch_part4"):
            (module_dir / (part + ".rs")).write_text(
                "pub(super) async fn %s(method: &str, seg: &[&str])"
                " -> Result<(), ()> {\n    Err(())\n}\n" % part,
                encoding="utf-8",
            )
        for label, rpc_arg in (
            ("rpc.rs path", split_rpc),
            ("rpc/ directory path", module_dir),
        ):
            split_failures, _, split_caps, split_checked = run_check(
                rpc_arg, split_protocol, extra_routes={}, exceptions={}
            )
            report(
                not split_failures and split_caps == 1 and split_checked >= 3,
                "CR-004 split layout read via " + label,
                " failures=%r caps=%d checked=%d"
                % (split_failures, split_caps, split_checked),
            )
    return 0 if passed else 1


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Check that advertised capabilities have dispatch routes."
    )
    parser.add_argument("--rpc", default=DEFAULT_RPC, help="path to rpc.rs or its rpc/ module directory")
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
