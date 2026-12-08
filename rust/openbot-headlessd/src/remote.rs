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

use std::collections::HashMap;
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

use crate::acp::Acp;
use crate::signal::{AuthContext, Transport};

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

pub(crate) fn user_data_dir() -> PathBuf {
    if let Ok(v) = std::env::var("OPENBOT_HEADLESS_USER_DATA") {
        if !v.is_empty() {
            return PathBuf::from(v);
        }
    }
    let home = std::env::var("HOME").unwrap_or_else(|_| "/var/lib/openbot".to_string());
    PathBuf::from(home).join(".config/OpenBot")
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
    let active = value
        .get("activeAccountId")
        .and_then(Value::as_str)
        .unwrap_or("");
    let hosts = value
        .get("hosts")
        .and_then(Value::as_array)
        .ok_or_else(|| anyhow::anyhow!("team store has no hosts"))?;
    let host = hosts
        .iter()
        .find(|h| {
            !active.is_empty()
                && h.get("members")
                    .and_then(Value::as_array)
                    .map(|ms| {
                        ms.iter()
                            .any(|m| m.get("accountId").and_then(Value::as_str) == Some(active))
                    })
                    .unwrap_or(false)
        })
        .or_else(|| hosts.first())
        .ok_or_else(|| anyhow::anyhow!("team store has no host identity"))?;
    let members = host.get("members").and_then(Value::as_array);
    let owner_id = members
        .and_then(|ms| {
            ms.iter()
                .find(|m| m.get("role").and_then(Value::as_str) == Some("owner"))
                .or_else(|| ms.first())
        })
        .and_then(|m| m.get("id"))
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| anyhow::anyhow!("team store has no owner membership"))?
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

async fn fetch_bearer(client: &reqwest::Client, session: &Session) -> String {
    let url = format!("{}/v1/auth/access-token", session.api_url);
    let issued = client.post(&url).bearer_auth(&session.token).send().await;
    if let Ok(resp) = issued {
        if resp.status().is_success() {
            if let Ok(v) = resp.json::<Value>().await {
                if let Some(t) = v.get("accessToken").and_then(Value::as_str) {
                    if !t.is_empty() {
                        return t.to_string();
                    }
                }
            }
        }
    }
    session.token.clone()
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
    let bearer = fetch_bearer(&client, &session).await;
    let machine_token = register(&client, &session, &identity, &bearer).await?;
    Ok((session, identity, client, machine_token))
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
    let (session, identity, client, machine_token) = loop {
        match prepare(&dir).await {
            Ok(prepared) => break prepared,
            Err(e) => {
                eprintln!("[remote] publish prepare failed: {e:#}");
                tokio::time::sleep(Duration::from_secs(10)).await;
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
    let ctx = crate::rpc::Ctx {
        acp: acp.clone(),
        workdir: workdir.clone(),
        user_data: dir.clone(),
        turn: turn.clone(),
        events: Some(event_tx.clone()),
        files: std::sync::Arc::new(crate::files::Store::new(&dir)),
    };
    // Routines fire from the host itself: one scheduler pass every 30 s.
    tokio::spawn(crate::rpc::scheduler_loop(std::sync::Arc::new(ctx.clone())));
    loop {
        let bearer = fetch_bearer(&client, &session).await;
        let (signal_url, ticket) =
            match ticket(&client, &session, &identity, &bearer, &machine_token).await {
                Ok(x) => x,
                Err(e) => {
                    eprintln!("[remote] ticket failed: {e:#}");
                    tokio::time::sleep(Duration::from_secs(10)).await;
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
        let (app_tx, mut app_rx) = mpsc::channel::<(String, crate::signal::Payload)>(64);
        let (rpc_tx, rpc_rx) = mpsc::channel::<(String, crate::signal::Payload)>(64);
        {
            // Live events (streaming deltas) from the Ctx bus into this
            // connection's rpc pump. Exits when the connection stops reading.
            let mut live_rx = event_tx.subscribe();
            let live_tx = rpc_tx.clone();
            tokio::spawn(async move {
                loop {
                    match live_rx.recv().await {
                        Ok((kind, text)) => {
                            if live_tx
                                .send((kind, crate::signal::Payload::Text(text)))
                                .await
                                .is_err()
                            {
                                break;
                            }
                        }
                        Err(tokio::sync::broadcast::error::RecvError::Lagged(skipped)) => {
                            eprintln!("[remote] live events lagged skipped={skipped}");
                        }
                        Err(tokio::sync::broadcast::error::RecvError::Closed) => break,
                    }
                }
            });
        }
        let auth = AuthContext {
            host_id: identity.host_id.clone(),
            host_secret_pem: identity.secret_pem.clone(),
            api_url: session.api_url.clone(),
        };
        if let Ok(mut st) = state.lock() {
            st.message = "the host is published; waiting for the app".to_string();
        }
        let signal_task = tokio::spawn(crate::signal::run(
            signal_url,
            ticket,
            auth,
            Transport {
                to_app: app_tx,
                from_app: rpc_rx,
            },
        ));
        // Watcher task + mpsc done-channel: polling a JoinHandle directly in
        // select! panics ("JoinHandle polled after completion") once it has
        // fired and another branch wins the race. mpsc recv is cancel-safe.
        let (done_tx, mut done_rx) = mpsc::channel::<()>(1);
        tokio::spawn(async move {
            let _ = signal_task.await;
            let _ = done_tx.send(()).await;
        });
        let mut announced = false;
        loop {
            tokio::select! {
                maybe = app_rx.recv() => {
                    let Some((channel, payload)) = maybe else { break; };
                    if !announced {
                        announced = true;
                        if let Ok(mut st) = state.lock() {
                            st.signal_connected = true;
                            st.message = "the phone can reach this host".to_string();
                        }
                        eprintln!("[remote] peer authenticated, rpc pump running");
                    }
                    let ctx2 = ctx.clone();
                    let tx2 = rpc_tx.clone();
                    tokio::spawn(async move {
                        let replies = crate::rpc::handle(&ctx2, &channel, payload).await;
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
        eprintln!("[remote] signal ended; reconnecting with a fresh ticket");
        tokio::time::sleep(Duration::from_secs(5)).await;
    }
}
