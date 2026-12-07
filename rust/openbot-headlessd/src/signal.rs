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
//! `docs/rust-remote-protocol.md`) before any RPC frame is released to the app:
//! ticket claims are cross-checked against the Signal `peer-ready`, the client's
//! proof of possession is verified, and only after `auth-complete` are
//! rpc/events frames delivered (outgoing rpc/events are queued until then).
//!
//! Logging: only `[signal]`-prefixed lines with message types, states and sizes.
//! Never payloads, the ticket, SDP bodies or ICE candidate strings.

use std::collections::{HashMap, HashSet, VecDeque};
use std::io::Read as _;
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::Arc;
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

use webrtc::api::{API, APIBuilder};
use webrtc::data_channel::data_channel_message::DataChannelMessage;
use webrtc::data_channel::data_channel_state::RTCDataChannelState;
use webrtc::data_channel::RTCDataChannel;
use webrtc::ice_transport::ice_candidate::{RTCIceCandidate, RTCIceCandidateInit};
use webrtc::ice_transport::ice_credential_type::RTCIceCredentialType;
use webrtc::ice_transport::ice_server::RTCIceServer;
use webrtc::peer_connection::configuration::RTCConfiguration;
use webrtc::peer_connection::offer_answer_options::RTCOfferOptions;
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

/// App-facing transport endpoints handed to [`run`].
pub struct Transport {
    /// Text received from the phone: `(channel, text)`.
    pub to_app: tokio::sync::mpsc::Sender<(String, String)>,
    /// Text the app wants sent to the phone: `(channel, text)`.
    pub from_app: tokio::sync::mpsc::Receiver<(String, String)>,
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

#[derive(Clone)]
struct Shared {
    signal_tx: mpsc::UnboundedSender<String>,
    to_app: mpsc::Sender<(String, String)>,
    internal_tx: mpsc::UnboundedSender<InternalEvent>,
    auth_host_id: String,
    auth_secret_pem: String,
    auth_api_url: String,
    /// Live data channels by kind (last bound wins; the app surface has no
    /// connection id, so outbound text goes to the most recent peer).
    channels: Arc<Mutex<HashMap<String, Arc<RTCDataChannel>>>>,
}

enum InternalEvent {
    ChannelBound(String),
    ChannelOpen(String),
    ChannelClosed(String),
    ConnectionGone(String),
    Authenticated,
    AuthFailed,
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
    pc: RTCPeerConnection,
    id: String,
    session_id: Option<String>,
    peer_user_id: Option<String>,
    peer_membership_id: Option<String>,
    peer_role: Option<String>,
    peer_session_expires_at_ms: Option<u64>,
    local_fp: Mutex<Option<String>>,
    remote_fp: Mutex<Option<String>>,
    auth: Mutex<AuthInner>,
    answer_sent: AtomicBool,
    remote_set: AtomicBool,
    /// Local candidates gathered before the answer went out (the peer cannot
    /// take candidates before it applied the answer; the TS bridge holds them
    /// the same way).
    pending_local: Mutex<Vec<RTCIceCandidateInit>>,
    /// Remote candidates heard before `set_remote_description`.
    pending_remote: Mutex<Vec<RTCIceCandidateInit>>,
    channels: Mutex<HashMap<String, Arc<RTCDataChannel>>>,
}

struct LoopState {
    ice_servers: Vec<RTCIceServer>,
    bound_kinds: HashSet<String>,
    ever_bound: bool,
    authenticated: bool,
}

impl LoopState {
    fn channels_done(&self) -> bool {
        self.ever_bound && self.bound_kinds.is_empty()
    }
}

// ---------------------------------------------------------------------------
// OBW2 incoming frame reassembly (text payloads only are deliverable here)
// ---------------------------------------------------------------------------

enum Decoded {
    Text(String),
    Binary(usize),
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
            if self.assemblies.len() >= MAX_ASSEMBLIES
                || self.buffered + total > MAX_BUFFERED_BYTES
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
            Ok(Some(Decoded::Binary(assembly.buf.len())))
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
    for server in servers {
        let urls: Vec<String> = server
            .urls
            .iter()
            .filter(|u| u.starts_with("stun:") || u.starts_with("turn:"))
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
    for server in servers {
        let urls: Vec<String> = match server.get("urls") {
            Some(Value::String(s)) => vec![s.clone()],
            Some(Value::Array(items)) => items
                .iter()
                .filter_map(Value::as_str)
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
    let _ = shared.signal_tx.send(value.to_string());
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

/// Decode a JWT payload without verifying its signature (the Signal server
/// already authenticated the client; possession of the client key is proven
/// by the auth-init signature). Returns the claims JSON value.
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
    let key = jwks
        .get("keys")?
        .as_array()?
        .iter()
        .find(|k| k.get("kid").and_then(Value::as_str) == Some(kid.as_str()))?;
    let x = key.get("x").and_then(Value::as_str)?;
    let y = key.get("y").and_then(Value::as_str)?;
    let decoding_key = jsonwebtoken::DecodingKey::from_ec_components(x, y).ok()?;
    let mut validation = jsonwebtoken::Validation::new(jsonwebtoken::Algorithm::ES256);
    validation.set_audience(&["openbot-remote"]);
    let data = jsonwebtoken::decode::<Value>(ticket, &decoding_key, &validation).ok()?;
    Some(data.claims)
}

/// The exact auth transcript: `teamProtocolV2AuthenticationTranscript` in
/// `packages/contracts/src/team-protocol/webrtc-framing.ts`, serialized the
/// same way `JSON.stringify` does (compact array, same string escaping for
/// the ASCII alphabets involved). `host_nonce` is `""` for the client's
/// auth-init signature and the generated nonce for the host's auth-ready.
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
        return dc
            .send_text(text.to_string())
            .await
            .map(|_| ())
            .map_err(|_| SendFail::Io);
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
        dc.send(&Bytes::from(frame))
            .await
            .map_err(|_| SendFail::Io)?;
        offset = end;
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
    ls: &mut LoopState,
) {
    ls.authenticated = false;
    let kinds: Vec<String> = state.channels.lock().await.keys().cloned().collect();
    close_connection(state, shared).await;
    connections.lock().await.remove(&state.id);
    for kind in kinds {
        ls.bound_kinds.remove(&kind);
    }
}

// ---------------------------------------------------------------------------
// Peer connection setup and data channel binding
// ---------------------------------------------------------------------------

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
    if let Some(existing) = connections.lock().await.get(connection_id) {
        return Ok(existing.clone());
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
    let state = Arc::new(ConnState {
        pc,
        id: connection_id.to_string(),
        session_id,
        peer_user_id,
        peer_membership_id,
        peer_role,
        peer_session_expires_at_ms,
        local_fp: Mutex::new(None),
        remote_fp: Mutex::new(None),
        auth: Mutex::new(AuthInner::new()),
        answer_sent: AtomicBool::new(false),
        remote_set: AtomicBool::new(false),
        pending_local: Mutex::new(Vec::new()),
        pending_remote: Mutex::new(Vec::new()),
        channels: Mutex::new(HashMap::new()),
    });

    {
        let state = Arc::clone(&state);
        let state_cb = Arc::clone(&state);
        let shared = shared.clone();
        state.pc.on_ice_candidate(Box::new(
            move |candidate: Option<RTCIceCandidate>| {
                let state = Arc::clone(&state_cb);
                let shared = shared.clone();
                Box::pin(async move {
                    if let Some(candidate) = candidate {
                        match candidate.to_json() {
                            Ok(init) => {
                                if state.answer_sent.load(Ordering::SeqCst) {
                                    send_ice_candidate_signal(&shared, &state.id, &init);
                                } else {
                                    state.pending_local.lock().await.push(init);
                                }
                            }
                            Err(_) => {
                                eprintln!("[signal] local ice candidate encode failed");
                            }
                        }
                    }
                })
            },
        ));
    }

    {
        let shared = shared.clone();
        let id = state.id.clone();
        state
            .pc
            .on_peer_connection_state_change(Box::new(move |phase| {
                let internal_tx = shared.internal_tx.clone();
                let id = id.clone();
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
                        let _ = internal_tx.send(InternalEvent::ConnectionGone(id));
                    }
                })
            }));
    }

    {
        let state = Arc::clone(&state);
        let state_cb = Arc::clone(&state);
        let shared = shared.clone();
        state.pc.on_data_channel(Box::new(move |dc: Arc<RTCDataChannel>| {
            let state = Arc::clone(&state_cb);
            let shared = shared.clone();
            Box::pin(async move {
                bind_channel(dc, state, shared).await;
            })
        }));
    }

    connections
        .lock()
        .await
        .insert(connection_id.to_string(), Arc::clone(&state));
    Ok(state)
}

async fn deliver_to_app(shared: &Shared, kind: &str, text: String) {
    if shared
        .to_app
        .send((kind.to_string(), text))
        .await
        .is_err()
    {
        eprintln!("[signal] app channel closed kind={kind}");
    }
}

/// Any auth failure ends the whole connection: log a short static reason
/// (never values), mark the phase failed and tell `run` to return Err.
async fn auth_fail(state: &Arc<ConnState>, shared: &Shared, reason: &'static str) {
    eprintln!("[signal] authentication failed reason={reason}");
    state.auth.lock().await.phase = AuthPhase::Failed;
    let _ = shared.internal_tx.send(InternalEvent::AuthFailed);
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
        && state.session_id.as_deref().map(|s| !s.is_empty()).unwrap_or(false)
        && field("sessionId") == state.session_id.as_deref()
        && state.peer_user_id.as_deref().map(|s| !s.is_empty()).unwrap_or(false)
        && field("userId") == state.peer_user_id.as_deref()
        && state.peer_membership_id.as_deref().map(|s| !s.is_empty()).unwrap_or(false)
        && field("membershipId") == state.peer_membership_id.as_deref()
        && state.peer_role.as_deref().map(|s| !s.is_empty()).unwrap_or(false)
        && field("role") == state.peer_role.as_deref()
        && field("clientPublicKey") == Some(client_public_key.as_str())
        && claim_expires_match
        && state.peer_session_expires_at_ms.map(|exp| exp > now_ms).unwrap_or(false);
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
        .and_then(|b| if b.len() == 64 { Some(b) } else { None })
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
    let host_signature = URL_SAFE_NO_PAD.encode(signing_key.sign(response_transcript.as_bytes()).to_bytes());
    let frame = json!({
        "version": 2,
        "type": "auth-ready",
        "clientNonce": client_nonce,
        "hostNonce": host_nonce,
        "signature": host_signature,
    });
    if dc.send_text(frame.to_string()).await.is_err() {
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
    if dc.send_text(frame.to_string()).await.is_err() {
        auth_fail(&state, &shared, "send-failed").await;
        return;
    }
    let _ = shared.internal_tx.send(InternalEvent::Authenticated);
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
                deliver_to_app(&shared, "rpc", text).await;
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
    match kind.as_str() {
        "rpc" => handle_rpc_text(text, dc, state, shared).await,
        "events" | "files" | "desktop" => {
            let phase = state.auth.lock().await.phase;
            if phase == AuthPhase::Authenticated {
                deliver_to_app(&shared, &kind, text).await;
            } else {
                eprintln!(
                    "[signal] pre-auth frame dropped kind={} len={}",
                    kind,
                    text.len()
                );
            }
        }
        _ => deliver_to_app(&shared, &kind, text).await,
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
        Ok(Some(Decoded::Binary(_))) => {
            if matches!(kind.as_str(), "rpc" | "events") {
                auth_fail(&state, &shared, "binary-payload").await;
            } else {
                eprintln!("[signal] incoming binary payload dropped kind={kind} len={len}");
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

    state.channels.lock().await.insert(kind.clone(), Arc::clone(&dc));
    shared
        .channels
        .lock()
        .await
        .insert(kind.clone(), Arc::clone(&dc));
    let _ = shared.internal_tx.send(InternalEvent::ChannelBound(kind.clone()));
    eprintln!("[signal] data channel bound kind={kind}");

    {
        let internal_tx = shared.internal_tx.clone();
        let kind = kind.clone();
        dc.on_open(Box::new(move || {
            let internal_tx = internal_tx.clone();
            let kind = kind.clone();
            Box::pin(async move {
                let _ = internal_tx.send(InternalEvent::ChannelOpen(kind));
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
                {
                    let mut chans = state.channels.lock().await;
                    let is_current = chans
                        .get(&kind)
                        .map(|cur| Arc::ptr_eq(cur, &dc_for_close))
                        .unwrap_or(false);
                    if is_current {
                        chans.remove(&kind);
                    }
                }
                {
                    let mut global = shared.channels.lock().await;
                    let is_current = global
                        .get(&kind)
                        .map(|cur| Arc::ptr_eq(cur, &dc_for_close))
                        .unwrap_or(false);
                    if is_current {
                        global.remove(&kind);
                    }
                }
                let _ = shared.internal_tx.send(InternalEvent::ChannelClosed(kind));
            })
        }));
    }

    {
        let decoder = Arc::new(Mutex::new(FrameDecoder::default()));
        let shared_for_msg = shared.clone();
        let kind_for_msg = kind.clone();
        let dc_for_msg = Arc::clone(&dc);
        let state_for_msg = Arc::clone(&state);
        dc.on_message(Box::new(move |msg: DataChannelMessage| {
            let decoder = Arc::clone(&decoder);
            let shared = shared_for_msg.clone();
            let kind = kind_for_msg.clone();
            let dc = Arc::clone(&dc_for_msg);
            let state = Arc::clone(&state_for_msg);
            Box::pin(async move {
                deliver_incoming(kind, msg, decoder, dc, state, shared).await;
            })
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
// Offer / answer / ice-restart handling (bridge wire formats)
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
    send_signal(
        shared,
        json!({
            "type": "answer",
            "version": 1,
            "connectionId": state.id,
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
        send_ice_candidate_signal(shared, &state.id, init);
    }
    eprintln!("[signal] answer sent offer_len={} answer_len={answer_len}", sdp.len());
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

async fn handle_ice_restart(state: &Arc<ConnState>, shared: &Shared) {
    // webrtc 0.11 has no public restartIce(); the standard trickle flow is a
    // fresh offer with ice_restart, answered by the peer via Signal.
    let offer = match state
        .pc
        .create_offer(Some(RTCOfferOptions {
            ice_restart: true,
            ..Default::default()
        }))
        .await
    {
        Ok(offer) => offer,
        Err(_) => {
            eprintln!("[signal] ice restart offer create failed");
            return;
        }
    };
    let offer_sdp = offer.sdp.clone();
    if state.pc.set_local_description(offer).await.is_err() {
        eprintln!("[signal] ice restart set local failed");
        return;
    }
    let applied = state
        .pc
        .local_description()
        .await
        .map(|d| d.sdp)
        .filter(|s| !s.is_empty())
        .unwrap_or(offer_sdp);
    *state.local_fp.lock().await = sdp_fingerprint(&applied);
    let offer_len = applied.len();
    send_signal(
        shared,
        json!({
            "type": "offer",
            "version": 1,
            "connectionId": state.id,
            "channel": "team",
            "sdp": applied,
        }),
    );
    eprintln!("[signal] ice restart offer sent len={offer_len}");
}

// ---------------------------------------------------------------------------
// Signal message dispatch; returns true when `run` should end
// ---------------------------------------------------------------------------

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
        eprintln!("[signal] signal message version unsupported len={}", text.len());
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
                .map(|id| connections.try_lock().map(|g| g.contains_key(id)).unwrap_or(false))
                .unwrap_or(false);
            if for_existing {
                // webrtc 0.11 cannot reconfigure ICE servers on a live peer
                // connection (set_configuration is not implemented there);
                // new servers apply to connections created from now on.
                eprintln!(
                    "[signal] signal type=ready ice_servers={count} existing_connection=1"
                );
            } else {
                eprintln!("[signal] signal type=ready ice_servers={count}");
            }
            false
        }
        "host-waiting" | "account-profile-changed" | "account-servers-changed"
        | "turn-refresh" => {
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
                .filter(|s| s.session_id.as_deref().map(|sid| ids.iter().any(|i| i == sid)).unwrap_or(false))
                .cloned()
                .collect();
            for state in &states {
                close_and_forget(state, shared, connections, ls).await;
            }
            eprintln!("[signal] signal type=sessions-ended closed={}", states.len());
            false
        }
        "peer-ready" => {
            let Some(connection_id) = get_str(&value, "connectionId") else {
                eprintln!("[signal] peer-ready without connection id len={}", text.len());
                return false;
            };
            let connection_id = connection_id.to_string();
            if let Some(existing) = connections.lock().await.get(&connection_id).cloned() {
                close_and_forget(&existing, shared, connections, ls).await;
            }
            let session_id = get_str(&value, "sessionId").map(|s| s.to_string());
            let peer_user_id = get_str(&value, "userId").map(|s| s.to_string());
            let peer_membership_id = get_str(&value, "membershipId").map(|s| s.to_string());
            let peer_role = get_str(&value, "role").map(|s| s.to_string());
            let peer_session_expires_at_ms =
                value.get("sessionExpiresAt").and_then(Value::as_u64);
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
                    // authenticated session (spec §5.6): force re-auth.
                    if ls.authenticated {
                        let new_fp = sdp_fingerprint(&sdp);
                        let old_fp = state.remote_fp.lock().await.clone();
                        if new_fp.is_some() && old_fp.is_some() && new_fp != old_fp {
                            ls.authenticated = false;
                            state.auth.lock().await.phase = AuthPhase::AwaitingInit;
                            eprintln!("[signal] renegotiation with new fingerprint; re-auth required");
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
            if let Some(state) = connections.lock().await.get(connection_id).cloned() {
                handle_answer(&state, sdp).await;
            } else {
                eprintln!("[signal] answer for unknown connection len={}", text.len());
            }
            false
        }
        "ice-candidate" => {
            let Some(connection_id) = get_str(&value, "connectionId") else {
                eprintln!("[signal] ice-candidate missing connection id len={}", text.len());
                return false;
            };
            let Some(candidate) = get_str(&value, "candidate") else {
                eprintln!("[signal] ice-candidate missing candidate len={}", text.len());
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
            if let Some(state) = connections.lock().await.get(connection_id).cloned() {
                if state.remote_set.load(Ordering::SeqCst) {
                    if state.pc.add_ice_candidate(init).await.is_err() {
                        eprintln!("[signal] remote ice candidate rejected len={}", candidate.len());
                    }
                } else {
                    state.pending_remote.lock().await.push(init);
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
            eprintln!("[signal] signal type=ice-restart ignored len={}", text.len());
            false
        }
        "disconnect" => {
            if let Some(connection_id) = get_str(&value, "connectionId") {
                let connection_id = connection_id.to_string();
                if let Some(state) = connections.lock().await.get(&connection_id).cloned() {
                    close_and_forget(&state, shared, connections, ls).await;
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
            matches!(
                code.as_str(),
                "session_revoked" | "authentication_required" | "permission_denied"
            )
        }
        _ => {
            let shown: String = ty.chars().take(64).collect();
            eprintln!("[signal] signal type={shown} len={}", text.len());
            false
        }
    }
}

async fn flush_pending(
    shared: &Shared,
    pending: &mut VecDeque<(String, String)>,
    pending_bytes: &mut usize,
    kind: &str,
) {
    let dc = shared.channels.lock().await.get(kind).cloned();
    let Some(dc) = dc else { return };
    if dc.ready_state() != RTCDataChannelState::Open {
        return;
    }
    while let Some(pos) = pending.iter().position(|(k, _)| k == kind) {
        let Some((kind_owned, text)) = pending.remove(pos) else {
            break;
        };
        let text_len = text.len();
        *pending_bytes = pending_bytes.saturating_sub(text_len);
        match send_app_text(&dc, &text).await {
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
/// channel closes, a terminal Signal error arrives, authentication fails, or
/// the app drops `from_app`. Reconnecting with a fresh ticket is the
/// caller's job.
pub async fn run(
    signal_url: String,
    ticket: String,
    auth: AuthContext,
    io: Transport,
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

    let (ws, _) = tokio_tungstenite::connect_async(signal_url.as_str())
        .await
        .map_err(|_| anyhow!("signal websocket connect failed"))?;
    let (mut ws_tx, mut ws_rx) = ws.split();
    let hello = json!({
        "type": "hello",
        "version": 1,
        "peer": "host",
        "token": ticket,
        "multiplex": true,
    });
    ws_tx
        .send(Message::Text(hello.to_string()))
        .await
        .map_err(|_| anyhow!("signal hello send failed"))?;
    eprintln!("[signal] connected type=hello");

    let (signal_tx, mut signal_rx) = mpsc::unbounded_channel::<String>();
    let writer = tokio::spawn(async move {
        while let Some(text) = signal_rx.recv().await {
            if ws_tx.send(Message::Text(text)).await.is_err() {
                break;
            }
        }
    });

    // Dedicated reader task: polling ws_rx.next() directly inside select!
    // is cancel-unsafe for tungstenite (a dropped Next future can lose the
    // peer's FIN and wedge the stream in CLOSE-WAIT). The reader owns the
    // stream half and forwards into a cancel-safe mpsc instead.
    let (reader_tx, mut reader_rx) = mpsc::unbounded_channel::<
        std::result::Result<Message, tokio_tungstenite::tungstenite::Error>,
    >();
    let reader = tokio::spawn(async move {
        while let Some(msg) = ws_rx.next().await {
            let done = msg.is_err();
            if reader_tx.send(msg).is_err() || done {
                break;
            }
        }
    });

    let (internal_tx, mut internal_rx) = mpsc::unbounded_channel::<InternalEvent>();
    let shared = Shared {
        signal_tx,
        to_app,
        internal_tx,
        auth_host_id,
        auth_secret_pem,
        auth_api_url,
        channels: Arc::new(Mutex::new(HashMap::new())),
    };
    let connections: Arc<Mutex<HashMap<String, Arc<ConnState>>>> =
        Arc::new(Mutex::new(HashMap::new()));
    let api = APIBuilder::new().build();
    let mut ls = LoopState {
        ice_servers: fallback_ice_servers(),
        bound_kinds: HashSet::new(),
        ever_bound: false,
        authenticated: false,
    };
    let mut pending: VecDeque<(String, String)> = VecDeque::new();
    let mut pending_bytes: usize = 0;
    let mut exit_error: Option<anyhow::Error> = None;

    'outer: loop {
        tokio::select! {
            maybe = reader_rx.recv() => {
                let Some(msg) = maybe else {
                    eprintln!("[signal] websocket ended");
                    break 'outer;
                };
                match msg {
                    Ok(Message::Text(text)) => {
                        if handle_signal(&text, &shared, &connections, &api, &mut ls).await {
                            eprintln!("[signal] ending after terminal signal message");
                            break 'outer;
                        }
                    }
                    Ok(Message::Close(_)) => {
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
                let Some((kind, text)) = maybe_app else {
                    eprintln!("[signal] app channel closed");
                    break 'outer;
                };
                if !CHANNEL_KINDS.contains(&kind.as_str()) {
                    eprintln!("[signal] app message unknown kind len={}", text.len());
                    continue;
                }
                let gated = !ls.authenticated && matches!(kind.as_str(), "rpc" | "events");
                let dc = if gated {
                    None
                } else {
                    shared.channels.lock().await.get(&kind).cloned()
                };
                let mut handled = false;
                if let Some(dc) = &dc {
                    if dc.ready_state() == RTCDataChannelState::Open {
                        match send_app_text(dc, &text).await {
                            Ok(()) => {
                                handled = true;
                            }
                            Err(SendFail::TooLarge) => {
                                handled = true;
                                eprintln!(
                                    "[signal] app message too large kind={kind} len={}",
                                    text.len()
                                );
                            }
                            Err(SendFail::Io) => {
                                eprintln!(
                                    "[signal] channel send failed kind={kind} len={}",
                                    text.len()
                                );
                            }
                        }
                    }
                }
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
                    InternalEvent::Authenticated => {
                        ls.authenticated = true;
                        flush_pending(&shared, &mut pending, &mut pending_bytes, "rpc").await;
                        flush_pending(&shared, &mut pending, &mut pending_bytes, "events").await;
                    }
                    InternalEvent::AuthFailed => {
                        exit_error = Some(anyhow!("signal authentication failed"));
                        break 'outer;
                    }
                    InternalEvent::ChannelBound(kind) => {
                        ls.ever_bound = true;
                        ls.bound_kinds.insert(kind);
                    }
                    InternalEvent::ChannelOpen(kind) => {
                        flush_pending(&shared, &mut pending, &mut pending_bytes, &kind).await;
                    }
                    InternalEvent::ChannelClosed(kind) => {
                        ls.bound_kinds.remove(&kind);
                    }
                    InternalEvent::ConnectionGone(id) => {
                        if let Some(state) = connections.lock().await.remove(&id) {
                            close_and_forget(&state, &shared, &connections, &mut ls).await;
                        }
                    }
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

    match exit_error {
        Some(e) => Err(e),
        None => Ok(()),
    }
}
