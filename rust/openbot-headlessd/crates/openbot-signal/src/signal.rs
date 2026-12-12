//! Signal + WebRTC transport for one host connection to the Signal server.
//!
//! Mirrors the Bun bridge (`packages/server-headless/src/headless-webrtc-bridge.ts`):
//! connect the Signal websocket, send the `hello` frame, answer the phone's offer,
//! trickle ICE both ways in the bridge's wire format and bind the four data
//! channels (rpc / events / files / desktop). One `run` call is one Signal
//! connection; issuing a fresh ticket and reconnecting is the caller's job.
//!
//! App-facing surface is deliberately text-only: `(channel, text)` pairs. Incoming
//! OBW2-framed text payloads (the bridge's >64 KiB path) are reassembled here so
//! the app layer sees plain strings, exactly like the TS bridge's `data` event
//! for text; outgoing payloads over the per-message limit are sliced into OBW2
//! binary frames the same way. Assembled *binary* payloads cannot be
//! represented as `String` and are dropped (logged by size only); the `files`
//! channel binary chunk path needs an interface change.
//!
//! The `rpc` channel carries the Ed25519 auth handshake (§3.3 of
//! `docs/rust-remote-protocol.md`) before any frame is released to the app:
//! ticket claims are cross-checked against the Signal `peer-ready`, the client's
//! proof of possession is verified, and only after `auth-complete` are frames
//! on any channel (rpc/events/files/desktop) delivered in either direction.
//! Data channels bound by a peer that has not authenticated yet are held in
//! quarantine: they are not registered for outbound delivery (so an
//! unauthenticated peer can never displace an authenticated peer's channels
//! or receive app traffic) and inbound frames on them are dropped. They are
//! promoted into the outbound registry when the peer authenticates.
//!
//! Logging: only `[signal]`-prefixed lines with message types, states and sizes.
//! Never payloads, the ticket, SDP bodies or ICE candidate strings.

use std::collections::{HashMap, VecDeque};
use std::io::Read as _;
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Weak};
use std::time::{Duration, Instant};

use anyhow::{anyhow, Result};
use base64::{engine::general_purpose::URL_SAFE_NO_PAD, Engine as _};
use bytes::Bytes;
use ed25519_dalek::pkcs8::{DecodePrivateKey, DecodePublicKey};
use ed25519_dalek::{Signature, Signer, SigningKey, VerifyingKey};
use futures_util::{SinkExt, StreamExt};
use serde_json::{json, Value};
use tokio::sync::{mpsc, Mutex};
use tokio_tungstenite::tungstenite::Message;

use webrtc::api::{APIBuilder, API};
use webrtc::data_channel::data_channel_message::DataChannelMessage;
use webrtc::data_channel::data_channel_state::RTCDataChannelState;
use webrtc::data_channel::RTCDataChannel;
use webrtc::ice_transport::ice_candidate::{RTCIceCandidate, RTCIceCandidateInit};
use webrtc::ice_transport::ice_credential_type::RTCIceCredentialType;
use webrtc::ice_transport::ice_server::RTCIceServer;
use webrtc::peer_connection::configuration::RTCConfiguration;
use webrtc::peer_connection::peer_connection_state::RTCPeerConnectionState;
use webrtc::peer_connection::sdp::session_description::RTCSessionDescription;
use webrtc::peer_connection::RTCPeerConnection;

/// Host identity and Ed25519 signing key (PKCS#8 PEM) for the rpc-channel
/// auth handshake. Supplied by the caller (extracted from the team store);
/// this module never reads the key store itself.
#[derive(Clone)]
pub struct AuthContext {
    pub host_id: String,
    pub host_secret_pem: String,
    pub api_url: String,
}

/// One logical payload on a data channel: JSON text, or a reassembled binary
/// frame (file chunks, desktop streams).
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Payload {
    Text(String),
    Binary(Vec<u8>),
}

impl Payload {
    pub fn text(&self) -> Option<&str> {
        match self {
            Payload::Text(text) => Some(text),
            Payload::Binary(_) => None,
        }
    }
}

/// Peer lifecycle events surfaced to the caller (see [`run_with_events`]).
/// Keyed by the Signal session id, which is stable across a resumed
/// `peer-ready` re-attach, so callers can keep a set of authenticated
/// sessions and derive "connected" from authentication itself instead of
/// from the first app message.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SignalEvent {
    /// The Signal server acknowledged this socket with a `ready` frame. This
    /// is the transport being ready, independent of any peer authenticating;
    /// emitted once per connection attempt.
    Ready,
    /// A peer completed the auth handshake (`auth-complete` verified).
    Authenticated { session_id: String },
    /// A previously authenticated peer is gone: its connection closed, the
    /// session ended, auth failed after authentication, or a renegotiation
    /// with a new DTLS fingerprint forced re-auth. Emitted at most once per
    /// `Authenticated`; unauthenticated peers never produce it.
    PeerClosed { session_id: String },
}

/// App-facing transport endpoints handed to [`run`].
pub struct Transport {
    /// Payloads received from the phone: `(channel, payload)`.
    pub to_app: tokio::sync::mpsc::Sender<(String, Payload)>,
    /// Payloads the app wants sent to the phone: `(channel, payload)`.
    pub from_app: tokio::sync::mpsc::Receiver<(String, Payload)>,
}

const CHANNEL_KINDS: [&str; 4] = ["rpc", "events", "files", "desktop"];
const DESKTOP_CHANNEL_LABEL: &str = "openbot.remote-desktop.signal.v1";
const BROWSER_EGRESS_CHANNEL_LABEL: &str = "openbot.browser-egress.v1";

const MAX_PENDING_MESSAGES: usize = 32;
const MAX_PENDING_BYTES: usize = 4 * 1024 * 1024;
const MAX_DC_MESSAGE_BYTES: usize = 64 * 1024;
const OBW2_CHUNK_BYTES: usize = MAX_DC_MESSAGE_BYTES - 17;

static MESSAGE_ID_COUNTER: AtomicU32 = AtomicU32::new(1);

// OBW2 payload framing (packages/team-client/src/webrtc-framing.ts).
const FRAME_MAGIC: u32 = 0x4F42_5732;
const FRAME_HEADER_BYTES: usize = 17;
const FRAME_TYPE_TEXT: u8 = 1;
const FRAME_TYPE_BINARY: u8 = 2;
const MAX_ASSEMBLIES: usize = 16;
const MAX_BUFFERED_BYTES: usize = 8 * 1024 * 1024;
const MAX_PAYLOAD_BYTES: usize = 2 * 1024 * 1024;
const ASSEMBLY_EXPIRY: Duration = Duration::from_secs(30);

fn channel_kind(label: &str) -> Option<&'static str> {
    match label {
        "openbot-team-v2-rpc" => Some("rpc"),
        "openbot-team-v2-events" => Some("events"),
        "openbot-team-v2-files" => Some("files"),
        DESKTOP_CHANNEL_LABEL => Some("desktop"),
        _ => None,
    }
}

/// Bounded-channel capacities (CR-032). Overflow policy is explicit per
/// channel: `signal_tx`/`internal_tx`/events drop the newest frame and log
/// (producers are sync callbacks that must never block the WebRTC stack);
/// the websocket reader instead awaits, applying backpressure to the socket.
const SIGNAL_TX_CAPACITY: usize = 256;
const READER_TX_CAPACITY: usize = 64;
const INTERNAL_TX_CAPACITY: usize = 128;
/// Per-connection inbound data-channel frames waiting for the single
/// consumer that processes them in callback order (auth before the next
/// frame). Overflow drops the newest frame and logs its kind: a peer
/// flooding faster than the app drains must not grow memory without
/// bound, and sync WebRTC callbacks must never block.
const INBOUND_TX_CAPACITY: usize = 128;
/// ICE candidates held before the answer / remote description. A real
/// peer trickles a handful; anything past this is a flood, dropped.
const MAX_PENDING_ICE: usize = 64;
/// Live peer connections one Signal socket will hold. `peer-ready` spam
/// must not allocate peer connections without bound; existing (possibly
/// authenticated) connections are never evicted to make room.
const MAX_CONNECTIONS: usize = 32;
/// ICE server entries / urls per entry accepted from the Signal server.
const MAX_ICE_SERVERS: usize = 16;
const MAX_ICE_URLS_PER_SERVER: usize = 8;
/// Timeouts for the websocket connect, the hello, and every send, so a
/// half-open socket or a stalled peer cannot wedge the loop forever.
const CONNECT_TIMEOUT: Duration = Duration::from_secs(15);
const HELLO_SEND_TIMEOUT: Duration = Duration::from_secs(10);
const WS_SEND_TIMEOUT: Duration = Duration::from_secs(10);
const DC_SEND_TIMEOUT: Duration = Duration::from_secs(10);
/// How long delivering one inbound frame to the app may block the
/// per-connection consumer before the frame is dropped and logged.
const APP_DELIVER_TIMEOUT: Duration = Duration::from_secs(30);

/// Push onto a bounded buffer; `false` (and nothing pushed) at capacity.
fn push_bounded<T>(buf: &mut Vec<T>, cap: usize, item: T) -> bool {
    if buf.len() >= cap {
        return false;
    }
    buf.push(item);
    true
}

#[derive(Clone)]
struct Shared {
    signal_tx: mpsc::Sender<String>,
    to_app: mpsc::Sender<(String, Payload)>,
    internal_tx: mpsc::Sender<InternalEvent>,
    /// Caller-facing lifecycle events (`run_with_events`); `None` for `run`.
    events_tx: Option<mpsc::Sender<SignalEvent>>,
    auth_host_id: String,
    auth_secret_pem: String,
    auth_api_url: String,
    /// Outbound data channels by kind. Only channels of *authenticated*
    /// peers are ever registered here (last authenticated peer wins; the
    /// app surface has no connection id, so outbound traffic goes to the
    /// most recent authenticated peer). Pre-auth binds are quarantined in
    /// the connection's own map and promoted on authentication.
    channels: Arc<Mutex<HashMap<String, Arc<RTCDataChannel>>>>,
    /// Set whenever a peer's `events` channel enters the outbound
    /// registry. Each app peer keeps its own `lastEventSequence`; a peer
    /// that starts receiving mid-stream without an `event-reset` fails
    /// the connection with "The host event stream has a gap." The loop
    /// consumes the flag right before the next events frame (or flush)
    /// and arms `event_reset_pending` for it.
    events_reset_requested: Arc<AtomicBool>,
}

impl Shared {
    fn request_events_reset(&self) {
        self.events_reset_requested.store(true, Ordering::SeqCst);
    }

    fn take_events_reset(&self) -> bool {
        self.events_reset_requested.swap(false, Ordering::SeqCst)
    }
}

enum InternalEvent {
    /// A channel entered the outbound registry (authenticated peer only).
    ChannelBound(String),
    ChannelOpen(String),
    /// A channel that was still its connection's current channel of that
    /// kind closed. The flag says it was also the outbound registry's
    /// current channel (only then may the loop reset event resync: a
    /// stale channel closing must not disturb the live peer).
    ChannelClosed(String, bool),
    /// A connection is gone, identified by connection id *and* the
    /// connection's unique uid: a stale callback from a replaced
    /// connection reusing the same id must never tear down its successor.
    ConnectionGone(String, u64),
    /// The websocket writer task ended (send error/timeout); the socket
    /// is unusable even if the reader has not noticed yet.
    WriterGone,
    /// Session id of the peer that just authenticated.
    Authenticated(String),
    /// Session id of an authenticated peer that is gone / must re-auth.
    PeerClosed(String),
}

/// Queue an internal event without ever blocking a WebRTC callback. A full
/// queue drops the event and logs its kind (never a payload).
fn send_internal(shared: &Shared, event: InternalEvent) {
    if shared.internal_tx.try_send(event).is_err() {
        eprintln!("[signal] internal event dropped (queue full or closed)");
    }
}

/// Queue a caller-facing lifecycle event; same drop-newest policy as
/// [`send_internal`]. Callers should size the channel generously (events
/// are per-peer, not per-frame).
fn send_event(shared: &Shared, event: SignalEvent) {
    if let Some(tx) = &shared.events_tx {
        if tx.try_send(event).is_err() {
            eprintln!("[signal] lifecycle event dropped (queue full or closed)");
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum AuthPhase {
    AwaitingInit,
    AwaitingComplete,
    Authenticated,
    Failed,
}

struct AuthInner {
    phase: AuthPhase,
    client_nonce: Option<String>,
    host_nonce: Option<String>,
}

impl AuthInner {
    fn new() -> Self {
        Self {
            phase: AuthPhase::AwaitingInit,
            client_nonce: None,
            host_nonce: None,
        }
    }
}

struct ConnState {
    /// Unique per peer connection in this process (never reused), so
    /// stale callbacks can be told apart from a successor connection
    /// that reuses the same Signal connection id.
    uid: u64,
    pc: RTCPeerConnection,
    /// Current Signal connection id. Behind a lock because a resumed
    /// `peer-ready` re-keys this live connection under the new id.
    id: Mutex<String>,
    session_id: Option<String>,
    peer_user_id: Option<String>,
    peer_membership_id: Option<String>,
    peer_role: Option<String>,
    peer_session_expires_at_ms: Option<u64>,
    local_fp: Mutex<Option<String>>,
    remote_fp: Mutex<Option<String>>,
    auth: Mutex<AuthInner>,
    /// True while this peer counts as authenticated for lifecycle events:
    /// set on `auth-complete`, cleared when `PeerClosed` is emitted, so the
    /// event fires at most once per authentication.
    counted_authenticated: AtomicBool,
    answer_sent: AtomicBool,
    remote_set: AtomicBool,
    /// Local candidates gathered before the answer went out (the peer cannot
    /// take candidates before it applied the answer; the TS bridge holds them
    /// the same way).
    pending_local: Mutex<Vec<RTCIceCandidateInit>>,
    /// Remote candidates heard before `set_remote_description`.
    pending_remote: Mutex<Vec<RTCIceCandidateInit>>,
    channels: Mutex<HashMap<String, Arc<RTCDataChannel>>>,
    /// Ordered inbound queue: data-channel callbacks only enqueue here;
    /// one consumer task per connection processes frames in order, so
    /// the auth handshake always completes before the frame after it.
    inbound_tx: mpsc::Sender<InboundMsg>,
    /// Set when teardown starts; the inbound consumer polls it and exits
    /// (dropping its `Shared` clones) instead of leaking per reconnect.
    closed: Arc<AtomicBool>,
}

/// One inbound data-channel message queued for ordered processing.
struct InboundMsg {
    kind: String,
    msg: DataChannelMessage,
    decoder: Arc<Mutex<FrameDecoder>>,
    dc: Arc<RTCDataChannel>,
}

/// Whether a `ConnectionGone(id, event_uid)` may tear down the
/// connection currently registered under `id` (uid `current_uid`).
fn connection_gone_matches(current_uid: u64, event_uid: u64) -> bool {
    current_uid == event_uid
}

struct LoopState {
    ice_servers: Vec<RTCIceServer>,
    /// Authenticated peer count per session id. Counted, not a set: two
    /// connections can carry the same session (resume overlap), and one
    /// of them closing must not deauthenticate the other. Outbound
    /// traffic is gated on this being non-empty *and* on the outbound
    /// registry, which only ever holds authenticated channels.
    authenticated_sessions: HashMap<String, usize>,
    event_reset_pending: bool,
}

impl LoopState {
    fn authenticated(&self) -> bool {
        !self.authenticated_sessions.is_empty()
    }

    fn note_authenticated(&mut self, session_id: String) {
        *self.authenticated_sessions.entry(session_id).or_insert(0) += 1;
    }

    /// Returns true when no authenticated peer remains at all.
    fn note_peer_closed(&mut self, session_id: &str) -> bool {
        if let Some(count) = self.authenticated_sessions.get_mut(session_id) {
            *count = count.saturating_sub(1);
            if *count == 0 {
                self.authenticated_sessions.remove(session_id);
            }
        }
        !self.authenticated()
    }
}

/// Whether app traffic on `kind` must be held because no peer has
/// authenticated yet. Applies to every channel kind: files/desktop carry
/// the same user data as rpc/events and get the same gate.
fn outbound_gated(authenticated: bool, kind: &str) -> bool {
    !authenticated && CHANNEL_KINDS.contains(&kind)
}

/// Whether a freshly bound channel may enter the outbound registry now.
/// Anything short of a completed handshake stays quarantined.
fn bind_promotes(phase: AuthPhase) -> bool {
    phase == AuthPhase::Authenticated
}

// ---------------------------------------------------------------------------
// OBW2 incoming frame reassembly (text payloads only are deliverable here)
// ---------------------------------------------------------------------------

enum Decoded {
    Text(String),
    Binary(Vec<u8>),
}

struct Assembly {
    typ: u8,
    buf: Vec<u8>,
    received: usize,
    deadline: Instant,
}

#[derive(Default)]
struct FrameDecoder {
    assemblies: HashMap<u32, Assembly>,
    buffered: usize,
}

fn be32(data: &[u8], at: usize) -> u32 {
    u32::from_be_bytes([data[at], data[at + 1], data[at + 2], data[at + 3]])
}

impl FrameDecoder {
    fn remove(&mut self, message_id: u32) {
        if let Some(assembly) = self.assemblies.remove(&message_id) {
            self.buffered = self.buffered.saturating_sub(assembly.buf.len());
        }
    }

    fn prune(&mut self, now: Instant) {
        let expired: Vec<u32> = self
            .assemblies
            .iter()
            .filter(|(_, a)| a.deadline <= now)
            .map(|(id, _)| *id)
            .collect();
        for id in expired {
            self.remove(id);
        }
    }

    fn push(&mut self, data: &[u8]) -> std::result::Result<Option<Decoded>, ()> {
        self.prune(Instant::now());
        if data.len() < FRAME_HEADER_BYTES || be32(data, 0) != FRAME_MAGIC {
            return Err(());
        }
        let message_id = be32(data, 4);
        let total = be32(data, 8) as usize;
        let offset = be32(data, 12) as usize;
        let typ = data[16];
        let chunk = &data[FRAME_HEADER_BYTES..];
        if !matches!(typ, FRAME_TYPE_TEXT | FRAME_TYPE_BINARY)
            || total > MAX_PAYLOAD_BYTES
            || offset > total
            || offset + chunk.len() > total
            || (total > 0 && chunk.is_empty())
        {
            self.remove(message_id);
            return Err(());
        }
        if offset == 0 {
            self.remove(message_id);
            if self.assemblies.len() >= MAX_ASSEMBLIES || self.buffered + total > MAX_BUFFERED_BYTES
            {
                return Err(());
            }
            self.assemblies.insert(
                message_id,
                Assembly {
                    typ,
                    buf: vec![0u8; total],
                    received: 0,
                    deadline: Instant::now() + ASSEMBLY_EXPIRY,
                },
            );
            self.buffered += total;
        }
        let valid = match self.assemblies.get(&message_id) {
            Some(a) => a.typ == typ && a.buf.len() == total && offset == a.received,
            None => false,
        };
        if !valid {
            self.remove(message_id);
            return Err(());
        }
        let assembly = self.assemblies.get_mut(&message_id).ok_or(())?;
        assembly.buf[offset..offset + chunk.len()].copy_from_slice(chunk);
        assembly.received += chunk.len();
        assembly.deadline = Instant::now() + ASSEMBLY_EXPIRY;
        if assembly.received != total {
            return Ok(None);
        }
        let assembly = self.assemblies.remove(&message_id).ok_or(())?;
        self.buffered = self.buffered.saturating_sub(assembly.buf.len());
        if assembly.typ == FRAME_TYPE_TEXT {
            String::from_utf8(assembly.buf)
                .map(|s| Some(Decoded::Text(s)))
                .map_err(|_| ())
        } else {
            Ok(Some(Decoded::Binary(assembly.buf)))
        }
    }
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

fn get_str<'a>(value: &'a Value, key: &str) -> Option<&'a str> {
    value.get(key).and_then(Value::as_str)
}

fn fallback_ice_servers() -> Vec<RTCIceServer> {
    vec![RTCIceServer {
        urls: vec!["stun:stun.l.google.com:19302".to_string()],
        ..Default::default()
    }]
}

fn sanitize_ice_servers(servers: &[RTCIceServer]) -> Vec<RTCIceServer> {
    // webrtc-rs rejects peer-connection creation when a TURN entry lacks
    // credentials (or uses the turns: scheme). Drop those entries instead of
    // failing outright; the STUN-only fallback still connects on the LAN.
    let mut out = Vec::new();
    for server in servers.iter().take(MAX_ICE_SERVERS) {
        let urls: Vec<String> = server
            .urls
            .iter()
            .filter(|u| u.starts_with("stun:") || u.starts_with("turn:"))
            .take(MAX_ICE_URLS_PER_SERVER)
            .cloned()
            .collect();
        if urls.is_empty() {
            continue;
        }
        let has_turn = urls.iter().any(|u| u.starts_with("turn:"));
        if has_turn && (server.username.is_empty() || server.credential.is_empty()) {
            continue;
        }
        out.push(RTCIceServer {
            urls,
            username: server.username.clone(),
            credential: server.credential.clone(),
            credential_type: RTCIceCredentialType::Password,
        });
    }
    out
}

fn parse_ice_servers(value: &Value) -> Vec<RTCIceServer> {
    let Some(servers) = value.get("iceServers").and_then(Value::as_array) else {
        return Vec::new();
    };
    let mut out = Vec::new();
    for server in servers.iter().take(MAX_ICE_SERVERS) {
        let urls: Vec<String> = match server.get("urls") {
            Some(Value::String(s)) => vec![s.clone()],
            Some(Value::Array(items)) => items
                .iter()
                .filter_map(Value::as_str)
                .take(MAX_ICE_URLS_PER_SERVER)
                .map(|s| s.to_string())
                .collect(),
            _ => Vec::new(),
        };
        if urls.is_empty() {
            continue;
        }
        out.push(RTCIceServer {
            urls,
            username: get_str(server, "username").unwrap_or("").to_string(),
            credential: get_str(server, "credential").unwrap_or("").to_string(),
            credential_type: RTCIceCredentialType::Password,
        });
    }
    out
}

fn send_signal(shared: &Shared, value: Value) {
    // Drop-newest on overflow: producers include sync ICE callbacks that
    // must not block, and a stalled Signal socket is torn down by the
    // reader/ready-deadline path anyway.
    if shared.signal_tx.try_send(value.to_string()).is_err() {
        eprintln!("[signal] signal frame dropped (queue full or closed)");
    }
}

/// DTLS fingerprint from an SDP: the `a=fingerprint:sha-256` value, upper-cased,
/// without the algorithm prefix (the TS bridge's `sdpFingerprint`).
fn sdp_fingerprint(sdp: &str) -> Option<String> {
    const PREFIX: &str = "a=fingerprint:sha-256";
    for line in sdp.lines() {
        let line = line.trim_end_matches('\r');
        if let Some(head) = line.get(..PREFIX.len()) {
            if head.eq_ignore_ascii_case(PREFIX) {
                if let Some(rest) = line.get(PREFIX.len()..) {
                    let rest = rest.trim();
                    if !rest.is_empty() {
                        return Some(rest.to_ascii_uppercase());
                    }
                }
            }
        }
    }
    None
}

fn b64url_decode(s: &str) -> Option<Vec<u8>> {
    URL_SAFE_NO_PAD.decode(s.trim_end_matches('=')).ok()
}

fn is_b64url_text(s: &str, min: usize, max: usize) -> bool {
    s.len() >= min
        && s.len() <= max
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

fn random_b64url_32() -> Option<String> {
    let mut buf = [0u8; 32];
    let mut file = std::fs::File::open("/dev/urandom").ok()?;
    file.read_exact(&mut buf).ok()?;
    Some(URL_SAFE_NO_PAD.encode(buf))
}

/// How long a fetched JWKS key stays usable, and the minimum gap between
/// JWKS fetches for one API origin. The gap bounds fetch amplification from
/// tickets carrying bogus `kid`s: an unknown kid right after a fetch fails
/// closed instead of refetching, and a legitimately rotated key is picked
/// up on the next attempt after the gap.
const JWKS_CACHE_TTL: Duration = Duration::from_secs(600);
const JWKS_MIN_FETCH_GAP: Duration = Duration::from_secs(30);

/// Process-wide JWKS cache, keyed by `(api_url, kid)`. Process-wide (not
/// per-`run`) so Signal reconnect cycles do not refetch either.
#[derive(Default)]
struct JwksCache {
    keys: HashMap<(String, String), (String, String, Instant)>,
    last_fetch: HashMap<String, Instant>,
}

impl JwksCache {
    fn lookup(&self, api: &str, kid: &str, now: Instant) -> Option<(String, String)> {
        let (x, y, fetched_at) = self.keys.get(&(api.to_string(), kid.to_string()))?;
        if now.duration_since(*fetched_at) < JWKS_CACHE_TTL {
            Some((x.clone(), y.clone()))
        } else {
            None
        }
    }

    fn may_fetch(&self, api: &str, now: Instant) -> bool {
        match self.last_fetch.get(api) {
            Some(at) => now.duration_since(*at) >= JWKS_MIN_FETCH_GAP,
            None => true,
        }
    }

    fn store(&mut self, api: &str, jwks: &Value, now: Instant) {
        self.last_fetch.insert(api.to_string(), now);
        // Prune expired entries so bogus kids cannot grow the cache.
        self.keys
            .retain(|_, (_, _, at)| now.duration_since(*at) < JWKS_CACHE_TTL);
        if let Some(keys) = jwks.get("keys").and_then(Value::as_array) {
            for key in keys {
                if let (Some(kid), Some(x), Some(y)) = (
                    key.get("kid").and_then(Value::as_str),
                    key.get("x").and_then(Value::as_str),
                    key.get("y").and_then(Value::as_str),
                ) {
                    self.keys.insert(
                        (api.to_string(), kid.to_string()),
                        (x.to_string(), y.to_string(), now),
                    );
                }
            }
        }
    }
}

fn jwks_cache() -> &'static std::sync::Mutex<JwksCache> {
    static CACHE: std::sync::OnceLock<std::sync::Mutex<JwksCache>> = std::sync::OnceLock::new();
    CACHE.get_or_init(|| std::sync::Mutex::new(JwksCache::default()))
}

/// The auth API origin must be https, except for loopback (local fake
/// account/signal in tests). A plain-http origin would let a network
/// attacker serve its own JWKS and forge tickets.
fn auth_api_url_allowed(api: &str) -> bool {
    let Ok(url) = reqwest::Url::parse(api) else {
        return false;
    };
    match url.scheme() {
        "https" => url.host_str().is_some(),
        "http" => match url.host_str() {
            Some("localhost") => true,
            // host_str keeps IPv6 brackets; strip them before parsing.
            Some(host) => host
                .trim_start_matches('[')
                .trim_end_matches(']')
                .parse::<std::net::IpAddr>()
                .map(|ip| ip.is_loopback())
                .unwrap_or(false),
            None => false,
        },
        _ => false,
    }
}

/// Expected ticket issuer, when configured via `OPENBOT_AUTH_ISSUER`.
/// Unset means "not configured": the audience and the cross-checked claims
/// still bind the ticket, but no `iss` requirement is invented for a value
/// this host cannot know.
fn expected_issuer() -> Option<String> {
    std::env::var("OPENBOT_AUTH_ISSUER")
        .ok()
        .map(|v| v.trim().to_string())
        .filter(|v| !v.is_empty())
}

fn ticket_validation(issuer: Option<&str>) -> jsonwebtoken::Validation {
    let mut validation = jsonwebtoken::Validation::new(jsonwebtoken::Algorithm::ES256);
    validation.set_audience(&["openbot-remote"]);
    if let Some(issuer) = issuer {
        validation.set_issuer(&[issuer]);
    }
    validation
}

async fn jwks_key(api: &str, kid: &str) -> Option<(String, String)> {
    let now = Instant::now();
    {
        let mut cache = jwks_cache().lock().ok()?;
        if let Some(key) = cache.lookup(api, kid, now) {
            return Some(key);
        }
        if !cache.may_fetch(api, now) {
            eprintln!("[signal] jwks fetch suppressed (recent fetch, unknown kid)");
            return None;
        }
        // Reserve the fetch slot before awaiting, so concurrent bogus-kid
        // tickets cannot stampede the JWKS endpoint; a failed fetch also
        // counts, failing closed until the gap passes.
        cache.last_fetch.insert(api.to_string(), now);
    }
    let client = reqwest::Client::builder()
        .timeout(Duration::from_secs(10))
        .build()
        .ok()?;
    let jwks: Value = client
        .get(format!("{api}/.well-known/jwks.json"))
        .send()
        .await
        .ok()?
        .error_for_status()
        .ok()?
        .json()
        .await
        .ok()?;
    let mut cache = jwks_cache().lock().ok()?;
    cache.store(api, &jwks, Instant::now());
    cache.lookup(api, kid, Instant::now())
}

/// Verify a client ticket JWT against the auth API's JWKS (ES256, audience
/// `openbot-remote`, plus the configured issuer when set) and return its
/// claims. Possession of the client key is proven separately by the
/// auth-init signature.
async fn verify_ticket_jwt(shared: &Shared, ticket: &str) -> Option<Value> {
    let mut parts = ticket.split('.');
    let header_b64 = parts.next()?;
    let _payload_b64 = parts.next()?;
    let _signature_b64 = parts.next()?;
    if parts.next().is_some() {
        return None;
    }
    let header_bytes = b64url_decode(header_b64)?;
    let header: Value = serde_json::from_slice(&header_bytes).ok()?;
    if header.get("alg").and_then(Value::as_str) != Some("ES256") {
        return None;
    }
    let kid = header.get("kid").and_then(Value::as_str)?.to_string();
    let api = shared.auth_api_url.trim_end_matches('/');
    if !auth_api_url_allowed(api) {
        eprintln!("[signal] auth api url refused (https required, loopback excepted)");
        return None;
    }
    let (x, y) = jwks_key(api, &kid).await?;
    let decoding_key = jsonwebtoken::DecodingKey::from_ec_components(&x, &y).ok()?;
    let validation = ticket_validation(expected_issuer().as_deref());
    let data = jsonwebtoken::decode::<Value>(ticket, &decoding_key, &validation).ok()?;
    Some(data.claims)
}

/// The exact auth transcript: `teamProtocolV2AuthenticationTranscript` in
/// `packages/contracts/src/team-protocol/webrtc-framing.ts`, serialized the
/// same way `JSON.stringify` does (compact array, same string escaping for
/// the ASCII alphabets involved). `host_nonce` is `""` for the client's
/// auth-init signature and the generated nonce for the host's auth-ready.
// Transcript fields stay flat to match the wire array 1:1.
#[allow(clippy::too_many_arguments)]
fn auth_transcript(
    host_id: &str,
    session_id: &str,
    ticket: &str,
    client_public_key: &str,
    client_nonce: &str,
    host_nonce: &str,
    client_fp: &str,
    host_fp: &str,
) -> Option<String> {
    serde_json::to_string(&json!([
        "openbot-team-v2-auth",
        host_id,
        session_id,
        ticket,
        client_public_key,
        client_nonce,
        host_nonce,
        client_fp,
        host_fp
    ]))
    .ok()
}

fn client_verifying_key(client_public_key: &str) -> Option<VerifyingKey> {
    // The reference client sends an SPKI PEM string (node:crypto
    // generateKeyPairSync with spki/pem encodings); accept a raw 32-byte
    // base64url key as a fallback for other clients.
    if let Ok(key) = VerifyingKey::from_public_key_pem(client_public_key) {
        return Some(key);
    }
    let decoded = b64url_decode(client_public_key)?;
    if decoded.len() != 32 {
        return None;
    }
    let arr: [u8; 32] = decoded.as_slice().try_into().ok()?;
    VerifyingKey::from_bytes(&arr).ok()
}

fn next_message_id() -> u32 {
    let counter = MESSAGE_ID_COUNTER.fetch_add(1, Ordering::SeqCst);
    let nanos = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.subsec_nanos())
        .unwrap_or(0);
    counter ^ nanos ^ std::process::id()
}

enum SendFail {
    Io,
    TooLarge,
}

/// Send one logical text payload: a single text message at or under the
/// 64 KiB per-message limit, otherwise OBW2 binary frames sliced at
/// 64 KiB − 17 bytes with one random messageId, exactly like the TS bridge's
/// `encodeTeamWebRtcPayload(text, 64 * 1024)` path.
async fn send_app_text(dc: &Arc<RTCDataChannel>, text: &str) -> Result<(), SendFail> {
    let total = text.len();
    if total > MAX_PAYLOAD_BYTES {
        return Err(SendFail::TooLarge);
    }
    if total <= MAX_DC_MESSAGE_BYTES {
        return match tokio::time::timeout(DC_SEND_TIMEOUT, dc.send_text(text.to_string())).await {
            Ok(Ok(_)) => Ok(()),
            _ => Err(SendFail::Io),
        };
    }
    let message_id = next_message_id();
    let bytes = text.as_bytes();
    let mut offset = 0usize;
    while offset < total {
        let end = std::cmp::min(offset + OBW2_CHUNK_BYTES, total);
        let chunk = &bytes[offset..end];
        let mut frame = Vec::with_capacity(FRAME_HEADER_BYTES + chunk.len());
        frame.extend_from_slice(&FRAME_MAGIC.to_be_bytes());
        frame.extend_from_slice(&message_id.to_be_bytes());
        frame.extend_from_slice(&(total as u32).to_be_bytes());
        frame.extend_from_slice(&(offset as u32).to_be_bytes());
        frame.push(FRAME_TYPE_TEXT);
        frame.extend_from_slice(chunk);
        match tokio::time::timeout(DC_SEND_TIMEOUT, dc.send(&Bytes::from(frame))).await {
            Ok(Ok(_)) => {}
            _ => return Err(SendFail::Io),
        }
        offset = end;
    }
    Ok(())
}

/// Send one logical binary payload: OBW2 binary frames sliced at 64 KiB − 17
/// bytes, exactly like the TS bridge's `encodeTeamWebRtcPayload(bytes, 64 * 1024)`.
async fn send_app_binary(dc: &Arc<RTCDataChannel>, bytes: &[u8]) -> Result<(), SendFail> {
    let total = bytes.len();
    if total > MAX_PAYLOAD_BYTES {
        return Err(SendFail::TooLarge);
    }
    let message_id = next_message_id();
    let mut offset = 0usize;
    loop {
        let end = std::cmp::min(offset + OBW2_CHUNK_BYTES, total);
        let chunk = &bytes[offset..end];
        let mut frame = Vec::with_capacity(FRAME_HEADER_BYTES + chunk.len());
        frame.extend_from_slice(&FRAME_MAGIC.to_be_bytes());
        frame.extend_from_slice(&message_id.to_be_bytes());
        frame.extend_from_slice(&(total as u32).to_be_bytes());
        frame.extend_from_slice(&(offset as u32).to_be_bytes());
        frame.push(FRAME_TYPE_BINARY);
        frame.extend_from_slice(chunk);
        match tokio::time::timeout(DC_SEND_TIMEOUT, dc.send(&Bytes::from(frame))).await {
            Ok(Ok(_)) => {}
            _ => return Err(SendFail::Io),
        }
        offset = end;
        if offset >= total {
            break;
        }
    }
    Ok(())
}

/// ICE trickle towards the Signal server, in the bridge's wire format.
fn send_ice_candidate_signal(shared: &Shared, connection_id: &str, init: &RTCIceCandidateInit) {
    // webrtc 0.11 reports sdpMid as "" — send null with the m-line index
    // instead; the bridge format allows both to be null and datachannel-only
    // sessions have a single (index 0) m-line.
    let mid = init.sdp_mid.clone().filter(|s| !s.is_empty());
    send_signal(
        shared,
        json!({
            "type": "ice-candidate",
            "version": 1,
            "connectionId": connection_id,
            "channel": "team",
            "candidate": init.candidate,
            "sdpMid": mid,
            "sdpMLineIndex": init.sdp_mline_index,
        }),
    );
}

async fn flush_pending_remote(state: &Arc<ConnState>) {
    let pending: Vec<RTCIceCandidateInit> = {
        let mut guard = state.pending_remote.lock().await;
        std::mem::take(&mut *guard)
    };
    let mut failed = 0usize;
    for init in pending {
        if state.pc.add_ice_candidate(init).await.is_err() {
            failed += 1;
        }
    }
    if failed > 0 {
        eprintln!("[signal] remote ice candidates rejected count={failed}");
    }
}

async fn close_connection(state: &Arc<ConnState>, shared: &Shared) {
    // Stop the inbound consumer first: queued frames of a dying peer are
    // dropped, never processed after teardown (or delivered as the next
    // peer's), and the consumer drops its Shared clones promptly.
    state.closed.store(true, Ordering::SeqCst);
    let channels: Vec<(String, Arc<RTCDataChannel>)> = {
        let mut guard = state.channels.lock().await;
        guard.drain().collect()
    };
    for (kind, dc) in channels {
        {
            let mut global = shared.channels.lock().await;
            let is_current = global
                .get(&kind)
                .map(|cur| Arc::ptr_eq(cur, &dc))
                .unwrap_or(false);
            if is_current {
                global.remove(&kind);
            }
        }
        let _ = tokio::time::timeout(Duration::from_secs(2), dc.close()).await;
    }
    let _ = tokio::time::timeout(Duration::from_secs(2), state.pc.close()).await;
}

async fn close_and_forget(
    state: &Arc<ConnState>,
    shared: &Shared,
    connections: &Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
) {
    // LoopState drops the session when it processes PeerClosed; the
    // outbound registry entry is removed by close_connection below, so no
    // frame can reach this peer in between.
    emit_peer_closed(state, shared);
    close_connection(state, shared).await;
    let current_id = state.id.lock().await.clone();
    // Remove only if the registry still points at *this* connection: a
    // successor reusing the id (peer-ready replace / resume re-key) is
    // live and must not be forgotten by this stale teardown.
    let mut guard = connections.lock().await;
    if guard
        .get(&current_id)
        .is_some_and(|cur| Arc::ptr_eq(cur, state))
    {
        guard.remove(&current_id);
    }
}

/// Removes a connection from the registry and hands it out, so the caller can
/// tear it down without holding the map lock: teardown takes the same lock
/// (`close_and_forget`), and a `MutexGuard` kept across that `await` is a
/// deadlock (tokio mutexes are not reentrant).
async fn take_connection(
    connections: &Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
    id: &str,
) -> Option<Arc<ConnState>> {
    connections.lock().await.remove(id)
}

/// Like [`take_connection`], but only when the registered connection is
/// the one the event came from (same uid). A stale `ConnectionGone` for
/// a replaced connection leaves its successor registered and alive.
async fn take_connection_if(
    connections: &Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
    id: &str,
    uid: u64,
) -> Option<Arc<ConnState>> {
    let mut guard = connections.lock().await;
    if guard
        .get(id)
        .is_some_and(|cur| connection_gone_matches(cur.uid, uid))
    {
        guard.remove(id)
    } else {
        None
    }
}

/// Clones the connection out of the registry, releasing the map lock before
/// the caller awaits anything else.
async fn find_connection(
    connections: &Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
    id: &str,
) -> Option<Arc<ConnState>> {
    connections.lock().await.get(id).cloned()
}

/// Moves the connection bound to `session_id` from its current map key to
/// `new_connection_id` and updates its stored id, so later Signal frames
/// (offer/ice/answer) route to the same live peer connection. Returns the
/// re-keyed connection plus any different connection that held the new key
/// (the caller tears that one down), or `None` when no live connection
/// matches the session. The resumed connection is neither closed nor
/// recreated: its peer connection and auth state carry over.
async fn rekey_connection_by_session(
    connections: &Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
    session_id: &str,
    new_connection_id: &str,
) -> Option<(Arc<ConnState>, Option<Arc<ConnState>>)> {
    let mut guard = connections.lock().await;
    let old_key = guard
        .iter()
        .find(|(_, state)| state.session_id.as_deref() == Some(session_id))
        .map(|(key, _)| key.clone())?;
    if old_key == new_connection_id {
        let state = guard.get(&old_key)?.clone();
        return Some((state, None));
    }
    let state = guard.remove(&old_key)?;
    let displaced = guard.remove(new_connection_id);
    *state.id.lock().await = new_connection_id.to_string();
    guard.insert(new_connection_id.to_string(), Arc::clone(&state));
    Some((state, displaced))
}

// ---------------------------------------------------------------------------
// Peer connection setup and data channel binding
// ---------------------------------------------------------------------------

// Peer fields are passed through unchanged; grouping would only add indirection.
#[allow(clippy::too_many_arguments)]
async fn get_or_create_connection(
    api: &API,
    connections: &Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
    shared: &Shared,
    ice_servers: &[RTCIceServer],
    connection_id: &str,
    session_id: Option<String>,
    peer_user_id: Option<String>,
    peer_membership_id: Option<String>,
    peer_role: Option<String>,
    peer_session_expires_at_ms: Option<u64>,
) -> Result<Arc<ConnState>> {
    {
        let guard = connections.lock().await;
        if let Some(existing) = guard.get(connection_id) {
            return Ok(existing.clone());
        }
        if guard.len() >= MAX_CONNECTIONS {
            eprintln!("[signal] peer connection refused: connection cap reached");
            return Err(anyhow::anyhow!("signal connection cap reached"));
        }
    }
    let clean_ice = sanitize_ice_servers(ice_servers);
    let config = RTCConfiguration {
        ice_servers: if clean_ice.is_empty() {
            fallback_ice_servers()
        } else {
            clean_ice
        },
        ..Default::default()
    };
    let pc = match api.new_peer_connection(config).await {
        Ok(pc) => pc,
        Err(e) => {
            let msg: String = e.to_string().chars().take(180).collect();
            eprintln!("[signal] pc create error: {msg}");
            return Err(anyhow::anyhow!("webrtc peer connection create failed"));
        }
    };
    static NEXT_CONN_UID: AtomicU64 = AtomicU64::new(1);
    let (inbound_tx, inbound_rx) = mpsc::channel::<InboundMsg>(INBOUND_TX_CAPACITY);
    let closed = Arc::new(AtomicBool::new(false));
    let state = Arc::new(ConnState {
        uid: NEXT_CONN_UID.fetch_add(1, Ordering::SeqCst),
        pc,
        id: Mutex::new(connection_id.to_string()),
        session_id,
        peer_user_id,
        peer_membership_id,
        peer_role,
        peer_session_expires_at_ms,
        local_fp: Mutex::new(None),
        remote_fp: Mutex::new(None),
        auth: Mutex::new(AuthInner::new()),
        counted_authenticated: AtomicBool::new(false),
        answer_sent: AtomicBool::new(false),
        remote_set: AtomicBool::new(false),
        pending_local: Mutex::new(Vec::new()),
        pending_remote: Mutex::new(Vec::new()),
        channels: Mutex::new(HashMap::new()),
        inbound_tx,
        closed: Arc::clone(&closed),
    });
    // Single ordered consumer for this connection's inbound frames. It
    // holds only a Weak to the state (no leak cycle) and exits when the
    // connection closes or every sender is gone, so reconnects do not
    // accumulate forwarder tasks holding the previous socket's clones.
    {
        let weak: Weak<ConnState> = Arc::downgrade(&state);
        let shared = shared.clone();
        tokio::spawn(async move {
            drain_inbound(inbound_rx, closed, move |inbound: InboundMsg| {
                let weak = weak.clone();
                let shared = shared.clone();
                async move {
                    if let Some(state) = weak.upgrade() {
                        if !state.closed.load(Ordering::SeqCst) {
                            deliver_incoming(
                                inbound.kind,
                                inbound.msg,
                                inbound.decoder,
                                inbound.dc,
                                state,
                                shared,
                            )
                            .await;
                        }
                    }
                }
            })
            .await;
        });
    }

    {
        let state = Arc::clone(&state);
        let state_cb = Arc::clone(&state);
        let shared = shared.clone();
        state
            .pc
            .on_ice_candidate(Box::new(move |candidate: Option<RTCIceCandidate>| {
                let state = Arc::clone(&state_cb);
                let shared = shared.clone();
                Box::pin(async move {
                    if let Some(candidate) = candidate {
                        match candidate.to_json() {
                            Ok(init) => {
                                if state.answer_sent.load(Ordering::SeqCst) {
                                    let current_id = state.id.lock().await.clone();
                                    send_ice_candidate_signal(&shared, &current_id, &init);
                                } else if !push_bounded(
                                    &mut *state.pending_local.lock().await,
                                    MAX_PENDING_ICE,
                                    init,
                                ) {
                                    eprintln!("[signal] local ice candidate dropped (cap)");
                                }
                            }
                            Err(_) => {
                                eprintln!("[signal] local ice candidate encode failed");
                            }
                        }
                    }
                })
            }));
    }

    {
        let shared = shared.clone();
        let state_cb = Arc::clone(&state);
        state
            .pc
            .on_peer_connection_state_change(Box::new(move |phase| {
                let internal_tx = shared.internal_tx.clone();
                let state = Arc::clone(&state_cb);
                Box::pin(async move {
                    let name = match phase {
                        RTCPeerConnectionState::New => "new",
                        RTCPeerConnectionState::Connecting => "connecting",
                        RTCPeerConnectionState::Connected => "connected",
                        RTCPeerConnectionState::Disconnected => "disconnected",
                        RTCPeerConnectionState::Failed => "failed",
                        RTCPeerConnectionState::Closed => "closed",
                        _ => "unspecified",
                    };
                    eprintln!("[signal] peer connection state={name}");
                    if matches!(
                        phase,
                        RTCPeerConnectionState::Failed | RTCPeerConnectionState::Closed
                    ) {
                        let current_id = state.id.lock().await.clone();
                        if internal_tx
                            .try_send(InternalEvent::ConnectionGone(current_id, state.uid))
                            .is_err()
                        {
                            eprintln!("[signal] internal event dropped (queue full or closed)");
                        }
                    }
                })
            }));
    }

    {
        let state = Arc::clone(&state);
        let state_cb = Arc::clone(&state);
        let shared = shared.clone();
        state
            .pc
            .on_data_channel(Box::new(move |dc: Arc<RTCDataChannel>| {
                let state = Arc::clone(&state_cb);
                let shared = shared.clone();
                Box::pin(async move {
                    bind_channel(dc, state, shared).await;
                })
            }));
    }

    {
        let mut guard = connections.lock().await;
        if let Some(existing) = guard.get(connection_id) {
            // Lost a create race: keep the registered connection, tear
            // this duplicate down instead of overwriting (and leaking)
            // the live one.
            let existing = existing.clone();
            drop(guard);
            close_connection(&state, shared).await;
            return Ok(existing);
        }
        if guard.len() >= MAX_CONNECTIONS {
            drop(guard);
            close_connection(&state, shared).await;
            return Err(anyhow::anyhow!("signal connection cap reached"));
        }
        guard.insert(connection_id.to_string(), Arc::clone(&state));
    }
    Ok(state)
}

async fn deliver_to_app(shared: &Shared, kind: &str, payload: Payload) {
    match tokio::time::timeout(
        APP_DELIVER_TIMEOUT,
        shared.to_app.send((kind.to_string(), payload)),
    )
    .await
    {
        Ok(Ok(())) => {}
        Ok(Err(_)) => eprintln!("[signal] app channel closed kind={kind}"),
        Err(_) => eprintln!("[signal] app channel stalled; frame dropped kind={kind}"),
    }
}

/// Lifecycle-event key for a peer: the Signal session id (stable across a
/// resumed re-attach). Authentication requires a session id, so the
/// connection-id fallback is only for peers that never got that far.
async fn event_session_id(state: &Arc<ConnState>) -> String {
    match &state.session_id {
        Some(session_id) if !session_id.is_empty() => session_id.clone(),
        _ => state.id.lock().await.clone(),
    }
}

/// Emit `PeerClosed` (internal + caller-facing) if this peer currently
/// counts as authenticated. The flag swap makes it fire at most once per
/// authentication, whichever teardown path gets here first.
fn emit_peer_closed(state: &Arc<ConnState>, shared: &Shared) {
    if !state.counted_authenticated.swap(false, Ordering::SeqCst) {
        return;
    }
    // Session id is immutable after creation; only the fallback needs the
    // async id lock, and an authenticated peer always has a session id.
    let session_id = state
        .session_id
        .clone()
        .filter(|s| !s.is_empty())
        .unwrap_or_default();
    send_internal(shared, InternalEvent::PeerClosed(session_id.clone()));
    send_event(shared, SignalEvent::PeerClosed { session_id });
}

/// Promote this peer's quarantined channels into the outbound registry.
/// Called once authentication completes; channels bound afterwards promote
/// themselves in `bind_channel`.
async fn promote_channels(state: &Arc<ConnState>, shared: &Shared) {
    let channels: Vec<(String, Arc<RTCDataChannel>)> = state
        .channels
        .lock()
        .await
        .iter()
        .map(|(kind, dc)| (kind.clone(), Arc::clone(dc)))
        .collect();
    for (kind, dc) in channels {
        // A newly promoted peer has its own event cursor: arm the reset
        // before the registry insert so the very next events frame it
        // receives is preceded by `event-reset`.
        if kind == "events" {
            shared.request_events_reset();
        }
        shared.channels.lock().await.insert(kind.clone(), dc);
        send_internal(shared, InternalEvent::ChannelBound(kind));
    }
}

/// Remove this peer's channels from the outbound registry (only entries
/// still pointing at this peer's channels; a newer authenticated peer's
/// registration is left alone). Used when a peer stops being authenticated
/// without its connection closing first (auth failure, re-auth).
async fn demote_channels(state: &Arc<ConnState>, shared: &Shared) {
    let channels: Vec<(String, Arc<RTCDataChannel>)> = state
        .channels
        .lock()
        .await
        .iter()
        .map(|(kind, dc)| (kind.clone(), Arc::clone(dc)))
        .collect();
    let mut global = shared.channels.lock().await;
    for (kind, dc) in channels {
        let is_current = global
            .get(&kind)
            .map(|cur| Arc::ptr_eq(cur, &dc))
            .unwrap_or(false);
        if is_current {
            global.remove(&kind);
        }
    }
}

/// Auth failure closes only this peer connection — the TS host does the same
/// (`#closeAfterFailure` → `#failProtocol(peerId)` → `disconnectPeer`), so one
/// aborted handshake never tears down the Signal socket (and its fresh-ticket
/// reconnect gap) for a healthy peer. Log a short static reason (never
/// values), mark the phase failed and let `run` tear down just this connection.
async fn auth_fail(state: &Arc<ConnState>, shared: &Shared, reason: &'static str) {
    eprintln!("[signal] authentication failed reason={reason}");
    state.auth.lock().await.phase = AuthPhase::Failed;
    // A peer that fails after authenticating must stop receiving app
    // traffic immediately, not when teardown gets around to it.
    demote_channels(state, shared).await;
    emit_peer_closed(state, shared);
    let current_id = state.id.lock().await.clone();
    send_internal(shared, InternalEvent::ConnectionGone(current_id, state.uid));
}

async fn process_auth_init(
    value: Value,
    dc: Arc<RTCDataChannel>,
    state: Arc<ConnState>,
    shared: Shared,
) {
    let ticket = get_str(&value, "ticket").unwrap_or("").to_string();
    let client_public_key = get_str(&value, "clientPublicKey").unwrap_or("").to_string();
    let client_nonce = get_str(&value, "clientNonce").unwrap_or("").to_string();
    let signature = get_str(&value, "signature").unwrap_or("").to_string();
    if ticket.is_empty()
        || ticket.len() > 8192
        || client_public_key.is_empty()
        || client_public_key.len() > 8192
        || !is_b64url_text(&client_nonce, 16, 128)
        || !is_b64url_text(&signature, 64, 256)
    {
        auth_fail(&state, &shared, "bad-frame").await;
        return;
    }
    let Some(claims) = verify_ticket_jwt(&shared, &ticket).await else {
        auth_fail(&state, &shared, "bad-ticket").await;
        return;
    };
    // Cross-check every claim against the AuthContext / Signal peer-ready,
    // exactly like the TS host peer (team-webrtc-host-peer.ts claims check).
    // Verified ticket claims and peer-ready both carry sessionExpiresAt in ms.
    let claim_expires_raw = claims.get("sessionExpiresAt").and_then(Value::as_u64);
    let claim_expires_match = match (claim_expires_raw, state.peer_session_expires_at_ms) {
        (Some(raw), Some(peer)) => raw == peer || raw.checked_mul(1000) == Some(peer),
        _ => false,
    };
    let now_ms = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or(0);
    let field = |key: &str| get_str(&claims, key).filter(|s| !s.is_empty());
    let claims_match = field("hostId") == Some(shared.auth_host_id.as_str())
        && state
            .session_id
            .as_deref()
            .map(|s| !s.is_empty())
            .unwrap_or(false)
        && field("sessionId") == state.session_id.as_deref()
        && state
            .peer_user_id
            .as_deref()
            .map(|s| !s.is_empty())
            .unwrap_or(false)
        && field("userId") == state.peer_user_id.as_deref()
        && state
            .peer_membership_id
            .as_deref()
            .map(|s| !s.is_empty())
            .unwrap_or(false)
        && field("membershipId") == state.peer_membership_id.as_deref()
        && state
            .peer_role
            .as_deref()
            .map(|s| !s.is_empty())
            .unwrap_or(false)
        && field("role") == state.peer_role.as_deref()
        && field("clientPublicKey") == Some(client_public_key.as_str())
        && claim_expires_match
        && state
            .peer_session_expires_at_ms
            .map(|exp| exp > now_ms)
            .unwrap_or(false);
    if !claims_match {
        auth_fail(&state, &shared, "claims-mismatch").await;
        return;
    }
    let Some(session_id) = state.session_id.clone() else {
        auth_fail(&state, &shared, "not-ready").await;
        return;
    };
    let client_fp = state.remote_fp.lock().await.clone();
    let host_fp = state.local_fp.lock().await.clone();
    let (Some(client_fp), Some(host_fp)) = (client_fp, host_fp) else {
        auth_fail(&state, &shared, "missing-fingerprint").await;
        return;
    };
    let Some(transcript) = auth_transcript(
        &shared.auth_host_id,
        &session_id,
        &ticket,
        &client_public_key,
        &client_nonce,
        "",
        &client_fp,
        &host_fp,
    ) else {
        auth_fail(&state, &shared, "internal").await;
        return;
    };
    let signature_bytes = b64url_decode(&signature);
    let signature_obj = signature_bytes
        .as_deref()
        .filter(|&b| b.len() == 64)
        .and_then(|b| Signature::from_slice(b).ok());
    let Some(signature_obj) = signature_obj else {
        auth_fail(&state, &shared, "bad-encoding").await;
        return;
    };
    let Some(verifying_key) = client_verifying_key(&client_public_key) else {
        auth_fail(&state, &shared, "bad-key").await;
        return;
    };
    if verifying_key
        .verify_strict(transcript.as_bytes(), &signature_obj)
        .is_err()
    {
        auth_fail(&state, &shared, "bad-signature").await;
        return;
    }
    let Some(host_nonce) = random_b64url_32() else {
        auth_fail(&state, &shared, "nonce-unavailable").await;
        return;
    };
    let Some(response_transcript) = auth_transcript(
        &shared.auth_host_id,
        &session_id,
        &ticket,
        &client_public_key,
        &client_nonce,
        &host_nonce,
        &client_fp,
        &host_fp,
    ) else {
        auth_fail(&state, &shared, "internal").await;
        return;
    };
    let signing_key = match SigningKey::from_pkcs8_pem(&shared.auth_secret_pem) {
        Ok(key) => key,
        Err(_) => {
            auth_fail(&state, &shared, "local-key").await;
            return;
        }
    };
    let host_signature =
        URL_SAFE_NO_PAD.encode(signing_key.sign(response_transcript.as_bytes()).to_bytes());
    let frame = json!({
        "version": 2,
        "type": "auth-ready",
        "clientNonce": client_nonce,
        "hostNonce": host_nonce,
        "signature": host_signature,
    });
    if !matches!(
        tokio::time::timeout(DC_SEND_TIMEOUT, dc.send_text(frame.to_string())).await,
        Ok(Ok(_))
    ) {
        auth_fail(&state, &shared, "send-failed").await;
        return;
    }
    {
        let mut inner = state.auth.lock().await;
        inner.phase = AuthPhase::AwaitingComplete;
        inner.client_nonce = Some(client_nonce);
        inner.host_nonce = Some(host_nonce);
    }
    eprintln!("[signal] authentication type=auth-ready sent");
}

async fn process_auth_complete(
    value: Value,
    dc: Arc<RTCDataChannel>,
    state: Arc<ConnState>,
    shared: Shared,
) {
    let client_nonce = get_str(&value, "clientNonce").unwrap_or("").to_string();
    let host_nonce = get_str(&value, "hostNonce").unwrap_or("").to_string();
    let matches = {
        let inner = state.auth.lock().await;
        inner.phase == AuthPhase::AwaitingComplete
            && inner.client_nonce.as_deref() == Some(client_nonce.as_str())
            && inner.host_nonce.as_deref() == Some(host_nonce.as_str())
    };
    if !matches {
        auth_fail(&state, &shared, "nonce-mismatch").await;
        return;
    }
    state.auth.lock().await.phase = AuthPhase::Authenticated;
    let frame = json!({
        "version": 2,
        "type": "auth-confirmed",
        "clientNonce": client_nonce,
        "hostNonce": host_nonce,
    });
    if !matches!(
        tokio::time::timeout(DC_SEND_TIMEOUT, dc.send_text(frame.to_string())).await,
        Ok(Ok(_))
    ) {
        auth_fail(&state, &shared, "send-failed").await;
        return;
    }
    // Only now may this peer's channels carry app traffic: promote the
    // quarantined binds, then announce authentication so the loop flushes
    // queued outbound frames onto the promoted channels.
    promote_channels(&state, &shared).await;
    state.counted_authenticated.store(true, Ordering::SeqCst);
    let session_id = event_session_id(&state).await;
    send_internal(&shared, InternalEvent::Authenticated(session_id.clone()));
    send_event(&shared, SignalEvent::Authenticated { session_id });
    eprintln!("[signal] authentication type=auth-confirmed sent");
}

async fn handle_rpc_text(
    text: String,
    dc: Arc<RTCDataChannel>,
    state: Arc<ConnState>,
    shared: Shared,
) {
    let parsed: Option<Value> = serde_json::from_str(&text).ok();
    let ty = parsed
        .as_ref()
        .and_then(|v| v.get("type"))
        .and_then(Value::as_str)
        .unwrap_or("")
        .to_string();
    let version_ok = parsed
        .as_ref()
        .and_then(|v| v.get("version"))
        .and_then(Value::as_u64)
        == Some(2);
    let phase = state.auth.lock().await.phase;
    match phase {
        AuthPhase::Authenticated => {
            if matches!(
                ty.as_str(),
                "auth-init" | "auth-ready" | "auth-complete" | "auth-confirmed"
            ) {
                auth_fail(&state, &shared, "unexpected-frame").await;
            } else {
                deliver_to_app(&shared, "rpc", Payload::Text(text)).await;
            }
        }
        AuthPhase::Failed => {}
        AuthPhase::AwaitingInit => {
            if ty == "auth-init" && version_ok {
                if let Some(value) = parsed {
                    process_auth_init(value, dc, state, shared).await;
                }
            } else {
                auth_fail(&state, &shared, "unexpected-frame").await;
            }
        }
        AuthPhase::AwaitingComplete => {
            if ty == "auth-complete" && version_ok {
                if let Some(value) = parsed {
                    process_auth_complete(value, dc, state, shared).await;
                }
            } else {
                auth_fail(&state, &shared, "unexpected-frame").await;
            }
        }
    }
}

/// Gate one logical text payload by channel and auth phase, then deliver it
/// to the app (rpc frames go through the auth handshake first).
async fn route_text(
    kind: String,
    text: String,
    dc: Arc<RTCDataChannel>,
    state: Arc<ConnState>,
    shared: Shared,
) {
    if debug_frames() {
        eprintln!(
            "[signal] app-in kind={kind} {}",
            redact_secrets(&text).chars().take(400).collect::<String>()
        );
    }
    match kind.as_str() {
        "rpc" => handle_rpc_text(text, dc, state, shared).await,
        "events" | "files" | "desktop" => {
            let phase = state.auth.lock().await.phase;
            if phase == AuthPhase::Authenticated {
                deliver_to_app(&shared, &kind, Payload::Text(text)).await;
            } else {
                eprintln!(
                    "[signal] pre-auth frame dropped kind={} len={}",
                    kind,
                    text.len()
                );
            }
        }
        // Unknown kinds cannot be bound (channel_kind filters labels), but
        // fail closed rather than deliver if one ever slips through.
        _ => eprintln!(
            "[signal] frame dropped unknown kind={} len={}",
            kind,
            text.len()
        ),
    }
}

/// Binary payloads (reassembled OBW2 frames) are file chunks today, so they
/// only flow after the auth handshake — same gate as `files` text controls.
async fn route_binary(kind: String, bytes: Vec<u8>, state: Arc<ConnState>, shared: Shared) {
    let phase = state.auth.lock().await.phase;
    if phase != AuthPhase::Authenticated {
        eprintln!(
            "[signal] pre-auth binary dropped kind={} len={}",
            kind,
            bytes.len()
        );
        return;
    }
    deliver_to_app(&shared, &kind, Payload::Binary(bytes)).await;
}

/// Drain one connection's inbound queue in enqueue order until the
/// connection closes or every sender is gone. Sequential `await` per
/// frame is the point: the auth handshake (and every frame after it) is
/// processed strictly in the order the callbacks fired, across all of
/// the connection's channels.
async fn drain_inbound<T, F, Fut>(mut rx: mpsc::Receiver<T>, closed: Arc<AtomicBool>, mut handle: F)
where
    F: FnMut(T) -> Fut,
    Fut: std::future::Future<Output = ()>,
{
    loop {
        if closed.load(Ordering::SeqCst) {
            return;
        }
        match tokio::time::timeout(Duration::from_millis(500), rx.recv()).await {
            Ok(Some(item)) => handle(item).await,
            Ok(None) => return,
            Err(_) => {}
        }
    }
}

async fn deliver_incoming(
    kind: String,
    msg: DataChannelMessage,
    decoder: Arc<Mutex<FrameDecoder>>,
    dc: Arc<RTCDataChannel>,
    state: Arc<ConnState>,
    shared: Shared,
) {
    let len = msg.data.len();
    if msg.is_string {
        match String::from_utf8(msg.data.to_vec()) {
            Ok(text) => route_text(kind, text, dc, state, shared).await,
            Err(_) => {
                if matches!(kind.as_str(), "rpc" | "events") {
                    auth_fail(&state, &shared, "bad-frame").await;
                } else {
                    eprintln!("[signal] incoming text not utf8 kind={kind} len={len}");
                }
            }
        }
        return;
    }
    match decoder.lock().await.push(&msg.data) {
        Ok(Some(Decoded::Text(text))) => route_text(kind, text, dc, state, shared).await,
        Ok(Some(Decoded::Binary(bytes))) => {
            if matches!(kind.as_str(), "rpc" | "events") {
                auth_fail(&state, &shared, "binary-payload").await;
            } else {
                let decoded_len = bytes.len();
                let _ = len;
                route_binary(kind, bytes, state, shared).await;
                let _ = decoded_len;
            }
        }
        Ok(None) => {}
        Err(()) => {
            if matches!(kind.as_str(), "rpc" | "events") {
                auth_fail(&state, &shared, "frame-invalid").await;
            } else {
                eprintln!("[signal] incoming binary frame dropped kind={kind} len={len}");
            }
        }
    }
}

async fn bind_channel(dc: Arc<RTCDataChannel>, state: Arc<ConnState>, shared: Shared) {
    let label = dc.label().to_string();
    // The TS bridge refuses the browser-egress channel (the headless host has
    // no browser) and any unknown label the same way: close, don't pretend.
    if label == BROWSER_EGRESS_CHANNEL_LABEL {
        eprintln!("[signal] data channel refused browser egress");
        let _ = tokio::time::timeout(Duration::from_secs(2), dc.close()).await;
        return;
    }
    let Some(kind) = channel_kind(&label) else {
        eprintln!("[signal] data channel refused label_len={}", label.len());
        let _ = tokio::time::timeout(Duration::from_secs(2), dc.close()).await;
        return;
    };
    let kind = kind.to_string();

    // Register in the connection's own map first, then decide promotion
    // under the auth lock: if auth completes concurrently, either this
    // bind sees Authenticated and promotes itself, or the insert already
    // happened before the phase flip and promote_channels picks it up.
    state
        .channels
        .lock()
        .await
        .insert(kind.clone(), Arc::clone(&dc));
    let phase = state.auth.lock().await.phase;
    if bind_promotes(phase) {
        if kind == "events" {
            shared.request_events_reset();
        }
        shared
            .channels
            .lock()
            .await
            .insert(kind.clone(), Arc::clone(&dc));
        send_internal(&shared, InternalEvent::ChannelBound(kind.clone()));
        eprintln!("[signal] data channel bound kind={kind}");
    } else {
        // Pre-auth bind refused for app traffic: the channel stays open
        // only so the rpc handshake (and the client's pre-opened
        // events/files/desktop channels) survive until authentication;
        // inbound frames are dropped by the route_* gates and nothing
        // outbound can reach it while it is out of the registry.
        eprintln!("[signal] pre-auth data channel held kind={kind}");
    }

    {
        let internal_tx = shared.internal_tx.clone();
        let kind = kind.clone();
        let state = Arc::clone(&state);
        let dc_for_open = Arc::clone(&dc);
        dc.on_open(Box::new(move || {
            let internal_tx = internal_tx.clone();
            let kind = kind.clone();
            let state = Arc::clone(&state);
            let dc_for_open = Arc::clone(&dc_for_open);
            Box::pin(async move {
                // A stale channel (replaced by a newer bind of this kind)
                // opening must not flush pending frames or otherwise
                // disturb the live channel.
                let is_current = state
                    .channels
                    .lock()
                    .await
                    .get(&kind)
                    .is_some_and(|cur| Arc::ptr_eq(cur, &dc_for_open));
                if is_current
                    && internal_tx
                        .try_send(InternalEvent::ChannelOpen(kind))
                        .is_err()
                {
                    eprintln!("[signal] internal event dropped (queue full or closed)");
                }
            })
        }));
    }

    {
        let shared = shared.clone();
        let state = Arc::clone(&state);
        let dc_for_close = Arc::clone(&dc);
        let kind = kind.clone();
        dc.on_close(Box::new(move || {
            let shared = shared.clone();
            let state = Arc::clone(&state);
            let dc_for_close = Arc::clone(&dc_for_close);
            let kind = kind.clone();
            Box::pin(async move {
                let was_current = {
                    let mut chans = state.channels.lock().await;
                    let is_current = chans
                        .get(&kind)
                        .is_some_and(|cur| Arc::ptr_eq(cur, &dc_for_close));
                    if is_current {
                        chans.remove(&kind);
                    }
                    is_current
                };
                if !was_current {
                    // Stale channel: a newer bind replaced it, or teardown
                    // already drained it. Its close must not tear down the
                    // live connection or reset the live peer's resync.
                    return;
                }
                let was_outbound = {
                    let mut global = shared.channels.lock().await;
                    let is_current = global
                        .get(&kind)
                        .is_some_and(|cur| Arc::ptr_eq(cur, &dc_for_close));
                    if is_current {
                        global.remove(&kind);
                    }
                    is_current
                };
                send_internal(&shared, InternalEvent::ChannelClosed(kind, was_outbound));
                // Bun parity: a current channel closing tears down the whole
                // connection (the peer connection is rebuilt on the next
                // peer-ready). Closing our own channels during teardown does
                // not reach here: they are already out of `state.channels`.
                let current_id = state.id.lock().await.clone();
                send_internal(
                    &shared,
                    InternalEvent::ConnectionGone(current_id, state.uid),
                );
            })
        }));
    }

    {
        let decoder = Arc::new(Mutex::new(FrameDecoder::default()));
        let kind_for_msg = kind.clone();
        let dc_for_msg = Arc::clone(&dc);
        let state_for_msg = Arc::clone(&state);
        dc.on_message(Box::new(move |msg: DataChannelMessage| {
            // Enqueue only: the connection's single consumer processes
            // frames in callback order (auth strictly before the next
            // frame, across channels). Spawning one future per message
            // here let the auth handshake race the frame after it.
            // Overflow drops the newest frame; callbacks never block.
            let inbound = InboundMsg {
                kind: kind_for_msg.clone(),
                msg,
                decoder: Arc::clone(&decoder),
                dc: Arc::clone(&dc_for_msg),
            };
            if state_for_msg.inbound_tx.try_send(inbound).is_err() {
                eprintln!(
                    "[signal] inbound frame dropped (queue full or closed) kind={}",
                    kind_for_msg
                );
            }
            Box::pin(async {})
        }));
    }

    {
        let kind = kind.clone();
        dc.on_error(Box::new(move |_err: webrtc::Error| {
            let kind = kind.clone();
            Box::pin(async move {
                eprintln!("[signal] data channel error kind={kind}");
            })
        }));
    }
}

// ---------------------------------------------------------------------------
// Offer / answer handling (bridge wire formats)
// ---------------------------------------------------------------------------

async fn handle_offer(state: &Arc<ConnState>, shared: &Shared, sdp: &str) {
    let desc = match RTCSessionDescription::offer(sdp.to_string()) {
        Ok(desc) => desc,
        Err(_) => {
            eprintln!("[signal] offer sdp invalid len={}", sdp.len());
            return;
        }
    };
    if state.pc.set_remote_description(desc).await.is_err() {
        eprintln!("[signal] set remote offer failed len={}", sdp.len());
        return;
    }
    state.remote_set.store(true, Ordering::SeqCst);
    *state.remote_fp.lock().await = sdp_fingerprint(sdp);
    flush_pending_remote(state).await;

    let answer = match state.pc.create_answer(None).await {
        Ok(answer) => answer,
        Err(_) => {
            eprintln!("[signal] create answer failed len={}", sdp.len());
            return;
        }
    };
    let answer_sdp = answer.sdp.clone();
    if state.pc.set_local_description(answer).await.is_err() {
        eprintln!("[signal] set local answer failed len={}", sdp.len());
        return;
    }
    // webrtc 0.11 applies the description synchronously here (gathering runs
    // in the background and trickles), so local_description is the answer to
    // send; fall back to the created SDP if it is somehow absent.
    let applied = state
        .pc
        .local_description()
        .await
        .map(|d| d.sdp)
        .filter(|s| !s.is_empty())
        .unwrap_or(answer_sdp);
    *state.local_fp.lock().await = sdp_fingerprint(&applied);
    let answer_len = applied.len();
    let current_id = state.id.lock().await.clone();
    send_signal(
        shared,
        json!({
            "type": "answer",
            "version": 1,
            "connectionId": current_id,
            "channel": "team",
            "sdp": applied,
        }),
    );
    state.answer_sent.store(true, Ordering::SeqCst);
    let held: Vec<RTCIceCandidateInit> = {
        let mut guard = state.pending_local.lock().await;
        std::mem::take(&mut *guard)
    };
    for init in &held {
        send_ice_candidate_signal(shared, &current_id, init);
    }
    eprintln!(
        "[signal] answer sent offer_len={} answer_len={answer_len}",
        sdp.len()
    );
}

async fn handle_answer(state: &Arc<ConnState>, sdp: &str) {
    let desc = match RTCSessionDescription::answer(sdp.to_string()) {
        Ok(desc) => desc,
        Err(_) => {
            eprintln!("[signal] answer sdp invalid len={}", sdp.len());
            return;
        }
    };
    if state.pc.set_remote_description(desc).await.is_err() {
        eprintln!("[signal] set remote answer failed len={}", sdp.len());
        return;
    }
    state.remote_set.store(true, Ordering::SeqCst);
    *state.remote_fp.lock().await = sdp_fingerprint(sdp);
    flush_pending_remote(state).await;
    eprintln!("[signal] remote answer applied len={}", sdp.len());
}

// ---------------------------------------------------------------------------
// Signal message dispatch; returns true when `run` should end
// ---------------------------------------------------------------------------

/// Whether a Signal control frame is the server's `ready` acknowledgement.
/// Only this frame (not `host-waiting`, `turn-refresh`, logs or the mere
/// absence of errors) may transition `remote_signal` to `ready`.
fn is_ready_frame(control: Option<&Value>) -> bool {
    control.is_some_and(|v| v.get("type").and_then(Value::as_str) == Some("ready"))
}

async fn handle_signal(
    text: &str,
    shared: &Shared,
    connections: &Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
    api: &API,
    ls: &mut LoopState,
) -> bool {
    let value: Value = match serde_json::from_str(text) {
        Ok(value) => value,
        Err(_) => {
            eprintln!("[signal] signal message unparsable len={}", text.len());
            return false;
        }
    };
    if value.get("version").and_then(Value::as_u64) != Some(1) {
        eprintln!(
            "[signal] signal message version unsupported len={}",
            text.len()
        );
        return false;
    }
    let ty = get_str(&value, "type").unwrap_or("unknown").to_string();
    match ty.as_str() {
        "ready" => {
            let servers = parse_ice_servers(&value);
            let count = servers.len();
            if !servers.is_empty() {
                ls.ice_servers = servers;
            }
            let for_existing = get_str(&value, "connectionId")
                .map(|id| {
                    connections
                        .try_lock()
                        .map(|g| g.contains_key(id))
                        .unwrap_or(false)
                })
                .unwrap_or(false);
            if for_existing {
                // webrtc 0.11 cannot reconfigure ICE servers on a live peer
                // connection (set_configuration is not implemented there);
                // new servers apply to connections created from now on.
                eprintln!("[signal] signal type=ready ice_servers={count} existing_connection=1");
            } else {
                eprintln!("[signal] signal type=ready ice_servers={count}");
            }
            false
        }
        "host-waiting" | "account-profile-changed" | "account-servers-changed" | "turn-refresh" => {
            eprintln!("[signal] signal type={ty} len={}", text.len());
            false
        }
        "go-away" => {
            let within_ms = value.get("withinMs").and_then(Value::as_u64).unwrap_or(0);
            eprintln!("[signal] signal type=go-away within_ms={within_ms}");
            false
        }
        "sessions-ended" => {
            let ids: Vec<String> = value
                .get("sessionIds")
                .and_then(Value::as_array)
                .map(|items| {
                    items
                        .iter()
                        .filter_map(Value::as_str)
                        .map(|s| s.to_string())
                        .collect()
                })
                .unwrap_or_default();
            let states: Vec<Arc<ConnState>> = connections
                .lock()
                .await
                .values()
                .filter(|s| {
                    s.session_id
                        .as_deref()
                        .map(|sid| ids.iter().any(|i| i == sid))
                        .unwrap_or(false)
                })
                .cloned()
                .collect();
            for state in &states {
                close_and_forget(state, shared, connections).await;
            }
            eprintln!(
                "[signal] signal type=sessions-ended closed={}",
                states.len()
            );
            false
        }
        "peer-ready" => {
            let Some(connection_id) = get_str(&value, "connectionId") else {
                eprintln!(
                    "[signal] peer-ready without connection id len={}",
                    text.len()
                );
                return false;
            };
            let connection_id = connection_id.to_string();
            let resumed = value
                .get("resumed")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let session_id = get_str(&value, "sessionId").map(|s| s.to_string());
            // A resumed re-attach (the client's Signal socket blipped, same
            // session) keeps the live peer connection: re-key it under the
            // new connection id instead of tearing it down and opening a
            // second one. An authenticated peer keeps its session; one that
            // has not finished the auth handshake simply continues it on
            // this same connection (there is no `incoming` frame to resend).
            if resumed {
                if let Some(sid) = session_id.as_deref() {
                    if let Some((_state, displaced)) =
                        rekey_connection_by_session(connections, sid, &connection_id).await
                    {
                        if let Some(stale) = displaced {
                            close_and_forget(&stale, shared, connections).await;
                        }
                        // Authenticated sessions are keyed by session id,
                        // which a resume keeps, so loop state is unchanged.
                        eprintln!("[signal] signal type=peer-ready resumed=1");
                        return false;
                    }
                }
                eprintln!("[signal] peer-ready resumed without live session");
            }
            if let Some(existing) = take_connection(connections, &connection_id).await {
                close_and_forget(&existing, shared, connections).await;
            }
            let peer_user_id = get_str(&value, "userId").map(|s| s.to_string());
            let peer_membership_id = get_str(&value, "membershipId").map(|s| s.to_string());
            let peer_role = get_str(&value, "role").map(|s| s.to_string());
            let peer_session_expires_at_ms = value.get("sessionExpiresAt").and_then(Value::as_u64);
            match get_or_create_connection(
                api,
                connections,
                shared,
                &ls.ice_servers,
                &connection_id,
                session_id,
                peer_user_id,
                peer_membership_id,
                peer_role,
                peer_session_expires_at_ms,
            )
            .await
            {
                Ok(_) => eprintln!("[signal] signal type=peer-ready"),
                Err(_) => eprintln!("[signal] peer connection create failed type=peer-ready"),
            }
            false
        }
        "offer" => {
            let (Some(connection_id), Some(sdp)) =
                (get_str(&value, "connectionId"), get_str(&value, "sdp"))
            else {
                eprintln!("[signal] offer missing fields len={}", text.len());
                return false;
            };
            let connection_id = connection_id.to_string();
            let sdp = sdp.to_string();
            match get_or_create_connection(
                api,
                connections,
                shared,
                &ls.ice_servers,
                &connection_id,
                None,
                None,
                None,
                None,
                None,
            )
            .await
            {
                Ok(state) => {
                    // Renegotiation under a new DTLS fingerprint invalidates the
                    // authenticated session (spec §5.6): force re-auth. The
                    // check is per-connection: another peer being
                    // authenticated says nothing about this one.
                    if state.auth.lock().await.phase == AuthPhase::Authenticated {
                        let new_fp = sdp_fingerprint(&sdp);
                        let old_fp = state.remote_fp.lock().await.clone();
                        if new_fp.is_some() && old_fp.is_some() && new_fp != old_fp {
                            state.auth.lock().await.phase = AuthPhase::AwaitingInit;
                            demote_channels(&state, shared).await;
                            emit_peer_closed(&state, shared);
                            eprintln!(
                                "[signal] renegotiation with new fingerprint; re-auth required"
                            );
                        }
                    }
                    handle_offer(&state, shared, &sdp).await
                }
                Err(_) => eprintln!("[signal] peer connection create failed type=offer"),
            }
            false
        }
        "answer" => {
            let (Some(connection_id), Some(sdp)) =
                (get_str(&value, "connectionId"), get_str(&value, "sdp"))
            else {
                eprintln!("[signal] answer missing fields len={}", text.len());
                return false;
            };
            if let Some(state) = find_connection(connections, connection_id).await {
                handle_answer(&state, sdp).await;
            } else {
                eprintln!("[signal] answer for unknown connection len={}", text.len());
            }
            false
        }
        "ice-candidate" => {
            let Some(connection_id) = get_str(&value, "connectionId") else {
                eprintln!(
                    "[signal] ice-candidate missing connection id len={}",
                    text.len()
                );
                return false;
            };
            let Some(candidate) = get_str(&value, "candidate") else {
                eprintln!(
                    "[signal] ice-candidate missing candidate len={}",
                    text.len()
                );
                return false;
            };
            let init = RTCIceCandidateInit {
                candidate: candidate.to_string(),
                sdp_mid: value
                    .get("sdpMid")
                    .and_then(Value::as_str)
                    .map(|s| s.to_string()),
                sdp_mline_index: value
                    .get("sdpMLineIndex")
                    .and_then(Value::as_u64)
                    .and_then(|n| u16::try_from(n).ok()),
                username_fragment: None,
            };
            if let Some(state) = find_connection(connections, connection_id).await {
                if state.remote_set.load(Ordering::SeqCst) {
                    if state.pc.add_ice_candidate(init).await.is_err() {
                        eprintln!(
                            "[signal] remote ice candidate rejected len={}",
                            candidate.len()
                        );
                    }
                } else if !push_bounded(
                    &mut *state.pending_remote.lock().await,
                    MAX_PENDING_ICE,
                    init,
                ) {
                    eprintln!("[signal] remote ice candidate dropped (cap)");
                }
            } else {
                eprintln!(
                    "[signal] ice-candidate for unknown connection len={}",
                    candidate.len()
                );
            }
            false
        }
        "ice-restart" => {
            // The phone is always the offerer (spec §2.1/§2.3): after this
            // message it re-offers with `iceRestart: true` on the same
            // connectionId, and the normal `offer` branch answers again.
            // webrtc 0.11 has no restartIce(), so there is nothing to call.
            eprintln!(
                "[signal] signal type=ice-restart awaiting re-offer len={}",
                text.len()
            );
            false
        }
        "disconnect" => {
            if let Some(connection_id) = get_str(&value, "connectionId") {
                let connection_id = connection_id.to_string();
                if let Some(state) = take_connection(connections, &connection_id).await {
                    close_and_forget(&state, shared, connections).await;
                }
            }
            eprintln!("[signal] signal type=disconnect len={}", text.len());
            false
        }
        "error" => {
            let code: String = get_str(&value, "code")
                .unwrap_or("unknown")
                .chars()
                .take(64)
                .collect();
            let msg_len = get_str(&value, "message").map(|m| m.len()).unwrap_or(0);
            eprintln!("[signal] signal error code={code} msg_len={msg_len}");
            // Terminal codes end the socket: the gateway revoked the
            // session, demands authentication, or refused this host
            // (`permission_denied`, e.g. a stale relay). `host_busy` and
            // `rate_limited` are transient — they only change the reconnect
            // delay, they do not end the socket.
            signal_error_is_terminal(&code)
        }
        _ => {
            let shown: String = ty.chars().take(64).collect();
            eprintln!("[signal] signal type={shown} len={}", text.len());
            false
        }
    }
}

/// Reconnect pacing for one ended Signal connection: exponential backoff
/// (1 s base, doubling, 30 s ceiling) with ±20% jitter, plus a fixed 60 s
/// hold when the server asked us to slow down (`rate_limited` close frame or
/// websocket close code 1008).
const BACKOFF_BASE: Duration = Duration::from_secs(1);
const BACKOFF_MAX: Duration = Duration::from_secs(30);
const RATE_LIMIT_HOLD: Duration = Duration::from_secs(60);
/// How long `ready` may take after the hello before the socket is treated
/// as dead and the connection cycle restarts.
const READY_DEADLINE: Duration = Duration::from_secs(30);
/// Outbound liveness/TURN probe cadence once `ready` has arrived.
const TURN_REFRESH_INTERVAL: Duration = Duration::from_secs(240);

/// Terminal Signal `error` codes, exactly as `docs/rust-remote-protocol.md`
/// §1.5 documents them: `session_revoked`, `authentication_required` and
/// `permission_denied` end the socket (the gateway then reconnects with
/// pacing). The only non-terminal `permission_denied` case is a home move
/// (§1.6), which the gateway-level move policy handles before it reaches this
/// handler. `host_busy` and `rate_limited` are transient — they only change
/// the delay, not whether the host comes back.
fn signal_error_is_terminal(code: &str) -> bool {
    matches!(
        code,
        "session_revoked" | "authentication_required" | "permission_denied"
    )
}

/// True when a close with `code` (websocket close code, or a `rate_limited`
/// error frame reported through `1008`) must hold 60 s before reconnecting.
fn is_rate_limited_close(code: u16) -> bool {
    code == 1008
}

/// Exponential backoff ceiling for attempt `attempt` (0-based), before
/// jitter: `BACKOFF_BASE * 2^attempt`, capped at `BACKOFF_MAX`.
fn backoff_ceiling(attempt: u32) -> Duration {
    let shift = attempt.min(10);
    BACKOFF_BASE.saturating_mul(1u32 << shift).min(BACKOFF_MAX)
}

/// Jittered delay before the next reconnect: the ceiling varied by ±20%.
/// `random` is a fractional value in [0, 1). Rate-limited closes always get
/// the fixed hold instead.
fn reconnect_delay(attempt: u32, rate_limited: bool, random: f64) -> Duration {
    if rate_limited {
        return RATE_LIMIT_HOLD;
    }
    let ceiling = backoff_ceiling(attempt).as_secs_f64();
    let jitter = 0.8 + 0.4 * random.clamp(0.0, 1.0);
    Duration::from_secs_f64(ceiling * jitter)
}

/// The ready deadline is armed at hello time and disarmed by the first
/// `ready`; once armed and past the deadline the socket is dead.
fn ready_deadline_expired(sent_at: Option<Instant>, now: Instant) -> bool {
    sent_at.is_some_and(|t| now.duration_since(t) >= READY_DEADLINE)
}

/// Sequence of an events-channel frame, when it carries one (`event` type).
fn event_frame_sequence(text: &str) -> Option<u64> {
    let value: Value = serde_json::from_str(text).ok()?;
    if value.get("type")?.as_str()? != "event" {
        return None;
    }
    value.get("sequence")?.as_u64()
}

/// Send one text payload, preceding it with an `event-reset` when the events
/// stream needs resyncing for this peer — the TS host's `#sendEvents` pump
/// does the same: a fresh peer expects sequence 1 while the process-wide
/// counter has long moved past it, and the client fails the peer on any gap
/// without the reset. Err leaves `reset_pending` set so the caller queues
/// the frame and retries the reset on the next attempt.
async fn send_text_with_event_reset(
    dc: &Arc<RTCDataChannel>,
    kind: &str,
    text: &str,
    reset_pending: &mut bool,
) -> Result<(), SendFail> {
    if kind == "events" && *reset_pending {
        if let Some(sequence) = event_frame_sequence(text) {
            let reset = json!({
                "version": 2,
                "type": "event-reset",
                "nextSequence": sequence,
            })
            .to_string();
            send_app_text(dc, &reset).await?;
            *reset_pending = false;
        }
    }
    send_app_text(dc, text).await
}

/// Drop queued frames of one kind, refunding their bytes. Used for `rpc` on
/// connection teardown: responses are paired to the dead peer's requests and
/// must never be delivered to the next peer (its client decodes every
/// pre-auth rpc frame as an auth frame and fails the peer).
fn drop_pending_kind(
    pending: &mut VecDeque<(String, String)>,
    pending_bytes: &mut usize,
    kind: &str,
) {
    let mut kept: VecDeque<(String, String)> = VecDeque::new();
    for (queued_kind, queued_text) in pending.drain(..) {
        if queued_kind == kind {
            *pending_bytes = pending_bytes.saturating_sub(queued_text.len());
        } else {
            kept.push_back((queued_kind, queued_text));
        }
    }
    *pending = kept;
}

/// Env-gated wire capture for protocol debugging (off by default): logs
/// app-bound and app-originated data-channel frames (kind + prefix).
fn debug_frames() -> bool {
    static DEBUG: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *DEBUG.get_or_init(|| {
        let value = std::env::var("OPENBOT_HEADLESS_DEBUG_FRAMES").ok();
        frame_debug_enabled(value.as_deref())
    })
}

fn frame_debug_enabled(value: Option<&str>) -> bool {
    value == Some("1")
}

/// Field names whose string values must never reach the log. The debug
/// frame capture above is opt-in, but a frame body can carry a credential
/// (e.g. a provider key in a request), so mask those values before
/// anything is printed. Same substring rule as the restricted-setting
/// filter in `acp.rs`.
const SECRET_KEYS: [&str; 9] = [
    "apikey",
    "api_key",
    "api-key",
    "token",
    "password",
    "passwd",
    "secret",
    "authorization",
    "credential",
];

fn is_secret_key(key: &str) -> bool {
    let lowered = key.to_ascii_lowercase();
    SECRET_KEYS.iter().any(|needle| lowered.contains(needle))
}

fn redact_value(value: &mut Value) {
    match value {
        Value::Object(map) => {
            // MCP/env pair arrays carry credentials as {"key","value"}
            // objects: neither field name looks secret, so mask the value
            // when the key names a credential.
            let pair_secret = matches!(
                (map.get("key").and_then(Value::as_str), map.get("value")),
                (Some(k), Some(v)) if v.is_string() && is_secret_key(k)
            );
            if pair_secret {
                map.insert("value".to_string(), Value::String("***".to_string()));
                return;
            }
            for (key, val) in map.iter_mut() {
                if is_secret_key(key) && val.is_string() {
                    *val = Value::String("***".to_string());
                } else {
                    redact_value(val);
                }
            }
        }
        Value::Array(items) => {
            for item in items.iter_mut() {
                redact_value(item);
            }
        }
        _ => {}
    }
}

/// Mask secret-looking string values in a frame body before logging.
/// Parses the text as JSON; non-JSON text is returned unchanged (frames
/// are JSON in practice, and the fallback keeps the debug output usable).
fn redact_secrets(text: impl AsRef<str>) -> String {
    let text = text.as_ref();
    match serde_json::from_str::<Value>(text) {
        Ok(mut value) => {
            redact_value(&mut value);
            serde_json::to_string(&value).unwrap_or_else(|_| text.to_string())
        }
        Err(_) => text.to_string(),
    }
}

async fn flush_pending(
    shared: &Shared,
    pending: &mut VecDeque<(String, String)>,
    pending_bytes: &mut usize,
    kind: &str,
    reset_pending: &mut bool,
) {
    // The registry may have just switched to another peer's events
    // channel: that peer needs its own `event-reset` first.
    if kind == "events" && shared.take_events_reset() {
        *reset_pending = true;
    }
    let dc = shared.channels.lock().await.get(kind).cloned();
    let Some(dc) = dc else { return };
    if dc.ready_state() != RTCDataChannelState::Open {
        return;
    }
    if kind == "events" && *reset_pending {
        // Mirror the TS pump: on resync only the newest queued frame goes
        // out (preceded by event-reset); older ones would only gap.
        let queued = pending.iter().filter(|(k, _)| k == kind).count();
        if queued > 1 {
            let mut seen = 0usize;
            let mut kept: VecDeque<(String, String)> = VecDeque::new();
            for (queued_kind, queued_text) in pending.drain(..) {
                if queued_kind == kind {
                    seen += 1;
                    if seen < queued {
                        *pending_bytes = pending_bytes.saturating_sub(queued_text.len());
                        continue;
                    }
                }
                kept.push_back((queued_kind, queued_text));
            }
            *pending = kept;
        }
    }
    while let Some(pos) = pending.iter().position(|(k, _)| k == kind) {
        let Some((kind_owned, text)) = pending.remove(pos) else {
            break;
        };
        let text_len = text.len();
        *pending_bytes = pending_bytes.saturating_sub(text_len);
        match send_text_with_event_reset(&dc, kind, &text, reset_pending).await {
            Ok(()) => {}
            Err(SendFail::TooLarge) => {
                eprintln!("[signal] pending message too large kind={kind} len={text_len}");
            }
            Err(SendFail::Io) => {
                pending.insert(pos, (kind_owned, text));
                *pending_bytes += text_len;
                eprintln!("[signal] pending flush failed kind={kind}");
                return;
            }
        }
    }
}

/// Run one Signal connection until the websocket closes, every bound data
/// channel closes, a terminal Signal error arrives, or
/// the app drops `from_app`. On exit the host paces itself (backoff with
/// jitter, 60 s on rate limiting) before returning; reconnecting with a
/// fresh ticket is the caller's job.
pub async fn run(
    signal_url: String,
    ticket: String,
    auth: AuthContext,
    io: Transport,
) -> Result<()> {
    run_inner(signal_url, ticket, auth, io, None).await
}

/// Like [`run`], plus peer lifecycle events on `events`: `Authenticated`
/// when a peer completes the handshake, `PeerClosed` when an authenticated
/// peer goes away. Lets the caller derive its connected state from
/// authentication instead of from the first app message.
pub async fn run_with_events(
    signal_url: String,
    ticket: String,
    auth: AuthContext,
    io: Transport,
    events: mpsc::Sender<SignalEvent>,
) -> Result<()> {
    run_inner(signal_url, ticket, auth, io, Some(events)).await
}

async fn run_inner(
    signal_url: String,
    ticket: String,
    auth: AuthContext,
    io: Transport,
    events_tx: Option<mpsc::Sender<SignalEvent>>,
) -> Result<()> {
    let Transport {
        to_app,
        mut from_app,
    } = io;
    let AuthContext {
        host_id: auth_host_id,
        host_secret_pem: auth_secret_pem,
        api_url: auth_api_url,
    } = auth;

    let (ws, _) = tokio::time::timeout(
        CONNECT_TIMEOUT,
        tokio_tungstenite::connect_async(signal_url.as_str()),
    )
    .await
    .map_err(|_| anyhow!("signal websocket connect timed out"))?
    .map_err(|_| anyhow!("signal websocket connect failed"))?;
    let (mut ws_tx, mut ws_rx) = ws.split();
    // goAway: a client that declares it gets the long (10 min) reconnect
    // grace from the Signal server instead of the default 30 s.
    let hello = json!({
        "type": "hello",
        "version": 1,
        "peer": "host",
        "token": ticket,
        "multiplex": true,
        "goAway": true,
    });
    tokio::time::timeout(
        HELLO_SEND_TIMEOUT,
        ws_tx.send(Message::Text(hello.to_string())),
    )
    .await
    .map_err(|_| anyhow!("signal hello send timed out"))?
    .map_err(|_| anyhow!("signal hello send failed"))?;
    eprintln!("[signal] connected type=hello");

    let (internal_tx, mut internal_rx) = mpsc::channel::<InternalEvent>(INTERNAL_TX_CAPACITY);
    let (signal_tx, mut signal_rx) = mpsc::channel::<String>(SIGNAL_TX_CAPACITY);
    let writer = {
        let internal_tx = internal_tx.clone();
        tokio::spawn(async move {
            while let Some(text) = signal_rx.recv().await {
                // A stalled socket must not wedge the writer (and with it
                // every queued answer/ICE frame) forever: on timeout or
                // error the writer reports its death and the loop ends
                // the connection cycle so the caller reconnects.
                let sent =
                    tokio::time::timeout(WS_SEND_TIMEOUT, ws_tx.send(Message::Text(text))).await;
                if !matches!(sent, Ok(Ok(()))) {
                    let _ = internal_tx.try_send(InternalEvent::WriterGone);
                    break;
                }
            }
        })
    };

    // Dedicated reader task: polling ws_rx.next() directly inside select!
    // is cancel-unsafe for tungstenite (a dropped Next future can lose the
    // peer's FIN and wedge the stream in CLOSE-WAIT). The reader owns the
    // stream half and forwards into a cancel-safe mpsc instead.
    // Bounded with await-send: a stalled loop backpressures the websocket
    // instead of buffering Signal frames without limit.
    let (reader_tx, mut reader_rx) = mpsc::channel::<
        std::result::Result<Message, tokio_tungstenite::tungstenite::Error>,
    >(READER_TX_CAPACITY);
    let reader = tokio::spawn(async move {
        while let Some(msg) = ws_rx.next().await {
            let done = msg.is_err();
            if reader_tx.send(msg).await.is_err() || done {
                break;
            }
        }
    });

    let shared = Shared {
        signal_tx,
        to_app,
        internal_tx,
        events_tx,
        auth_host_id,
        auth_secret_pem,
        auth_api_url,
        channels: Arc::new(Mutex::new(HashMap::new())),
        events_reset_requested: Arc::new(AtomicBool::new(false)),
    };
    let connections: Arc<Mutex<HashMap<String, Arc<ConnState>>>> =
        Arc::new(Mutex::new(HashMap::new()));
    let api = APIBuilder::new().build();
    let mut ls = LoopState {
        ice_servers: fallback_ice_servers(),
        authenticated_sessions: HashMap::new(),
        event_reset_pending: true,
    };
    let mut pending: VecDeque<(String, String)> = VecDeque::new();
    let mut pending_bytes: usize = 0;
    let mut exit_error: Option<anyhow::Error> = None;
    // Liveness state: the ready deadline starts at the hello above; a
    // rate-limited close asks for the long hold instead of plain backoff.
    let hello_at = Instant::now();
    let mut ready_at: Option<Instant> = None;
    let mut rate_limited = false;
    let mut last_turn_refresh = hello_at;

    'outer: loop {
        tokio::select! {
            maybe = reader_rx.recv() => {
                let Some(msg) = maybe else {
                    eprintln!("[signal] websocket ended");
                    break 'outer;
                };
                match msg {
                    Ok(Message::Text(text)) => {
                        let control_frame = serde_json::from_str::<Value>(&text).ok();
                        let is_ready = is_ready_frame(control_frame.as_ref());
                        if is_ready {
                            if ready_at.is_none() {
                                send_event(&shared, SignalEvent::Ready);
                            }
                            ready_at = Some(Instant::now());
                        }
                        // Only a real `error` frame with code `rate_limited`
                        // asks for the long hold; a message that merely
                        // mentions the word must not trigger it.
                        if control_frame.as_ref().is_some_and(|v| {
                            v.get("type").and_then(Value::as_str) == Some("error")
                                && v.get("code").and_then(Value::as_str) == Some("rate_limited")
                        }) {
                            rate_limited = true;
                        }
                        if handle_signal(&text, &shared, &connections, &api, &mut ls).await {
                            eprintln!("[signal] ending after terminal signal message");
                            break 'outer;
                        }
                    }
                    Ok(Message::Close(frame)) => {
                        if frame.as_ref().is_some_and(|f| is_rate_limited_close(f.code.into())) {
                            rate_limited = true;
                        }
                        eprintln!("[signal] websocket close received");
                        break 'outer;
                    }
                    Ok(Message::Ping(_)) | Ok(Message::Pong(_)) => {}
                    Ok(Message::Binary(data)) => {
                        eprintln!("[signal] websocket binary ignored len={}", data.len());
                    }
                    Ok(_) => {}
                    Err(_) => {
                        exit_error = Some(anyhow!("signal websocket receive failed"));
                        break 'outer;
                    }
                }
            }
            maybe_app = from_app.recv() => {
                let Some((kind, payload)) = maybe_app else {
                    eprintln!("[signal] app channel closed");
                    break 'outer;
                };
                let len = match &payload {
                    Payload::Text(text) => text.len(),
                    Payload::Binary(bytes) => bytes.len(),
                };
                if !CHANNEL_KINDS.contains(&kind.as_str()) {
                    eprintln!("[signal] app message unknown kind len={len}");
                    continue;
                }
                // Every kind is gated pre-auth, files/desktop included;
                // the registry lookup below is the second line of defence
                // (it only holds authenticated peers' channels).
                let gated = outbound_gated(ls.authenticated(), &kind);
                let dc = if gated {
                    None
                } else {
                    shared.channels.lock().await.get(&kind).cloned()
                };
                // Consume a pending peer switch before this frame can be
                // delivered to the newly promoted events channel: the flag
                // is armed before that channel enters the registry, so a
                // lookup that already found it must not skip the reset.
                if kind == "events" && shared.take_events_reset() {
                    ls.event_reset_pending = true;
                }
                let mut handled = false;
                if let Some(dc) = &dc {
                    if dc.ready_state() == RTCDataChannelState::Open {
                        let sent = match &payload {
                            Payload::Text(text) => {
                                if debug_frames() {
                                    eprintln!("[signal] app-out kind={kind} {}", redact_secrets(text).chars().take(600).collect::<String>());
                                }
                                send_text_with_event_reset(
                                    dc,
                                    &kind,
                                    text,
                                    &mut ls.event_reset_pending,
                                )
                                .await
                            }
                            Payload::Binary(bytes) => send_app_binary(dc, bytes).await,
                        };
                        match sent {
                            Ok(()) => handled = true,
                            Err(SendFail::TooLarge) => {
                                // The caller already reported the protocol
                                // size error; never queue it for later.
                                handled = true;
                                eprintln!("[signal] app message too large kind={kind} len={len}");
                            }
                            Err(SendFail::Io) => {
                                eprintln!("[signal] channel send failed kind={kind} len={len}");
                            }
                        }
                    }
                }
                let text = match payload {
                    Payload::Text(text) => text,
                    // Binary frames are never queued: pre-auth they are
                    // dropped here, post-auth a failed send is final and
                    // the client retries the transfer.
                    Payload::Binary(_) => {
                        if !handled {
                            eprintln!("[signal] binary frame dropped kind={kind} len={len}");
                        }
                        continue;
                    }
                };
                if !handled {
                    while !pending.is_empty()
                        && (pending.len() >= MAX_PENDING_MESSAGES
                            || pending_bytes + text.len() > MAX_PENDING_BYTES)
                    {
                        if let Some((_, dropped)) = pending.pop_front() {
                            pending_bytes = pending_bytes.saturating_sub(dropped.len());
                            eprintln!(
                                "[signal] pending queue overflow dropped len={}",
                                dropped.len()
                            );
                        }
                    }
                    if pending.len() < MAX_PENDING_MESSAGES
                        && pending_bytes + text.len() <= MAX_PENDING_BYTES
                    {
                        pending_bytes += text.len();
                        pending.push_back((kind, text));
                    } else {
                        eprintln!(
                            "[signal] app message dropped kind={} len={}",
                            kind,
                            text.len()
                        );
                    }
                }
            }
            maybe_ev = internal_rx.recv() => {
                let Some(ev) = maybe_ev else {
                    eprintln!("[signal] internal channel closed");
                    break 'outer;
                };
                match ev {
                    InternalEvent::Authenticated(session_id) => {
                        ls.note_authenticated(session_id);
                        for kind in CHANNEL_KINDS {
                            flush_pending(&shared, &mut pending, &mut pending_bytes, kind, &mut ls.event_reset_pending).await;
                        }
                    }
                    InternalEvent::PeerClosed(session_id) => {
                        if ls.note_peer_closed(&session_id) {
                            // Queued rpc responses belong to the dead peer;
                            // never deliver them to the next one.
                            drop_pending_kind(&mut pending, &mut pending_bytes, "rpc");
                            ls.event_reset_pending = true;
                        }
                    }
                    InternalEvent::ChannelBound(_kind) => {
                        // Only authenticated peers' channels are promoted,
                        // so a bind never resets authentication state; an
                        // unauthenticated peer cannot disturb a live one.
                    }
                    InternalEvent::WriterGone => {
                        eprintln!("[signal] websocket writer ended; closing socket");
                        exit_error = Some(anyhow!("signal websocket send failed"));
                        break 'outer;
                    }
                    InternalEvent::ChannelOpen(kind) => {
                        // Pre-auth flush poisons the handshake: the client decodes
                        // every pre-auth rpc frame as an auth frame and fails the
                        // peer. Queued frames go out on Authenticated instead.
                        if ls.authenticated() {
                            flush_pending(&shared, &mut pending, &mut pending_bytes, &kind, &mut ls.event_reset_pending).await;
                        }
                    }
                    InternalEvent::ChannelClosed(kind, was_outbound) => {
                        // Only the outbound registry's current events
                        // channel closing forces a resync; a stale or
                        // quarantined channel must not reset the live
                        // peer's event stream.
                        if kind == "events" && was_outbound {
                            ls.event_reset_pending = true;
                        }
                    }
                    InternalEvent::ConnectionGone(id, uid) => {
                        // take_connection_if releases the map lock before
                        // the teardown, which takes it again, and ignores
                        // stale events from a replaced connection.
                        if let Some(state) = take_connection_if(&connections, &id, uid).await {
                            close_and_forget(&state, &shared, &connections).await;
                        }
                        // Rpc-pending purge and event resync happen on
                        // PeerClosed, so an unauthenticated peer dying
                        // cannot disturb an authenticated session.
                    }
                }
            }
            _ = tokio::time::sleep(Duration::from_secs(1)) => {
                let now = Instant::now();
                // No ready within the deadline after the hello: the socket
                // is half-open; restart the connection cycle instead of
                // hanging forever.
                if ready_at.is_none() && ready_deadline_expired(Some(hello_at), now) {
                    eprintln!("[signal] ready deadline exceeded; closing socket");
                    exit_error = Some(anyhow!("signal ready deadline exceeded"));
                    break 'outer;
                }
                // Periodically probe liveness (and refresh TURN) once
                // ready: the server answers with ready/turn-refresh.
                if ready_at.is_some()
                    && now.duration_since(last_turn_refresh) >= TURN_REFRESH_INTERVAL
                {
                    last_turn_refresh = now;
                    let probe = json!({
                        "type": "turn-refresh",
                        "version": 1,
                        "connectionId": null,
                    });
                    send_signal(&shared, probe);
                    eprintln!("[signal] turn-refresh probe sent");
                }
            }
        }
    }

    let states: Vec<Arc<ConnState>> = connections.lock().await.values().cloned().collect();
    for state in &states {
        close_connection(state, &shared).await;
    }
    writer.abort();
    reader.abort();

    // Pace the caller-side reconnect: exponential backoff with jitter, or
    // the 60 s hold when the server rate-limited us. The attempt counter is
    // per connection cycle (a fresh run gets a fresh ticket anyway), so a
    // single jittered step of the sequence is all one run can apply.
    static SIGNAL_RECONNECT_ATTEMPT: std::sync::atomic::AtomicU32 =
        std::sync::atomic::AtomicU32::new(0);
    let random = {
        let seed = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_nanos() as u64)
            .unwrap_or(0)
            ^ ((std::process::id() as u64) << 32);
        let mixed = seed ^ seed.wrapping_mul(0x9E37_79B9_7F4A_7C15);
        (mixed % 1000) as f64 / 1000.0
    };
    let attempt = if ready_at.is_some() {
        // A connection that reached ready resets the ladder.
        SIGNAL_RECONNECT_ATTEMPT.store(0, Ordering::SeqCst);
        0
    } else {
        SIGNAL_RECONNECT_ATTEMPT.fetch_add(1, Ordering::SeqCst)
    };
    let delay = reconnect_delay(attempt, rate_limited, random);
    eprintln!(
        "[signal] reconnect pacing secs={}",
        delay.as_secs_f64().round()
    );
    tokio::time::sleep(delay).await;

    match exit_error {
        Some(e) => Err(e),
        None => Ok(()),
    }
}

// ---------------------------------------------------------------------------
// Tests (pure logic: framing, fingerprints, auth transcript)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;

    fn frame(message_id: u32, total: usize, offset: usize, typ: u8, chunk: &[u8]) -> Vec<u8> {
        let mut out = Vec::with_capacity(FRAME_HEADER_BYTES + chunk.len());
        out.extend_from_slice(&FRAME_MAGIC.to_be_bytes());
        out.extend_from_slice(&message_id.to_be_bytes());
        out.extend_from_slice(&(total as u32).to_be_bytes());
        out.extend_from_slice(&(offset as u32).to_be_bytes());
        out.push(typ);
        out.extend_from_slice(chunk);
        out
    }

    #[test]
    fn single_chunk_text_frame_decodes() {
        let mut decoder = FrameDecoder::default();
        let data = frame(7, 5, 0, FRAME_TYPE_TEXT, b"hello");
        match decoder.push(&data) {
            Ok(Some(Decoded::Text(text))) => assert_eq!(text, "hello"),
            other => panic!("expected text, got {:?}", other.is_ok()),
        }
    }

    #[test]
    fn multi_chunk_text_frame_reassembles_in_order() {
        let mut decoder = FrameDecoder::default();
        assert!(matches!(
            decoder.push(&frame(1, 6, 0, FRAME_TYPE_TEXT, b"abc")),
            Ok(None)
        ));
        match decoder.push(&frame(1, 6, 3, FRAME_TYPE_TEXT, b"def")) {
            Ok(Some(Decoded::Text(text))) => assert_eq!(text, "abcdef"),
            _ => panic!("expected reassembled text"),
        }
        // Assembly is gone after completion: the same id can be reused.
        assert!(
            matches!(decoder.push(&frame(1, 2, 0, FRAME_TYPE_TEXT, b"ok")), Ok(Some(Decoded::Text(t))) if t == "ok")
        );
    }

    #[test]
    fn out_of_order_and_duplicate_chunks_fail_closed() {
        let mut decoder = FrameDecoder::default();
        assert!(decoder
            .push(&frame(2, 6, 0, FRAME_TYPE_TEXT, b"abc"))
            .is_ok());
        // offset 4 != received 3 -> protocol error and assembly dropped
        assert!(decoder
            .push(&frame(2, 6, 4, FRAME_TYPE_TEXT, b"xx"))
            .is_err());
        // the dropped assembly must not accept the remainder later
        assert!(decoder
            .push(&frame(2, 6, 3, FRAME_TYPE_TEXT, b"def"))
            .is_err());
    }

    #[test]
    fn malformed_frames_are_rejected() {
        let mut decoder = FrameDecoder::default();
        assert!(decoder.push(b"short").is_err());
        let mut bad_magic = frame(0, 1, 0, FRAME_TYPE_TEXT, b"a");
        bad_magic[0] ^= 0xFF;
        assert!(decoder.push(&bad_magic).is_err());
        // unknown payload type
        assert!(decoder.push(&frame(3, 1, 0, 9, b"a")).is_err());
        // offset beyond total
        assert!(decoder
            .push(&frame(4, 2, 5, FRAME_TYPE_TEXT, b"a"))
            .is_err());
        // declared total above the 2 MiB cap
        assert!(decoder
            .push(&frame(5, MAX_PAYLOAD_BYTES + 1, 0, FRAME_TYPE_TEXT, b"a"))
            .is_err());
        // empty chunk for a non-empty message
        assert!(decoder.push(&frame(6, 4, 0, FRAME_TYPE_TEXT, b"")).is_err());
    }

    #[test]
    fn binary_payload_reports_its_size() {
        let mut decoder = FrameDecoder::default();
        match decoder.push(&frame(9, 4, 0, FRAME_TYPE_BINARY, b"bin!")) {
            Ok(Some(Decoded::Binary(bytes))) => assert_eq!(bytes, b"bin!"),
            _ => panic!("expected binary"),
        }
    }

    #[test]
    fn sdp_fingerprint_is_normalized_uppercase() {
        let sdp = "v=0\r\na=fingerprint:sha-256 ab:cd:ef:01\r\na=setup:actpass\r\n";
        assert_eq!(sdp_fingerprint(sdp).as_deref(), Some("AB:CD:EF:01"));
        assert_eq!(sdp_fingerprint("v=0\r\n"), None);
    }

    #[test]
    fn auth_transcript_matches_the_client_byte_for_byte() {
        let transcript = auth_transcript(
            "host-1",
            "sess-1",
            "ticket.jwt",
            "CLIENT-KEY",
            "nonce-c",
            "nonce-h",
            "FP-C",
            "FP-H",
        )
        .expect("transcript");
        assert_eq!(
            transcript,
            r#"["openbot-team-v2-auth","host-1","sess-1","ticket.jwt","CLIENT-KEY","nonce-c","nonce-h","FP-C","FP-H"]"#
        );
    }

    #[test]
    fn client_key_accepts_spki_pem_and_raw_base64url() {
        use base64::engine::general_purpose::URL_SAFE_NO_PAD as B64URL;
        use ed25519_dalek::pkcs8::EncodePublicKey;

        let signing = SigningKey::from_bytes(&[7u8; 32]);
        let pem = signing
            .verifying_key()
            .to_public_key_pem(Default::default())
            .unwrap();
        let from_pem = client_verifying_key(&pem).expect("pem");
        assert_eq!(from_pem, signing.verifying_key());

        let raw = B64URL.encode(signing.verifying_key().to_bytes());
        let from_raw = client_verifying_key(&raw).expect("raw");
        assert_eq!(from_raw, signing.verifying_key());

        assert!(client_verifying_key("not-a-key").is_none());
    }

    #[test]
    fn base64url_text_bounds_are_enforced() {
        let thirty_two = random_b64url_32().expect("random");
        assert!(is_b64url_text(&thirty_two, 32, 64));
        assert!(!is_b64url_text("short", 8, 64));
        assert!(!is_b64url_text("has spaces in it", 4, 64));
        assert!(!is_b64url_text(&"a".repeat(70), 32, 64));
    }

    #[test]
    fn ice_servers_are_sanitized_to_stun_turn_only() {
        let parsed = parse_ice_servers(&json!({
            "iceServers": [
                {"urls": ["stun:stun.example:3478"]},
                {"urls": "turn:turn.example:3478", "username": "u", "credential": "c"},
                {"urls": ["http://evil.example"]},
            ]
        }));
        assert_eq!(parsed.len(), 3, "parse keeps every URL list");
        let clean = sanitize_ice_servers(&parsed);
        assert_eq!(clean.len(), 2, "sanitize drops non-stun/turn URLs");
        assert!(clean[0].urls[0].starts_with("stun:"));
        assert!(clean[1].urls[0].starts_with("turn:"));

        // a TURN server without credentials cannot authenticate: dropped
        let no_creds =
            parse_ice_servers(&json!({"iceServers": [{"urls": "turn:relay.example:3478"}]}));
        assert!(sanitize_ice_servers(&no_creds).is_empty());
    }

    #[test]
    fn backoff_sequence_grows_and_is_capped() {
        let ceilings: Vec<Duration> = (0..=8).map(backoff_ceiling).collect();
        assert_eq!(ceilings[0], Duration::from_secs(1));
        assert!(ceilings.windows(2).all(|w| w[1] >= w[0]));
        assert_eq!(*ceilings.last().unwrap(), BACKOFF_MAX);
        assert_eq!(backoff_ceiling(100), BACKOFF_MAX);
        // jitter stays inside ±20% of the ceiling
        for attempt in 0..=6 {
            let ceiling = backoff_ceiling(attempt).as_secs_f64();
            for random in [0.0, 0.5, 0.999] {
                let delay = reconnect_delay(attempt, false, random).as_secs_f64();
                assert!((0.8 * ceiling..=1.2 * ceiling).contains(&delay));
            }
        }
    }

    #[test]
    fn rate_limited_close_holds_sixty_seconds() {
        assert!(is_rate_limited_close(1008));
        assert!(!is_rate_limited_close(1000));
        assert_eq!(reconnect_delay(9, true, 0.5), RATE_LIMIT_HOLD);
        assert_eq!(RATE_LIMIT_HOLD, Duration::from_secs(60));
    }

    #[test]
    fn event_frame_sequence_only_matches_sequenced_event_frames() {
        assert_eq!(
            event_frame_sequence(r#"{"version":2,"type":"event","sequence":5,"payload":{}}"#),
            Some(5)
        );
        assert_eq!(
            event_frame_sequence(r#"{"version":2,"type":"event-reset","nextSequence":5}"#),
            None,
            "reset frames carry no sequence of their own"
        );
        assert_eq!(
            event_frame_sequence(r#"{"version":2,"type":"event"}"#),
            None
        );
        assert_eq!(event_frame_sequence("not json"), None);
    }

    #[test]
    fn drop_pending_kind_keeps_other_kinds_and_refunds_bytes() {
        let mut pending: VecDeque<(String, String)> = VecDeque::from([
            ("rpc".to_string(), "aaaa".to_string()),
            ("events".to_string(), "bb".to_string()),
            ("rpc".to_string(), "cc".to_string()),
        ]);
        let mut pending_bytes = 8usize;
        drop_pending_kind(&mut pending, &mut pending_bytes, "rpc");
        assert_eq!(pending.len(), 1);
        assert_eq!(pending[0].0, "events");
        assert_eq!(pending_bytes, 2);
    }

    #[test]
    fn ready_deadline_expires_without_ready() {
        let hello_at = Instant::now();
        assert!(!ready_deadline_expired(Some(hello_at), hello_at));
        assert!(!ready_deadline_expired(
            Some(hello_at),
            hello_at + READY_DEADLINE - Duration::from_secs(1)
        ));
        assert!(ready_deadline_expired(
            Some(hello_at),
            hello_at + READY_DEADLINE
        ));
        // disarmed (ready already received) never expires
        assert!(!ready_deadline_expired(
            None,
            hello_at + Duration::from_secs(600)
        ));
    }

    #[test]
    fn session_loss_is_terminal_and_transient_errors_are_not() {
        // docs/rust-remote-protocol.md §1.5: these three end the socket.
        assert!(signal_error_is_terminal("permission_denied"));
        assert!(signal_error_is_terminal("session_revoked"));
        assert!(signal_error_is_terminal("authentication_required"));
        // Transient: they only change the reconnect delay.
        assert!(!signal_error_is_terminal("host_busy"));
        assert!(!signal_error_is_terminal("rate_limited"));
        assert!(!signal_error_is_terminal("unknown"));
    }
    async fn test_shared() -> (
        Shared,
        mpsc::Receiver<(String, Payload)>,
        mpsc::Receiver<InternalEvent>,
        mpsc::Receiver<SignalEvent>,
    ) {
        let (signal_tx, _signal_rx) = mpsc::channel::<String>(SIGNAL_TX_CAPACITY);
        let (to_app, to_app_rx) = mpsc::channel(4);
        let (internal_tx, internal_rx) = mpsc::channel::<InternalEvent>(INTERNAL_TX_CAPACITY);
        let (events_tx, events_rx) = mpsc::channel::<SignalEvent>(16);
        let shared = Shared {
            signal_tx,
            to_app,
            internal_tx,
            events_tx: Some(events_tx),
            auth_host_id: "host-1".to_string(),
            auth_secret_pem: String::new(),
            auth_api_url: String::new(),
            channels: Arc::new(Mutex::new(HashMap::new())),
            events_reset_requested: Arc::new(AtomicBool::new(false)),
        };
        (shared, to_app_rx, internal_rx, events_rx)
    }

    async fn registry_with_connection(
        shared: &Shared,
        connection_id: &str,
        session_id: &str,
    ) -> (
        API,
        Arc<Mutex<HashMap<String, Arc<ConnState>>>>,
        Arc<ConnState>,
    ) {
        let api = APIBuilder::new().build();
        let connections: Arc<Mutex<HashMap<String, Arc<ConnState>>>> =
            Arc::new(Mutex::new(HashMap::new()));
        let state = get_or_create_connection(
            &api,
            &connections,
            shared,
            &[],
            connection_id,
            Some(session_id.to_string()),
            None,
            None,
            None,
            None,
        )
        .await
        .expect("create connection");
        (api, connections, state)
    }

    #[tokio::test]
    async fn events_reset_flag_is_consumed_once() {
        // A peer switch arms the flag before the new events channel enters
        // the registry; the next frame/flush consumes it exactly once.
        let (shared, _to_app_rx, _internal_rx, _events_rx) = test_shared().await;
        assert!(!shared.take_events_reset());
        shared.request_events_reset();
        assert!(shared.take_events_reset());
        assert!(!shared.take_events_reset());
    }

    #[tokio::test]
    async fn resumed_peer_ready_rekeys_connection_by_session() {
        let (shared, _to_app_rx, _internal_rx, _events_rx) = test_shared().await;
        let (_api, connections, original) =
            registry_with_connection(&shared, "conn-old", "sess-1").await;
        assert_eq!(connections.lock().await.len(), 1);

        let (rekeyed, displaced) = rekey_connection_by_session(&connections, "sess-1", "conn-new")
            .await
            .expect("live session re-keys");
        assert!(displaced.is_none(), "nothing else held the new id");
        assert!(Arc::ptr_eq(&rekeyed, &original), "same live connection");

        let guard = connections.lock().await;
        assert_eq!(guard.len(), 1, "resume must not duplicate the connection");
        assert!(guard.contains_key("conn-new"), "stored under the new id");
        assert!(!guard.contains_key("conn-old"), "old key is gone");
        assert_eq!(rekeyed.id.lock().await.as_str(), "conn-new");
        assert_eq!(rekeyed.session_id.as_deref(), Some("sess-1"));
    }

    #[tokio::test]
    async fn peer_ready_without_resume_creates_a_new_connection() {
        let (shared, _to_app_rx, _internal_rx, _events_rx) = test_shared().await;
        let (api, connections, first) = registry_with_connection(&shared, "conn-1", "sess-1").await;

        // Non-resumed `peer-ready` for a new attach: the branch closes the
        // displaced same-id connection and `get_or_create_connection`
        // always builds a fresh `ConnState` (never reuses by session).
        let second = get_or_create_connection(
            &api,
            &connections,
            &shared,
            &[],
            "conn-2",
            Some("sess-1".to_string()),
            None,
            None,
            None,
            None,
        )
        .await
        .expect("create second connection");
        assert!(!Arc::ptr_eq(&second, &first), "a new connection object");
        assert_eq!(second.id.lock().await.as_str(), "conn-2");
        assert!(connections.lock().await.contains_key("conn-2"));
    }

    #[tokio::test]
    async fn rekey_without_live_session_is_a_noop() {
        let (shared, _to_app_rx, _internal_rx, _events_rx) = test_shared().await;
        let (_api, connections, _state) =
            registry_with_connection(&shared, "conn-1", "sess-1").await;
        assert!(
            rekey_connection_by_session(&connections, "sess-other", "conn-2")
                .await
                .is_none()
        );
        let guard = connections.lock().await;
        assert_eq!(guard.len(), 1);
        assert!(guard.contains_key("conn-1"));
    }

    #[test]
    fn wire_debug_requires_explicit_opt_in() {
        for value in [None, Some(""), Some("0"), Some("false")] {
            assert!(!frame_debug_enabled(value));
        }
        assert!(frame_debug_enabled(Some("1")));
    }

    #[test]
    fn redact_secrets_masks_credential_values() {
        let redacted =
            redact_secrets(r#"{"op":"x","config":{"apiKey":"sk-live-123","token":"abc"},"n":1}"#);
        assert!(redacted.contains("\"apiKey\":\"***\""));
        assert!(redacted.contains("\"token\":\"***\""));
        assert!(redacted.contains("\"n\":1"));
        assert!(!redacted.contains("sk-live-123"));
        assert!(!redacted.contains("abc"));
    }

    #[test]
    fn redact_secrets_masks_mcp_pair_values() {
        let redacted = redact_secrets(
            r#"{"env":[{"key":"API_TOKEN","value":"sk-live-123"},{"key":"PLAIN","value":"keep-me"}],"headers":[{"key":"Authorization","value":"Bearer abc"}]}"#,
        );
        assert!(!redacted.contains("sk-live-123"), "{redacted}");
        assert!(!redacted.contains("Bearer abc"), "{redacted}");
        assert!(redacted.contains("keep-me"), "{redacted}");
    }

    #[test]
    fn redact_secrets_leaves_plain_values_and_non_json_alone() {
        assert_eq!(redact_secrets("not json"), "not json");
        let redacted = redact_secrets(r#"{"name":"openbot","count":3}"#);
        assert!(redacted.contains("\"name\":\"openbot\""));
        assert!(redacted.contains("\"count\":3"));
    }

    #[test]
    fn pre_auth_gate_covers_every_channel_kind() {
        for kind in CHANNEL_KINDS {
            assert!(outbound_gated(false, kind), "{kind} must be gated pre-auth");
            assert!(!outbound_gated(true, kind), "{kind} flows after auth");
        }
        assert!(!outbound_gated(false, "unknown"));
        // Only a completed handshake promotes a bind into the registry.
        assert!(!bind_promotes(AuthPhase::AwaitingInit));
        assert!(!bind_promotes(AuthPhase::AwaitingComplete));
        assert!(!bind_promotes(AuthPhase::Failed));
        assert!(bind_promotes(AuthPhase::Authenticated));
    }

    #[tokio::test]
    async fn pre_auth_frames_on_files_and_desktop_are_dropped() {
        let (shared, mut to_app_rx, _internal_rx, _events_rx) = test_shared().await;
        let (_api, _connections, state) =
            registry_with_connection(&shared, "conn-1", "sess-1").await;
        // state is AwaitingInit: nothing may reach the app, any kind.
        for kind in ["events", "files", "desktop"] {
            route_binary(
                kind.to_string(),
                vec![1, 2, 3],
                Arc::clone(&state),
                shared.clone(),
            )
            .await;
        }
        assert!(to_app_rx.try_recv().is_err(), "pre-auth binary delivered");
        // After authentication the same frames flow.
        state.auth.lock().await.phase = AuthPhase::Authenticated;
        route_binary(
            "files".to_string(),
            vec![1, 2, 3],
            Arc::clone(&state),
            shared.clone(),
        )
        .await;
        match to_app_rx.try_recv() {
            Ok((kind, Payload::Binary(bytes))) => {
                assert_eq!(kind, "files");
                assert_eq!(bytes, vec![1, 2, 3]);
            }
            other => panic!("expected files binary, got {other:?}"),
        }
    }

    #[tokio::test]
    async fn peer_closed_fires_once_and_only_after_authentication() {
        let (shared, _to_app_rx, mut internal_rx, mut events_rx) = test_shared().await;
        let (_api, _connections, state) =
            registry_with_connection(&shared, "conn-1", "sess-1").await;
        // Unauthenticated peer: no event, however it dies.
        emit_peer_closed(&state, &shared);
        assert!(events_rx.try_recv().is_err());
        assert!(internal_rx.try_recv().is_err());
        // Authenticated peer: exactly one PeerClosed, keyed by session.
        state.counted_authenticated.store(true, Ordering::SeqCst);
        emit_peer_closed(&state, &shared);
        emit_peer_closed(&state, &shared);
        match events_rx.try_recv() {
            Ok(SignalEvent::PeerClosed { session_id }) => assert_eq!(session_id, "sess-1"),
            other => panic!("expected PeerClosed, got {other:?}"),
        }
        assert!(events_rx.try_recv().is_err(), "duplicate PeerClosed");
        assert!(matches!(
            internal_rx.try_recv(),
            Ok(InternalEvent::PeerClosed(ref id)) if id == "sess-1"
        ));
    }

    #[test]
    fn only_the_ready_frame_is_a_ready_frame() {
        assert!(is_ready_frame(Some(
            &json!({"version": 1, "type": "ready"})
        )));
        assert!(is_ready_frame(Some(
            &json!({"version": 1, "type": "ready", "connectionId": "c-1"})
        )));
        assert!(!is_ready_frame(Some(
            &json!({"version": 1, "type": "hello"})
        )));
        assert!(!is_ready_frame(Some(
            &json!({"version": 1, "type": "turn-refresh"})
        )));
        assert!(!is_ready_frame(Some(&json!({"version": 1}))));
        assert!(!is_ready_frame(None));
    }

    #[test]
    fn auth_api_url_requires_https_except_loopback() {
        assert!(auth_api_url_allowed("https://api.openbot.run"));
        assert!(auth_api_url_allowed("http://127.0.0.1:8791"));
        assert!(auth_api_url_allowed("http://localhost:8791"));
        assert!(auth_api_url_allowed("http://[::1]:8791"));
        assert!(!auth_api_url_allowed("http://api.openbot.run"));
        assert!(!auth_api_url_allowed("http://192.168.1.10:8791"));
        assert!(!auth_api_url_allowed("http://localhost.evil.example"));
        assert!(!auth_api_url_allowed("ftp://127.0.0.1"));
        assert!(!auth_api_url_allowed("not a url"));
        assert!(!auth_api_url_allowed(""));
    }

    #[test]
    fn jwks_cache_is_per_kid_with_ttl_and_fetch_gap() {
        let api = "https://api.example";
        let jwks = json!({"keys": [
            {"kid": "k1", "x": "x1", "y": "y1"},
            {"kid": "k2", "x": "x2", "y": "y2"},
            {"kid": "broken"},
        ]});
        let t0 = Instant::now();
        let mut cache = JwksCache::default();
        assert!(cache.may_fetch(api, t0), "first fetch allowed");
        cache.store(api, &jwks, t0);
        // N verifications, one fetch: hits served from cache, per kid.
        for _ in 0..5 {
            assert_eq!(
                cache.lookup(api, "k1", t0),
                Some(("x1".to_string(), "y1".to_string()))
            );
        }
        assert_eq!(
            cache.lookup(api, "k2", t0),
            Some(("x2".to_string(), "y2".to_string()))
        );
        assert_eq!(cache.lookup(api, "unknown", t0), None);
        assert_eq!(cache.lookup("https://other.example", "k1", t0), None);
        // Bogus-kid refetch suppressed inside the gap, allowed after it.
        assert!(!cache.may_fetch(api, t0 + Duration::from_secs(1)));
        assert!(cache.may_fetch(api, t0 + JWKS_MIN_FETCH_GAP));
        // Entries expire at the TTL.
        assert!(cache
            .lookup(api, "k1", t0 + JWKS_CACHE_TTL - Duration::from_secs(1))
            .is_some());
        assert_eq!(cache.lookup(api, "k1", t0 + JWKS_CACHE_TTL), None);
    }

    #[test]
    fn ticket_validation_sets_issuer_only_when_configured() {
        let plain = ticket_validation(None);
        assert!(plain.iss.is_none());
        let with_issuer = ticket_validation(Some("https://api.openbot.run"));
        assert!(with_issuer
            .iss
            .as_ref()
            .is_some_and(|iss| iss.contains("https://api.openbot.run")));
    }

    #[test]
    fn bounded_signal_queue_drops_newest_instead_of_growing() {
        let (signal_tx, mut signal_rx) = mpsc::channel::<String>(1);
        let (to_app, _to_app_rx) = mpsc::channel(1);
        let (internal_tx, _internal_rx) = mpsc::channel::<InternalEvent>(1);
        let shared = Shared {
            signal_tx,
            to_app,
            internal_tx,
            events_tx: None,
            auth_host_id: String::new(),
            auth_secret_pem: String::new(),
            auth_api_url: String::new(),
            channels: Arc::new(Mutex::new(HashMap::new())),
            events_reset_requested: Arc::new(AtomicBool::new(false)),
        };
        send_signal(&shared, json!({"type": "answer"}));
        // Queue full: dropped + logged, never blocks, never grows.
        send_signal(&shared, json!({"type": "ice-candidate"}));
        assert!(signal_rx.try_recv().is_ok());
        assert!(signal_rx.try_recv().is_err(), "overflow frame was queued");
    }

    #[test]
    fn closing_one_peer_does_not_deauthenticate_the_other() {
        let mut ls = LoopState {
            ice_servers: Vec::new(),
            authenticated_sessions: HashMap::new(),
            event_reset_pending: true,
        };
        ls.note_authenticated("sess-1".to_string());
        ls.note_authenticated("sess-1".to_string());
        ls.note_authenticated("sess-2".to_string());
        assert!(ls.authenticated());
        assert!(!ls.note_peer_closed("sess-1"), "twin connection remains");
        assert!(ls.authenticated());
        assert!(!ls.note_peer_closed("sess-1"), "sess-2 remains");
        assert!(ls.note_peer_closed("sess-2"), "last peer gone");
        assert!(!ls.authenticated());
        // A duplicate close for an unknown session is a no-op.
        assert!(ls.note_peer_closed("sess-2"));
    }

    #[test]
    fn pending_ice_buffers_are_bounded() {
        let mut buf: Vec<u32> = Vec::new();
        for i in 0..MAX_PENDING_ICE as u32 {
            assert!(push_bounded(&mut buf, MAX_PENDING_ICE, i));
        }
        assert!(!push_bounded(&mut buf, MAX_PENDING_ICE, 999));
        assert_eq!(buf.len(), MAX_PENDING_ICE);
    }

    #[test]
    fn stale_connection_gone_never_matches_its_successor() {
        assert!(connection_gone_matches(7, 7));
        assert!(!connection_gone_matches(8, 7), "replaced connection");
    }

    #[test]
    fn ice_server_lists_are_capped() {
        let servers: Vec<Value> = (0..64)
            .map(|i| {
                json!({"urls": (0..64).map(|j| format!("stun:s{i}-{j}.example")).collect::<Vec<_>>()})
            })
            .collect();
        let parsed = parse_ice_servers(&json!({"iceServers": servers}));
        assert_eq!(parsed.len(), MAX_ICE_SERVERS);
        assert!(parsed
            .iter()
            .all(|server| server.urls.len() <= MAX_ICE_URLS_PER_SERVER));
        assert!(sanitize_ice_servers(&parsed).len() <= MAX_ICE_SERVERS);
    }

    /// Loop-level integration of the ordered inbound queue: frames are
    /// handled strictly in enqueue order even when an early frame's
    /// handler is slow (the auth-before-next-frame guarantee), overflow
    /// drops instead of growing, and closing the connection ends the
    /// consumer so no forwarder leaks into the next reconnect.
    #[tokio::test]
    async fn inbound_queue_preserves_order_bounds_and_stops_on_close() {
        let (tx, rx) = mpsc::channel::<u32>(4);
        // Fill before the consumer starts so the overflow check is exact.
        for item in 0..4 {
            tx.try_send(item).expect("within capacity");
        }
        assert!(tx.try_send(99).is_err(), "overflow must drop, not grow");
        let closed = Arc::new(AtomicBool::new(false));
        let seen = Arc::new(Mutex::new(Vec::new()));
        let consumer = {
            let closed = Arc::clone(&closed);
            let seen = Arc::clone(&seen);
            tokio::spawn(drain_inbound(rx, closed, move |item: u32| {
                let seen = Arc::clone(&seen);
                async move {
                    if item == 0 {
                        tokio::time::sleep(Duration::from_millis(50)).await;
                    }
                    seen.lock().await.push(item);
                }
            }))
        };
        tokio::time::sleep(Duration::from_millis(150)).await;
        assert_eq!(*seen.lock().await, vec![0, 1, 2, 3], "callback order kept");
        closed.store(true, Ordering::SeqCst);
        tokio::time::timeout(Duration::from_secs(2), consumer)
            .await
            .expect("consumer exits on close")
            .expect("consumer did not panic");
    }
}
