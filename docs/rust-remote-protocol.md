# Remote protocol specification for the Rust host

Exact wire specification to reimplement, in Rust, the host half of the OpenBot
remote-access protocol currently implemented in Bun (`openbot-0850` fork):

- `packages/contracts/src/signal-protocol/` — Signal message types and validation
- `packages/contracts/src/team-protocol/webrtc-framing.ts` — DataChannel labels and v2 frame codecs
- `packages/team-client/src/webrtc-framing.ts` — payload chunking over DataChannels
- `packages/server-headless/src/headless-webrtc-bridge.ts` — current host bridge (werift)
- `src/main/team-webrtc-host-gateway.ts` — Signal lifecycle, reconnect, home moves
- `src/main/team-webrtc-host-peer.ts` — per-client auth, RPC proxy, events proxy, files, desktop

All examples use placeholders (`<ticket>`, `<connection-id>`, …). No real
secrets appear in this document.

Scope note: account registration (`POST /v2/remote/hosts/register`) and host
ticket issuance (`POST /v2/remote/hosts/{id}/ticket`) already work from Rust
and are **not** re-specified here, except where ticket lifetime interacts with
the Signal socket. The Signal URL and the host ticket come from the ticket
response (`{ signalUrl, ticket }`).

---

## 1. Signal WebSocket

### 1.1 Constants

| Constant | Value | Meaning |
|---|---|---|
| `SIGNAL_PROTOCOL_VERSION` | `1` | `version` field of every Signal message |
| `SIGNAL_MESSAGE_BYTES_LIMIT` | 64 KiB | max inbound Signal frame size |
| `SIGNAL_TURN_CREDENTIAL_TTL_SECONDS` | 3600 | TURN credential lifetime returned in `ready` |
| `SIGNAL_TURN_REFRESH_INTERVAL_MS` | 2_700_000 (75% of TTL) | client-side TURN refresh cadence |
| `SIGNAL_DEFAULT_RECONNECT_GRACE_MS` | 30_000 | default server-side reconnect grace |
| `SIGNAL_CLIENT_RECONNECT_GRACE_MS` | 600_000 | grace when the client advertises `goAway` |
| `SIGNAL_NO_READY_CLOSE_CODE` | `"no-ready"` | synthetic close code when Signal stays silent |
| `SIGNAL_GO_AWAY_WITHIN_MS_LIMIT` | 600_000 | max legal `withinMs` in a `go-away` |
| `SIGNAL_SESSIONS_ENDED_LIMIT` | 256 | max ids in one `sessions-ended` |

Capabilities (strings in `capabilities` arrays): `"go-away"`, `"resume-from"`,
`"home-watch"`, `"ingress-routes"`, `"ingress-resume"`.

Signal error codes (`error.code`): `authentication_required`, `invalid_message`,
`host_unavailable`, `host_busy`, `permission_denied`, `rate_limited`,
`session_revoked`, `protocol_error`.

Channels (`SignalChannel`): `"team"`, `"remote-desktop"`. The host bridge only
ever uses `"team"`; `"remote-desktop"` belongs to the separate desktop flow.

### 1.2 Host lifecycle

```
connect WS to signalUrl
  -> send hello { peer:"host", token:<host ticket or resumeToken>, multiplex:true }
  <- ready { connectionId:null, resumeToken, iceServers }
       (host is now reachable; store resumeToken + iceServers)
  <- peer-ready { connectionId, sessionId, userId, membershipId, role, sessionExpiresAt, resumed }
       (a client attached; create the RTCPeerConnection for this connectionId)
  <- offer { connectionId, channel:"team", sdp }
  -> answer { connectionId, channel:"team", sdp }
  <-> ice-candidate { connectionId, channel:"team", candidate, sdpMid, sdpMLineIndex }
  ... DataChannels open; auth handshake on rpc channel (see §3.3) ...
  <- disconnect { connectionId }        (tear down that one connection)
  <- sessions-ended { sessionIds }      (tear down connections with those sessionIds)
  <- go-away { withinMs }               (drain: move home within the window, see §1.6)
  <- error { code, message }            (see terminal codes below)
WS close -> reconnect with backoff (§1.5) or move home (§1.6)
```

Rules observed in the current host bridge:

- One Signal socket per host, **multiplexed**: many client connections share it,
  keyed by `connectionId`. `hello.multiplex` must be `true`.
- `hello.token` is the host ticket on first connect and the latest
  `resumeToken` (from `ready`/`host-waiting`) on reconnects. The ticket is only
  re-requested from the account API when the gateway decides to (re)connect or
  move (§1.6); the bridge itself never fetches tickets.
- A second `ready` with a non-null `connectionId` is a TURN/ICE refresh for an
  existing connection: apply the new `iceServers` via `setConfiguration` and
  flush buffered candidates. `ready` with `connectionId:null` means "host
  socket ready".
- `peer-ready` for a `connectionId` that already has a connection tears the old
  one down first.
- Unknown/undecodable server messages: invalid JSON or schema violations raise
  `protocol_error` and close the socket (reconnect follows); well-formed but
  unknown `type`s are ignored (`decodeSignalServerMessage` returns `null`).
- Binary WS frames are ignored. Text frames only.
- Client→host relay messages for other capabilities (Telegram/Slack/webhook/
  GitHub/Discord/watch ingress deliveries, `telegram-call`, delivery results,
  `ingress-routes`, `queued-delivery-ack`) exist in the shared schema but are
  **not** handled by the team host bridge; a Rust host may ignore them unless it
  also implements ingress hosting. They are catalogued in §1.4 for completeness.

### 1.3 `hello` and `resumeToken`

First connect (host):

```json
{ "type": "hello", "version": 1, "peer": "host", "token": "<host-ticket>", "multiplex": true }
```

Reconnect (host): same shape, `token` = `<resume-token>` from the last
`ready` or `host-waiting`. The bridge resets `attempts` on every successful
socket open.

For reference, the phone (client) sends:

```json
{ "type": "hello", "version": 1, "peer": "client", "token": "<ticket-or-resume-token>",
  "goAway": true, "resumeFrom": "<session-id>", "waitForHost": true }
```

`waitForHost`/`resumeFrom` are optional client-only fields; the host must not
send them. `resumeFrom` is only sent together with a fresh ticket (no resume
token held).

`ready` (server → host):

```json
{ "type": "ready", "version": 1, "connectionId": null, "resumeToken": "<resume-token>",
  "iceServers": [ { "urls": "turn:turn.example:3478", "username": "<turn-user>", "credential": "<turn-cred>" } ],
  "capabilities": ["go-away", "resume-from"], "reconnectGraceMs": 30000 }
```

`host-waiting` (server → host, host socket accepted but no client yet is
possible; also carries a fresh resume token):

```json
{ "type": "host-waiting", "version": 1, "resumeToken": "<resume-token>", "capabilities": ["home-watch"] }
```

`peer-ready` (server → host, one per attached client):

```json
{ "type": "peer-ready", "version": 1, "connectionId": "<connection-id>",
  "sessionId": "<session-id>", "userId": "<user-id>", "membershipId": "<membership-id>",
  "role": "member", "sessionExpiresAt": 1733400000000, "resumed": false }
```

`role` ∈ `owner | admin | member`. `sessionExpiresAt` is epoch **milliseconds**
(note: inside the ticket JWT it is seconds — see §1.7). `resumed:true` means the
client re-attached after a dropped socket within the reconnect grace.

### 1.4 Message catalogue

`version:1` on every message. Direction: C→S = client/host to Signal server,
S→H = server to host.

**Relay messages (both directions, routed by `connectionId`)**

| Type | Dir | Fields | Example |
|---|---|---|---|
| `offer` | C→S→H | `connectionId`, `channel`, `sdp` | `{ "type":"offer","version":1,"connectionId":"<id>","channel":"team","sdp":"v=0\r\n…" }` |
| `answer` | H→S→C | `connectionId`, `channel`, `sdp` | same shape, `type:"answer"` |
| `ice-candidate` | both | `connectionId`, `channel`, `candidate` (string, may be `""` end-of-candidates), `sdpMid` (string\|null), `sdpMLineIndex` (number\|null) | `{ "type":"ice-candidate","version":1,"connectionId":"<id>","channel":"team","candidate":"candidate:1 1 udp …","sdpMid":"0","sdpMLineIndex":0 }` |
| `ice-restart` | C→S→H (host may also send) | `connectionId`, `channel` | `{ "type":"ice-restart","version":1,"connectionId":"<id>","channel":"team" }` |
| `turn-refresh` | both | `connectionId` (string\|null) | `{ "type":"turn-refresh","version":1,"connectionId":null }` |
| `disconnect` | both | `connectionId` | `{ "type":"disconnect","version":1,"connectionId":"<id>" }` |

**Handshake / lifecycle (S→H unless noted)**

| Type | Fields | Notes |
|---|---|---|
| `hello` (C→S) | `peer` (`host\|client\|ingress`), `token`, optional `multiplex`, `waitForHost`, `goAway`, `resumeFrom`, route fields (ingress only) | host sends only `peer/token/multiplex` |
| `ready` | `connectionId` (string\|null), `resumeToken`, `iceServers[]`, optional `capabilities[]`, `reconnectGraceMs` | `iceServers[]`: `{ urls: string\|string[], username?, credential? }` |
| `host-waiting` | `resumeToken`, optional `capabilities[]` | capability `home-watch` gates home-return checks in the gateway |
| `go-away` | `withinMs` (0…600_000) | drain notice, see §1.6 |
| `sessions-ended` | `sessionIds[]` (≤256) | revoke those client sessions now |
| `peer-ready` | `connectionId`, `sessionId`, `userId`, `membershipId`, `role`, `sessionExpiresAt` (ms), `resumed` | create peer connection |
| `error` | `code`, `message`, optional `connectionId` | terminal codes below |
| `account-profile-changed` | — | no payload; gateway re-reads account |
| `account-servers-changed` | — | no payload |

**Ingress-only messages (ignore in a team-only Rust host)**

Server→host: `slack-delivery`, `telegram-delivery`, `telegram-call-result`,
`discord-session`, `discord-delivery`, `webhook-delivery`, `github-delivery`,
`queued-delivery`, `watch-delivery`, `ingress-resume`, `ingress-routes-result`,
`webhook-ready`, `github-ready`.
Host→server: `telegram-call`, `slack-delivery-result`, `webhook-delivery-result`,
`github-delivery-result`, `watch-delivery-result`, `queued-delivery-ack`,
`ingress-routes`. Full field definitions live in
`packages/contracts/src/signal-protocol/messages.ts`; none are produced or
consumed by the team bridge.

### 1.5 Reconnect and backoff (host socket)

Bridge-level (socket drops, non-terminal errors):

- Delay = `min(30_000, 1_000 * 2^attempts)` ms, attempts incremented per
  scheduled reconnect, reset to 0 on socket `open`.
- On reconnect, `hello.token` = stored `resumeToken` if present, else the
  original ticket.
- Close code **4000** is terminal: the host closes all connections and does
  **not** reconnect.
- Signal `error` codes `session_revoked`, `authentication_required`,
  `permission_denied` are terminal for the socket (the bridge handler tears it
  down and the gateway reconnects with the backoff above). The single
  exception is `permission_denied` received during a home move: the
  gateway-level move policy treats it as non-terminal and keeps peers — see
  §1.6.
- Undecodable server message → `protocol_error`, socket closed, reconnect.

Gateway-level (above the bridge; the Rust host needs the equivalent policy):

- Non-terminal close → schedule a **home move** after
  `min(20_000 * 2^moves, 600_000)` ms: request a fresh ticket for a (possibly
  new) home and `moveSignal` (replace socket, keep peers/channels alive,
  clear `resumeToken`, 30 s deadline for the next `ready`; on failure fall back
  to full reconnect with peers dropped).
- If no `ready` within **3 min** of a close, report "Signal lost" (status
  surface only).
- Health check every **60 s**: `GET {signal http origin}/health/ready`
  (ws→http, wss→https), 10 s timeout. After **3 consecutive failures** (only
  counted once that URL has answered OK at least once), move home.
- Renewal refused (account returns a final client error, e.g. 4xx that will not
  heal): stop asking for new tickets/home moves entirely.

Client-side reconnect (for interoperability awareness): the phone reconnects
with its `resumeToken` (or fresh ticket + `resumeFrom:<session-id>`) and
re-offers or resumes within the server grace (`reconnectGraceMs`, default
30 s; 10 min for `goAway` clients). TURN credentials refresh every 45 min
(75% of the 1 h TTL) via `turn-refresh`/`ready`.

### 1.6 Home moves and `go-away`

- `go-away { withinMs }`: schedule a move at a random delay in
  `[0, min(withinMs, 600_000))` ms, then fetch a new ticket
  (`issueRemoteHostTicket(hostId, { failedSignalUrl })`) and `moveSignal`.
  Peers and DataChannels stay up across the move.
- `moveSignal`: close old socket (code 1000, reason "The host moves to another
  Signal home"), clear `resumeToken`, reset attempts, open new socket with the
  new ticket; resolve on next `ready`, reject after 30 s.
- Preferred-home return check (optional): every 15 min, if a preferred home is
  configured, differs from current, and this ticket is home-pinned (ticket
  `signal` claim present), probe it and move back if it answers.

### 1.7 Tickets

The host ticket is a JWT (`aud:"openbot-remote"`, protocol version 2,
`role:"host"`). Claims relevant to the host:

```json
{ "aud": "openbot-remote", "jti": "<id>", "sessionId": "<id>", "hostId": "<id>",
  "userId": "<id>", "membershipId": "<id>", "role": "host", "authEpoch": 0,
  "protocolMinimum": 1, "protocolMaximum": 1, "sessionExpiresAt": 1733400000,
  "signal": "wss://signal-home.example", "iat": 1733396400, "exp": 1733400000 }
```

- `exp`/`iat`/`sessionExpiresAt` are **seconds** in the JWT; `peer-ready`
  converts `sessionExpiresAt` to milliseconds.
- Optional `signal` claim names the pinned Signal home URL (used by the
  gateway's home logic; readable without verification by decoding the middle
  JWT segment). Optional `clientPublicKey` appears on client tickets.
- Practical lifetime: the ticket is a short-lived bootstrap credential. Once
  `ready` arrives, liveness is carried by `resumeToken`. Reconnects must use
  the resume token; only home moves / terminal auth errors trigger a fresh
  ticket request. Treat `exp` as: if the socket dies after `exp` and no resume
  token is accepted, fetch a new ticket.
- Client tickets (presented later on the `rpc` DataChannel, §3.3) carry
  `role` ∈ `owner|admin|member` and `clientPublicKey`; the host verifies them
  against the account (see §5) and cross-checks every claim against the
  Signal `peer-ready` values.

---

## 2. WebRTC peer connection (host side)

### 2.1 Roles

- **The phone (client) always creates the offer.** The host never offers
  (except implicit ICE-restart answers). This is a hard invariant of the
  current implementation ("Host role only: the phone is always the offerer").
- The host creates one `RTCPeerConnection` per `peer-ready`, configured with
  the latest `iceServers` from `ready`.
- No audio/video transceivers are ever added by either side. The connection is
  data-only: the SDP contains only `application` m-lines (one per DataChannel
  created by the client). A Rust stack (e.g. `webrtc-rs`) needs only
  DataChannel support — no media tracks.

### 2.2 Offer / answer flow

1. Client creates the `RTCPeerConnection`, creates all four DataChannels
   (§3.1, `ordered:true`), creates an offer, `setLocalDescription`.
2. Client sends the offer over Signal (`channel:"team"`).
3. Host: `setRemoteDescription(offer)`, flush any buffered remote candidates,
   `createAnswer()`, apply it locally, send `answer` over Signal.
4. ICE trickle runs in both directions after that (§2.3). DTLS handshake
   completes from the client's ICE checks; the host stack must start ICE/DTLS
   immediately after applying the answer — **not** wait for gathering to
   finish (an unreachable STUN/TURN URL must not delay the answer; the current
   bridge sends the answer with host candidates only and trickles the rest).
5. `connected` is reported when the peer connection reaches `connected` **and**
   both SDP fingerprints (`a=fingerprint:sha-256 …`, upper-cased) are known —
   the fingerprint pair binds the DataChannel auth handshake (§3.3). If all
   four channels open first, that also counts as connected (same fingerprint
   requirement).

### 2.3 ICE trickle

- Format is the Signal `ice-candidate` message (§1.4): raw candidate string
  (`candidate:…`), `sdpMid`, `sdpMLineIndex`. End-of-candidates may arrive as
  an empty candidate string.
- Host→client candidates gathered **before** the answer is sent must be
  buffered and flushed immediately after the `answer`, in order. (Chromium
  rejects candidates received with no remote description.)
- Client→host candidates arriving before the remote description is applied
  are buffered and flushed after `setRemoteDescription`.
- `ice-restart` from the client: call `restartIce()` on the host connection;
  the resulting new offer arrives as a fresh `offer` message on the same
  `connectionId` (the client re-offers with `iceRestart:true`). The host
  simply answers again through the normal flow.
- Mid-session `ready` with non-null `connectionId` (TURN refresh): apply new
  ICE servers with `setConfiguration` (do not recreate the connection).

### 2.4 Connection state mapping (host→upper layers)

| PC / ICE event | Host behaviour |
|---|---|
| `connected` (PC) after a previously reported loss | emit path-restored; clear path-lost flag |
| `failed` / `disconnected` (PC) after connected | emit path-lost (once); keep channels/session alive for resume |
| `closed` (PC) | tear down connection, notify disconnected |
| any DataChannel `close` | tear down the whole connection |
| DataChannel `error` | non-fatal error surface (`data_channel_error`) |

---

## 3. DataChannels

### 3.1 Labels and creator

Created **by the client** (offerer side), `ordered: true`, before the offer:

| Kind | Label | Purpose |
|---|---|---|
| `rpc` | `openbot-team-v2-rpc` | auth handshake + HTTP-over-RPC (§4) |
| `events` | `openbot-team-v2-events` | server→client event stream + client controls (§4.3) |
| `files` | `openbot-team-v2-files` | file transfer control + binary chunks (§3.5) |
| `desktop` | `openbot.remote-desktop.signal.v1` | remote-screen / browser-view stream proxy (§3.6) |

Host side: bind incoming channels by label. Unknown labels are closed
immediately. In the headless host, a channel labelled
`openbot.browser-egress.v1` is also refused/closed (no browser in headless
mode). Each channel gets its own payload decoder (§3.2). When all four are
`open`, the peer is considered connected (subject to §2.2 step 5).

Channel events carrying a framed payload that fails to decode are fatal for
that connection (`protocol_error` → close).

### 3.2 Transport framing (payload chunking)

Every logical payload on `rpc`/`events`/`files`/`desktop` is a JSON text frame
(or binary for file chunks / desktop binary). Payloads larger than the
per-message limit are split into binary chunk frames:

- Sender limit: **64 KiB** per DataChannel message
  (`TEAM_PROTOCOL_V2_MAX_BINARY_FRAME_BYTES`). Text payloads ≤ limit are sent
  as a single text message, untouched.
- Chunk frame layout (big-endian):

```
offset 0   u32  magic 0x4F425732 ("OBW2")
offset 4   u32  messageId (random per logical payload)
offset 8   u32  totalBytes (full payload length)
offset 12  u32  offset of this chunk within the payload
offset 16  u8   type: 1 = text, 2 = binary
offset 17  …    chunk bytes (≤ 64 KiB − 17)
```

- Logical payload max: **2 MiB** (`TEAM_PROTOCOL_V2_MAX_JSON_FRAME_BYTES`).
- Receiver: reassemble per `messageId`, chunks must be contiguous from 0;
  max 16 concurrent assemblies, max 8 MiB buffered, assemblies expire after
  30 s. Text payloads reassemble to a UTF-8 string; binary to `ArrayBuffer`.
- The `files` channel additionally carries its **own** binary chunk format for
  file bytes (§3.5) — those frames are *not* payload-chunked; they are sent as
  complete DataChannel messages ≤ 64 KiB. (In practice the file-transfer layer
  sends each chunk as one message; the payload chunker above applies to the
  JSON control frames and to rpc/events/desktop payloads.)

### 3.3 `rpc` channel — auth handshake (before any RPC)

All frames are JSON text, `version:2`. Handshake (client proof-of-possession
over Ed25519):

1. Client → host `auth-init`:

```json
{ "version": 2, "type": "auth-init", "ticket": "<client-ticket-jwt>",
  "clientPublicKey": "<base64url-ed25519-pubkey>", "clientNonce": "<base64url-16..128>",
  "signature": "<base64url-signature>" }
```

   Signature is over the transcript
   `JSON.stringify(["openbot-team-v2-auth", hostId, sessionId, ticket,
   clientPublicKey, clientNonce, "", clientFingerprint, hostFingerprint])`
   (UTF-8 bytes). Fingerprints are the DTLS `a=fingerprint:sha-256` values
   from the respective SDPs, upper-cased, without the algorithm prefix.
   All ticket claims must match the Signal `peer-ready` (hostId, sessionId,
   userId, membershipId, role, sessionExpiresAt) and `clientPublicKey`.
2. Host → client `auth-ready` (host signs the same transcript with
   `hostNonce` filled in):

```json
{ "version": 2, "type": "auth-ready", "clientNonce": "<echo>", "hostNonce": "<base64url-32-bytes>",
  "signature": "<base64url-host-signature>" }
```

3. Client → host `auth-complete`:

```json
{ "version": 2, "type": "auth-complete", "clientNonce": "<echo>", "hostNonce": "<echo>" }
```

4. On success the host opens the local session (§5), marks the peer
   authenticated (files gate opens), and replies:

```json
{ "version": 2, "type": "auth-confirmed", "clientNonce": "<echo>", "hostNonce": "<echo>" }
```

Any failure (bad ticket, mismatched claims, bad signature, wrong state, frames
before auth completes other than the two auth steps) closes the connection.
Non-string (binary) payloads on `rpc`/`events` after chunk reassembly are a
protocol error and close the connection.

Field validation (from the v2 codec): `ticket`/`clientPublicKey` ≤ 8192 chars;
nonces base64url 16–128 chars; signatures base64url 64–256 chars.

### 3.4 `events` channel

Client → host frames (`type` values):

```json
{ "version": 2, "type": "event-control", "control": { "type": "runtime-snapshot-request" } }
{ "version": 2, "type": "event-control", "control": { "type": "team-typing", "botId": "<agent-id-or-null>", "typing": true } }
{ "version": 2, "type": "event-control", "control": { "type": "team-direct-typing", "recipientMemberId": "<member-id>", "typing": false } }
{ "version": 2, "type": "event-ack", "throughSequence": 42 }
```

Plus sync-protocol client messages and workflow-spot controls, forwarded
verbatim to the local events socket (§5). `event-control` payloads other than
the above/sync/spot are rejected (connection closed).

Host → client frames:

```json
{ "version": 2, "type": "event", "sequence": 43, "payload": { "...": "team API event JSON" } }
{ "version": 2, "type": "event-reset", "nextSequence": 44 }
```

Sequencing rules (host side): sequence starts at 1 per local session,
monotonic. The host buffers recent frames (≤ 2000 frames / 32 MiB chars);
`event-ack.throughSequence` prunes acked frames and is otherwise advisory.
If the buffer overflows or the stream was interrupted, the host sends
`event-reset` with the next sequence to send and skips the gap. Client must
treat `event-reset` as "resync via snapshot/RPC".

### 3.5 `files` channel

JSON control frames (text):

```json
{ "version": 2, "type": "file-open", "transferId": "<id>", "name": "photo.png",
  "size": 12345, "mimeType": "image/png", "sha256": "<64-hex>", "requestId": "<rpc-request-id>" }
{ "version": 2, "type": "file-ack", "transferId": "<id>", "receivedThrough": 8192 }
{ "version": 2, "type": "file-complete", "transferId": "<id>" }
{ "version": 2, "type": "file-cancel", "transferId": "<id>", "reason": "too large" }
```

Limits: single file ≤ 100 MiB, per-transfer-set ≤ 250 MiB.

Binary chunk frames (one DataChannel message each, ≤ 64 KiB total):

```
offset 0        u8   version = 2
offset 1        u8   transferId byte length (UTF-8)
offset 2        …    transferId bytes
offset 2+len    u64  big-endian byte offset within the file
offset 10+len   …    payload bytes (non-empty)
```

`file-open` may carry the `requestId` of the `http.request` RPC that consumes
the upload (`bodyTransferId`, §4.1); the host stages the received file to disk
and streams it as the HTTP body. Downloads (non-JSON HTTP responses) are pushed
host→client the same way and referenced from the RPC result (§4.2).

### 3.6 `desktop` channel

A WebSocket-shaped tunnel: the client opens logical streams to loopback
WebSocket endpoints (§5). Text frames are JSON controls; binary frames use a
magic prefix:

```
"OBD1" (4f 42 44 31) | u8 streamIdLen | streamId bytes | payload bytes
```

Controls:

```json
{ "type": "open",  "streamId": "<id>", "path": "/v1/remote-screen/sessions/<id>/stream" }
{ "type": "opened","streamId": "<id>" }
{ "type": "text",  "streamId": "<id>", "data": "…" }
{ "type": "close", "streamId": "<id>", "code": 1000, "reason": "…" }
{ "type": "error", "streamId": "<id>", "message": "…" }
```

Max 6 concurrent streams; max signal 1 MiB. Allowed paths only:
`/v1/remote-screen/sessions/<id>/stream` and browser-view stream paths.
Anything else → `error` control back to the client.

---

## 4. RPC over the `rpc` channel

There is exactly **one** RPC operation. Everything else is HTTP tunnelling.

### 4.1 Request / response framing

Client → host:

```json
{ "version": 2, "type": "request", "requestId": "<id>", "operation": "http.request",
  "payload": { "method": "GET", "path": "/v1/agents", "body": null,
               "capabilities": ["…"], "client": { "…": "…" } } }
```

`payload` (`HttpRequestPayload`):

| Field | Type | Notes |
|---|---|---|
| `method` | `GET\|POST\|PUT\|PATCH\|DELETE` | required |
| `path` | string ≤2048 | must resolve under `/v1/` on loopback |
| `body` | any JSON (required key, may be `null`) | request body |
| `capabilities` | string[] (optional) | peer capability list; drives protocol version + wire transforms (§4.4) |
| `absent` | string[] (optional) | v10 absent-capability list |
| `bodyTransferId` | string (optional) | use a `files`-channel upload as body |
| `contentType` | string (optional) | forwarded as HTTP `Content-Type` |
| `client` | any JSON (optional) | client descriptor → `TEAM_CLIENT_KIND_HEADER` via `readTeamClientKind` |

`requestId` / `transferId` identifier: `[A-Za-z0-9:_-]{1,128}`.
`operation` must match `[a-z0-9][a-z0-9._:/-]{0,127}`; anything other than
`http.request` → error response `unsupported_operation` (400).

Host → client (success):

```json
{ "version": 2, "type": "response", "requestId": "<id>",
  "result": { "status": 200, "body": { "…": "…" } } }
```

Host → client (error):

```json
{ "version": 2, "type": "response", "requestId": "<id>",
  "error": { "code": "host_error", "message": "…", "retryable": true, "status": 500 } }
```

`error` fields: `code` (operation-pattern string), `message` ≤512 chars,
`retryable` bool, optional `status` 400–599. Exactly one of `result`/`error`
must be present.

Result body conventions:

- JSON HTTP 2xx → `result.body` is the (possibly wire-transformed) JSON body.
  HTTP 204 → `body: {}`.
- Non-JSON / attachment responses → body is streamed over `files` and
  `result = { "status": …, "body": null, "file": { "transferId", "name", "mimeType", "size" } }`.
- HTTP non-2xx → RPC **error** frame: `code` = body `code` if present else
  `team_api_error`, `message` = body `error` if present else
  `The host returned <status>.`, `status` = HTTP status,
  `retryable = status >= 500`.
- Host-generated errors: `unsupported_operation` (400), `invalid_operation_path`
  (400), `protocol_error` (400, bad capability headers), `client_update_required`
  (426), `remote_session_missing` (401), `remote_disconnected` (503),
  `file_too_large` (413), `response_too_large` (413, codec overflow fallback),
  `host_error` (500).

Resilience semantics the phone relies on:

- **Idempotency cache**: non-GET responses are cached per session
  (≤1000 entries / 4 Mi chars, LRU-evicted) keyed by `requestId`. A retried
  request with the same `requestId` returns the cached frame without
  re-dispatching. GETs are never cached. Concurrent duplicates join the
  in-flight operation.
- Frames arriving while the local session is still being prepared are held
  until preparation completes.

### 4.2 Minimal chat/agent catalogue (HTTP paths inside `http.request`)

The phone's chat is ordinary team-API HTTP. The minimum viable set for chat:

| Purpose | Method + path | Notes |
|---|---|---|
| Capability/protocol probe | `GET /v1/compatibility` | first call; drives version negotiation (§4.4). Response is passed through unmodified for v9/v10 peers |
| List agents | `GET /v1/agents` | agent list (large-list capability may apply) |
| Agent status | `GET /v1/agents/status` | activity/presence |
| Read conversation | `GET /v1/agents/<agent-id>/conversation` (+ `-page` variant) | history |
| **Send message to agent** | `POST /v1/agents/<agent-id>/messages` | body = team-API message payload (see §6, incógnita 2) |
| Interrupt a turn | `POST /v1/agents/<agent-id>/interrupt` | stop generation |
| Retry turn | `POST /v1/agents/<agent-id>/retry-turn` | |
| Direct threads | `GET /v1/direct/threads`, `POST /v1/direct/messages` | member↔member chat |
| Identity | `GET /v1/identity`, `GET /v1/me` | session/member info |
| Events stream | loopback WS `/v1/events` → `events` channel (§4.3) | streaming replies arrive here |

Exact request/response bodies for these paths are the team-API schemas in
`packages/contracts/src/team-protocol/*-v1.ts` (one file per feature area,
e.g. `agent-threads-v1.ts`, `agent-tasks-v1.ts`, `chat-history-v1.ts`) plus
the per-protocol wire adapters (§4.4). The Rust host does **not** need to
understand these bodies if it forwards to a loopback API that does — which is
exactly the current architecture (§5). If the Rust host must serve the API
itself (ACP/DB), those schemas become the API contract to implement.

### 4.3 Event streaming

The assistant's streaming output (tokens, tool calls, turn lifecycle) travels
on the `events` DataChannel as `{type:"event", sequence, payload}` frames,
where `payload` is a team-API event object (shapes in
`team-protocol/events-v1.ts` and the per-feature `*-v1.ts` files), optionally
wire-transformed per negotiated protocol. Client acknowledgements
(`event-ack`) and controls (§3.4) flow the other way. There is no token-level
RPC; streaming is purely events-channel push, plus `runtime-snapshot-request`
controls to force a resync snapshot from the local API.

### 4.4 Protocol versions and capability negotiation

The RPC/UI layer negotiates a **team protocol version 4–10** from the client's
`capabilities` array on each `http.request`:

| Signal in `capabilities` | Protocol |
|---|---|
| `team-capability-baseline` (v10 baseline) | 10 |
| long-capability-lists | 9 |
| open-providers | 8 |
| pi-muse | 7 |
| cursor-cline | 6 |
| local-providers | 5 |
| `opencode` | 4 |
| (none of the above) | rejected → `client_update_required` 426 |

Versions 4–9 use an explicit `capabilities` list; v10 uses a compact
baseline+absent encoding (`capabilities` may be omitted/replaced by `absent`,
max 32 absent entries). The negotiated version selects:

- request body decoding adapters (`v4…v9-webrtc-adapter.ts`: older clients send
  older key names/shapes; the host rewrites them to current API shape),
- response encoding adapters (current API shape → client's older shape),
- event encoding adapters,
- a set of capability-gated field extensions (`withXxx` post-processors:
  ui-block auto-answers/vault/location requests, near payments, skill
  suggestions, prompt details, attachment dimensions) applied only when the
  client advertised the matching capability.

**Rust implication:** if the Rust host serves only its own current API, it can
either (a) implement the adapters for old clients, or (b) advertise/require a
minimum protocol and reject older ones with 426 — accepting that older phones
stop working. Option (b) is a product decision, not a protocol necessity;
new phones (v9/v10) pass bodies through nearly unchanged. This is the largest
compatibility surface in the whole protocol (see §6).

### 4.5 Rust host: supported RPC routes (as implemented in `rpc.rs`)

Unlike the bridge in §5 (a loopback proxy to a Bun team API), the Rust host
serves these routes natively: the dispatch in
`rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs`
answers over the `rpc` channel from the ACP agent plus the agent's SQLite
projection tables (`projection_*`, via the `sqlite3` CLI). Bodies are the
current team-API shapes; there are no v4–v8 down-conversion adapters (§4.4) —
peers below protocol 9 are rejected with `client_update_required` (426).
Any route not listed returns an `unsupported_operation` error frame.

**Compatibility / probe**

| Method + route | Behaviour |
|---|---|
| `GET /v1/compatibility` | `{appVersion, protocol:{minimum:9, maximum:10}, capabilities}`; explicit list, without the `absent` discriminator that expands the client's baseline |
| `GET /v1/health`, `GET /v1/status` | `{ok:true, status:"ok"}` |

**Agents**

| Method + route | Behaviour |
|---|---|
| `GET /v1/agents` | agent summaries from `projection_agents` |
| `GET /v1/agents/status` | phase `ready`/`starting`, chat `ready`/`setup-required`, browser/computerUse `unavailable`, `fullAccess:true`, `providers:[]` |
| `POST /v1/agents` | 201; "new agent" flow (thread + agent projection rows) |
| `PATCH /v1/agents/<id>` | 200; profile/runtime edit |
| `DELETE /v1/agents/<id>` | 204; deletes agent + thread rows, emits `agents-changed` |

**Conversation**

| Method + route | Behaviour |
|---|---|
| `GET /v1/agents/<id>/conversation` | latest-messages snapshot for the agent's thread |
| `GET /v1/agents/<id>/conversation-page?before=&around=&limit=` | anchored page with `references`/`pageInfo` (Bun `pageAnchor`/`pageLimit`) |
| `POST /v1/agents/<id>/messages` | persists the user message, runs the ACP turn synchronously, persists the assistant reply, answers 202 with the queued receipt `{messageId, deliveries}` only; the reply arrives via `events` + the persisted page |
| `POST /v1/agents/<id>/interrupt` | ACP `session/cancel`; `{ok:true, cancelled:bool}` |
| `POST /v1/agents/<id>/retry-turn` | re-runs the last user message (events carry the reply); 404 `not_found` when there is none |
| `POST /v1/agents/<id>/retry-turn/model` | same, applying `{model, reasoningEffort?}` to the agent row first |
| `POST /v1/agent-context/clear` | `{agentId}`; "new chat" — rotates the thread and resets the ACP session |

Streaming: while a turn runs, the `events` channel carries `turn-started`, one
`conversation-delta` per agent chunk, then `turn-completed` +
`conversation-invalidated`; a failed turn emits an `error` event. Sequences are
contiguous from 1 per process; the delta `revision` is the thread's persisted
`last_event_sequence`.

**Attachments** (upload/download bytes over the `files` channel, §3.5)

| Method + route | Behaviour |
|---|---|
| `POST /v1/attachments?name=…` | consumes a staged `files`-channel upload (`bodyTransferId` required, 400 otherwise); 201 with the attachment summary |
| `GET /v1/attachments/<id>`, `GET /v1/attachments/<id>/preview` | result `{status:200, body:null, file:{transferId, name, mimeType, size}}`; bytes streamed over `files` (§4.1) |
| `DELETE /v1/attachments/<id>` | 204; 404 when unknown |

**Search / reactions / delete**

| Method + route | Behaviour |
|---|---|
| `GET /v1/messages/search?q=&limit=&cursor=offset:<n>` | `{results:[{agentId, message}], total, nextCursor}` over persisted message text |
| `POST /v1/agents/<id>/reactions` | `{messageId, emoji}` — one emoji per message, `emoji:null` clears |
| `POST /v1/messages/delete` | `{messageId}` — deletes the message |

**Read state**

| Method + route | Behaviour |
|---|---|
| `GET /v1/agents/conversation-reads` | read states from `projection_thread_reads` joined to agents |
| `POST /v1/agents/<id>/conversation/read` | `{throughMessageId?}`; returns the resulting state |
| `POST /v1/agents/<id>/conversation/unread` | marks unread; returns the resulting state |

**Memories** — `GET|POST /v1/agents/<id>/memories`,
`PATCH|DELETE /v1/agents/<id>/memories/<memory-id>` (text ≤ 4000 chars; emits
`memories-changed`).

**Routines** — per-agent CRUD plus a scheduler:

| Method + route | Behaviour |
|---|---|
| `GET /v1/agents/<id>/routines` | routine list |
| `POST /v1/agents/<id>/routines` | create; emits `routines-changed` |
| `PATCH /v1/agents/<id>/routines/<routine-id>` | update; emits `routines-changed` |
| `DELETE /v1/agents/<id>/routines/<routine-id>` | 204; emits `routines-changed` |
| `POST /v1/agents/<id>/routines/<routine-id>/test` | runs the routine now, returns the run |
| `GET /v1/agents/<id>/routines/<routine-id>/runs?limit=` | run history (default limit 50) |

A background scheduler loop (30 s tick, spawned with the remote host) fires due
routines even with no app connected. Schedules are evaluated in the routine's
own timezone: hourly/daily/weekdays/weekly/monthly/advanced/custom five-field
cron, `interval` from its anchor, and `once` — see `src/routines.rs`.

**Pins**

| Method + route | Behaviour |
|---|---|
| `POST /v1/message-pins/list` | `{agentId}` → pinned-message snapshot for the agent's thread |
| `POST /v1/message-pins/set` | `{agentId, messageId, pinned}` → snapshot; emits `message-pins-changed` |

Sidebar pins are UI state, below (`/v1/sidebar-pins`).

**Sidebar / UI state** (persisted in `openbot-rust-ui-state.json`; reads accept
GET or POST, mutations are the `/set`, `/actions`, `/seed`, `/server` subroutes)

| Method + route | Behaviour |
|---|---|
| `GET\|POST /v1/sidebar-folders` | layout snapshot |
| `POST /v1/sidebar-folders/actions` | create/rename/delete/move/assign/move-agent/nest |
| `GET\|POST /v1/hidden-agents`, `POST /v1/hidden-agents/set` | hidden-agent state |
| `GET\|POST /v1/agent-colors`, `POST /v1/agent-colors/set` | per-agent colours |
| `GET\|POST /v1/sidebar-pins`, `POST /v1/sidebar-pins/set\|seed` | sidebar pins |
| `GET\|POST /v1/agent-notification-levels`, `POST …/set`, `POST …/server` | notification levels |

**Model**

| Method + route | Behaviour |
|---|---|
| `GET /v1/agents/models` | ACP model list as agent model options (provider, `defaultReasoningEffort:"medium"`, `supportedReasoningEfforts:["medium"]`) |
| `GET\|POST /v1/agent-speed/models` | `{models:[{provider, id, fastServiceTier:"standard"}]}` |
| `GET\|POST /v1/model-steering/list` | `{models:[{provider, id}]}` |
| `POST /v1/agent-pending-runtime/update` | `{agentId, provider, model, reasoningEffort?}` — persists the per-agent runtime and applies it to the live ACP session |

**Tasks and threads**

| Method + route | Behaviour |
|---|---|
| `POST /v1/agent-tasks/{list,read,start,send,stop,close,reopen}` | tasks over `projection_agent_threads` (the app's own task table); `start` opens the thread, writes the row and runs the turn, `send` posts into it, `stop` interrupts, `close`/`reopen` move the state |
| `POST /v1/agent-tasks/from-queued-message` | `{agentId, deliveryId}` — promotes a queued delivery into a task and removes it from the queue |
| `POST /v1/agent-threads/{read,read-older,reads,rename,delete,branch,branches,list-archived}` | thread reads/paging, rename, delete, branch with provenance and history copy, paged archive |
| `GET\|POST /v1/agents/<id>/queue`, `POST …/queue/{cancel,edit,steer,update,reorder}` | per-agent queue; an open `edit` session blocks the worker from starting that entry |
| `POST /v1/agent-thread-queue/{list,reorder}` | queue listing/reorder in the thread shape |

**Admin settings** (all `POST`, all under `/v1/admin/…`)

| Route family | Behaviour |
|---|---|
| `agents/{settings,host-settings,defaults,instructions,backup-models,folders}` (+ `/update`, `/choice`, `/save`, `/add`, `/remove`, `/exclude`, `/include`, `/browse`) | the agent's own admin screens; `instructions` enforces the codec's expected-hash (409 on a stale `expected`) |
| `agents/{task-limit,session-settings}` and `host/agent-memory-limit` | per-agent limits and the ACP `configOptions` snapshot/set/reset |
| `host/{prompt-cache-ttl,cache-expiry-compaction,context-compaction-sizes,claude-compact-window,model-visibility}` (+ `/update`, `/listing`) | cache and compaction windows, model visibility |
| `host/{timezone,machine/alerts}` `/update`, `background-processes/{list,stop}` | host timezone, alerts, and the host's own descendants |
| `host/{browsing-memory,memory-review,claude-user-setup}` (+ `/update`) | the round-3 real capabilities (R3-A1–R3-A3): settings-backed 200s with the stored preference (or its true default); `claude-user-setup/update` rejects a non-boolean `enabled` with 400. Deliberate divergence from the Bun headless host, which answers 400 (no `admin` producer) — parity with the desktop / `AgentService` instead |
| `admin/shared-tables/{list,delete}` | the round-3 real capability (R3-A4): `list` answers the true empty (`[]`, no shared-tables producer) and `delete` always answers 409 (`shared_data_unavailable`) |
| `POST /v1/feedback/withdraw` (not under `/v1/admin/…`, listed here with the round-3 real capabilities) | the round-3 real capability (R3-A5): `{status:"notFound"}` with the exact contract shape for a known agent — the Rust host never archives feedback, so `notFound` is the true answer; unknown or hidden agent → 404 |

**Storage**

| Method + route | Behaviour |
|---|---|
| `POST /v1/storage/{usage,clear,delete-file}` | usage/clear/delete; the walk runs off the async runtime |
| `GET /v1/agents/usage` | per-agent storage usage |

**Other served routes** (honest stubs, not full surfaces)

| Method + route | Behaviour |
|---|---|
| `GET /v1/channels` | `projection_channels` rows with real counters from the channel projections (unread after the read cursor, running tasks, latest-message preview) |
| `GET /v1/browser/tabs` | `[]` (no browser in headless mode) |
| `GET /v1/remote-screen/capabilities` | `{ready:false, platform:"linux", runtime:"sunshine-moonlight", protocolVersion:2, displays:[], activeSessions:0, maxSessions:1}` |
| `GET\|POST /v1/admin/host/update/status`, `POST /v1/admin/host/update/check` | live release check against GitHub `vX.Y.Z-rust` tags (hourly background poll, on-demand check); remote install disabled, no download/restart staged |

**Honest shapes**

Every route the host serves answers in one of four shapes. The host never
returns a fake 200 and never invents data:

| Shape | Meaning | Example |
|---|---|---|
| Real | Full implementation backed by a producer (projection tables, ACP, settings store). | `GET /v1/agents` from `projection_agents`; `POST /v1/email/set-settings` writing the real `email` section |
| Empty shape | 200 with the codec's empty shape, where the empty state is the true state — including when the subsystem itself is absent (no real source is required; the empty is true by absence). | `GET /v1/browser/tabs` → `[]` (no browser engine on this host); `vault list` with no encrypted vault store |
| Honest 400 | The route exists but the subsystem behind it does not; the error names the missing producer. | `POST /v1/admin/connectors/*` → 400 (no connector subsystem on this host) |
| Honest 404 | The route exists and the resource genuinely does not exist. | `POST /v1/agents/<id>/retry-turn` with no turn to retry → 404 `not_found` |

**Rule: only announce what has a route.** A capability appears in
`GET /v1/compatibility` only if it has at least one dispatch arm in
`dispatch_part1`–`4`; the guard (`scripts/check-capability-routes.py`, a
gate step) fails if an advertised capability has a contract route with no
handler. The reverse is allowed: a served capability may stay unannounced
until its surface is real enough to show in the app. An arm existing is not
a claim of a full surface — and the route counts count honest-400 and
empty-shape arms as "served", so they are not a measure of useful coverage
(see "Rust host completeness (2026-12-11)" in
[`measured.md`](measured.md)). The round-2 arms, shape by shape, are in the
table below.

**Round 2 surfaces (2026-12-11, HEAD `6918574`)** — 126 new dispatch arms, 0
removed. All honest stubs (empty shapes or honest 400s) unless noted; none
announced except where stated.

| Method + route | Behaviour |
|---|---|
| `POST /v1/admin/connectors/*` (37 arms: bitwarden, discord, github, messaging, onepassword, whatsapp) | connector connect/disconnect/status/overview/groups/senders; honest empty/400 shapes, not announced |
| `GET\|POST /v1/admin/sign-in-relay/*`, `POST /v1/admin/providers/host-sign-in/*`, `POST /v1/admin/providers/sign-out`, `POST /v1/admin/mcp-servers/sign-in-app*` (16 arms) | sign-in relay / OAuth start/complete/cancel/status; honest 400 shapes, not announced |
| `POST /v1/agent-import/*`, `POST /v1/hermes-import/*`, `POST /v1/agent-approvals/media/*`, `POST /v1/agents/<id>/duplicate` (15 arms) | import/export/transfer stage/apply/discard; honest 400 shapes, not announced |
| `POST /v1/workflows/media/*`, `POST /v1/email/*`, `POST /v1/crm/source-sync` (24 arms) | workflows media catalog/credits/providers/service-accounts, email accounts/signature-cards/pictures, CRM source sync; `email-signature-cards-v1` announced, the rest not announced |
| `POST /v1/admin/acp-registry/*`, `POST /v1/admin/agents/{install-marketplace,install-template,template-preview,template-publish,template-unpublish,update-marketplace}`, `POST /v1/admin/events/*`, `POST /v1/admin/webhook-tests/send`, `GET\|PUT\|DELETE /v1/channels/image`, `POST /v1/dashboard`, `POST /v1/dashboard/actions`, `GET /v1/direct/conversations/<id>/page`, `POST /v1/host/remote-chat-content`, `POST /v1/admin/host/remote-chat-content/update`, `POST /v1/routine-check-scripts*`, `POST /v1/server/safe-mode`, `GET\|POST /v1/sidebar-layout`, `POST /v1/side-questions/ask` (34 arms) | host/misc/provider surfaces; `local-providers`, `local-providers-v2`, `local-providers-v3`, `open-providers-v1` and `remote-chat-content-v1` announced, the rest served but not announced; `side-questions/ask` was an honest 400 at that HEAD — since round 3 it is real and announced (see below) |

(Recounted 2026-12-11 with the guard's method — distinct (method,
path-template) pairs in `dispatch_part1`–`4`, base `792992f` → `6918574`:
37 + 16 + 15 + 24 + 34 = 126 added, 0 removed. The table is correct as
written; the commit messages were the imprecise part. `0bd0ea3` said "25":
the commit added 25 arms, but only 24 belong to the workflows/email/CRM
family — `POST /v1/side-questions/ask` belongs to host/misc. `6918574` said
"24": the commit added 27 arms (21 host/misc + 6 transfer-family
media-approval/duplicate arms), and the host/misc row's 34 sums all five
round-2 commits (6 acp-registry from `c65be33` + 6 agents-template from
`6affe6a` + 1 side-questions from `0bd0ea3` + 21 from `6918574`). Likewise
`c65be33` said "21" but added 22 arms (16 sign-in + 6 acp-registry).)

**Round 3 (2026-12-11, code-100% batch)** — `context-compact-v1` is real
(host-side handoff rotation, `compact-availability` reports the true value)
and announced; `POST /v1/side-questions/ask` is real (disposable tool-less
agent process, `taskId` selects that task's thread) with
`side-question-v1` + `side-question-threads-v1` announced;
`agent-waits-v1` list/cancel stay served but were un-announced (no producer:
waits open only through the agent tool this host does not expose);
instance-transfer `summary` and `export` are served but unannounced (the
destructive `apply` stays out). Advertised total after the flip: **147**;
the guard passes (147 capabilities, 246 routes) against the pinned fork.

On the `events` channel, `runtime-snapshot-request` is answered with a full
`runtime-snapshot` event built from the database; `event-ack` is advisory and
ignored. The `desktop` channel is **not** proxied: frames get a per-stream
`error` control (`unsupported`) or an unsupported-operation error.

**Explicitly not implemented** (→ `unsupported_operation`): the `desktop`
channel/streams, direct member threads (`/v1/direct/*`), identity routes
(`/v1/identity`, `/v1/me`), the admin host-release route
(`POST /v1/admin/host/release` — the member read routes
`GET|POST /v1/host/release/status` and `POST /v1/host/release/check` exist),
and the protocol 4–8 wire adapters (§4.4).

(Corrected 2026-12-10 at HEAD `bea0a5a`: this paragraph used to list
providers/MCP/skills admin, host restart/release, update start/cancel/settings,
appearance/personality/turn-limits/voice-model, `agent-waits`, thread replies
and start/send-with-files as not implemented. All of those have dispatch arms
in `crates/openbot-rpc/src/rpc.rs` since the 2026-12-08 Rust 100% migration —
providers admin 79 (method, path) pairs, MCP admin 12, skills admin 7, host
admin 52; `POST /v1/admin/host/restart` is served but not announced, and
`POST /v1/admin/host/update/start|…/cancel` answer an honest refusal because
remote updates are disabled (`src/host_update.rs`). Some admin reads answer
their codec's empty shape and some flows are honest 400 where the host has no
producer — an arm existing is not a claim of a full surface.)

(Corrected 2026-12-11 at HEAD `6918574`, round 2: providers admin 83, MCP
admin 18, skills admin 7, host admin 53 — same counting as above, distinct
(method, path) pairs under the family's `/v1/admin/<family>` prefix, except MCP,
which counts every arm with an `mcp` path segment; 3 of the 18 MCP arms are the
round-2 sign-in-relay `/mcp/` routes. Round 2 added 126 arms in total —
connectors, sign-in relay/OAuth, import/export/transfer, workflows media/CRM/
email and host/misc/provider — see the table above. The 2026-12-10 counts stay
as the measurement at that HEAD.)

(Corrected 2026-12-11 at HEAD `179a9cd`, round 3: host admin 53 → **60** — same
counting as above, distinct (method, path) pairs under `/v1/admin/host/*`.
Round 3 added 6 host routes (`browsing-memory` + `/update`, `memory-review` +
`/update`, `claude-user-setup` + `/update` — the R3-A1–R3-A3 real capabilities,
see the "Admin settings" table above) and `POST /v1/admin/host/key/rotate`
(honest 400, R3-A8). Providers admin (83), MCP (18) and skills (7) are
unchanged from round 2 — no route of those families was added or removed in
round 3. The 2026-12-10 and round-2 counts stay as the measurements at those
HEADs.)

---

## 5. What the host proxy does with frames today

Architectural invariant: **the WebRTC layer terminates nothing**. After the
auth handshake it is a translator between DataChannels and a loopback HTTP/WS
"team API" (`http://127.0.0.1:<localApiPort>`). The Rust host should reproduce
the same seam (loopback API or in-process equivalent) so that API logic stays
single-sourced.

Per authenticated session the current peer:

1. **Opens a local session** (`TeamStore.openRemoteSession` with the verified
   ticket claims + expiry): receives a local bearer token + session id,
   schedules forced close at `sessionExpiresAt`. On teardown:
   `closeRemoteSession`, marks peer unauthenticated (files gate closes),
   drops caches/buffers, closes desktop sockets and the events socket.
2. **`rpc` request** → validates `operation == "http.request"` and payload
   shape; resolves `path` against `http://127.0.0.1:<port>`; rejects
   non-`/v1/` paths (400). Decodes the body through the negotiated-version
   adapter (or side-route codec for special paths), then fetches loopback:
   - `Authorization: Bearer <local-session-token>`
   - `Content-Type`: uploaded file mime, else payload `contentType`, else `application/json`
   - `OpenBot-Protocol-Version`, `OpenBot-App-Version`, `OpenBot-Capabilities`
     (+ absent-capabilities header for v10), `X-OpenBot-WebRTC-Session: <session-id>`,
     client-kind header.
   - Body: GET → none; `bodyTransferId` → staged upload file as body;
     `body:null` → none; else adapted JSON.
   Response handling per §4.1 (JSON passthrough with response adapter +
   capability extensions; file streaming; error mapping).
3. **`events`**: maintains one loopback WS to `ws://127.0.0.1:<port>/v1/events`
   (subprotocols `openbot-team-v1`, `openbot-token.<local-token>`). On open it
   sends an `agent-event-scope` client event (conversation-inclusive) filtered
   to the intersection of host and peer capabilities. Inbound loopback events
   are encoded (version adapter + `optionalTeamEvent` filtering: events the
   peer lacks capability for are dropped/reshaped), sequenced, buffered, and
   sent on the `events` channel per §3.4. Client `event-control` frames are
   forwarded to the loopback socket (sync messages verbatim as JSON; others
   through the v1 client-event encoder). Local events socket reconnects with
   backoff `min(10 s, 250 ms * 2^n)`; a close with reason
   `large-agent-lists` is not retried unless the peer has that capability.
   The events socket is (lazily) connected when the peer first advertises
   capabilities including large-agent-lists, or on first events-channel control.
4. **`files`**: `TeamWebRtcFileTransfer` — stages uploads to
   `<transferDirectory>/sha256(peerId)/`, verifies size/sha256, honours
   ack/complete/cancel flow, gates on peer-authenticated state, and streams
   downloads on request. Exceeding single-file/set limits → `file_too_large`.
5. **`desktop`**: each `open` control opens a loopback WS to the validated
   path with header `X-OpenBot-WebRTC-Session: <session-id>`; text/binary
   messages are relayed both ways wrapped as §3.6; close/error translated.
   Max 6 streams.
6. **Session binding**: the DTLS fingerprint pair from `connected` is stored;
   a later `peer-ready`/`connected` for the same session with different
   fingerprints forces local-session close (a resumed client must re-auth).
   `sessions-ended` from Signal and gateway `revokeSession` close the local
   session and disconnect the peer.

For the Rust host, items 2–5 map to: loopback (or in-process) HTTP client with
the same headers, one events WS per session, file staging area, desktop WS
proxy — all gated on the local session token minted at auth-complete time.
Whether that local API is the existing Bun server's or a Rust implementation
of the team API (ACP/DB) is invisible to the phone.

---

## 6. Known unknowns / implementation risks

1. **Wire adapters (biggest surface).** Protocol versions 4–8 rewrite request
   bodies, responses, and events between old client shapes and the current
   API. The adapters live in `team-protocol/v{4..9}-webrtc-adapter.ts` +
   `v{4..8}-adapter.ts` and are feature-by-feature. A Rust host that only
   speaks current shapes works for current phones but breaks older ones
   unless it returns 426 for protocol < 9/10. Decide explicitly.
2. **Chat message body schema.** `POST /v1/agents/<id>/messages` bodies are
   defined by the team-API schemas + adapters, not by the webrtc layer. If
   Rust replaces the loopback API, implement from
   `agent-threads-v1.ts` / `chat-history-v1.ts` (and message-client-id
   semantics for dedup) rather than guessing from this document.
3. **Events payload catalogue.** Event objects are capability-filtered and
   version-adapted in the peer (`optionalTeamEvent`, per-version event
   factories). A Rust-native API must reproduce the event type names/shapes
   the phone expects, or the phone UI silently drops them.
4. **Side routes.** A handful of paths bypass the version adapters through
   `side-routes.ts` codecs (with capability-dependent options). Enumerate
   before assuming pass-through.
5. **`openRemoteSession` semantics.** Local session minting/closing,
   auth-epoch checks, and `signRemoteAuthentication` (host Ed25519 key) are
   `TeamStore` behaviours not fully specified by the wire protocol; the Rust
   host needs an equivalent key store, or auth-ready signing cannot be
   reproduced (the phone verifies it).
6. **Ticket verification endpoint.** Client-ticket verification goes through
   the account (`verifyRemoteSessionTicket`); its exact HTTP contract is in
   `central-auth-manager`, outside the "register/ticket already work in Rust"
   scope. Whether the Rust host can verify client JWTs locally (public keys)
   or must call the account affects offline behaviour.
7. **TURN-only reachability.** The bridge deliberately sends answers before
   ICE gathering completes. With `webrtc-rs`, ensure the answer path does not
   block on gathering, and that host candidates gathered pre-answer are held
   and trickled after — mirroring §2.3.
8. **Ingress capabilities** (Slack/Telegram/webhook/GitHub/Discord/watch) share
   the Signal socket schema but are out of scope for a team-only host;
   accepting and ignoring those server→host types is safe, but if the product
   later wants ingress hosting, the hello grows route fields and the message
   set in §1.4 (ingress half) becomes mandatory.

---

## 7. Offline end-to-end harness (Rust host)

`rust/openbot-headlessd/tests/remote-e2e.sh` proves the remote path with no
internet, no real account and no phone: pairing → auth → RPC → streaming chat →
attachment → interrupt, against the Rust host alone. `scripts/verify-headless.sh`
runs it together with `cargo test`. Two examples make it possible:

### 7.1 `examples/fake_account_signal.rs` — fake account API + Signal gateway

A local stand-in for the account API and the Signal server (loopback only,
test-only keys). HTTP endpoints:

| Endpoint | Behaviour |
|---|---|
| `POST /v1/auth/access-token` | `{accessToken}` (simulated bearer) |
| `POST /v2/remote/hosts/register` | `{machineToken}` |
| `POST /v2/remote/hosts/{id}/ticket` | `{ticket, signalUrl, hostId}` — the host ticket |
| `GET /.well-known/jwks.json` | JWKS for the ES256 ticket-signing key (`kid: "sim-key-1"`, P-256; the host verifies client tickets against it) |
| `GET /sim/ticket` | client ticket + identity for `app_sim` (`ticket`, `signalUrl`, `hostId`, `sessionId`, `userId`, `membershipId`, `role`, `sessionExpiresAt`, `clientPublicKey`, `clientSeed`) |
| `GET /health/ready` | `{ok:true}` |

Tickets are ES256 JWTs (`aud:"openbot-remote"`, protocol 1 claims per §1.7,
`clientPublicKey` on client tickets). The Signal gateway is a raw WebSocket on
`/signal` in single-host/single-client mode: it accepts the host `hello` and
answers `ready` (`connectionId:null`, resume token, loopback STUN server), and
on the first client `offer` it sends `peer-ready` to the host and then relays
`offer`/`answer`/`ice-candidate`/`disconnect` between the two sockets keyed by
the offer's `connectionId`.

Run modes: `--host-id <id> --info <json path>` serves HTTP + Signal on
ephemeral loopback ports and writes `{httpPort, wsUrl, hostId}` to the info
file. `--write-session <userData> <token>` writes the `openbot-central-auth-v1.bin`
blob the host decrypts at startup (`obk1` + AES-256-GCM under the existing
`secret-storage.key`), so the orchestrator shell never handles crypto.

### 7.2 `examples/app_sim.rs` — app simulator, harness mode

`app_sim` acts as a real client: Signal hello, WebRTC offerer, Ed25519
auth handshake (§3.3), then `http.request` probes (compatibility → agents →
sidebar layout → a chat round-trip whose reply must contain a marker word),
exiting 0 only if every step passes.

In **harness mode** it skips the real account entirely — no desktop-app
identity, no internet:

| Env var | Meaning |
|---|---|
| `OPENBOT_SIM_TICKET` | client ticket JWT (from `GET /sim/ticket`) |
| `OPENBOT_SIM_SIGNAL_URL` | Signal WebSocket URL of the fake gateway |
| `OPENBOT_SIM_SESSION_ID` | session id the ticket was issued for (required in harness mode) |
| `OPENBOT_SIM_CLIENT_SEED` | optional base64url Ed25519 seed (32 bytes) for the client key; random when unset |

Harness mode is active when ticket **and** signal URL are both set. The host
id and host public key still come from the local identity file
(`openbot-team-server-v2.json` under `OPENBOT_USER_DATA`), which is what lets
the simulator verify the host's `auth-ready` signature. Without the harness
envs, `app_sim` runs against a real account (session token →
`POST /v2/remote/sessions/` → ticket → Signal), as before.

---

## Appendix: source map

| Topic | Source |
|---|---|
| Signal types, limits, capabilities | `packages/contracts/src/signal-protocol/messages.ts` |
| Server-message validation | `packages/contracts/src/signal-protocol/decode.ts` |
| Ticket claims | `packages/contracts/src/signal-protocol/ticket.ts` |
| Host bridge (Signal + WebRTC) | `packages/server-headless/src/headless-webrtc-bridge.ts` |
| Gateway lifecycle/moves | `src/main/team-webrtc-host-gateway.ts` |
| Peer: auth, RPC proxy, events, desktop | `src/main/team-webrtc-host-peer.ts` |
| Channel labels, v2 codecs, auth transcript | `packages/contracts/src/team-protocol/webrtc-framing.ts` |
| Payload chunking (64 KiB) | `packages/team-client/src/webrtc-framing.ts` |
| Desktop stream framing | `packages/contracts/src/team-protocol/remote-stream-v1.ts` |
| Client offer/hello behaviour | `packages/team-client/src/remote-peer.ts` |
| Team API paths | `packages/contracts/src/team-api-routes.ts` |
| Host publishing flow | `packages/server-headless/src/headless-remote-host.ts` |
| Rust host RPC dispatch (§4.5) | `rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs` |
| Offline fake account + Signal (§7.1) | `rust/openbot-headlessd/examples/fake_account_signal.rs` |
| App simulator / harness mode (§7.2) | `rust/openbot-headlessd/examples/app_sim.rs` |
| Offline remote e2e (§7) | `rust/openbot-headlessd/tests/remote-e2e.sh` |
