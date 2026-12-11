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
use std::time::Duration;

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

#[derive(Clone)]
pub struct PublishState {
    pub account: String,
    pub message: String,
    pub signal_connected: bool,
}

impl Default for PublishState {
    fn default() -> Self {
        Self {
            account: "signed_out".to_string(),
            message: "the remote host is not published".to_string(),
            signal_connected: false,
        }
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
    let token = value
        .get("sessionToken")
        .and_then(Value::as_str)
        .filter(|t| !t.is_empty())
        .ok_or_else(|| anyhow::anyhow!("session has no sessionToken"))?
        .to_string();
    let mut machine_tokens = HashMap::new();
    if let Some(obj) = value.get("teamHostTokens").and_then(Value::as_object) {
        for (k, v) in obj {
            if let Some(t) = v.as_str() {
                if !t.is_empty() {
                    machine_tokens.insert(k.to_lowercase(), t.to_string());
                }
            }
        }
    }
    let api_url = std::env::var("OPENBOT_AUTH_API_URL")
        .ok()
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| "https://api.openbot.run".to_string())
        .trim_end_matches('/')
        .to_string();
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
            .map(|ms| {
                ms.iter()
                    .any(|m| m.get("accountId").and_then(Value::as_str) == Some(active))
            })
            .unwrap_or(false)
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
    let mut body = json!({
        "hostId": identity.host_id,
        "name": identity.name,
        "ownerMembershipId": identity.owner_id,
        "devicePublicKey": identity.public_key,
        "automatic": true,
        "rotateCredential": stored.is_none(),
    });
    if let Some(m) = &stored {
        body["machineToken"] = json!(m);
    }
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
    if let Some(mt) = value.get("machineToken").and_then(Value::as_str) {
        if !mt.is_empty() {
            return Ok(mt.to_string());
        }
    }
    stored.ok_or_else(|| anyhow::anyhow!("register returned no machine token"))
}

fn urlenc(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for b in s.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'~' | b'.' => {
                out.push(b as char)
            }
            _ => out.push_str(&format!("%{b:02X}")),
        }
    }
    out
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
        .json(&json!({ "machineToken": machine_token, "signalHome": false }))
        .send()
        .await
        .context("ticket request failed")?;
    if !resp.status().is_success() {
        let status = resp.status().as_u16();
        let body = resp.text().await.unwrap_or_default();
        let body: String = body.chars().take(200).collect();
        bail!("ticket failed: HTTP {status} {body}");
    }
    let value: Value = resp.json().await.context("ticket response is not JSON")?;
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
    let parsed = reqwest::Url::parse(&signal_url).ok();
    let dev_host = parsed
        .as_ref()
        .map(|u| u.host_str() == Some("127.0.0.1") || u.host_str() == Some("localhost"))
        .unwrap_or(false);
    let scheme_ok = parsed
        .as_ref()
        .map(|u| u.scheme() == "wss" || (u.scheme() == "ws" && dev_host))
        .unwrap_or(false);
    if !scheme_ok {
        bail!("signal URL is not wss");
    }
    Ok((signal_url, ticket))
}

async fn prepare(dir: &Path) -> Result<(Session, Identity, reqwest::Client, String)> {
    let session = load_session(dir)?;
    let identity = load_identity(dir)?;
    let client = reqwest::Client::builder()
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
                            if live_tx
                                .send((
                                    "events".to_string(),
                                    openbot_signal::signal::Payload::Text(reset),
                                ))
                                .await
                                .is_err()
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
                if live_tx
                    .send((kind, openbot_signal::signal::Payload::Text(text)))
                    .await
                    .is_err()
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
    }
    eprintln!(
        "[remote] registered host={} name={} (machine token ok)",
        identity.host_id, identity.name
    );
    let signal_enabled = std::env::var("OPENBOT_HEADLESS_SIGNAL").ok().as_deref() == Some("1");
    // One broadcast bus for live events; each Signal connection forwards it
    // into its own rpc pump, so a reconnect does not need a new Ctx.
    let (event_tx, _) = tokio::sync::broadcast::channel::<(String, String)>(256);
    let ctx = openbot_core::Ctx {
        acp: acp.clone(),
        workdir: workdir.clone(),
        user_data: dir.clone(),
        turn: turn.clone(),
        events: Some(event_tx.clone()),
        files: std::sync::Arc::new(openbot_core::files::Store::new(&dir)),
    };
    // Routines fire from the host itself: one scheduler pass every 30 s.
    tokio::spawn(openbot_rpc::rpc::scheduler_loop(std::sync::Arc::new(
        ctx.clone(),
    )));
    // Shared by ticket failures and signal drops; reset on authentication.
    let mut backoff = Backoff::new();
    loop {
        let bearer = match fetch_bearer(&client, &session).await {
            Ok(bearer) => bearer,
            Err(e) => {
                eprintln!("[remote] access-token failed: {e:#}");
                tokio::time::sleep(Duration::from_secs(10)).await;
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
            return;
        }
        let (app_tx, mut app_rx) = mpsc::channel::<(String, openbot_signal::signal::Payload)>(64);
        let (rpc_tx, rpc_rx) = mpsc::channel::<(String, openbot_signal::signal::Payload)>(64);
        // Live events (streaming deltas) from the Ctx bus into this
        // connection's rpc pump; a lagged receiver resyncs with an
        // event-reset instead of dropping sequenced frames (CR-030).
        tokio::spawn(forward_live_events(event_tx.subscribe(), rpc_tx.clone()));
        let auth = AuthContext {
            host_id: identity.host_id.clone(),
            host_secret_pem: identity.secret_pem.clone(),
            api_url: session.api_url.clone(),
        };
        if let Ok(mut st) = state.lock() {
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
        tokio::spawn(async move {
            let _ = signal_task.await;
            let _ = done_tx.send(()).await;
        });
        // signal_connected tracks authenticated peers, not app traffic: a
        // peer that authenticates without sending still counts as connected,
        // and its close disconnects even while the Signal task stays up.
        let mut authenticated: HashSet<String> = HashSet::new();
        let mut signal_events_open = true;
        loop {
            tokio::select! {
                maybe = signal_event_rx.recv(), if signal_events_open => {
                    match maybe {
                        Some(SignalEvent::Authenticated { session_id }) => {
                            authenticated.insert(session_id);
                            // Real authentication resets the reconnect
                            // backoff (CR-033).
                            backoff.reset();
                            eprintln!(
                                "[remote] peer authenticated, rpc pump running peers={}",
                                authenticated.len()
                            );
                        }
                        Some(SignalEvent::PeerClosed { session_id }) => {
                            authenticated.remove(&session_id);
                            eprintln!("[remote] peer closed peers={}", authenticated.len());
                        }
                        // Sender dropped with the Signal task; done_rx ends
                        // the loop, so just stop polling this branch.
                        None => signal_events_open = false,
                    }
                    if let Ok(mut st) = state.lock() {
                        st.signal_connected = !authenticated.is_empty();
                        st.message = if st.signal_connected {
                            "the phone can reach this host".to_string()
                        } else {
                            "the host is published; waiting for the app".to_string()
                        };
                    }
                }
                maybe = app_rx.recv() => {
                    let Some((channel, payload)) = maybe else { break; };
                    let ctx2 = ctx.clone();
                    let tx2 = rpc_tx.clone();
                    tokio::spawn(async move {
                        let replies = openbot_rpc::rpc::handle(&ctx2, &channel, payload).await;
                        for pair in replies {
                            if tx2.send(pair).await.is_err() {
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
        if let Ok(mut st) = state.lock() {
            st.signal_connected = false;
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
mod tests {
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
