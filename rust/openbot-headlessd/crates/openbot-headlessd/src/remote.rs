//! Remote publish, phase A: decrypt the account session written by the app,
//! register this host, take a Signal ticket and hold the Signal socket open.
//!
//! Mirrors the native flow in the TypeScript host (headless-remote-host.ts):
//!   1. POST /v2/remote/hosts/register   (idempotent, returns the machine token)
//!   2. POST /v2/remote/hosts/{id}/ticket (returns { ticket, signalUrl })
//!   3. Signal websocket: send the `hello` frame and stay connected
//!
//! No session token, machine token or Signal ticket is ever logged. The
//! WebRTC peer and the app RPC surface live in `signal.rs`/`rpc.rs`; this
//! module only keeps the host present (signed in, Signal connected).

use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use aes_gcm::aead::KeyInit;
use aes_gcm::aead::{Aead, Payload};
use aes_gcm::Aes256Gcm;
use anyhow::{bail, Context, Result};
use base64::{engine::general_purpose::STANDARD as B64, Engine};
use serde_json::{json, Value};
use tokio::sync::mpsc;

use openbot_core::acp::Acp;
use openbot_core::user_data_dir;
use openbot_signal::signal::{AuthContext, SignalEvent, Transport};

/// Signal transport state reported as `remote_signal` in `/v1/status`.
///
/// Every value is driven by a real event in [`run`]: `Ready` only after the
/// Signal server's `ready` frame, never inferred from log lines or from the
/// absence of errors. When the publish path is not running at all the status
/// omits the field instead of pretending the Signal link is closed.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RemoteSignal {
    /// Ticket/registration still in progress, or a fresh connection attempt
    /// that has not reached `ready` yet.
    Connecting,
    /// The Signal server acknowledged the socket with a `ready` frame.
    Ready,
    /// The socket ended (or never came up) and a fresh ticket is being
    /// requested; peers from the dead connection are gone.
    Reconnecting,
    /// The publish path stopped on purpose (Signal held off).
    Closed,
}

impl RemoteSignal {
    pub fn as_str(self) -> &'static str {
        match self {
            RemoteSignal::Connecting => "connecting",
            RemoteSignal::Ready => "ready",
            RemoteSignal::Reconnecting => "reconnecting",
            RemoteSignal::Closed => "closed",
        }
    }
}

#[derive(Clone)]
pub struct PublishState {
    pub account: String,
    pub message: String,
    /// At least one authenticated peer right now (`remote_peers > 0`).
    pub signal_connected: bool,
    /// `None` while the publish path is not running: `/v1/status` then omits
    /// `remote_signal`/`remote_peers` rather than claiming a state.
    pub signal: Option<RemoteSignal>,
    /// Authenticated peers (distinct Signal session ids) right now.
    pub peers: usize,
    /// When the current connection last reached `ready`, for
    /// `remote_last_ready_age_s`.
    pub last_ready_at: Option<Instant>,
}

impl Default for PublishState {
    fn default() -> Self {
        Self {
            account: "signed_out".to_string(),
            message: "the remote host is not published".to_string(),
            signal_connected: false,
            signal: None,
            peers: 0,
            last_ready_at: None,
        }
    }
}

impl PublishState {
    /// A connection attempt starts (first one or after a drop): no peer can
    /// be authenticated on a socket that has not reached `ready` yet.
    pub fn begin_connect(&mut self) {
        self.signal = Some(RemoteSignal::Connecting);
        self.signal_connected = false;
        self.peers = 0;
    }

    /// The Signal server's `ready` frame arrived on this socket.
    pub fn signal_ready(&mut self) {
        self.signal = Some(RemoteSignal::Ready);
        self.last_ready_at = Some(Instant::now());
    }

    /// Authenticated peer bookkeeping; the count is the number of distinct
    /// session ids, not a guess from traffic.
    pub fn set_peers(&mut self, peers: usize) {
        self.peers = peers;
        self.signal_connected = peers > 0;
    }

    /// The socket ended and the caller will retry with a fresh ticket.
    pub fn signal_lost(&mut self) {
        self.signal = Some(RemoteSignal::Reconnecting);
        self.signal_connected = false;
        self.peers = 0;
    }

    /// The publish path stopped on purpose.
    pub fn signal_closed(&mut self) {
        self.signal = Some(RemoteSignal::Closed);
        self.signal_connected = false;
        self.peers = 0;
    }
}

struct Session {
    token: String,
    api_url: String,
    machine_tokens: HashMap<String, String>,
}

struct Identity {
    host_id: String,
    name: String,
    owner_id: String,
    public_key: Option<String>,
    secret_pem: String,
}

fn load_key(dir: &Path) -> Result<[u8; 32]> {
    let text = std::fs::read_to_string(dir.join("secret-storage.key"))
        .context("secret-storage.key unreadable")?;
    let bytes = B64
        .decode(text.trim())
        .context("secret-storage.key is not base64")?;
    if bytes.len() != 32 {
        bail!("secret-storage.key has invalid length");
    }
    let mut key = [0u8; 32];
    key.copy_from_slice(&bytes);
    Ok(key)
}

/// The obk1 envelope the app writes: "obk1" || iv(12) || tag(16) || ciphertext,
/// AES-256-GCM with the file key. Mirrors secret-storage-cipher.ts.
fn decrypt_obk1(dir: &Path, blob: &[u8]) -> Result<Vec<u8>> {
    if blob.len() < 4 + 12 + 16 || &blob[0..4] != b"obk1" {
        bail!("session blob is not in obk1 format");
    }
    let key = load_key(dir)?;
    let nonce = aes_gcm::Nonce::from_slice(&blob[4..16]);
    let mut ct = blob[32..].to_vec();
    ct.extend_from_slice(&blob[16..32]);
    let cipher =
        Aes256Gcm::new_from_slice(&key).map_err(|_| anyhow::anyhow!("invalid session key"))?;
    cipher
        .decrypt(nonce, Payload { msg: &ct, aad: &[] })
        .map_err(|_| anyhow::anyhow!("session decrypt failed"))
}

fn load_session(dir: &Path) -> Result<Session> {
    let text = std::fs::read_to_string(dir.join("openbot-central-auth-v1.bin"))
        .context("central auth session unreadable")?;
    let blob = B64
        .decode(text.trim())
        .context("central auth session is not base64")?;
    let plain = decrypt_obk1(dir, &blob)?;
    let value: Value = serde_json::from_slice(&plain).context("session plaintext is not JSON")?;
    let api_url = std::env::var("OPENBOT_AUTH_API_URL")
        .ok()
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| "https://api.openbot.run".to_string())
        .trim_end_matches('/')
        .to_string();
    session_from_value(&value, api_url)
}

/// Pure session shape check, split from the file/decrypt path so the
/// token rules are unit-testable: a non-empty session token is
/// mandatory, machine tokens are keyed by lowercased host id and empty
/// values are dropped (an empty stored token would otherwise suppress
/// credential rotation in `register`).
fn session_from_value(value: &Value, api_url: String) -> Result<Session> {
    let token = value
        .get("sessionToken")
        .and_then(Value::as_str)
        .filter(|t| !t.is_empty())
        .ok_or_else(|| anyhow::anyhow!("session has no sessionToken"))?
        .to_string();
    let mut machine_tokens = HashMap::new();
    if let Some(obj) = value.get("teamHostTokens").and_then(Value::as_object) {
        for (k, v) in obj {
            if let Some(t) = v.as_str().filter(|t| !t.is_empty()) {
                machine_tokens.insert(k.to_lowercase(), t.to_string());
            }
        }
    }
    Ok(Session {
        token,
        api_url,
        machine_tokens,
    })
}

fn load_identity(dir: &Path) -> Result<Identity> {
    let text = std::fs::read_to_string(dir.join("openbot-team-server-v2.json"))
        .context("team store unreadable")?;
    let value: Value = serde_json::from_str(&text).context("team store is not JSON")?;
    identity_from_value(&value)
}

/// Exact-match only: the host must be the unique one whose members include
/// the active account, and the owner membership must be the unique member
/// with role `owner`. Falling back to the first host/member could publish
/// the wrong host under the wrong owner, so no match (or an ambiguous one)
/// is an honest error instead.
fn identity_from_value(value: &Value) -> Result<Identity> {
    let active = value
        .get("activeAccountId")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| anyhow::anyhow!("team store has no active account"))?;
    let hosts = value
        .get("hosts")
        .and_then(Value::as_array)
        .ok_or_else(|| anyhow::anyhow!("team store has no hosts"))?;
    let mut matching = hosts.iter().filter(|h| {
        h.get("members")
            .and_then(Value::as_array)
            .is_some_and(|ms| {
                ms.iter()
                    .any(|m| m.get("accountId").and_then(Value::as_str) == Some(active))
            })
    });
    let host = matching
        .next()
        .ok_or_else(|| anyhow::anyhow!("team store has no host for the active account"))?;
    if matching.next().is_some() {
        bail!("team store has multiple hosts for the active account");
    }
    let members = host
        .get("members")
        .and_then(Value::as_array)
        .ok_or_else(|| anyhow::anyhow!("team store host has no members"))?;
    let mut owners = members
        .iter()
        .filter(|m| m.get("role").and_then(Value::as_str) == Some("owner"));
    let owner = owners
        .next()
        .ok_or_else(|| anyhow::anyhow!("team store has no owner membership"))?;
    if owners.next().is_some() {
        bail!("team store has multiple owner memberships");
    }
    let owner_id = owner
        .get("id")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| anyhow::anyhow!("team store owner membership has no id"))?
        .to_string();
    Ok(Identity {
        host_id: host
            .get("serverId")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| anyhow::anyhow!("team store has no serverId"))?
            .to_string(),
        name: host
            .get("serverName")
            .and_then(Value::as_str)
            .unwrap_or("OpenBot")
            .to_string(),
        owner_id,
        public_key: host
            .get("publicKey")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(|s| s.to_string()),
        secret_pem: host
            .get("privateKey")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| anyhow::anyhow!("team store has no host secret key"))?
            .to_string(),
    })
}

/// Short-lived access token for the register/ticket calls. A failed
/// issuance is an error: the long-lived session token must never be sent
/// in its place.
async fn fetch_bearer(client: &reqwest::Client, session: &Session) -> Result<String> {
    let url = format!("{}/v1/auth/access-token", session.api_url);
    let resp = client
        .post(&url)
        .bearer_auth(&session.token)
        .send()
        .await
        .context("access-token request failed")?;
    if !resp.status().is_success() {
        bail!(
            "access-token issuance failed: HTTP {}",
            resp.status().as_u16()
        );
    }
    let value: Value = resp
        .json()
        .await
        .context("access-token response is not JSON")?;
    access_token_from_value(&value)
}

fn access_token_from_value(value: &Value) -> Result<String> {
    value
        .get("accessToken")
        .and_then(Value::as_str)
        .filter(|t| !t.is_empty())
        .map(|t| t.to_string())
        .ok_or_else(|| anyhow::anyhow!("access-token response has no accessToken"))
}

async fn register(
    client: &reqwest::Client,
    session: &Session,
    identity: &Identity,
    bearer: &str,
) -> Result<String> {
    let stored = session
        .machine_tokens
        .get(&identity.host_id.to_lowercase())
        .cloned();
    let body = register_body(identity, stored.as_deref());
    let resp = client
        .post(format!("{}/v2/remote/hosts/register", session.api_url))
        .bearer_auth(bearer)
        .json(&body)
        .send()
        .await
        .context("register request failed")?;
    if !resp.status().is_success() {
        let status = resp.status().as_u16();
        let body = resp.text().await.unwrap_or_default();
        let body: String = body.chars().take(200).collect();
        bail!("register failed: HTTP {status} {body}");
    }
    let value: Value = resp.json().await.context("register response is not JSON")?;
    machine_token_from_value(&value, stored)
}

/// Register request body: the stored machine token is presented when
/// there is one, and credential rotation is requested exactly when
/// there is not (a fresh token must come back in the response then).
fn register_body(identity: &Identity, stored: Option<&str>) -> Value {
    let mut body = json!({
        "hostId": identity.host_id,
        "name": identity.name,
        "ownerMembershipId": identity.owner_id,
        "devicePublicKey": identity.public_key,
        "automatic": true,
        "rotateCredential": stored.is_none(),
    });
    if let Some(m) = stored {
        body["machineToken"] = json!(m);
    }
    body
}

/// The machine token to keep after registering: the fresh one from the
/// response when present, otherwise the stored one. Neither is an
/// error, never an empty token.
fn machine_token_from_value(value: &Value, stored: Option<String>) -> Result<String> {
    if let Some(mt) = value
        .get("machineToken")
        .and_then(Value::as_str)
        .filter(|mt| !mt.is_empty())
    {
        return Ok(mt.to_string());
    }
    stored
        .filter(|mt| !mt.is_empty())
        .ok_or_else(|| anyhow::anyhow!("register returned no machine token"))
}

fn urlenc(s: &str) -> String {
    use std::fmt::Write as _;
    let mut out = String::with_capacity(s.len());
    for b in s.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'~' | b'.' => {
                out.push(b as char)
            }
            _ => {
                let _ = write!(out, "%{b:02X}");
            }
        }
    }
    out
}

fn host_ticket_body(machine_token: &str) -> Value {
    // The account service routes client tickets to the host's stored
    // Signal home. Without this claim the host can receive `ready` on
    // the entry server while the app gets `host_unavailable` elsewhere.
    json!({ "machineToken": machine_token, "signalHome": true })
}

async fn ticket(
    client: &reqwest::Client,
    session: &Session,
    identity: &Identity,
    bearer: &str,
    machine_token: &str,
) -> Result<(String, String)> {
    let url = format!(
        "{}/v2/remote/hosts/{}/ticket",
        session.api_url,
        urlenc(&identity.host_id)
    );
    let resp = client
        .post(&url)
        .bearer_auth(bearer)
        .json(&host_ticket_body(machine_token))
        .send()
        .await
        .context("ticket request failed")?;
    if !resp.status().is_success() {
        let status = resp.status().as_u16();
        bail!("ticket failed: HTTP {status}");
    }
    let value: Value = resp.json().await.context("ticket response is not JSON")?;
    ticket_from_value(&value)
}

/// Pure ticket shape check: both fields present and non-empty, and the
/// Signal URL is `wss` (plain `ws` only to a loopback dev server, so a
/// compromised or misconfigured API cannot downgrade the transport).
fn ticket_from_value(value: &Value) -> Result<(String, String)> {
    let ticket = value
        .get("ticket")
        .and_then(Value::as_str)
        .filter(|t| !t.is_empty())
        .ok_or_else(|| anyhow::anyhow!("ticket response has no ticket"))?
        .to_string();
    let signal_url = value
        .get("signalUrl")
        .and_then(Value::as_str)
        .filter(|t| !t.is_empty())
        .ok_or_else(|| anyhow::anyhow!("ticket response has no signalUrl"))?
        .to_string();
    if !signal_url_allowed(&signal_url) {
        bail!("signal URL is not wss");
    }
    Ok((signal_url, ticket))
}

fn signal_url_allowed(signal_url: &str) -> bool {
    let Ok(parsed) = reqwest::Url::parse(signal_url) else {
        return false;
    };
    let dev_host = matches!(parsed.host_str(), Some("127.0.0.1" | "localhost"));
    parsed.scheme() == "wss" || (parsed.scheme() == "ws" && dev_host)
}

async fn prepare(dir: &Path) -> Result<(Session, Identity, reqwest::Client, String)> {
    let session = load_session(dir)?;
    let identity = load_identity(dir)?;
    // Connect and total bounds for every account-API call made with
    // this client (access-token, register, ticket): a black-holed
    // connection must fail into the reconnect backoff, not park the
    // publish loop forever.
    let client = reqwest::Client::builder()
        .connect_timeout(Duration::from_secs(5))
        .timeout(Duration::from_secs(15))
        .build()?;
    let bearer = fetch_bearer(&client, &session).await?;
    let machine_token = register(&client, &session, &identity, &bearer).await?;
    Ok((session, identity, client, machine_token))
}

// --- Reconnect backoff (CR-033) ---

const RECONNECT_BASE: Duration = Duration::from_secs(5);
const RECONNECT_CAP: Duration = Duration::from_secs(60);

/// Exponential reconnect backoff with equal jitter: the ceiling doubles per
/// consecutive failure (5 s, 10 s, 20 s, 40 s) up to the 60 s cap, and the
/// actual sleep is uniform in [ceiling/2, ceiling] so a fleet of hosts
/// dropped by the same outage does not retry in lockstep. Reset on peer
/// authentication (SignalEvent::Authenticated), so a healthy connection
/// that later drops starts from the base again instead of the cap.
struct Backoff {
    attempt: u32,
}

impl Backoff {
    fn new() -> Self {
        Self { attempt: 0 }
    }

    fn reset(&mut self) {
        self.attempt = 0;
    }

    fn next_delay(&mut self) -> Duration {
        let delay = backoff_delay(self.attempt, jitter_fraction());
        self.attempt = self.attempt.saturating_add(1);
        delay
    }
}

/// Pure delay for `attempt` given a jitter fraction in [0, 1]; split out so
/// the growth/cap bounds are unit-testable without sleeping.
fn backoff_delay(attempt: u32, jitter: f64) -> Duration {
    // 5 s << 4 = 80 s already exceeds the cap; clamp the shift there.
    let ceiling = RECONNECT_BASE
        .saturating_mul(1u32 << attempt.min(4))
        .min(RECONNECT_CAP);
    let half = ceiling / 2;
    half + half.mul_f64(jitter.clamp(0.0, 1.0))
}

fn jitter_fraction() -> f64 {
    let mut bytes = [0u8; 8];
    if openbot_core::os_random_bytes(&mut bytes) {
        return u64::from_be_bytes(bytes) as f64 / u64::MAX as f64;
    }
    // OS RNG unavailable: sub-second clock bits are jitter enough here.
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| (d.subsec_nanos() % 1_000_000) as f64 / 1_000_000.0)
        .unwrap_or(0.5)
}

/// Bound for one send into a connection's rpc pump. The pump is a
/// 64-slot channel drained by the Signal task; if it stays full this
/// long the connection is wedged, and the sender must give up (the
/// reconnect path resyncs) instead of parking a task per event/reply.
const PUMP_SEND_TIMEOUT: Duration = Duration::from_secs(10);

async fn send_to_pump(
    tx: &mpsc::Sender<(String, openbot_signal::signal::Payload)>,
    frame: (String, openbot_signal::signal::Payload),
) -> bool {
    match tokio::time::timeout(PUMP_SEND_TIMEOUT, tx.send(frame)).await {
        Ok(Ok(())) => true,
        Ok(Err(_)) => false,
        Err(_) => {
            eprintln!("[remote] rpc pump send timed out after {PUMP_SEND_TIMEOUT:?}; giving up on this connection's pump");
            false
        }
    }
}

/// Forward live events from the process-wide broadcast bus into one
/// connection's rpc pump.
///
/// Sequences are allocated at emit time (rpc_shared::event_frame) and the
/// client treats any gap as a fatal stream error, so a `Lagged` receiver
/// must not silently drop frames: remember the loss and precede the next
/// forwarded event with an `event-reset` naming its sequence (CR-030, same
/// resync shape signal.rs sends a fresh peer). Frames already queued ahead
/// of the reset keep their order; the reset covers exactly the skipped
/// range. Exits when the bus closes or the connection stops reading.
async fn forward_live_events(
    mut live_rx: tokio::sync::broadcast::Receiver<(String, String)>,
    live_tx: mpsc::Sender<(String, openbot_signal::signal::Payload)>,
) {
    let mut reset_pending = false;
    loop {
        match live_rx.recv().await {
            Ok((kind, text)) => {
                if reset_pending && kind == "events" {
                    match openbot_core::event_frame_sequence(&text) {
                        Some(sequence) => {
                            let reset = openbot_core::event_reset_frame(sequence);
                            if !send_to_pump(
                                &live_tx,
                                (
                                    "events".to_string(),
                                    openbot_signal::signal::Payload::Text(reset),
                                ),
                            )
                            .await
                            {
                                break;
                            }
                            reset_pending = false;
                        }
                        None => {
                            // Cannot name the next sequence, so the reset
                            // stays pending for the next parseable event
                            // frame instead of being dropped silently.
                            eprintln!(
                                "[remote] live event without sequence after lag; reset still pending"
                            );
                        }
                    }
                }
                if !send_to_pump(
                    &live_tx,
                    (kind, openbot_signal::signal::Payload::Text(text)),
                )
                .await
                {
                    break;
                }
            }
            Err(tokio::sync::broadcast::error::RecvError::Lagged(skipped)) => {
                reset_pending = true;
                eprintln!(
                    "[remote] live events lagged skipped={skipped}; event-reset before next event"
                );
            }
            Err(tokio::sync::broadcast::error::RecvError::Closed) => break,
        }
    }
}

/// Register + ticket once, then (with OPENBOT_HEADLESS_SIGNAL=1) hold the
/// Signal socket open, re-issuing a ticket on every reconnect.
pub async fn run(
    state: Arc<Mutex<PublishState>>,
    acp: Arc<Acp>,
    workdir: PathBuf,
    turn: Arc<tokio::sync::Mutex<()>>,
) {
    let dir = user_data_dir();
    let mut prepare_backoff = Backoff::new();
    let (session, identity, client, machine_token) = loop {
        match prepare(&dir).await {
            Ok(prepared) => break prepared,
            Err(e) => {
                let delay = prepare_backoff.next_delay();
                eprintln!("[remote] publish prepare failed: {e:#}; retrying in {delay:?}");
                tokio::time::sleep(delay).await;
            }
        }
    };
    if let Ok(mut st) = state.lock() {
        st.account = "signed_in".to_string();
        st.begin_connect();
    }
    eprintln!(
        "[remote] registered host={} name={} (machine token ok)",
        identity.host_id, identity.name
    );
    let signal_enabled = std::env::var("OPENBOT_HEADLESS_SIGNAL").ok().as_deref() == Some("1");
    // One broadcast bus for live events; each Signal connection forwards it
    // into its own rpc pump, so a reconnect does not need a new Ctx.
    let (event_tx, _) = tokio::sync::broadcast::channel::<(String, String)>(256);
    // The ACP reader announces held approvals/questions and tool
    // progress on this same bus: it has no Ctx, and the app only learns
    // about a waiting tool from an event frame.
    acp.set_events(event_tx.clone());
    let ctx = openbot_core::Ctx {
        acp: acp.clone(),
        workdir: workdir.clone(),
        user_data: dir.clone(),
        turn: turn.clone(),
        events: Some(event_tx.clone()),
        files: std::sync::Arc::new(openbot_core::files::Store::new(&dir)),
    };
    // Routines fire from the host itself: one scheduler pass every 30 s.
    // Supervised: a scheduler panic/exit used to stop routines silently
    // for the rest of the process lifetime. The supervisor handle is
    // deliberately detached: when Signal is held off this function
    // returns, and the scheduler must keep firing routines anyway. (If
    // `run` itself is restarted after a panic, a second scheduler can
    // briefly coexist; routine claiming is atomic, so runs do not
    // duplicate.)
    let scheduler_ctx = std::sync::Arc::new(ctx.clone());
    let _scheduler = crate::supervise::spawn_supervised(
        "scheduler",
        crate::supervise::Policy::LOOP,
        move || openbot_rpc::rpc::scheduler_loop(std::sync::Arc::clone(&scheduler_ctx)),
    );
    // Shared by ticket failures and signal drops; reset on authentication.
    let mut backoff = Backoff::new();
    loop {
        let bearer = match fetch_bearer(&client, &session).await {
            Ok(bearer) => bearer,
            Err(e) => {
                // Same capped backoff as ticket/signal failures: a
                // permanently rejected session must not hammer the
                // account API every 10 s forever.
                let delay = backoff.next_delay();
                eprintln!("[remote] access-token failed: {e:#}; retrying in {delay:?}");
                tokio::time::sleep(delay).await;
                continue;
            }
        };
        let (signal_url, ticket) =
            match ticket(&client, &session, &identity, &bearer, &machine_token).await {
                Ok(x) => x,
                Err(e) => {
                    let delay = backoff.next_delay();
                    eprintln!("[remote] ticket failed: {e:#}; retrying in {delay:?}");
                    tokio::time::sleep(delay).await;
                    continue;
                }
            };
        eprintln!(
            "[remote] ticket ok signalUrl_present={} ticket_len={}",
            !signal_url.is_empty(),
            ticket.len()
        );
        if !signal_enabled {
            eprintln!("[remote] signal held off by OPENBOT_HEADLESS_SIGNAL");
            if let Ok(mut st) = state.lock() {
                st.signal_closed();
            }
            return;
        }
        let (app_tx, mut app_rx) = mpsc::channel::<(String, openbot_signal::signal::Payload)>(64);
        let (rpc_tx, rpc_rx) = mpsc::channel::<(String, openbot_signal::signal::Payload)>(64);
        // Tasks owned by this connection attempt; aborted when the
        // attempt ends so reconnects do not accumulate forwarders
        // holding clones of dead pumps.
        let mut connection_tasks = crate::supervise::TaskGuard::new();
        // Live events (streaming deltas) from the Ctx bus into this
        // connection's rpc pump; a lagged receiver resyncs with an
        // event-reset instead of dropping sequenced frames (CR-030).
        connection_tasks.push(crate::supervise::spawn_logged(
            "live-event-forwarder",
            forward_live_events(event_tx.subscribe(), rpc_tx.clone()),
        ));
        let auth = AuthContext {
            host_id: identity.host_id.clone(),
            host_secret_pem: identity.secret_pem.clone(),
            api_url: session.api_url.clone(),
        };
        if let Ok(mut st) = state.lock() {
            st.begin_connect();
            st.message = "the host is published; waiting for the app".to_string();
        }
        let (signal_event_tx, mut signal_event_rx) = mpsc::channel::<SignalEvent>(64);
        let signal_task = tokio::spawn(openbot_signal::signal::run_with_events(
            signal_url,
            ticket,
            auth,
            Transport {
                to_app: app_tx,
                from_app: rpc_rx,
            },
            signal_event_tx,
        ));
        // Watcher task + mpsc done-channel: polling a JoinHandle directly in
        // select! panics ("JoinHandle polled after completion") once it has
        // fired and another branch wins the race. mpsc recv is cancel-safe.
        let (done_tx, mut done_rx) = mpsc::channel::<()>(1);
        connection_tasks.push(tokio::spawn(async move {
            // AbortOnDrop: aborting this watcher (connection teardown)
            // must take the Signal task with it, not detach it holding
            // the socket open into the next reconnect.
            let mut signal_task = crate::supervise::AbortOnDrop(signal_task);
            match (&mut signal_task.0).await {
                Ok(Ok(())) => {}
                Ok(Err(e)) => eprintln!("[remote] signal task failed: {e:#}"),
                Err(error) if error.is_cancelled() => {}
                Err(error) => {
                    eprintln!("[remote] signal task panicked: {error}");
                }
            }
            let _ = done_tx.send(()).await;
        }));
        // signal_connected tracks authenticated peers, not app traffic: a
        // peer that authenticates without sending still counts as connected,
        // and its close disconnects even while the Signal task stays up.
        let mut authenticated: HashSet<String> = HashSet::new();
        let mut signal_events_open = true;
        loop {
            tokio::select! {
                maybe = signal_event_rx.recv(), if signal_events_open => {
                    match maybe {
                        Some(SignalEvent::Ready) => {
                            if let Ok(mut st) = state.lock() {
                                st.signal_ready();
                            }
                        }
                        Some(SignalEvent::Authenticated { session_id }) => {
                            authenticated.insert(session_id);
                            // Real authentication resets the reconnect
                            // backoff (CR-033).
                            backoff.reset();
                            eprintln!(
                                "[remote] peer authenticated, rpc pump running peers={}",
                                authenticated.len()
                            );
                            if let Ok(mut st) = state.lock() {
                                st.set_peers(authenticated.len());
                            }
                        }
                        Some(SignalEvent::PeerClosed { session_id }) => {
                            authenticated.remove(&session_id);
                            eprintln!("[remote] peer closed peers={}", authenticated.len());
                            if let Ok(mut st) = state.lock() {
                                st.set_peers(authenticated.len());
                            }
                        }
                        // Sender dropped with the Signal task; done_rx ends
                        // the loop, so just stop polling this branch.
                        None => signal_events_open = false,
                    }
                    if let Ok(mut st) = state.lock() {
                        st.message = if authenticated.is_empty() {
                            "the host is published; waiting for the app".to_string()
                        } else {
                            "the phone can reach this host".to_string()
                        };
                    }
                }
                maybe = app_rx.recv() => {
                    let Some((channel, payload)) = maybe else { break; };
                    let ctx2 = ctx.clone();
                    let tx2 = rpc_tx.clone();
                    // Logged, not supervised: the work belongs to one
                    // request, but its panic must not vanish silently.
                    // Replies go through the bounded pump send so a
                    // wedged connection cannot park the handler task.
                    crate::supervise::spawn_logged("rpc-handler", async move {
                        let replies = openbot_rpc::rpc::handle(&ctx2, &channel, payload).await;
                        for pair in replies {
                            if !send_to_pump(&tx2, pair).await {
                                break;
                            }
                        }
                    });
                }
                _ = done_rx.recv() => {
                    eprintln!("[remote] signal task ended");
                    break;
                }
            }
        }
        // Tear this attempt's tasks down now, not after the backoff
        // sleep at the end of the iteration.
        connection_tasks.abort_all();
        if let Ok(mut st) = state.lock() {
            st.signal_lost();
            if st.account == "signed_in" {
                st.message = "the remote host is not published".to_string();
            }
        }
        let delay = backoff.next_delay();
        eprintln!("[remote] signal ended; reconnecting with a fresh ticket in {delay:?}");
        tokio::time::sleep(delay).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn backoff_ceiling_doubles_to_the_cap_and_jitter_stays_in_bounds() {
        // Jitter 1.0 = the ceiling itself; 0.0 = half of it.
        assert_eq!(backoff_delay(0, 1.0), Duration::from_secs(5));
        assert_eq!(backoff_delay(0, 0.0), Duration::from_millis(2_500));
        assert_eq!(backoff_delay(1, 1.0), Duration::from_secs(10));
        assert_eq!(backoff_delay(2, 1.0), Duration::from_secs(20));
        assert_eq!(backoff_delay(3, 1.0), Duration::from_secs(40));
        assert_eq!(backoff_delay(4, 1.0), RECONNECT_CAP);
        assert_eq!(backoff_delay(100, 1.0), RECONNECT_CAP);
        assert_eq!(backoff_delay(100, 0.0), RECONNECT_CAP / 2);
        for attempt in 0..8 {
            let delay = backoff_delay(attempt, 0.5);
            assert!(delay >= RECONNECT_BASE / 2 && delay <= RECONNECT_CAP);
        }
    }

    #[test]
    fn backoff_reset_returns_to_the_base_attempt() {
        let mut backoff = Backoff::new();
        let _ = backoff.next_delay();
        let _ = backoff.next_delay();
        assert_eq!(backoff.attempt, 2);
        backoff.reset();
        assert_eq!(backoff.attempt, 0);
    }

    fn event_text(sequence: u64) -> String {
        format!(r#"{{"version":2,"type":"event","sequence":{sequence},"payload":{{}}}}"#)
    }

    #[tokio::test]
    async fn lagged_live_events_emit_event_reset_before_the_next_event() {
        // Capacity 2, five frames before the forwarder starts: the receiver
        // lags and only sequences 4 and 5 survive in the ring.
        let (event_tx, _) = tokio::sync::broadcast::channel::<(String, String)>(2);
        let live_rx = event_tx.subscribe();
        let (live_tx, mut out_rx) = mpsc::channel(8);
        for sequence in 1..=5 {
            event_tx
                .send(("events".to_string(), event_text(sequence)))
                .unwrap();
        }
        let task = tokio::spawn(forward_live_events(live_rx, live_tx));

        let (kind, first) = out_rx.recv().await.expect("event-reset frame");
        assert_eq!(kind, "events");
        let reset: Value = serde_json::from_str(first.text().unwrap()).unwrap();
        assert_eq!(reset["type"], "event-reset");
        assert_eq!(reset["nextSequence"], 4);

        let (_, second) = out_rx.recv().await.expect("retained event frame");
        assert_eq!(
            openbot_core::event_frame_sequence(second.text().unwrap()),
            Some(4)
        );

        drop(event_tx);
        task.await.unwrap();
    }

    #[tokio::test]
    async fn pump_send_reports_closed_channel_instead_of_parking() {
        let (tx, mut rx) = mpsc::channel(1);
        assert!(
            send_to_pump(
                &tx,
                (
                    "events".to_string(),
                    openbot_signal::signal::Payload::Text("x".to_string()),
                ),
            )
            .await
        );
        assert!(rx.recv().await.is_some());
        drop(rx);
        assert!(
            !send_to_pump(
                &tx,
                (
                    "events".to_string(),
                    openbot_signal::signal::Payload::Text("x".to_string()),
                ),
            )
            .await
        );
    }

    #[tokio::test]
    async fn live_events_without_lag_are_forwarded_without_a_reset() {
        let (event_tx, _) = tokio::sync::broadcast::channel::<(String, String)>(8);
        let live_rx = event_tx.subscribe();
        let (live_tx, mut out_rx) = mpsc::channel(8);
        let task = tokio::spawn(forward_live_events(live_rx, live_tx));
        event_tx
            .send(("events".to_string(), event_text(1)))
            .unwrap();
        let (_, frame) = out_rx.recv().await.expect("event frame");
        assert_eq!(frame.text(), Some(event_text(1).as_str()));
        drop(event_tx);
        task.await.unwrap();
    }
}

#[cfg(test)]
mod identity_tests {
    use super::*;

    fn host(server_id: &str, members: Value) -> Value {
        json!({
            "serverId": server_id,
            "serverName": "Host",
            "publicKey": "pub",
            "privateKey": "secret",
            "members": members,
        })
    }

    #[test]
    fn identity_requires_the_exact_active_host_and_owner() {
        // The active account is a member of the second host only; its owner
        // is the second member. Neither may come from a `first()` fallback.
        let value = json!({
            "activeAccountId": "acct-1",
            "hosts": [
                host("host-other", json!([
                    {"id": "m-other", "accountId": "acct-2", "role": "owner"},
                ])),
                host("host-mine", json!([
                    {"id": "m-member", "accountId": "acct-1", "role": "member"},
                    {"id": "m-owner", "accountId": "acct-1", "role": "owner"},
                ])),
            ],
        });
        let identity = identity_from_value(&value).expect("exact match resolves");
        assert_eq!(identity.host_id, "host-mine");
        assert_eq!(identity.owner_id, "m-owner");
    }

    #[test]
    fn identity_without_exact_match_is_an_error_not_a_fallback() {
        // No active account: must not publish the first host.
        let no_active = json!({
            "hosts": [host("host-1", json!([
                {"id": "m-1", "accountId": "acct-1", "role": "owner"},
            ]))],
        });
        assert!(identity_from_value(&no_active).is_err());
        // Active account is a member of no host.
        let no_host = json!({
            "activeAccountId": "acct-9",
            "hosts": [host("host-1", json!([
                {"id": "m-1", "accountId": "acct-1", "role": "owner"},
            ]))],
        });
        assert!(identity_from_value(&no_host).is_err());
        // Host matches but nobody has the owner role: must not promote the
        // first member.
        let no_owner = json!({
            "activeAccountId": "acct-1",
            "hosts": [host("host-1", json!([
                {"id": "m-1", "accountId": "acct-1", "role": "member"},
            ]))],
        });
        assert!(identity_from_value(&no_owner).is_err());
        // Ambiguous matches are refused rather than picked arbitrarily.
        let two_hosts = json!({
            "activeAccountId": "acct-1",
            "hosts": [
                host("host-1", json!([
                    {"id": "m-1", "accountId": "acct-1", "role": "owner"},
                ])),
                host("host-2", json!([
                    {"id": "m-2", "accountId": "acct-1", "role": "owner"},
                ])),
            ],
        });
        assert!(identity_from_value(&two_hosts).is_err());
    }

    #[test]
    fn session_requires_token_and_normalizes_machine_tokens() {
        let session = session_from_value(
            &json!({
                "sessionToken": "session",
                "teamHostTokens": {"HOST-A": "machine-a", "host-b": "", "host-c": 42},
            }),
            "https://api.example".to_string(),
        )
        .expect("valid session");
        assert_eq!(session.token, "session");
        assert_eq!(
            session.machine_tokens.get("host-a").map(String::as_str),
            Some("machine-a")
        );
        assert_eq!(session.machine_tokens.len(), 1, "empty/non-string dropped");
        assert!(session_from_value(&json!({}), "https://api.example".into()).is_err());
        assert!(
            session_from_value(&json!({"sessionToken": ""}), "https://api.example".into()).is_err()
        );
    }

    #[test]
    fn host_ticket_requests_the_same_signal_home_as_mobile_clients() {
        let body = host_ticket_body("fixture");
        assert_eq!(body["signalHome"], true);
        assert_eq!(body["machineToken"], "fixture");
        assert!(body.get("failedSignalUrl").is_none());
    }

    #[test]
    fn register_body_rotates_only_without_stored_token() {
        let identity = Identity {
            host_id: "host-1".to_string(),
            name: "Host".to_string(),
            owner_id: "owner-1".to_string(),
            public_key: Some("pub".to_string()),
            secret_pem: "secret".to_string(),
        };
        let fresh = register_body(&identity, None);
        assert_eq!(fresh["rotateCredential"], true);
        assert!(fresh.get("machineToken").is_none());
        let stored = register_body(&identity, Some("machine"));
        assert_eq!(stored["rotateCredential"], false);
        assert_eq!(stored["machineToken"], "machine");
    }

    #[test]
    fn machine_token_prefers_fresh_then_stored_never_empty() {
        assert_eq!(
            machine_token_from_value(
                &json!({"machineToken": "fresh"}),
                Some("stored".to_string())
            )
            .unwrap(),
            "fresh"
        );
        assert_eq!(
            machine_token_from_value(&json!({}), Some("stored".to_string())).unwrap(),
            "stored"
        );
        assert!(machine_token_from_value(&json!({"machineToken": ""}), None).is_err());
        assert!(machine_token_from_value(&json!({}), Some(String::new())).is_err());
    }

    #[test]
    fn ticket_requires_wss_except_loopback_dev() {
        let (url, ticket) = ticket_from_value(&json!({
            "ticket": "t", "signalUrl": "wss://signal.example/ws",
        }))
        .expect("wss accepted");
        assert_eq!(url, "wss://signal.example/ws");
        assert_eq!(ticket, "t");
        assert!(ticket_from_value(&json!({
            "ticket": "t", "signalUrl": "ws://127.0.0.1:8080/ws",
        }))
        .is_ok());
        assert!(ticket_from_value(&json!({
            "ticket": "t", "signalUrl": "ws://signal.example/ws",
        }))
        .is_err());
        assert!(ticket_from_value(&json!({
            "ticket": "t", "signalUrl": "https://signal.example/ws",
        }))
        .is_err());
        assert!(ticket_from_value(&json!({"signalUrl": "wss://signal.example"})).is_err());
        assert!(ticket_from_value(&json!({"ticket": "", "signalUrl": "wss://x"})).is_err());
        assert!(!signal_url_allowed("not a url"));
    }

    #[test]
    fn urlenc_escapes_reserved_and_keeps_unreserved() {
        assert_eq!(urlenc("host-1_~.abcXYZ09"), "host-1_~.abcXYZ09");
        assert_eq!(urlenc("a/b?c=d e"), "a%2Fb%3Fc%3Dd%20e");
        assert_eq!(urlenc(""), "");
    }

    #[test]
    fn decrypt_obk1_rejects_malformed_blobs_before_reading_the_key() {
        let dir = Path::new("/nonexistent-openbot-test-dir");
        assert!(decrypt_obk1(dir, b"").is_err());
        assert!(decrypt_obk1(dir, b"obk1-short").is_err());
        let mut wrong_magic = b"xxxx".to_vec();
        wrong_magic.extend_from_slice(&[0u8; 64]);
        assert!(decrypt_obk1(dir, &wrong_magic).is_err());
    }

    #[test]
    fn publish_state_defaults_to_signed_out() {
        let state = PublishState::default();
        assert_eq!(state.account, "signed_out");
        assert!(!state.signal_connected);
        assert_eq!(state.signal, None);
        assert_eq!(state.peers, 0);
        assert_eq!(state.last_ready_at, None);
    }

    #[test]
    fn remote_signal_telemetry_follows_real_events_only() {
        let mut state = PublishState::default();
        // Nothing has run: no state to report, not a fake "closed".
        assert_eq!(state.signal, None);

        state.begin_connect();
        assert_eq!(state.signal, Some(RemoteSignal::Connecting));
        assert!(!state.signal_connected);
        assert_eq!(state.peers, 0);
        assert_eq!(state.signal.map(RemoteSignal::as_str), Some("connecting"));

        // A socket that is up but not acknowledged stays `connecting`; only
        // the server's ready frame flips it.
        assert_eq!(state.signal, Some(RemoteSignal::Connecting));

        state.signal_ready();
        assert_eq!(state.signal, Some(RemoteSignal::Ready));
        assert_eq!(state.signal.map(RemoteSignal::as_str), Some("ready"));
        let ready_at = state.last_ready_at.expect("ready timestamp recorded");
        assert!(ready_at.elapsed() < Duration::from_secs(5));

        state.set_peers(2);
        assert_eq!(state.peers, 2);
        assert!(state.signal_connected);
        state.set_peers(1);
        assert_eq!(state.peers, 1);
        state.set_peers(0);
        assert!(!state.signal_connected);

        // Losing the socket drops the peer count instead of leaving a stale
        // positive, and reports reconnecting (the caller retries).
        state.set_peers(1);
        state.signal_lost();
        assert_eq!(state.signal, Some(RemoteSignal::Reconnecting));
        assert_eq!(state.peers, 0);
        assert!(!state.signal_connected);
        assert!(state.last_ready_at.is_some(), "last ready is history");

        // A new attempt re-enters connecting; ready again is a fresh event.
        state.begin_connect();
        assert_eq!(state.signal, Some(RemoteSignal::Connecting));
        state.signal_ready();
        assert_eq!(state.signal, Some(RemoteSignal::Ready));

        state.signal_closed();
        assert_eq!(state.signal, Some(RemoteSignal::Closed));
        assert_eq!(state.signal.map(RemoteSignal::as_str), Some("closed"));
        assert_eq!(state.peers, 0);
    }

    #[test]
    fn access_token_must_be_present_and_non_empty() {
        assert_eq!(
            access_token_from_value(&json!({"accessToken": "short-lived"})).unwrap(),
            "short-lived"
        );
        assert!(access_token_from_value(&json!({})).is_err());
        assert!(access_token_from_value(&json!({"accessToken": ""})).is_err());
        assert!(access_token_from_value(&json!({"sessionToken": "long"})).is_err());
    }
}
