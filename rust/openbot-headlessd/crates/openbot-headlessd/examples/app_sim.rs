//! app_sim — end-to-end simulator of the phone app against the Rust host.
//!
//! Acts as a real client: creates a remote session with the account API,
//! connects to Signal, negotiates WebRTC, completes the Ed25519 auth
//! handshake, then drives the rpc channel (`http.request`) through
//! compatibility -> agents -> sidebar layout -> a chat round-trip whose
//! reply must contain a marker word. Exits 0 only if every step passes.
//!
//! Usage: cargo run --release --example app_sim

use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use aes_gcm::aead::{Aead, Payload};
use aes_gcm::{Aes256Gcm, KeyInit};
use anyhow::{bail, Context, Result};
use base64::{
    engine::general_purpose::STANDARD as B64, engine::general_purpose::URL_SAFE_NO_PAD as B64URL,
    Engine,
};
use bytes::Bytes;
use ed25519_dalek::pkcs8::DecodePublicKey;
use ed25519_dalek::{Signature, Signer, SigningKey, VerifyingKey};
use futures_util::{SinkExt, StreamExt};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use tokio::sync::mpsc;
use tokio_tungstenite::tungstenite::Message;

fn user_data() -> String {
    std::env::var("OPENBOT_USER_DATA")
        .ok()
        .filter(|value| !value.is_empty())
        .unwrap_or_else(|| "/var/lib/openbot/.config/OpenBot".to_string())
}

fn step(name: &str, ok: bool, detail: &str) {
    println!(
        "[sim] {} {} {}",
        if ok { "PASS" } else { "FAIL" },
        name,
        detail
    );
}

fn load_session_token() -> Result<(String, String)> {
    // returns (session_token, api_url)
    let user_data = user_data();
    let key_text = std::fs::read_to_string(format!("{user_data}/secret-storage.key"))?;
    let key_bytes = B64.decode(key_text.trim())?;
    if key_bytes.len() != 32 {
        bail!("bad key file length");
    }
    let blob_text = std::fs::read_to_string(format!("{user_data}/openbot-central-auth-v1.bin"))?;
    let blob = B64.decode(blob_text.trim())?;
    if blob.len() < 32 || &blob[0..4] != b"obk1" {
        bail!("session blob is not obk1");
    }
    let cipher = Aes256Gcm::new_from_slice(&key_bytes).map_err(|_| anyhow::anyhow!("bad key"))?;
    let nonce = aes_gcm::Nonce::from_slice(&blob[4..16]);
    let mut ct = blob[32..].to_vec();
    ct.extend_from_slice(&blob[16..32]);
    let plain = cipher
        .decrypt(nonce, Payload { msg: &ct, aad: &[] })
        .map_err(|_| anyhow::anyhow!("session decrypt failed"))?;
    let value: Value = serde_json::from_slice(&plain)?;
    let token = value
        .get("sessionToken")
        .and_then(Value::as_str)
        .filter(|t| !t.is_empty())
        .ok_or_else(|| anyhow::anyhow!("no sessionToken"))?
        .to_string();
    let api = std::env::var("OPENBOT_AUTH_API_URL")
        .ok()
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| "https://api.openbot.run".to_string())
        .trim_end_matches('/')
        .to_string();
    Ok((token, api))
}

fn team_host() -> Result<(String, String, String)> {
    // (host_id, host_name, host_public_key_pem)
    let text = std::fs::read_to_string(format!("{}/openbot-team-server-v2.json", user_data()))?;
    let value: Value = serde_json::from_str(&text)?;
    let active = value
        .get("activeAccountId")
        .and_then(Value::as_str)
        .unwrap_or("");
    let hosts = value
        .get("hosts")
        .and_then(Value::as_array)
        .ok_or_else(|| anyhow::anyhow!("no hosts"))?;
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
        .ok_or_else(|| anyhow::anyhow!("no host"))?;
    Ok((
        host.get("serverId")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string(),
        host.get("serverName")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string(),
        host.get("publicKey")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string(),
    ))
}

fn spki_pem(pubkey: &[u8; 32]) -> String {
    // Ed25519 SubjectPublicKeyInfo DER prefix + 32 raw key bytes, PEM wrapped.
    let mut der = vec![
        0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00,
    ];
    der.extend_from_slice(pubkey);
    let b64 = B64.encode(&der);
    let mut pem = String::from("-----BEGIN PUBLIC KEY-----\n");
    let mut i = 0;
    while i < b64.len() {
        let end = (i + 64).min(b64.len());
        pem.push_str(&b64[i..end]);
        pem.push('\n');
        i = end;
    }
    pem.push_str("-----END PUBLIC KEY-----\n");
    pem
}

fn sdp_fingerprint(sdp: &str) -> Option<String> {
    for line in sdp.lines() {
        let line = line.trim_end_matches('\r');
        if let Some(rest) = line
            .to_ascii_lowercase()
            .strip_prefix("a=fingerprint:sha-256")
        {
            let fp = rest.trim().to_ascii_uppercase();
            if !fp.is_empty() {
                return Some(fp);
            }
        }
    }
    None
}

fn random_bytes(n: usize) -> Vec<u8> {
    use std::io::Read;
    let mut buf = vec![0u8; n];
    if let Ok(mut f) = std::fs::File::open("/dev/urandom") {
        let _ = f.read_exact(&mut buf);
    }
    buf
}

fn new_uuid() -> String {
    let b = random_bytes(16);
    let hex: Vec<String> = b.iter().map(|x| format!("{x:02x}")).collect();
    format!(
        "{}-{}-{}-{}-{}",
        hex[0..4].join(""),
        hex[4..6].join(""),
        hex[6..8].join(""),
        hex[8..10].join(""),
        hex[10..16].join("")
    )
}

struct Incoming {
    kind: String,
    text: String,
    binary: Option<Vec<u8>>,
}

// Both the queue receipt and the user's message can echo the challenge.
// Count only assistant deltas and never join chunks from different messages.
#[derive(Default)]
struct ReplyProbe {
    message: String,
    tail: String,
}

impl ReplyProbe {
    fn observe(&mut self, incoming: &Incoming, agent: &str, marker: &str) -> bool {
        if incoming.kind != "events" {
            return false;
        }
        let Ok(frame) = serde_json::from_str::<Value>(&incoming.text) else {
            return false;
        };
        let p = &frame["payload"];
        if p["type"] != "conversation-delta" || p["botId"].as_str() != Some(agent) {
            return false;
        }
        let (Some(id), Some(delta)) = (p["messageId"].as_str(), p["delta"].as_str()) else {
            return false;
        };
        if id.is_empty() {
            return false;
        }
        if id != self.message {
            self.tail.clear();
            self.message = id.to_owned();
        }
        // The challenge is ASCII. Keep only a possible prefix across frames.
        for byte in delta.bytes() {
            if !byte.is_ascii() {
                self.tail.clear();
                continue;
            }
            self.tail.push(byte.to_ascii_lowercase() as char);
            while !marker.starts_with(&self.tail) {
                self.tail.remove(0);
            }
            if self.tail == marker {
                return true;
            }
        }
        false
    }
}

#[test]
fn reply_probe_rejects_echoes_and_tracks_split_deltas() {
    let mut probe = ReplyProbe::default();
    let mut check = |kind: &str, event: &str, bot: &str, id: &str, delta: &str| {
        let incoming = Incoming {
            kind: kind.into(),
            binary: None,
            text: json!({"payload": {
                "type": event, "botId": bot, "messageId": id, "delta": delta
            }})
            .to_string(),
        };
        probe.observe(&incoming, "a", "pong42")
    };
    let delta = "conversation-delta";
    assert!(!check("rpc", delta, "a", "1", "pong42"));
    assert!(!check("events", "message", "a", "1", "pong42"));
    assert!(!check("events", delta, "b", "1", "pong42"));
    assert!(!check("events", delta, "a", "1", "pong"));
    assert!(!check("events", delta, "a", "2", "42"));
    assert!(!check("events", delta, "a", "2", "✅ PON"));
    assert!(check("events", delta, "a", "2", "G42\n"));
}

/// Decode one OBW2 frame (text or binary) into its reassembled payload.
fn decode_frame(
    assemblies: &mut HashMap<u32, (usize, Vec<u8>)>,
    data: &[u8],
) -> Option<(u8, Vec<u8>)> {
    if data.len() < 17 || &data[0..4] != b"OBW2" {
        return None;
    }
    let be32 = |o: usize| u32::from_be_bytes([data[o], data[o + 1], data[o + 2], data[o + 3]]);
    let (message_id, total, offset, ty) = (be32(4), be32(8) as usize, be32(12) as usize, data[16]);
    if !matches!(ty, 1 | 2) || total > 2 * 1024 * 1024 {
        return None;
    }
    let entry = assemblies
        .entry(message_id)
        .or_insert_with(|| (total, Vec::new()));
    if offset != entry.1.len() {
        return None;
    }
    entry.1.extend_from_slice(&data[17..]);
    if entry.1.len() >= total {
        let (_, buf) = assemblies.remove(&message_id)?;
        Some((ty, buf))
    } else {
        None
    }
}

/// Encode one logical binary payload as OBW2 type-2 frames (≤ 64 KiB − 17).
fn encode_binary_frames(message_id: u32, bytes: &[u8]) -> Vec<Vec<u8>> {
    const CHUNK: usize = 64 * 1024 - 17;
    let mut out = Vec::new();
    let mut offset = 0usize;
    while offset < bytes.len() {
        let end = (offset + CHUNK).min(bytes.len());
        let mut frame = Vec::with_capacity(17 + (end - offset));
        frame.extend_from_slice(b"OBW2");
        frame.extend_from_slice(&message_id.to_be_bytes());
        frame.extend_from_slice(&(bytes.len() as u32).to_be_bytes());
        frame.extend_from_slice(&(offset as u32).to_be_bytes());
        frame.push(2);
        frame.extend_from_slice(&bytes[offset..end]);
        out.push(frame);
        offset = end;
    }
    out
}

async fn bearer(client: &reqwest::Client, api: &str, session_token: &str) -> String {
    let url = format!("{api}/v1/auth/access-token");
    if let Ok(resp) = client.post(&url).bearer_auth(session_token).send().await {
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
    session_token.to_string()
}

#[tokio::main]
async fn main() {
    let attempt_run = async {
        let mut attempt = 0usize;
        loop {
            attempt += 1;
            match run().await {
                Ok(()) => return Ok::<(), anyhow::Error>(()),
                Err(e) => {
                    let msg = format!("{e:#}");
                    if msg.contains("host_unavailable") && attempt < 4 {
                        println!("[sim] host not bound yet, retrying (attempt {attempt})");
                        tokio::time::sleep(Duration::from_secs(5)).await;
                        continue;
                    }
                    return Err(e);
                }
            }
        }
    };
    let code = match tokio::time::timeout(Duration::from_secs(600), attempt_run).await {
        Ok(Ok(())) => {
            println!("[sim] RESULT PASS");
            0
        }
        Ok(Err(e)) => {
            println!("[sim] RESULT FAIL: {e:#}");
            1
        }
        Err(_) => {
            println!("[sim] RESULT FAIL: overall timeout");
            1
        }
    };
    std::process::exit(code);
}

async fn run() -> Result<()> {
    let (host_id, host_name, host_pub_pem) = team_host().context("load identity")?;
    step(
        "identity",
        !host_id.is_empty(),
        &format!("host={host_name}"),
    );

    // Harness mode: a local fake account/Signal (examples/fake_account_signal.rs)
    // supplies the ticket, the signal URL and the client identity, so no real
    // account, no internet and no desktop-app identity are touched.
    let harness_ticket = std::env::var("OPENBOT_SIM_TICKET")
        .ok()
        .filter(|v| !v.is_empty());
    let harness_signal = std::env::var("OPENBOT_SIM_SIGNAL_URL")
        .ok()
        .filter(|v| !v.is_empty());
    let harness_mode = harness_ticket.is_some() && harness_signal.is_some();

    let seed_vec = if harness_mode {
        match std::env::var("OPENBOT_SIM_CLIENT_SEED")
            .ok()
            .filter(|v| !v.is_empty())
        {
            Some(encoded) => {
                let bytes = B64URL.decode(encoded.trim_end_matches('='))?;
                if bytes.len() != 32 {
                    bail!("OPENBOT_SIM_CLIENT_SEED must decode to 32 bytes");
                }
                bytes
            }
            None => random_bytes(32),
        }
    } else {
        random_bytes(32)
    };
    let mut seed = [0u8; 32];
    seed.copy_from_slice(&seed_vec);
    let signing = SigningKey::from_bytes(&seed);
    let client_pub_pem = spki_pem(signing.verifying_key().as_bytes());
    let client_nonce = B64URL.encode(random_bytes(16));

    let (session_id, ticket, signal_url, saved_resume) = if let (Some(ticket), Some(signal_url)) =
        (harness_ticket, harness_signal)
    {
        let session_id = std::env::var("OPENBOT_SIM_SESSION_ID")
            .ok()
            .filter(|v| !v.is_empty())
            .ok_or_else(|| anyhow::anyhow!("OPENBOT_SIM_SESSION_ID is required in harness mode"))?;
        step("harness", true, "local account/signal");
        (session_id, ticket, signal_url, None)
    } else {
        let (session_token, api) = load_session_token().context("load session")?;
        let client = reqwest::Client::builder()
            .timeout(Duration::from_secs(20))
            .build()?;
        let bearer = bearer(&client, &api, &session_token).await;

        let start: Value = client
            .post(format!("{api}/v2/remote/sessions/"))
            .bearer_auth(&session_token)
            .json(&json!({ "hostId": host_id, "clientPublicKey": client_pub_pem }))
            .send()
            .await
            .context("start session request")?
            .error_for_status()
            .context("start session status")?
            .json()
            .await
            .context("start session body")?;
        let session_id = start
            .get("sessionId")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| anyhow::anyhow!("start session: no sessionId"))?
            .to_string();
        step(
            "session",
            true,
            &format!("session={}", &session_id[..8.min(session_id.len())]),
        );
        let sim_state_path = "/tmp/opencode/app-sim-state.json";
        let saved_resume: Option<String> = std::fs::read_to_string(sim_state_path)
            .ok()
            .and_then(|t| serde_json::from_str::<Value>(&t).ok())
            .filter(|v| v.get("sessionId").and_then(Value::as_str) == Some(session_id.as_str()))
            .and_then(|v| {
                v.get("resumeToken")
                    .and_then(Value::as_str)
                    .map(|s| s.to_string())
            });

        let ticket_resp: Value = client
            .post(format!("{api}/v2/remote/sessions/{session_id}/ticket"))
            .bearer_auth(&bearer)
            .json(&json!({ "clientPublicKey": client_pub_pem }))
            .send()
            .await
            .context("ticket request")?
            .error_for_status()
            .context("ticket status")?
            .json()
            .await
            .context("ticket body")?;
        let ticket = ticket_resp
            .get("ticket")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| anyhow::anyhow!("ticket: empty"))?
            .to_string();
        let signal_url = ticket_resp
            .get("signalUrl")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .ok_or_else(|| anyhow::anyhow!("ticket: no signalUrl"))?
            .to_string();
        step("ticket", true, "ok");
        (session_id, ticket, signal_url, saved_resume)
    };

    let (ws, _) = tokio_tungstenite::connect_async(&signal_url)
        .await
        .map_err(|_| anyhow::anyhow!("signal connect failed"))?;
    let (mut ws_tx, mut ws_rx) = ws.split();
    let mut hello = json!({"type":"hello","version":1,"peer":"client","token":ticket.clone(),"goAway":true,"waitForHost":true});
    if let Some(resume) = &saved_resume {
        hello["token"] = json!(resume);
    } else {
        hello["resumeFrom"] = json!(session_id);
    }
    ws_tx
        .send(Message::Text(hello.to_string()))
        .await
        .map_err(|_| anyhow::anyhow!("signal hello failed"))?;
    step("signal", true, "hello sent");

    // --- WebRTC offerer side -------------------------------------------------
    use webrtc::api::APIBuilder;
    use webrtc::data_channel::data_channel_state::RTCDataChannelState;
    use webrtc::ice_transport::ice_server::RTCIceServer;
    use webrtc::peer_connection::configuration::RTCConfiguration;
    use webrtc::peer_connection::sdp::session_description::RTCSessionDescription;

    let connection_id = Arc::new(tokio::sync::Mutex::new(new_uuid()));
    let (app_tx, mut app_rx) = mpsc::channel::<Incoming>(128);

    // signal pump: forward pc<->ws
    let (sig_tx, mut sig_rx) = mpsc::channel::<Value>(256);
    let ws_task = tokio::spawn(async move {
        while let Some(v) = sig_rx.recv().await {
            if ws_tx.send(Message::Text(v.to_string())).await.is_err() {
                break;
            }
        }
    });

    let mut ready_ice: Vec<RTCIceServer> = Vec::new();
    // Wait for the Signal server to bind us to the host (`ready`) before
    // sending the offer — offering earlier is rejected permission_denied.
    let ready_deadline = tokio::time::Instant::now() + Duration::from_secs(60);
    let mut ready = false;
    while !ready {
        match tokio::time::timeout(Duration::from_secs(20), ws_rx.next()).await {
            Ok(Some(Ok(Message::Text(text)))) => {
                let value: Value = serde_json::from_str(&text).unwrap_or(Value::Null);
                eprintln!(
                    "[sim] signal type={}",
                    value.get("type").and_then(Value::as_str).unwrap_or("?")
                );
                match value.get("type").and_then(Value::as_str).unwrap_or("") {
                    "ready" => {
                        if !harness_mode {
                            if let Some(rt) = value.get("resumeToken").and_then(Value::as_str) {
                                let _ = std::fs::write(
                                    "/tmp/opencode/app-sim-state.json",
                                    json!({"sessionId": session_id, "resumeToken": rt}).to_string(),
                                );
                            }
                        }
                        ready_ice = parse_ice_servers_sim(&value);
                        ready = true;
                    }
                    "error" => {
                        let code = value.get("code").and_then(Value::as_str).unwrap_or("?");
                        bail!("signal error before ready code={code}");
                    }
                    _ => {}
                }
            }
            Ok(Some(_)) => {}
            Ok(None) => bail!("signal closed before ready"),
            Err(_) => {
                if tokio::time::Instant::now() > ready_deadline {
                    bail!("timeout waiting signal ready");
                }
            }
        }
    }
    step("signal-ready", true, "ready");
    let api_med = APIBuilder::new().build();
    let pc = Arc::new(
        api_med
            .new_peer_connection(RTCConfiguration {
                ice_servers: if ready_ice.is_empty() {
                    vec![RTCIceServer {
                        urls: vec!["stun:stun.l.google.com:19302".to_string()],
                        ..Default::default()
                    }]
                } else {
                    ready_ice
                },
                ..Default::default()
            })
            .await
            .context("pc create")?,
    );
    {
        pc.on_peer_connection_state_change(Box::new(move |st| {
            Box::pin(async move {
                eprintln!("[sim] pc state={st:?}");
            })
        }));
    }
    let mut channels: HashMap<String, Arc<webrtc::data_channel::RTCDataChannel>> = HashMap::new();
    for (kind, label) in [
        ("rpc", "openbot-team-v2-rpc"),
        ("events", "openbot-team-v2-events"),
        ("files", "openbot-team-v2-files"),
        ("desktop", "openbot.remote-desktop.signal.v1"),
    ] {
        let dc = pc
            .create_data_channel(label, None)
            .await
            .context("create channel")?;
        let tx = app_tx.clone();
        let kind_owned = kind.to_string();
        let assemblies = Arc::new(tokio::sync::Mutex::new(
            HashMap::<u32, (usize, Vec<u8>)>::new(),
        ));
        let assemblies2 = assemblies.clone();
        dc.on_message(Box::new(move |msg| {
            let tx = tx.clone();
            let kind_owned = kind_owned.clone();
            let assemblies = assemblies2.clone();
            Box::pin(async move {
                let incoming = if msg.is_string {
                    Incoming {
                        kind: kind_owned,
                        text: String::from_utf8_lossy(&msg.data).into_owned(),
                        binary: None,
                    }
                } else {
                    let mut guard = assemblies.lock().await;
                    match decode_frame(&mut guard, &msg.data) {
                        Some((1, buf)) => Incoming {
                            kind: kind_owned,
                            text: String::from_utf8_lossy(&buf).into_owned(),
                            binary: None,
                        },
                        Some((2, buf)) => Incoming {
                            kind: kind_owned,
                            text: String::new(),
                            binary: Some(buf),
                        },
                        _ => {
                            return;
                        }
                    }
                };
                let _ = tx.send(incoming).await;
            })
        }));
        channels.insert(kind.to_string(), dc);
    }
    let sig_tx2 = sig_tx.clone();
    let connection_id_cb = connection_id.clone();
    pc.on_ice_candidate(Box::new(move |candidate| {
        let tx = sig_tx2.clone();
        let connection_id_cb = connection_id_cb.clone();
        Box::pin(async move {
            let cid = connection_id_cb.lock().await.clone();
            if let Some(candidate) = candidate {
                if let Ok(init) = candidate.to_json() {
                    let _ = tx
                        .send(json!({
                            "type": "ice-candidate", "version": 1,
                            "connectionId": cid, "channel": "team",
                            "candidate": init.candidate,
                            "sdpMid": init.sdp_mid,
                            "sdpMLineIndex": init.sdp_mline_index,
                        }))
                        .await;
                }
            }
        })
    }));
    let offer = pc.create_offer(None).await.context("create offer")?;
    pc.set_local_description(offer)
        .await
        .context("set local offer")?;
    let local_sdp = pc
        .local_description()
        .await
        .map(|d| d.sdp)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| anyhow::anyhow!("no local sdp"))?;
    let sdp_for_offer = local_sdp.clone();
    let connection_id = connection_id.lock().await.clone();
    let _ = sig_tx
        .send(json!({
            "type": "offer", "version": 1,
            "connectionId": connection_id, "channel": "team",
            "sdp": sdp_for_offer,
        }))
        .await;
    step("offer", true, "sent");

    // signal receive loop (in main task, with deadline handling below)
    let mut answer_sdp: Option<String> = None;
    let mut ready_seen = false;
    let deadline = tokio::time::Instant::now() + Duration::from_secs(60);
    while answer_sdp.is_none() {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        if remaining.is_zero() {
            bail!("timeout waiting for answer");
        }
        match tokio::time::timeout(remaining, ws_rx.next()).await {
            Ok(Some(Ok(Message::Text(text)))) => {
                let value: Value = serde_json::from_str(&text).unwrap_or(Value::Null);
                let ty = value.get("type").and_then(Value::as_str).unwrap_or("");
                match ty {
                    "ready" | "host-waiting" => {
                        ready_seen = true;
                        step("signal-ready", true, ty);
                    }
                    "answer" => {
                        if let Some(sdp) = value.get("sdp").and_then(Value::as_str) {
                            answer_sdp = Some(sdp.to_string());
                        }
                    }
                    "ice-candidate" => {
                        if let Some(init) = parse_candidate(&value) {
                            let _ = pc.add_ice_candidate(init).await;
                        }
                    }
                    "error" => {
                        let code = value.get("code").and_then(Value::as_str).unwrap_or("?");
                        bail!("signal error code={code}");
                    }
                    _ => {}
                }
            }
            Ok(Some(_)) => {}
            Ok(None) => bail!("signal closed before answer"),
            Err(_) => bail!("timeout waiting for answer"),
        }
    }
    let _ = ready_seen;
    let answer_sdp = answer_sdp.unwrap();
    pc.set_remote_description(
        RTCSessionDescription::answer(answer_sdp.clone()).context("parse answer sdp")?,
    )
    .await
    .context("set remote answer")?;
    step("answer", true, "applied");
    // Keep forwarding trickled ICE candidates from the host after the answer:
    // the answer SDP itself carries none yet (gathering finishes async).
    {
        let pc2 = pc.clone();
        tokio::spawn(async move {
            while let Some(msg) = ws_rx.next().await {
                if let Ok(Message::Text(text)) = msg {
                    let value: Value = serde_json::from_str(&text).unwrap_or(Value::Null);
                    if value.get("type").and_then(Value::as_str) == Some("ice-candidate") {
                        if let Some(init) = parse_candidate(&value) {
                            let _ = pc2.add_ice_candidate(init).await;
                        }
                    }
                }
            }
        });
    }

    // wait for rpc channel open
    let rpc_dc = channels
        .get("rpc")
        .cloned()
        .ok_or_else(|| anyhow::anyhow!("no rpc channel"))?;
    let wait_deadline = tokio::time::Instant::now() + Duration::from_secs(30);
    while rpc_dc.ready_state() != RTCDataChannelState::Open {
        if tokio::time::Instant::now() > wait_deadline {
            bail!(
                "rpc channel not open in 30s (state={:?})",
                rpc_dc.ready_state()
            );
        }
        tokio::time::sleep(Duration::from_millis(200)).await;
    }
    step("channels", true, "rpc open");

    // --- auth handshake -------------------------------------------------------
    let client_fp =
        sdp_fingerprint(&local_sdp).ok_or_else(|| anyhow::anyhow!("no client fingerprint"))?;
    let host_fp =
        sdp_fingerprint(&answer_sdp).ok_or_else(|| anyhow::anyhow!("no host fingerprint"))?;
    let transcript = serde_json::to_string(&vec![
        "openbot-team-v2-auth".to_string(),
        host_id.clone(),
        session_id.clone(),
        ticket.clone(),
        client_pub_pem.clone(),
        client_nonce.clone(),
        String::new(),
        client_fp.clone(),
        host_fp.clone(),
    ])?;
    let signature = B64URL.encode(signing.sign(transcript.as_bytes()).to_bytes());
    let auth_init = json!({
        "version": 2, "type": "auth-init",
        "ticket": ticket,
        "clientPublicKey": client_pub_pem,
        "clientNonce": client_nonce,
        "signature": signature,
    });
    rpc_dc
        .send_text(auth_init.to_string())
        .await
        .context("send auth-init")?;

    let mut host_nonce: Option<String> = None;
    let auth_deadline = tokio::time::Instant::now() + Duration::from_secs(30);
    while host_nonce.is_none() {
        let Some(frame) = recv_until(&mut app_rx, "rpc", auth_deadline).await? else {
            bail!("timeout waiting auth-ready");
        };
        let value: Value = serde_json::from_str(&frame.text).unwrap_or(Value::Null);
        let ty = value.get("type").and_then(Value::as_str).unwrap_or("");
        if ty == "auth-ready" {
            host_nonce = value
                .get("hostNonce")
                .and_then(Value::as_str)
                .map(|s| s.to_string());
            // verify host signature over transcript with hostNonce filled
            let hn = host_nonce.clone().unwrap_or_default();
            let host_transcript = serde_json::to_string(&vec![
                "openbot-team-v2-auth".to_string(),
                host_id.clone(),
                session_id.clone(),
                ticket.clone(),
                client_pub_pem.clone(),
                client_nonce.clone(),
                hn.clone(),
                client_fp.clone(),
                host_fp.clone(),
            ])?;
            let sig_b64 = value.get("signature").and_then(Value::as_str).unwrap_or("");
            let sig_ok = (|| -> Option<bool> {
                let sig_bytes = B64URL.decode(sig_b64).ok()?;
                let sig = Signature::from_slice(&sig_bytes).ok()?;
                let vk = VerifyingKey::from_public_key_pem(&host_pub_pem).ok()?;
                Some(vk.verify_strict(host_transcript.as_bytes(), &sig).is_ok())
            })()
            .unwrap_or(false);
            step("auth-host-signature", sig_ok, "");
            let complete = json!({
                "version": 2, "type": "auth-complete",
                "clientNonce": client_nonce,
                "hostNonce": hn,
            });
            rpc_dc
                .send_text(complete.to_string())
                .await
                .context("send auth-complete")?;
        } else {
            bail!("unexpected frame before auth-ready: type={ty}");
        }
    }
    // expect auth-confirmed
    let conf_deadline = tokio::time::Instant::now() + Duration::from_secs(15);
    loop {
        let Some(frame) = recv_until(&mut app_rx, "rpc", conf_deadline).await? else {
            bail!("timeout waiting auth-confirmed");
        };
        let value: Value = serde_json::from_str(&frame.text).unwrap_or(Value::Null);
        if value.get("type").and_then(Value::as_str) == Some("auth-confirmed") {
            break;
        }
    }
    step("auth", true, "confirmed");

    // --- rpc probes ------------------------------------------------------------
    let compat = rpc_request(
        &rpc_dc,
        &mut app_rx,
        "sim-compat",
        "GET",
        "/v1/compatibility",
        json!(null),
    )
    .await?;
    if harness_mode {
        if let Some(path) = std::env::var_os("OPENBOT_SIM_COMPATIBILITY_FILE") {
            std::fs::write(path, serde_json::to_vec_pretty(&compat["body"])?)
                .context("save compatibility response for contract verification")?;
        }
    }
    step(
        "compatibility",
        compat.get("status").and_then(Value::as_u64) == Some(200),
        &format!(
            "status={}",
            compat
                .get("status")
                .map(|v| v.to_string())
                .unwrap_or_default()
        ),
    );

    // A protocol-10 peer compresses the baseline out of `capabilities`
    // (`encodeTeamCapabilitiesV10`): the baseline marker is gone and only
    // unserved baseline capabilities stay in `absent`. The request must
    // still be served, not rejected with 426.
    if harness_mode {
        let compressed = rpc_request_payload(
            &rpc_dc,
            &mut app_rx,
            "sim-compat-compressed",
            json!({
                "method": "GET",
                "path": "/v1/agents",
                "body": Value::Null,
                "capabilities": ["long-capability-lists-v1"],
                "absent": ["mac-apps-limit-v1", "workspace-only-process-limit-v1"],
            }),
        )
        .await?;
        step(
            "compatibility-compressed",
            compressed.get("status").and_then(Value::as_u64) == Some(200),
            &format!(
                "status={:?}",
                compressed.get("status").and_then(Value::as_u64)
            ),
        );
    }

    let agents = rpc_request(
        &rpc_dc,
        &mut app_rx,
        "sim-agents",
        "GET",
        "/v1/agents",
        json!(null),
    )
    .await?;
    let agents_body = agents.get("body").cloned().unwrap_or(Value::Null);
    let agent_id = find_first_agent_id(&agents_body);
    step(
        "agents",
        agents.get("status").and_then(Value::as_u64) == Some(200) && agent_id.is_some(),
        &format!(
            "status={} first={}",
            agents
                .get("status")
                .map(|v| v.to_string())
                .unwrap_or_default(),
            agent_id.clone().unwrap_or_default()
        ),
    );
    let agent_id = agent_id.ok_or_else(|| anyhow::anyhow!("no agent id in list"))?;

    let layout = rpc_request(
        &rpc_dc,
        &mut app_rx,
        "sim-layout",
        "POST",
        "/v1/sidebar-folders",
        json!({}),
    )
    .await?;
    let layout_body = layout.get("body").cloned().unwrap_or(Value::Null);
    let order: Vec<String> = layout_body
        .get("order")
        .and_then(Value::as_array)
        .map(|a| {
            a.iter()
                .filter_map(Value::as_str)
                .map(|s| s.to_string())
                .collect()
        })
        .unwrap_or_default();
    let sections: Vec<String> = layout_body
        .get("sections")
        .and_then(Value::as_array)
        .map(|a| {
            a.iter()
                .filter_map(|s| s.get("id").and_then(Value::as_str).map(|s| s.to_string()))
                .collect()
        })
        .unwrap_or_default();
    let mut expected: Vec<String> = vec!["people".into(), "unassigned".into()];
    expected.extend(sections.iter().cloned());
    let layout_ok = layout.get("status").and_then(Value::as_u64) == Some(200)
        && order.len() == expected.len()
        && expected.iter().all(|e| order.contains(e));
    step("sidebar-layout", layout_ok, &format!("order={order:?}"));

    if harness_mode {
        harness_extras(&rpc_dc, channels.get("files"), &mut app_rx, &agent_id).await?;
    }

    // chat round-trip with marker; collect rpc response + events until marker seen
    let marker = if harness_mode {
        "reply-ok".to_owned()
    } else {
        format!("pong{}", &new_uuid()[..8])
    };
    let prompt_word = marker.to_ascii_uppercase();
    let mut probe = ReplyProbe::default();
    let send_body = json!({"text": format!("Responda apenas com a palavra: {prompt_word}")});
    let rpc_dc2 = rpc_dc.clone();
    let frame = json!({
        "version": 2, "type": "request", "requestId": "sim-msg",
        "operation": "http.request",
        "payload": {"method": "POST", "path": format!("/v1/agents/{agent_id}/messages"), "body": send_body,
                    "capabilities": ["capability-baseline-v1", "long-capability-lists-v1"]},
    });
    rpc_dc2
        .send_text(frame.to_string())
        .await
        .context("send messages frame")?;
    let mut found = String::new();
    let chat_deadline =
        tokio::time::Instant::now() + Duration::from_secs(if harness_mode { 40 } else { 240 });
    while tokio::time::Instant::now() < chat_deadline {
        let remaining = chat_deadline.saturating_duration_since(tokio::time::Instant::now());
        match tokio::time::timeout(remaining, app_rx.recv()).await {
            Ok(Some(incoming)) => {
                if probe.observe(&incoming, &agent_id, &marker) {
                    found = incoming.kind;
                    break;
                }
            }
            _ => break,
        }
    }
    step("chat-reply", !found.is_empty(), &format!("via={found}"));

    if harness_mode && std::env::var("OPENBOT_SIM_INTERRUPT").ok().as_deref() == Some("1") {
        interrupt_and_check(&rpc_dc, &mut app_rx, &agent_id).await?;
    }

    // CRUD extras over the same rpc channel (memories, routines, pins,
    // search, reactions, delete, context clear). Runs after chat/interrupt
    // and before the final RESULT; any FAIL fails the whole sim.
    if harness_mode {
        harness_crud_extras(&rpc_dc, &mut app_rx, &agent_id).await?;
    }

    ws_task.abort();
    if found.is_empty() {
        bail!("chat marker not seen");
    }
    Ok(())
}

async fn recv_until(
    rx: &mut mpsc::Receiver<Incoming>,
    kind: &str,
    deadline: tokio::time::Instant,
) -> Result<Option<Incoming>> {
    while tokio::time::Instant::now() < deadline {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        match tokio::time::timeout(remaining, rx.recv()).await {
            Ok(Some(frame)) => {
                if frame.kind == kind {
                    return Ok(Some(frame));
                }
            }
            Ok(None) => return Ok(None),
            Err(_) => return Ok(None),
        }
    }
    Ok(None)
}

fn parse_ice_servers_sim(value: &Value) -> Vec<webrtc::ice_transport::ice_server::RTCIceServer> {
    let mut out = Vec::new();
    if let Some(servers) = value.get("iceServers").and_then(Value::as_array) {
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
            out.push(webrtc::ice_transport::ice_server::RTCIceServer {
                urls,
                username: server
                    .get("username")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string(),
                credential: server
                    .get("credential")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string(),
                credential_type:
                    webrtc::ice_transport::ice_credential_type::RTCIceCredentialType::Password,
            });
        }
    }
    out
}

fn parse_candidate(
    value: &Value,
) -> Option<webrtc::ice_transport::ice_candidate::RTCIceCandidateInit> {
    let candidate = value.get("candidate").and_then(Value::as_str)?.to_string();
    Some(webrtc::ice_transport::ice_candidate::RTCIceCandidateInit {
        candidate,
        sdp_mid: value
            .get("sdpMid")
            .and_then(Value::as_str)
            .map(|s| s.to_string()),
        sdp_mline_index: value
            .get("sdpMLineIndex")
            .and_then(Value::as_u64)
            .map(|n| n as u16),
        username_fragment: None,
    })
}

async fn rpc_request(
    dc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    request_id: &str,
    method: &str,
    path: &str,
    body: Value,
) -> Result<Value> {
    let payload = json!({
        "method": method,
        "path": path,
        "body": body,
        "capabilities": ["capability-baseline-v1", "long-capability-lists-v1"],
    });
    rpc_request_payload(dc, rx, request_id, payload).await
}

async fn rpc_request_payload(
    dc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    request_id: &str,
    payload: Value,
) -> Result<Value> {
    let frame = rpc_frame(dc, rx, request_id, payload).await?;
    if let Some(result) = frame.get("result") {
        return Ok(result.clone());
    }
    bail!(
        "rpc error frame: {}",
        frame
            .get("error")
            .map(|e| e.to_string())
            .unwrap_or_default()
    )
}

async fn rpc_frame(
    dc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    request_id: &str,
    payload: Value,
) -> Result<Value> {
    let frame = json!({
        "version": 2, "type": "request", "requestId": request_id,
        "operation": "http.request",
        "payload": payload,
    });
    dc.send_text(frame.to_string())
        .await
        .context("send rpc frame")?;
    let deadline = tokio::time::Instant::now() + Duration::from_secs(60);
    while tokio::time::Instant::now() < deadline {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        match tokio::time::timeout(remaining, rx.recv()).await {
            Ok(Some(incoming)) => {
                if incoming.kind != "rpc" {
                    continue;
                }
                let value: Value = serde_json::from_str(&incoming.text).unwrap_or(Value::Null);
                if value.get("requestId").and_then(Value::as_str) == Some(request_id) {
                    return Ok(value);
                }
            }
            Ok(None) => bail!("channel closed waiting rpc response"),
            Err(_) => bail!("timeout waiting rpc response for {request_id}"),
        }
    }
    bail!("timeout waiting rpc response for {request_id}")
}

fn find_first_agent_id(body: &Value) -> Option<String> {
    let list = body
        .as_array()
        .cloned()
        .or_else(|| body.get("agents").and_then(Value::as_array).cloned())
        .unwrap_or_default();
    list.first()
        .and_then(|a| a.get("id").or_else(|| a.get("agentId")))
        .and_then(Value::as_str)
        .map(|s| s.to_string())
}

// ---------------------------------------------------------------------------
// Harness extras: conversation page, attachment upload/download, interrupt.
// Only compiled-in code paths reachable with OPENBOT_SIM_TICKET set.
// ---------------------------------------------------------------------------

fn sha256_hex(data: &[u8]) -> String {
    let mut hasher = Sha256::new();
    hasher.update(data);
    format!("{:x}", hasher.finalize())
}

fn encode_file_chunk(transfer_id: &str, offset: u64, bytes: &[u8]) -> Vec<u8> {
    let id = transfer_id.as_bytes();
    let mut out = Vec::with_capacity(10 + id.len() + bytes.len());
    out.push(2u8);
    out.push(id.len() as u8);
    out.extend_from_slice(id);
    out.extend_from_slice(&offset.to_be_bytes());
    out.extend_from_slice(bytes);
    out
}

/// Reassemble raw `files`-channel chunk frames (already unwrapped from OBW2).
fn assemble_file_chunks(frames: &[Vec<u8>]) -> Option<(String, Vec<u8>)> {
    let mut transfer_id = String::new();
    let mut total = 0usize;
    let mut parts: Vec<(u64, Vec<u8>)> = Vec::new();
    for frame in frames {
        if frame.len() < 12 || frame[0] != 2 {
            return None;
        }
        let id_len = frame[1] as usize;
        if id_len == 0 || frame.len() < 10 + id_len {
            return None;
        }
        let id = std::str::from_utf8(&frame[2..2 + id_len]).ok()?.to_string();
        let offset = u64::from_be_bytes(frame[2 + id_len..10 + id_len].try_into().ok()?);
        let payload = &frame[10 + id_len..];
        transfer_id = id;
        total = total.max(offset as usize + payload.len());
        parts.push((offset, payload.to_vec()));
    }
    let mut buf = vec![0u8; total];
    for (offset, payload) in parts {
        let at = offset as usize;
        buf[at..at + payload.len()].copy_from_slice(&payload);
    }
    Some((transfer_id, buf))
}

async fn wait_files_text(
    rx: &mut mpsc::Receiver<Incoming>,
    needle: &str,
    timeout: Duration,
) -> Result<String> {
    let deadline = tokio::time::Instant::now() + timeout;
    while tokio::time::Instant::now() < deadline {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        match tokio::time::timeout(remaining, rx.recv()).await {
            Ok(Some(incoming)) if incoming.kind == "files" && incoming.text.contains(needle) => {
                return Ok(incoming.text);
            }
            Ok(Some(_)) => {}
            _ => break,
        }
    }
    bail!("timeout waiting files frame {needle}")
}

async fn rpc_frame_collect_files(
    dc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    request_id: &str,
    payload: Value,
) -> Result<(Value, Vec<Vec<u8>>, Vec<String>)> {
    let frame = json!({
        "version": 2, "type": "request", "requestId": request_id,
        "operation": "http.request",
        "payload": payload,
    });
    dc.send_text(frame.to_string())
        .await
        .context("send rpc frame")?;
    let mut binaries: Vec<Vec<u8>> = Vec::new();
    let mut texts: Vec<String> = Vec::new();
    let mut response: Option<Value> = None;
    let mut complete_seen = false;
    let hard_deadline = tokio::time::Instant::now() + Duration::from_secs(30);
    while tokio::time::Instant::now() < hard_deadline {
        let wait = if response.is_some() {
            Duration::from_millis(1500)
        } else {
            hard_deadline.saturating_duration_since(tokio::time::Instant::now())
        };
        match tokio::time::timeout(wait, rx.recv()).await {
            Ok(Some(incoming)) => {
                if incoming.kind == "files" {
                    match incoming.binary {
                        Some(bytes) => binaries.push(bytes),
                        None => {
                            if incoming.text.contains("\"file-complete\"") {
                                complete_seen = true;
                            }
                            texts.push(incoming.text);
                        }
                    }
                    if complete_seen && response.is_some() {
                        break;
                    }
                    continue;
                }
                if incoming.kind == "rpc" {
                    let value: Value = serde_json::from_str(&incoming.text).unwrap_or(Value::Null);
                    if value.get("requestId").and_then(Value::as_str) == Some(request_id) {
                        response = Some(value);
                        if complete_seen {
                            break;
                        }
                    }
                }
            }
            Ok(None) => break,
            Err(_) => {
                if response.is_some() {
                    break;
                }
                bail!("timeout waiting rpc response for {request_id}");
            }
        }
    }
    match response {
        Some(frame) => Ok((frame, binaries, texts)),
        None => bail!("timeout waiting rpc response for {request_id}"),
    }
}

async fn harness_extras(
    rpc: &Arc<webrtc::data_channel::RTCDataChannel>,
    files: Option<&Arc<webrtc::data_channel::RTCDataChannel>>,
    rx: &mut mpsc::Receiver<Incoming>,
    agent_id: &str,
) -> Result<()> {
    let files = files
        .cloned()
        .ok_or_else(|| anyhow::anyhow!("no files channel"))?;

    // conversation-page over the rpc channel
    let page = rpc_request(
        rpc,
        rx,
        "sim-page",
        "GET",
        &format!("/v1/agents/{agent_id}/conversation-page?limit=10"),
        json!(null),
    )
    .await?;
    let page_ok = page.get("status").and_then(Value::as_u64) == Some(200)
        && page
            .pointer("/body/messages")
            .and_then(Value::as_array)
            .is_some()
        && page.pointer("/body/pageInfo").is_some();
    step("conversation-page", page_ok, "");

    // Upload an attachment: files channel (file-open + chunk + file-complete),
    // then POST /v1/attachments with bodyTransferId.
    let payload = b"openbot e2e attachment payload\n".repeat(200);
    let sha = sha256_hex(&payload);
    let transfer_id = "sim-upload-1";
    let open = json!({
        "version": 2, "type": "file-open", "transferId": transfer_id,
        "name": "nota.txt", "size": payload.len(), "mimeType": "text/plain", "sha256": sha,
    });
    files
        .send_text(open.to_string())
        .await
        .context("send file-open")?;
    wait_files_text(rx, "\"file-ack\"", Duration::from_secs(10)).await?;
    let chunk = encode_file_chunk(transfer_id, 0, &payload);
    for frame in encode_binary_frames(0x51ab_cdef, &chunk) {
        files
            .send(&Bytes::from(frame))
            .await
            .context("send upload chunk")?;
    }
    // The host dispatches each channel frame on its own spawned task, so the
    // binary chunk and the file-complete control can race. Give the chunk task
    // time to record the received bytes before completing the transfer.
    tokio::time::sleep(Duration::from_millis(700)).await;
    files
        .send_text(
            json!({"version": 2, "type": "file-complete", "transferId": transfer_id}).to_string(),
        )
        .await
        .context("send file-complete")?;

    let attach_payload = json!({
        "method": "POST",
        "path": "/v1/attachments?name=nota.txt",
        "body": Value::Null,
        "bodyTransferId": transfer_id,
        "contentType": "text/plain",
        "capabilities": ["capability-baseline-v1", "long-capability-lists-v1"],
    });
    // file-complete and the attachment request are handled by separate spawned
    // tasks on the host, so retry while the staged upload is not complete yet.
    let mut attach = Value::Null;
    for attempt in 0..20 {
        let request_id = format!("sim-attach-{attempt}");
        let frame = rpc_frame(rpc, rx, &request_id, attach_payload.clone()).await?;
        attach = frame;
        let status = attach.pointer("/result/status").and_then(Value::as_u64);
        if status == Some(201) {
            break;
        }
        tokio::time::sleep(Duration::from_millis(200)).await;
    }
    let attach_status = attach.pointer("/result/status").and_then(Value::as_u64);
    let attachment_id = attach
        .pointer("/result/body/id")
        .and_then(Value::as_str)
        .map(|s| s.to_string());
    step(
        "attachment-upload",
        attach_status == Some(201) && attachment_id.is_some(),
        &format!("status={attach_status:?}"),
    );

    // Download it back: GET /v1/attachments/<id> streams the file over `files`.
    if let Some(id) = attachment_id {
        let download_payload = json!({
            "method": "GET",
            "path": format!("/v1/attachments/{id}"),
            "body": Value::Null,
            "capabilities": ["capability-baseline-v1", "long-capability-lists-v1"],
        });
        let (frame, binaries, texts) =
            rpc_frame_collect_files(rpc, rx, "sim-download", download_payload).await?;
        let assembled = assemble_file_chunks(&binaries);
        let size_ok = frame.pointer("/result/file/size").and_then(Value::as_u64)
            == Some(payload.len() as u64);
        let bytes_ok = assembled
            .as_ref()
            .map(|(_, bytes)| bytes.as_slice() == payload.as_slice())
            .unwrap_or(false);
        let complete_ok = texts.iter().any(|text| text.contains("\"file-complete\""));
        step(
            "attachment-download",
            frame.pointer("/result/status").and_then(Value::as_u64) == Some(200)
                && size_ok
                && bytes_ok
                && complete_ok,
            &format!(
                "bytes={}",
                assembled.as_ref().map(|(_, b)| b.len()).unwrap_or(0)
            ),
        );
    } else {
        step("attachment-download", false, "no attachment id");
    }

    Ok(())
}

async fn interrupt_and_check(
    rpc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    agent_id: &str,
) -> Result<()> {
    let payload = json!({
        "method": "POST",
        "path": format!("/v1/agents/{agent_id}/interrupt"),
        "body": Value::Null,
        "capabilities": ["capability-baseline-v1", "long-capability-lists-v1"],
    });
    let frame = json!({
        "version": 2, "type": "request", "requestId": "sim-interrupt",
        "operation": "http.request",
        "payload": payload,
    });
    rpc.send_text(frame.to_string())
        .await
        .context("send interrupt")?;

    let deadline = tokio::time::Instant::now() + Duration::from_secs(40);
    let mut cancelled = false;
    let mut interrupted = false;
    let mut chat_response = false;
    while tokio::time::Instant::now() < deadline {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        match tokio::time::timeout(remaining, rx.recv()).await {
            Ok(Some(incoming)) if incoming.kind == "rpc" => {
                let value: Value = serde_json::from_str(&incoming.text).unwrap_or(Value::Null);
                match value.get("requestId").and_then(Value::as_str) {
                    Some("sim-interrupt") => {
                        // Bun answers `empty(204)`; the old Rust body
                        // (`{ok, cancelled}`) is no longer on the wire.
                        let status = value.pointer("/result/status").and_then(Value::as_u64);
                        cancelled = status == Some(204)
                            || value
                                .pointer("/result/body/cancelled")
                                .and_then(Value::as_bool)
                                == Some(true);
                    }
                    Some("sim-msg") => chat_response = true,
                    _ => {}
                }
            }
            Ok(Some(incoming)) if incoming.kind == "events" => {
                let value: Value = serde_json::from_str(&incoming.text).unwrap_or(Value::Null);
                if value.pointer("/payload/type").and_then(Value::as_str) == Some("turn-completed")
                    && value.pointer("/payload/status").and_then(Value::as_str)
                        == Some("interrupted")
                {
                    interrupted = true;
                }
            }
            Ok(Some(_)) => {}
            _ => break,
        }
        if cancelled && interrupted {
            break;
        }
    }
    step(
        "interrupt",
        cancelled && interrupted,
        &format!("cancelled={cancelled} interrupted={interrupted} chat_response={chat_response}"),
    );
    if !(cancelled && interrupted) {
        bail!("interrupt did not stop the running turn");
    }
    Ok(())
}

// ---------------------------------------------------------------------------
// Harness CRUD extras: conversation-page shape, memories, routines, message
// pins, search, reactions, message delete and context clear, all over the
// real rpc channel (`http.request`). Each step prints PASS/FAIL (SKIP when
// the host answers `unsupported_operation`, i.e. the route does not exist
// yet); any FAIL makes the sim exit non-zero via the returned error.
// ---------------------------------------------------------------------------

#[derive(Clone)]
enum XResp {
    /// The rpc result (`{status, body}`), whatever the HTTP status was.
    Result(Value),
    /// Route not implemented by the host yet: SKIP, not a failure.
    Skip(String),
    /// Transport/protocol failure talking to the host.
    Fail(String),
}

fn short_json(value: &Value) -> String {
    let text = value.to_string();
    text.chars().take(240).collect()
}

/// `xreq` for a route that legitimately answers 4xx: a non-unsupported error
/// frame becomes a `Result` carrying the error's `status`, so the check can
/// assert the rejection (`xstatus` → 400/404). A missing route still reads as
/// `SKIP`; a transport failure still reads as `Fail`.
async fn xreject(
    dc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    request_id: &str,
    method: &str,
    path: &str,
    body: Value,
) -> XResp {
    let payload = json!({
        "method": method,
        "path": path,
        "body": body,
        "capabilities": ["capability-baseline-v1", "long-capability-lists-v1"],
    });
    match rpc_frame(dc, rx, request_id, payload).await {
        Ok(frame) => {
            if let Some(result) = frame.get("result") {
                return XResp::Result(result.clone());
            }
            let error = frame.get("error").cloned().unwrap_or(Value::Null);
            let code = error.get("code").and_then(Value::as_str).unwrap_or("");
            if code == "unsupported_operation" {
                XResp::Skip(format!(
                    "route not implemented by host: {}",
                    short_json(&error)
                ))
            } else {
                XResp::Result(json!({"status": error.get("status"), "error": error}))
            }
        }
        Err(e) => XResp::Fail(format!("{e:#}")),
    }
}

fn xstatus(resp: &XResp) -> Option<u64> {
    match resp {
        XResp::Result(result) => result.get("status").and_then(Value::as_u64),
        _ => None,
    }
}

fn xbody(resp: &XResp) -> Value {
    match resp {
        XResp::Result(result) => result.get("body").cloned().unwrap_or(Value::Null),
        XResp::Skip(_) | XResp::Fail(_) => Value::Null,
    }
}

/// Print one extras verdict. SKIP (unsupported route) never counts as a
/// failure; a Result with `ok == false` and any transport Fail do.
fn xverdict(failures: &mut u32, name: &str, resp: &XResp, ok: bool, detail: String) {
    match resp {
        XResp::Skip(reason) => println!("[sim] SKIP {name} {reason}"),
        XResp::Fail(reason) => {
            *failures += 1;
            println!("[sim] FAIL {name} {reason}");
        }
        XResp::Result(_) => {
            step(name, ok, &detail);
            if !ok {
                *failures += 1;
            }
        }
    }
}

/// Verdict for a step whose prerequisite already failed or was skipped:
/// inherit the prerequisite's classification without sending a request
/// with a bogus id.
fn xcascade(failures: &mut u32, name: &str, prev: &XResp) {
    match prev {
        XResp::Result(_) => {
            *failures += 1;
            println!("[sim] FAIL {name} prerequisite step failed");
        }
        XResp::Skip(_) | XResp::Fail(_) => xverdict(failures, name, prev, false, String::new()),
    }
}

async fn xreq(
    dc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    request_id: &str,
    method: &str,
    path: &str,
    body: Value,
) -> XResp {
    let payload = json!({
        "method": method,
        "path": path,
        "body": body,
        "capabilities": ["capability-baseline-v1", "long-capability-lists-v1"],
    });
    match rpc_frame(dc, rx, request_id, payload).await {
        Ok(frame) => {
            if let Some(result) = frame.get("result") {
                return XResp::Result(result.clone());
            }
            let error = frame.get("error").cloned().unwrap_or(Value::Null);
            let code = error.get("code").and_then(Value::as_str).unwrap_or("");
            if code == "unsupported_operation" {
                XResp::Skip(format!(
                    "route not implemented by host: {}",
                    short_json(&error)
                ))
            } else {
                XResp::Fail(format!("rpc error: {}", short_json(&error)))
            }
        }
        Err(e) => XResp::Fail(format!("{e:#}")),
    }
}

/// One declarative route check: one request, the expected status, a body key
/// that must exist (`""` skips it, `"error"` also accepts the RPC error
/// envelope) and an optional predicate for assertions beyond the key.
struct RouteCheck {
    name: &'static str,
    method: &'static str,
    path: String,
    body: Value,
    status: u64,
    key: &'static str,
    extra: Option<fn(&Value) -> bool>,
}

/// Runs the table through the real transport and prints one verdict per row.
/// Expected 4xx rows go through `xreject` so a legitimate rejection is a PASS.
async fn run_route_checks(
    checks: Vec<RouteCheck>,
    rpc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    failures: &mut u32,
) {
    for check in checks {
        let request_id = format!("sim-x-{}", check.name);
        let resp = if check.status >= 400 {
            xreject(rpc, rx, &request_id, check.method, &check.path, check.body).await
        } else {
            xreq(rpc, rx, &request_id, check.method, &check.path, check.body).await
        };
        let body = xbody(&resp);
        // xreject preserves RPC errors next to status, not inside an HTTP
        // body. These still satisfy a check that expects an error object.
        let has_rpc_error = check.key == "error"
            && matches!(&resp, XResp::Result(result) if result["error"].is_object());
        let ok = xstatus(&resp) == Some(check.status)
            && (check.key.is_empty() || body.get(check.key).is_some() || has_rpc_error)
            && check.extra.is_none_or(|assert| assert(&body));
        xverdict(
            failures,
            check.name,
            &resp,
            ok,
            format!("status={:?} body={}", xstatus(&resp), short_json(&body)),
        );
    }
}

async fn harness_crud_extras(
    rpc: &Arc<webrtc::data_channel::RTCDataChannel>,
    rx: &mut mpsc::Receiver<Incoming>,
    agent_id: &str,
) -> Result<()> {
    let mut failures = 0u32;

    // --- conversation page shape (limit + pageInfo) -------------------------
    let page = xreq(
        rpc,
        rx,
        "sim-x-page",
        "GET",
        &format!("/v1/agents/{agent_id}/conversation-page?limit=10"),
        json!(null),
    )
    .await;
    let page_body = xbody(&page);
    let page_messages = page_body
        .get("messages")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    let page_ok = xstatus(&page) == Some(200)
        && !page_messages.is_empty()
        && page_messages
            .iter()
            .all(|m| m.get("id").and_then(Value::as_str).is_some())
        && page_body.get("botId").and_then(Value::as_str) == Some(agent_id)
        && page_body
            .get("threadId")
            .and_then(Value::as_str)
            .is_some_and(|t| !t.is_empty())
        && page_body
            .pointer("/pageInfo/hasOlder")
            .and_then(Value::as_bool)
            .is_some()
        && page_body.pointer("/pageInfo/olderCursor").is_some();
    xverdict(
        &mut failures,
        "extras-conversation-page",
        &page,
        page_ok,
        format!(
            "status={:?} messages={} pageInfo={}",
            xstatus(&page),
            page_messages.len(),
            page_body
                .get("pageInfo")
                .map(short_json)
                .unwrap_or_default()
        ),
    );
    // A real message of this thread for pins/reactions/delete below. The
    // remote-e2e fixture seeds `seed-user-1`; fall back to it.
    let target_message = page_messages
        .iter()
        .find(|m| m.get("id").and_then(Value::as_str) == Some("seed-user-1"))
        .or_else(|| page_messages.first())
        .and_then(|m| m.get("id").and_then(Value::as_str).map(str::to_string))
        .unwrap_or_else(|| "seed-user-1".to_string());
    let old_thread_id = page_body
        .get("threadId")
        .and_then(Value::as_str)
        .map(str::to_string);

    // --- memories: create, list, patch, delete ------------------------------
    let mem_create = xreq(
        rpc,
        rx,
        "sim-x-mem-create",
        "POST",
        &format!("/v1/agents/{agent_id}/memories"),
        json!({"text": "gosta de café (e2e)"}),
    )
    .await;
    let mem_body = xbody(&mem_create);
    let memory_id = mem_body
        .get("id")
        .and_then(Value::as_str)
        .map(str::to_string);
    let mem_ok = xstatus(&mem_create) == Some(200)
        && memory_id.is_some()
        && mem_body.get("text").and_then(Value::as_str) == Some("gosta de café (e2e)")
        && mem_body.get("origin").and_then(Value::as_str) == Some("manual")
        && mem_body.get("agentId").and_then(Value::as_str) == Some(agent_id);
    xverdict(
        &mut failures,
        "extras-memories-create",
        &mem_create,
        mem_ok,
        format!(
            "status={:?} body={}",
            xstatus(&mem_create),
            short_json(&mem_body)
        ),
    );

    if let Some(memory_id) = memory_id.clone() {
        let mem_list = xreq(
            rpc,
            rx,
            "sim-x-mem-list",
            "GET",
            &format!("/v1/agents/{agent_id}/memories"),
            json!(null),
        )
        .await;
        let mem_list_body = xbody(&mem_list);
        let listed = mem_list_body
            .as_array()
            .map(|items| {
                items
                    .iter()
                    .any(|m| m.get("id").and_then(Value::as_str) == Some(memory_id.as_str()))
            })
            .unwrap_or(false);
        let ok = xstatus(&mem_list) == Some(200) && listed;
        xverdict(
            &mut failures,
            "extras-memories-list",
            &mem_list,
            ok,
            format!("status={:?} found={listed}", xstatus(&mem_list)),
        );

        let mem_patch = xreq(
            rpc,
            rx,
            "sim-x-mem-patch",
            "PATCH",
            &format!("/v1/agents/{agent_id}/memories/{memory_id}"),
            json!({"text": "gosta de chá (e2e)"}),
        )
        .await;
        let ok = xstatus(&mem_patch) == Some(200)
            && xbody(&mem_patch).get("text").and_then(Value::as_str) == Some("gosta de chá (e2e)");
        xverdict(
            &mut failures,
            "extras-memories-patch",
            &mem_patch,
            ok,
            format!(
                "status={:?} body={}",
                xstatus(&mem_patch),
                short_json(&xbody(&mem_patch))
            ),
        );

        let mem_delete = xreq(
            rpc,
            rx,
            "sim-x-mem-delete",
            "DELETE",
            &format!("/v1/agents/{agent_id}/memories/{memory_id}"),
            json!(null),
        )
        .await;
        let mut ok = xstatus(&mem_delete) == Some(204);
        if ok {
            // Confirm the row is gone in a follow-up list.
            let after = xreq(
                rpc,
                rx,
                "sim-x-mem-after",
                "GET",
                &format!("/v1/agents/{agent_id}/memories"),
                json!(null),
            )
            .await;
            let still_there = xbody(&after).as_array().is_some_and(|items| {
                items
                    .iter()
                    .any(|m| m.get("id").and_then(Value::as_str) == Some(memory_id.as_str()))
            });
            ok = xstatus(&after) == Some(200) && !still_there;
        }
        xverdict(
            &mut failures,
            "extras-memories-delete",
            &mem_delete,
            ok,
            format!("status={:?}", xstatus(&mem_delete)),
        );
    } else {
        xcascade(&mut failures, "extras-memories-list", &mem_create);
        xcascade(&mut failures, "extras-memories-patch", &mem_create);
        xcascade(&mut failures, "extras-memories-delete", &mem_create);
    }

    // --- routines: create (daily), list, patch, delete ----------------------
    let routine_create = xreq(
        rpc,
        rx,
        "sim-x-routine-create",
        "POST",
        &format!("/v1/agents/{agent_id}/routines"),
        json!({
            "name": "E2E briefing",
            "instruction": "Resuma o dia (e2e)",
            "active": true,
            "timezone": "America/Sao_Paulo",
            "schedule": {"kind": "daily", "time": "08:00"},
            "runIn": "chat",
        }),
    )
    .await;
    let routine_body = xbody(&routine_create);
    let routine_id = routine_body
        .get("id")
        .and_then(Value::as_str)
        .map(str::to_string);
    let next_run = routine_body
        .pointer("/trigger/nextRunAt")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(str::to_string);
    let routine_ok = xstatus(&routine_create) == Some(200)
        && routine_id.is_some()
        && next_run.is_some()
        && routine_body
            .pointer("/trigger/schedule/kind")
            .and_then(Value::as_str)
            == Some("daily")
        && routine_body.get("agentId").and_then(Value::as_str) == Some(agent_id);
    xverdict(
        &mut failures,
        "extras-routines-create",
        &routine_create,
        routine_ok,
        format!(
            "status={:?} nextRunAt={}",
            xstatus(&routine_create),
            next_run.clone().unwrap_or_else(|| "null".to_string())
        ),
    );

    if let Some(routine_id) = routine_id.clone() {
        let routine_list = xreq(
            rpc,
            rx,
            "sim-x-routine-list",
            "GET",
            &format!("/v1/agents/{agent_id}/routines"),
            json!(null),
        )
        .await;
        let listed = xbody(&routine_list).as_array().is_some_and(|items| {
            items
                .iter()
                .any(|r| r.get("id").and_then(Value::as_str) == Some(routine_id.as_str()))
        });
        let ok = xstatus(&routine_list) == Some(200) && listed;
        xverdict(
            &mut failures,
            "extras-routines-list",
            &routine_list,
            ok,
            format!("status={:?} found={listed}", xstatus(&routine_list)),
        );

        let routine_patch = xreq(
            rpc,
            rx,
            "sim-x-routine-patch",
            "PATCH",
            &format!("/v1/agents/{agent_id}/routines/{routine_id}"),
            json!({
                "name": "E2E briefing editado",
                "schedule": {"kind": "daily", "time": "09:30"},
            }),
        )
        .await;
        let patched_body = xbody(&routine_patch);
        let patched_next = patched_body
            .pointer("/trigger/nextRunAt")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty());
        let ok = xstatus(&routine_patch) == Some(200)
            && patched_body.get("name").and_then(Value::as_str) == Some("E2E briefing editado")
            && patched_next.is_some()
            && patched_body
                .pointer("/trigger/schedule/time")
                .and_then(Value::as_str)
                == Some("09:30");
        xverdict(
            &mut failures,
            "extras-routines-patch",
            &routine_patch,
            ok,
            format!(
                "status={:?} nextRunAt={}",
                xstatus(&routine_patch),
                patched_next.unwrap_or("null")
            ),
        );

        let routine_delete = xreq(
            rpc,
            rx,
            "sim-x-routine-delete",
            "DELETE",
            &format!("/v1/agents/{agent_id}/routines/{routine_id}"),
            json!(null),
        )
        .await;
        let mut ok = xstatus(&routine_delete) == Some(204);
        if ok {
            let after = xreq(
                rpc,
                rx,
                "sim-x-routine-after",
                "GET",
                &format!("/v1/agents/{agent_id}/routines"),
                json!(null),
            )
            .await;
            let still_there = xbody(&after).as_array().is_some_and(|items| {
                items
                    .iter()
                    .any(|r| r.get("id").and_then(Value::as_str) == Some(routine_id.as_str()))
            });
            ok = xstatus(&after) == Some(200) && !still_there;
        }
        xverdict(
            &mut failures,
            "extras-routines-delete",
            &routine_delete,
            ok,
            format!("status={:?}", xstatus(&routine_delete)),
        );
    } else {
        xcascade(&mut failures, "extras-routines-list", &routine_create);
        xcascade(&mut failures, "extras-routines-patch", &routine_create);
        xcascade(&mut failures, "extras-routines-delete", &routine_create);
    }

    // --- message pins: list, set (pin), set (unpin) --------------------------
    let pins_list = xreq(
        rpc,
        rx,
        "sim-x-pins-list",
        "POST",
        "/v1/message-pins/list",
        json!({"agentId": agent_id}),
    )
    .await;
    let pins_body = xbody(&pins_list);
    let ok = xstatus(&pins_list) == Some(200)
        && pins_body.get("agentId").and_then(Value::as_str) == Some(agent_id)
        && pins_body.get("pins").and_then(Value::as_array).is_some();
    xverdict(
        &mut failures,
        "extras-pins-list",
        &pins_list,
        ok,
        format!(
            "status={:?} pins={}",
            xstatus(&pins_list),
            pins_body
                .get("pins")
                .and_then(Value::as_array)
                .map(|p| p.len())
                .unwrap_or(0)
        ),
    );

    let pin_set = xreq(
        rpc,
        rx,
        "sim-x-pins-set",
        "POST",
        "/v1/message-pins/set",
        json!({"agentId": agent_id, "messageId": target_message, "pinned": true}),
    )
    .await;
    let pin_body = xbody(&pin_set);
    let has_pin = pin_body
        .get("pins")
        .and_then(Value::as_array)
        .is_some_and(|pins| {
            pins.iter().any(|p| {
                p.get("messageId").and_then(Value::as_str) == Some(target_message.as_str())
            })
        });
    let ok = xstatus(&pin_set) == Some(200) && has_pin;
    xverdict(
        &mut failures,
        "extras-pins-set",
        &pin_set,
        ok,
        format!("status={:?} pinned={has_pin}", xstatus(&pin_set)),
    );

    let pin_unset = xreq(
        rpc,
        rx,
        "sim-x-pins-unset",
        "POST",
        "/v1/message-pins/set",
        json!({"agentId": agent_id, "messageId": target_message, "pinned": false}),
    )
    .await;
    let still_pinned = xbody(&pin_unset)
        .get("pins")
        .and_then(Value::as_array)
        .is_some_and(|pins| {
            pins.iter().any(|p| {
                p.get("messageId").and_then(Value::as_str) == Some(target_message.as_str())
            })
        });
    let ok = xstatus(&pin_unset) == Some(200) && !still_pinned;
    xverdict(
        &mut failures,
        "extras-pins-unset",
        &pin_unset,
        ok,
        format!(
            "status={:?} still_pinned={still_pinned}",
            xstatus(&pin_unset)
        ),
    );

    // --- message search -------------------------------------------------------
    let search = xreq(
        rpc,
        rx,
        "sim-x-search",
        "GET",
        "/v1/messages/search?q=seed&limit=10",
        json!(null),
    )
    .await;
    let search_body = xbody(&search);
    let hit = search_body
        .get("results")
        .and_then(Value::as_array)
        .is_some_and(|results| {
            results.iter().any(|r| {
                r.pointer("/message/text")
                    .and_then(Value::as_str)
                    .is_some_and(|text| text.contains("seed"))
                    && r.get("agentId").and_then(Value::as_str) == Some(agent_id)
            })
        });
    let ok = xstatus(&search) == Some(200)
        && hit
        && search_body.get("total").and_then(Value::as_u64).is_some();
    xverdict(
        &mut failures,
        "extras-search",
        &search,
        ok,
        format!(
            "status={:?} total={} body={}",
            xstatus(&search),
            search_body.get("total").map(short_json).unwrap_or_default(),
            short_json(&search_body)
        ),
    );

    // --- reactions ------------------------------------------------------------
    let reaction = xreq(
        rpc,
        rx,
        "sim-x-reaction",
        "POST",
        &format!("/v1/agents/{agent_id}/reactions"),
        json!({"messageId": target_message, "emoji": "❤"}),
    )
    .await;
    let ok = xstatus(&reaction) == Some(200);
    xverdict(
        &mut failures,
        "extras-reactions",
        &reaction,
        ok,
        format!("status={:?}", xstatus(&reaction)),
    );

    // --- message delete ---------------------------------------------------------
    let delete_msg = xreq(
        rpc,
        rx,
        "sim-x-delete-msg",
        "POST",
        "/v1/messages/delete",
        json!({"agentId": agent_id, "messageId": target_message}),
    )
    .await;
    let mut ok = xstatus(&delete_msg) == Some(200);
    if ok {
        let after = xreq(
            rpc,
            rx,
            "sim-x-delete-after",
            "GET",
            &format!("/v1/agents/{agent_id}/conversation-page?limit=50"),
            json!(null),
        )
        .await;
        let still_there = xbody(&after)
            .get("messages")
            .and_then(Value::as_array)
            .is_some_and(|messages| {
                messages
                    .iter()
                    .any(|m| m.get("id").and_then(Value::as_str) == Some(target_message.as_str()))
            });
        ok = xstatus(&after) == Some(200) && !still_there;
    }
    xverdict(
        &mut failures,
        "extras-message-delete",
        &delete_msg,
        ok,
        format!("status={:?}", xstatus(&delete_msg)),
    );

    // --- context compact — before clear, on purpose ---------------------------
    // Compact needs the live provider session the chat round-trip created:
    // it rotates the session behind a history handoff and answers 200.
    // The route-check table further down runs after the clear below, and
    // clear zeroes the session, so a compact probe there would only ever
    // see the 409 refusal — the probe has to run here, while the session
    // is still alive.
    let compact = xreq(
        rpc,
        rx,
        "sim-x-extras-context-compact",
        "POST",
        "/v1/agent-context/compact",
        json!({"agentId": agent_id}),
    )
    .await;
    xverdict(
        &mut failures,
        "extras-context-compact",
        &compact,
        xstatus(&compact) == Some(200),
        format!("status={:?}", xstatus(&compact)),
    );

    // --- context clear (new chat) — after compact: it rotates the thread -----
    // and zeroes the session, which is why the compact probe above runs
    // before it, not in the route-check table below.
    let clear = xreq(
        rpc,
        rx,
        "sim-x-clear",
        "POST",
        "/v1/agent-context/clear",
        json!({"agentId": agent_id}),
    )
    .await;
    let mut ok = xstatus(&clear) == Some(200);
    if ok {
        if let Some(old_thread) = old_thread_id.clone() {
            let agents = xreq(
                rpc,
                rx,
                "sim-x-clear-agents",
                "GET",
                "/v1/agents",
                json!(null),
            )
            .await;
            let new_thread = xbody(&agents).as_array().and_then(|items| {
                items
                    .iter()
                    .find(|a| a.get("id").and_then(Value::as_str) == Some(agent_id))
                    .and_then(|a| {
                        a.get("threadId")
                            .and_then(Value::as_str)
                            .map(str::to_string)
                    })
            });
            ok = xstatus(&agents) == Some(200)
                && new_thread.is_some()
                && new_thread.as_deref() != Some(old_thread.as_str());
        }
    }
    xverdict(
        &mut failures,
        "extras-context-clear",
        &clear,
        ok,
        format!("status={:?}", xstatus(&clear)),
    );

    // --- task/thread remainder: files, replies, requests, waits --------------
    // `start-with-files` validates the attachment list before it starts the
    // turn, so one id past the codec cap is a 400 and never creates a task.
    let too_many_drafts: Vec<String> = (0..11).map(|i| format!("draft-{i}")).collect();
    let thread_files = xreject(
        rpc,
        rx,
        "sim-x-thread-files",
        "POST",
        "/v1/agent-threads/start-with-files",
        json!({
            "agentId": agent_id,
            "text": "início com anexos (e2e)",
            "attachmentDraftIds": too_many_drafts,
        }),
    )
    .await;
    let ok = xstatus(&thread_files) == Some(400);
    xverdict(
        &mut failures,
        "extras-thread-files",
        &thread_files,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&thread_files),
            short_json(&xbody(&thread_files))
        ),
    );

    // An unknown task id is a 404 before any reply row is written.
    let thread_replies = xreject(
        rpc,
        rx,
        "sim-x-thread-replies",
        "POST",
        "/v1/agent-threads/send-reply",
        json!({
            "agentId": agent_id,
            "taskId": "task-unknown",
            "replyToMessageId": target_message,
            "text": "resposta (e2e)",
        }),
    )
    .await;
    let ok = xstatus(&thread_replies) == Some(404);
    xverdict(
        &mut failures,
        "extras-thread-replies",
        &thread_replies,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&thread_replies),
            short_json(&xbody(&thread_replies))
        ),
    );

    // Thread requests: shape only — nothing is queued at this point.
    let thread_requests = xreq(
        rpc,
        rx,
        "sim-x-thread-requests",
        "POST",
        "/v1/agent-thread-requests/list",
        json!({"agentId": agent_id}),
    )
    .await;
    let requests_body = xbody(&thread_requests);
    let ok = xstatus(&thread_requests) == Some(200)
        && requests_body.get("agentId").and_then(Value::as_str) == Some(agent_id)
        && requests_body
            .get("threads")
            .and_then(Value::as_array)
            .is_some();
    xverdict(
        &mut failures,
        "extras-thread-requests",
        &thread_requests,
        ok,
        format!(
            "status={:?} threads={} body={}",
            xstatus(&thread_requests),
            requests_body
                .get("threads")
                .and_then(Value::as_array)
                .map(|t| t.len())
                .unwrap_or(0),
            short_json(&requests_body)
        ),
    );

    // Waits: served but not announced — no producer lands waits yet
    // (opening one is the agent's `openbot.await_event` tool, which
    // this host does not expose), so an empty list is legitimate.
    let waits = xreq(
        rpc,
        rx,
        "sim-x-waits-list",
        "POST",
        "/v1/agent-waits/list",
        json!({"agentId": agent_id}),
    )
    .await;
    let waits_body = xbody(&waits);
    let ok = xstatus(&waits) == Some(200)
        && waits_body.get("agentId").and_then(Value::as_str) == Some(agent_id)
        && waits_body.get("waits").and_then(Value::as_array).is_some();
    xverdict(
        &mut failures,
        "extras-waits",
        &waits,
        ok,
        format!(
            "status={:?} waits={} body={}",
            xstatus(&waits),
            waits_body
                .get("waits")
                .and_then(Value::as_array)
                .map(|w| w.len())
                .unwrap_or(0),
            short_json(&waits_body)
        ),
    );

    // --- routine batch: plan card, recovery, actions, run places, once, flows --
    let plan_card = xreq(
        rpc,
        rx,
        "sim-x-plan-card",
        "POST",
        "/v1/admin/agents/plan-card",
        json!({"agentId": agent_id}),
    )
    .await;
    let plan_body = xbody(&plan_card);
    let ok = xstatus(&plan_card) == Some(200)
        && plan_body
            .get("quickAcknowledgement")
            .and_then(Value::as_bool)
            .is_some();
    xverdict(
        &mut failures,
        "extras-plan-card",
        &plan_card,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&plan_card),
            short_json(&plan_body)
        ),
    );

    let owner = json!({"kind": "agent", "id": agent_id});
    let recovery = xreq(
        rpc,
        rx,
        "sim-x-routine-recovery",
        "POST",
        "/v1/admin/routine-recovery/routines/list",
        json!({"owner": owner.clone()}),
    )
    .await;
    let ok = xstatus(&recovery) == Some(200) && xbody(&recovery).is_array();
    xverdict(
        &mut failures,
        "extras-routine-recovery",
        &recovery,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&recovery),
            short_json(&xbody(&recovery))
        ),
    );

    // run-command on a routine that does not exist: the host answers 404
    // after building the command from the automation settings.
    let action = xreject(
        rpc,
        rx,
        "sim-x-routine-actions",
        "POST",
        "/v1/admin/routines/run-command",
        json!({"agentId": agent_id, "routineId": "routine-e2e-unknown"}),
    )
    .await;
    let ok = xstatus(&action) == Some(404);
    xverdict(
        &mut failures,
        "extras-routine-actions",
        &action,
        ok,
        format!("status={:?} (unknown routine → 404)", xstatus(&action)),
    );

    let place_set = xreq(
        rpc,
        rx,
        "sim-x-routine-place-set",
        "POST",
        "/v1/routine-run-places/set",
        json!({"agentId": agent_id, "routineId": "routine-e2e", "runIn": "thread"}),
    )
    .await;
    let places = xreq(
        rpc,
        rx,
        "sim-x-routine-places",
        "POST",
        "/v1/routine-run-places",
        json!({"agentId": agent_id}),
    )
    .await;
    let has_place = xbody(&places)
        .get("routines")
        .and_then(Value::as_array)
        .is_some_and(|rows| {
            rows.iter()
                .any(|row| row.get("routineId").and_then(Value::as_str) == Some("routine-e2e"))
        });
    let ok = xstatus(&place_set) == Some(200) && xstatus(&places) == Some(200) && has_place;
    xverdict(
        &mut failures,
        "extras-routine-run-places",
        &places,
        ok,
        format!(
            "set={:?} list={:?} present={has_place}",
            xstatus(&place_set),
            xstatus(&places)
        ),
    );

    let once = xreq(
        rpc,
        rx,
        "sim-x-routines-once",
        "POST",
        "/v1/routines-once/list",
        json!({"owner": owner}),
    )
    .await;
    let ok = xstatus(&once) == Some(200)
        && xbody(&once)
            .get("routines")
            .and_then(Value::as_array)
            .is_some();
    xverdict(
        &mut failures,
        "extras-routines-once",
        &once,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&once),
            short_json(&xbody(&once))
        ),
    );

    let flows = xreq(
        rpc,
        rx,
        "sim-x-routine-flows",
        "POST",
        "/v1/routine-flows/canvas",
        json!({"agentId": agent_id}),
    )
    .await;
    let ok = xstatus(&flows) == Some(200) && xbody(&flows).is_object();
    xverdict(
        &mut failures,
        "extras-routine-flows",
        &flows,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&flows),
            short_json(&xbody(&flows))
        ),
    );

    // Active queues: shape only (the harness has no delivery in flight).
    let active = xreq(
        rpc,
        rx,
        "sim-x-active-queues",
        "POST",
        "/v1/agent-active-queues/list",
        json!({}),
    )
    .await;
    let ok = xstatus(&active) == Some(200)
        && xbody(&active)
            .get("queues")
            .and_then(Value::as_array)
            .is_some();
    xverdict(
        &mut failures,
        "extras-agent-active-queues",
        &active,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&active),
            short_json(&xbody(&active))
        ),
    );

    // Routine results: destinations this host can post into (honestly empty
    // without a messaging connector) and the per-routine preference.
    let results = xreq(
        rpc,
        rx,
        "sim-x-routine-results",
        "POST",
        "/v1/admin/routine-results/options",
        json!({}),
    )
    .await;
    let ok = xstatus(&results) == Some(200)
        && xbody(&results)
            .get("connections")
            .and_then(Value::as_array)
            .is_some();
    xverdict(
        &mut failures,
        "extras-routine-results",
        &results,
        ok,
        format!(
            "status={:?} body={}",
            xstatus(&results),
            short_json(&xbody(&results))
        ),
    );

    // Declarative route checks: one row per route (status + a required body
    // key). Deep shape assertions live in the unit tests; this only proves
    // the route is wired through the transport.
    fn access_roles_ok(body: &Value) -> bool {
        body.get("roles").and_then(Value::as_array).is_some()
    }
    fn selection_budget_ok(body: &Value) -> bool {
        body.get("budgetBytes").and_then(Value::as_u64) == Some(8192)
    }
    fn memory_review_choices_ok(body: &Value) -> bool {
        body.get("choices")
            .and_then(Value::as_array)
            .is_some_and(|choices| {
                choices.iter().map(Value::as_u64).collect::<Vec<_>>()
                    == vec![Some(0), Some(10), Some(20), Some(40)]
            })
    }
    fn enabled_true_ok(body: &Value) -> bool {
        body.get("enabled").and_then(Value::as_bool) == Some(true)
    }
    fn memory_review_interval_10_ok(body: &Value) -> bool {
        body.get("interval").and_then(Value::as_u64) == Some(10) && memory_review_choices_ok(body)
    }
    fn shared_tables_empty(body: &Value) -> bool {
        body.as_array().is_some_and(|tables| tables.is_empty())
    }
    fn feedback_withdraw_not_found(body: &Value) -> bool {
        body.get("status").and_then(Value::as_str) == Some("notFound")
    }
    fn thread_search_hit_ok(body: &Value) -> bool {
        body.get("results")
            .and_then(Value::as_array)
            .is_some_and(|results| {
                results.iter().any(|result| {
                    result
                        .get("message")
                        .and_then(|message| message.get("id"))
                        .and_then(Value::as_str)
                        == Some("seed-turn-1:assistant")
                })
            })
    }
    fn provider_restart_hold_ok(body: &Value) -> bool {
        body.get("hold")
            .and_then(|hold| hold.get("reason"))
            .and_then(Value::as_str)
            .is_some_and(|reason| reason == "provider-restart")
    }
    fn provider_cancel_restart_ok(body: &Value) -> bool {
        body.get("hold").is_none()
    }
    fn channels_list_ok(body: &Value) -> bool {
        body.is_array()
    }
    fn personality_classic_ok(body: &Value) -> bool {
        body.get("responseStyle").and_then(Value::as_str) == Some("classic")
    }
    fn compatibility_flat_ok(body: &Value) -> bool {
        let capabilities: Vec<&str> = body
            .get("capabilities")
            .and_then(Value::as_array)
            .map(|list| list.iter().filter_map(Value::as_str).collect())
            .unwrap_or_default();
        body.get("absent").is_none()
            && !capabilities.is_empty()
            && !capabilities.contains(&"mac-apps-limit-v1")
            && !capabilities.contains(&"workspace-only-process-limit-v1")
            && !capabilities.contains(&"push-notifications-v1")
    }
    fn compatibility_quiet_answers_ok(body: &Value) -> bool {
        body.get("capabilities")
            .and_then(Value::as_array)
            .is_some_and(|list| {
                list.iter()
                    .any(|capability| capability.as_str() == Some("routine-quiet-answers-v1"))
            })
    }
    // Instance-transfer summary: every agent carries exactly the ten
    // codec fields (`avatarUrl` dropped), text as strings, `avatarHue`
    // a count or null, and the five counts as unsigned integers.
    fn instance_transfer_summary_ok(body: &Value) -> bool {
        let Some(agents) = body.get("agents").and_then(Value::as_array) else {
            return false;
        };
        !agents.is_empty()
            && agents.iter().all(|agent| {
                let text = |key: &str| agent.get(key).is_some_and(Value::is_string);
                let count = |key: &str| agent.get(key).is_some_and(|v| v.as_u64().is_some());
                agent.as_object().is_some_and(|fields| fields.len() == 10)
                    && text("id")
                    && text("name")
                    && text("title")
                    && text("avatarSeed")
                    && agent
                        .get("avatarHue")
                        .is_some_and(|hue| hue.is_null() || hue.as_u64().is_some())
                    && count("skillCount")
                    && count("routineCount")
                    && count("memoryCount")
                    && count("fileCount")
                    && count("fileBytes")
            })
    }
    let checks = vec![
        RouteCheck {
            name: "extras-memory-page",
            method: "POST",
            path: "/v1/agent-memories/page".into(),
            body: json!({"agentId": agent_id, "after": null}),
            status: 200,
            key: "memories",
            extra: None,
        },
        RouteCheck {
            name: "extras-memory-selection",
            method: "POST",
            path: "/v1/agent-memories/selection".into(),
            body: json!({"agentId": agent_id, "after": null}),
            status: 200,
            key: "selections",
            extra: Some(selection_budget_ok),
        },
        RouteCheck {
            name: "extras-memory-inclusion",
            method: "POST",
            path: "/v1/agent-memories/inclusion".into(),
            body: json!({"agentId": agent_id, "changes": []}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-thread-search",
            method: "POST",
            path: "/v1/messages/search-threads".into(),
            body: json!({"query": "seed"}),
            status: 200,
            key: "results",
            extra: Some(thread_search_hit_ok),
        },
        RouteCheck {
            name: "extras-agent-new-chat",
            method: "POST",
            path: "/v1/admin/agents/new-chat".into(),
            body: json!({"agentId": agent_id}),
            status: 200,
            key: "allowNewChat",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-new-chat-set",
            method: "POST",
            path: "/v1/admin/agents/new-chat/update".into(),
            body: json!({"agentId": agent_id, "allowNewChat": true}),
            status: 200,
            key: "allowNewChat",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-builtin-memory",
            method: "POST",
            path: "/v1/admin/agents/builtin-memory".into(),
            body: json!({"agentId": agent_id}),
            status: 200,
            key: "memory",
            extra: None,
        },
        RouteCheck {
            name: "extras-fast-mode-models",
            method: "POST",
            path: "/v1/agent-fast-mode/models".into(),
            body: json!({}),
            status: 200,
            key: "models",
            extra: None,
        },
        RouteCheck {
            name: "extras-custom-agents",
            method: "POST",
            path: "/v1/admin/custom-agents/list".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // Host restart: the handler arms the restart signal, which the
        // sim never waits on, so the check is safe here (the real exit
        // only happens in main.rs).
        RouteCheck {
            name: "extras-host-restart",
            method: "POST",
            path: "/v1/admin/host/restart".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        // Server safe-mode: this host never enters safe mode, so the
        // honest answer is a 400 (expected 4xx rows go through xreject).
        RouteCheck {
            name: "extras-server-safe-mode",
            method: "GET",
            path: "/v1/server/safe-mode".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-access",
            method: "POST",
            path: "/v1/agent-access".into(),
            body: json!({}),
            status: 200,
            key: "everyone",
            extra: Some(access_roles_ok),
        },
        RouteCheck {
            name: "extras-chat-colors",
            method: "GET",
            path: "/v1/chat-colors".into(),
            body: json!({}),
            status: 200,
            key: "agents",
            extra: None,
        },
        RouteCheck {
            name: "extras-unread-from",
            method: "POST",
            path: "/v1/conversations/unread-from".into(),
            body: json!({"agentId": agent_id}),
            status: 200,
            key: "unreadCount",
            extra: None,
        },
        RouteCheck {
            name: "extras-model-visibility-kept",
            method: "POST",
            path: "/v1/model-visibility/kept".into(),
            body: json!({}),
            status: 200,
            key: "models",
            extra: None,
        },
        RouteCheck {
            name: "extras-file-search",
            method: "POST",
            path: "/v1/conversation-files/search".into(),
            body: json!({"agentId": agent_id, "query": "zzz-sem-match"}),
            status: 200,
            key: "results",
            extra: None,
        },
        RouteCheck {
            name: "extras-user-files",
            method: "GET",
            path: "/v1/storage/user-files".into(),
            body: json!({}),
            status: 200,
            key: "userBytes",
            extra: None,
        },
        RouteCheck {
            name: "extras-pending-prompts",
            method: "POST",
            path: "/v1/agent-prompts/list".into(),
            body: json!({"agentId": agent_id}),
            status: 200,
            key: "prompts",
            extra: None,
        },
        RouteCheck {
            name: "extras-push-registration",
            method: "POST",
            path: "/v1/push-notifications/android-registration".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-pending-approval-read",
            method: "POST",
            path: "/v1/agent-approvals/read".into(),
            body: json!({"agentId": agent_id, "requestId": "no-such-request"}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-push-threads",
            method: "POST",
            path: "/v1/push-notifications/threads".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-push-registration-remove",
            method: "POST",
            path: "/v1/push-notifications/android-registration/remove".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-push-registration-ios",
            method: "POST",
            path: "/v1/push-notifications/registration".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-push-registration-ios-remove",
            method: "POST",
            path: "/v1/push-notifications/registration/remove".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-push-voice-call",
            method: "POST",
            path: "/v1/push-notifications/voice-call".into(),
            body: json!({"agentIds": [], "threadIds": []}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-activity-registration",
            method: "POST",
            path: "/v1/live-activity/registration".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-activity-android-registration",
            method: "POST",
            path: "/v1/live-activity/android-registration".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-activity-remove",
            method: "POST",
            path: "/v1/live-activity/registration/remove".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-activity-android-remove",
            method: "POST",
            path: "/v1/live-activity/android-registration/remove".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-voice-start",
            method: "POST",
            path: "/v1/live-voice/start".into(),
            body: json!({"agentId": agent_id, "sdp": "v=0"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-voice-stop",
            method: "POST",
            path: "/v1/live-voice/stop".into(),
            body: json!({"sessionId": "sess-1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-voice-account",
            method: "POST",
            path: "/v1/admin/providers/accounts/live-voice".into(),
            body: json!({}),
            status: 200,
            key: "accountId",
            extra: None,
        },
        RouteCheck {
            name: "extras-live-voice-account-update",
            method: "POST",
            path: "/v1/admin/providers/accounts/live-voice/update".into(),
            body: json!({"accountId": null}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-voice-transcribe",
            method: "POST",
            path: "/v1/voice/transcribe".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // Side question is real and announced, but a valid ask cannot
        // be probed end-to-end in this harness: generation spawns a
        // disposable copy of the ACP command, which here is the
        // remote-e2e fake-agent wrapper with FAKE_AGENT_HANG=1 — its
        // prompt is held until cancel, so the ask would sit in the
        // 120 s generation timeout, past this sim's 60 s rpc_frame
        // deadline. An unknown `taskId` instead exercises the real
        // route and its thread resolution (`side-question-threads-v1`)
        // and answers the Bun 409 thread-not-found before any
        // generation starts; generation itself is covered by the
        // fake-agent unit tests in side_question.rs.
        RouteCheck {
            name: "extras-side-question-ask",
            method: "POST",
            path: "/v1/side-questions/ask".into(),
            body: json!({
                "agentId": agent_id,
                "question": "oi?",
                "earlier": [],
                "taskId": "no-such-task",
            }),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-attention-queue",
            method: "POST",
            path: "/v1/attention-queue/list".into(),
            body: json!({}),
            status: 200,
            key: "items",
            extra: None,
        },
        RouteCheck {
            name: "extras-notification-rules",
            method: "POST",
            path: "/v1/notification-rules".into(),
            body: json!({}),
            status: 200,
            key: "defaults",
            extra: None,
        },
        RouteCheck {
            name: "extras-notification-rules-defaults",
            method: "POST",
            path: "/v1/notification-rules/defaults".into(),
            body: json!({"defaults": {
                "kinds": ["approval"],
                "phoneOnlyWhenAway": false,
                "awayAfterSeconds": 30,
                "updatedAt": 0,
            }}),
            status: 200,
            key: "defaults",
            extra: None,
        },
        RouteCheck {
            name: "extras-notification-rules-exception",
            method: "POST",
            path: "/v1/notification-rules/exception".into(),
            body: json!({"exception": {
                "scope": "agent",
                "id": agent_id,
                "level": "all",
                "kinds": ["reply"],
                "devices": {"computer": true, "phone": true},
                "mute": null,
            }}),
            status: 200,
            key: "exceptions",
            extra: None,
        },
        RouteCheck {
            name: "extras-notification-rules-exception-remove",
            method: "POST",
            path: "/v1/notification-rules/exception/remove".into(),
            body: json!({"scope": "agent", "id": agent_id}),
            status: 200,
            key: "exceptions",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-voices",
            method: "POST",
            path: "/v1/agent-voices".into(),
            body: json!({}),
            status: 200,
            key: "agents",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-voices-set",
            method: "POST",
            path: "/v1/agent-voices/set".into(),
            body: json!({"agents": [{"agentId": agent_id, "live": "juniper", "spoken": "F1"}]}),
            status: 200,
            key: "agents",
            extra: None,
        },
        // Round-3 real capabilities (R3-A1–R3-A5): the browsing-memory,
        // memory-review and claude-user-setup preferences are real
        // settings sections; shared-tables list is the true empty with
        // delete always 409; feedback-withdraw answers `{status:
        // "notFound"}` for a known agent.
        RouteCheck {
            name: "extras-browsing-memory",
            method: "POST",
            path: "/v1/admin/host/browsing-memory".into(),
            body: json!({}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-browsing-memory-update",
            method: "POST",
            path: "/v1/admin/host/browsing-memory/update".into(),
            body: json!({"enabled": true}),
            status: 200,
            key: "enabled",
            extra: Some(enabled_true_ok),
        },
        RouteCheck {
            name: "extras-memory-review",
            method: "POST",
            path: "/v1/admin/host/memory-review".into(),
            body: json!({}),
            status: 200,
            key: "interval",
            extra: Some(memory_review_choices_ok),
        },
        RouteCheck {
            name: "extras-memory-review-update",
            method: "POST",
            path: "/v1/admin/host/memory-review/update".into(),
            body: json!({"interval": 10}),
            status: 200,
            key: "interval",
            extra: Some(memory_review_interval_10_ok),
        },
        RouteCheck {
            name: "extras-claude-user-setup",
            method: "POST",
            path: "/v1/admin/host/claude-user-setup".into(),
            body: json!({}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-claude-user-setup-update",
            method: "POST",
            path: "/v1/admin/host/claude-user-setup/update".into(),
            body: json!({"enabled": true}),
            status: 200,
            key: "enabled",
            extra: Some(enabled_true_ok),
        },
        RouteCheck {
            name: "extras-shared-tables-list",
            method: "POST",
            path: "/v1/admin/shared-tables/list".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: Some(shared_tables_empty),
        },
        RouteCheck {
            name: "extras-shared-tables-delete",
            method: "POST",
            path: "/v1/admin/shared-tables/delete".into(),
            body: json!({"name": "notes"}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-feedback-withdraw",
            method: "POST",
            path: "/v1/feedback/withdraw".into(),
            body: json!({"agentId": agent_id, "messageId": "no-such-message"}),
            status: 200,
            key: "status",
            extra: Some(feedback_withdraw_not_found),
        },
        RouteCheck {
            name: "extras-channel-folders",
            method: "POST",
            path: "/v1/admin/channels/folders".into(),
            body: json!({"channelId": "ch-1"}),
            status: 200,
            key: "folders",
            extra: None,
        },
        RouteCheck {
            name: "extras-channel-folders-add",
            method: "POST",
            path: "/v1/admin/channels/folders/add".into(),
            body: json!({"channelId": "ch-1", "path": "."}),
            status: 200,
            key: "outcome",
            extra: None,
        },
        RouteCheck {
            name: "extras-channel-folders-remove",
            method: "POST",
            path: "/v1/admin/channels/folders/remove".into(),
            body: json!({"channelId": "ch-1", "path": "."}),
            status: 200,
            key: "outcome",
            extra: None,
        },
        RouteCheck {
            name: "extras-channel-folders-browse",
            method: "POST",
            path: "/v1/admin/channels/folders/browse".into(),
            body: json!({"channelId": "ch-1", "path": null}),
            status: 200,
            key: "entries",
            extra: None,
        },
        RouteCheck {
            name: "extras-channel-compact-availability",
            method: "POST",
            path: "/v1/channels/context/compact-availability".into(),
            body: json!({"channelId": "ch-1"}),
            status: 200,
            key: "available",
            extra: None,
        },
        RouteCheck {
            name: "extras-pending-approval-respond",
            method: "POST",
            path: "/v1/approvals/respond".into(),
            body: json!({"requestId": "no-such-request", "decision": "accept"}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-phone-feedback",
            method: "POST",
            path: "/v1/agent-approvals/send-phone-feedback".into(),
            body: json!({"requestId": "no-such-request", "phone": {"platform": "iOS", "appVersion": "1.0", "system": "iOS 18", "network": "wifi", "log": "log"}}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-list",
            method: "POST",
            path: "/v1/workflows/list".into(),
            body: json!({}),
            status: 200,
            key: "workflows",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-get",
            method: "POST",
            path: "/v1/workflows/get".into(),
            body: json!({"workflowId": "nope"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-create",
            method: "POST",
            path: "/v1/workflows/create".into(),
            body: json!({"title": "Sim"}),
            status: 200,
            key: "summary",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-rename",
            method: "POST",
            path: "/v1/workflows/rename".into(),
            body: json!({"workflowId": "nope", "title": "X"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-delete",
            method: "POST",
            path: "/v1/workflows/delete".into(),
            body: json!({"workflowId": "nope"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-save-graph",
            method: "POST",
            path: "/v1/workflows/save-graph".into(),
            body: json!({"workflowId": "nope", "baseRevision": 1, "graph": {"nodes": [], "edges": [], "strokes": []}}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-versions",
            method: "POST",
            path: "/v1/workflows/versions".into(),
            body: json!({"workflowId": "nope"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-version-graph",
            method: "POST",
            path: "/v1/workflows/version-graph".into(),
            body: json!({"workflowId": "nope", "versionId": "v1"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-restore-version",
            method: "POST",
            path: "/v1/workflows/restore-version".into(),
            body: json!({"workflowId": "nope", "versionId": "v1"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-runs",
            method: "POST",
            path: "/v1/workflows/runs".into(),
            body: json!({"workflowId": "nope", "limit": 10}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-run",
            method: "POST",
            path: "/v1/workflows/run".into(),
            body: json!({"runId": "r1"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-start-run",
            method: "POST",
            path: "/v1/workflows/start-run".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-run-step",
            method: "POST",
            path: "/v1/workflows/run-step".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-stop-step",
            method: "POST",
            path: "/v1/workflows/stop-step".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-stop-run",
            method: "POST",
            path: "/v1/workflows/stop-run".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-retry-step",
            method: "POST",
            path: "/v1/workflows/retry-step".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-decide",
            method: "POST",
            path: "/v1/workflows/decide".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-rotate-webhook-secret",
            method: "POST",
            path: "/v1/workflows/rotate-webhook-secret".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-step-settings",
            method: "POST",
            path: "/v1/workflows/step-settings".into(),
            body: json!({"stepId": "nope"}),
            status: 200,
            key: "settings",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-export",
            method: "POST",
            path: "/v1/workflows/export".into(),
            body: json!({"workflowId": "nope"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-pause",
            method: "POST",
            path: "/v1/workflows/pause".into(),
            body: json!({"workflowId": "nope", "paused": true}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-keep-picture",
            method: "POST",
            path: "/v1/workflows/media/keep-picture".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-github-catalog",
            method: "POST",
            path: "/v1/workflows/github/catalog".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-github-options",
            method: "POST",
            path: "/v1/workflows/github/options".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-github-history",
            method: "POST",
            path: "/v1/workflows/github/history".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-github-run-last-event",
            method: "POST",
            path: "/v1/workflows/github/run-last-event".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-media-catalog",
            method: "POST",
            path: "/v1/workflows/media/catalog".into(),
            body: json!({}),
            status: 200,
            key: "models",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-media-catalog-v2",
            method: "POST",
            path: "/v1/workflows/media/v2/catalog".into(),
            body: json!({}),
            status: 200,
            key: "models",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-media-price",
            method: "POST",
            path: "/v1/workflows/media/price".into(),
            body: json!({"model": "m1", "kind": "image", "aspect": "16:9", "duration": 0, "resolution": null, "transparent": false}),
            status: 200,
            key: "credits",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-media-price-v2",
            method: "POST",
            path: "/v1/workflows/media/v2/price".into(),
            body: json!({"model": "m1", "kind": "video", "aspect": "21:9", "duration": 5, "resolution": "1080p", "transparent": false, "options": []}),
            status: 200,
            key: "credits",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-credit-media-catalog",
            method: "POST",
            path: "/v1/workflows/media/credit/catalog".into(),
            body: json!({}),
            status: 200,
            key: "models",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-credit-media-credits",
            method: "POST",
            path: "/v1/workflows/media/credit/credits".into(),
            body: json!({}),
            status: 200,
            key: "openbot",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-credit-media-unavailable",
            method: "POST",
            path: "/v1/workflows/media/credit/unavailable".into(),
            body: json!({}),
            status: 200,
            key: "models",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-sunra-providers",
            method: "POST",
            path: "/v1/workflows/media/providers".into(),
            body: json!({}),
            status: 200,
            key: "sunra",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-sunra-credits",
            method: "POST",
            path: "/v1/workflows/media/credits".into(),
            body: json!({}),
            status: 200,
            key: "sunra",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-higgsfield-providers",
            method: "POST",
            path: "/v1/workflows/media/higgsfield/providers".into(),
            body: json!({}),
            status: 200,
            key: "higgsfield",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-higgsfield-credits",
            method: "POST",
            path: "/v1/workflows/media/higgsfield/credits".into(),
            body: json!({}),
            status: 200,
            key: "higgsfield",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-media-service-accounts",
            method: "POST",
            path: "/v1/workflows/media/service-accounts".into(),
            body: json!({}),
            status: 200,
            key: "accounts",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflows-media-service-credits",
            method: "POST",
            path: "/v1/workflows/media/service-credits".into(),
            body: json!({}),
            status: 200,
            key: "accounts",
            extra: None,
        },
        RouteCheck {
            name: "extras-local-servers",
            method: "POST",
            path: "/v1/admin/host/local-servers".into(),
            body: json!({}),
            status: 200,
            key: "servers",
            extra: None,
        },
        RouteCheck {
            name: "extras-local-servers-create",
            method: "POST",
            path: "/v1/admin/host/local-servers/create".into(),
            body: json!({"name": "Test Server"}),
            status: 200,
            key: "serverId",
            extra: None,
        },
        RouteCheck {
            name: "extras-local-servers-delete",
            method: "POST",
            path: "/v1/admin/host/local-servers/delete".into(),
            body: json!({"serverId": "missing"}),
            status: 409,
            key: "",
            extra: None,
        },
        // Browser (§5.7): the reads answer the empty shapes, every action
        // refuses — no browser engine on this host. See src/browser.rs.
        RouteCheck {
            name: "extras-browser-display",
            method: "GET",
            path: "/v1/browser/display".into(),
            body: json!({}),
            status: 200,
            key: "tabs",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-control",
            method: "GET",
            path: "/v1/browser/control".into(),
            body: json!({}),
            status: 200,
            key: "sessions",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-open",
            method: "POST",
            path: "/v1/browser/open".into(),
            body: json!({"url": "https://example.com"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-activate",
            method: "POST",
            path: "/v1/browser/activate".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-navigate",
            method: "POST",
            path: "/v1/browser/navigate".into(),
            body: json!({"tabId": "t1", "direction": "back"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-load",
            method: "POST",
            path: "/v1/browser/load".into(),
            body: json!({"tabId": "t1", "url": "https://example.com"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-reload",
            method: "POST",
            path: "/v1/browser/reload".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-close",
            method: "POST",
            path: "/v1/browser/close".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-preview",
            method: "POST",
            path: "/v1/browser/preview".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-visible",
            method: "POST",
            path: "/v1/browser/visible".into(),
            body: json!({"visible": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-user-control",
            method: "POST",
            path: "/v1/browser/user-control".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-user-control-take",
            method: "POST",
            path: "/v1/browser/user-control/take".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-user-control-release",
            method: "POST",
            path: "/v1/browser/user-control/release".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-teach-start",
            method: "POST",
            path: "/v1/browser/teach/start".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-teach-stop",
            method: "POST",
            path: "/v1/browser/teach/stop".into(),
            body: json!({"tabId": "t1", "save": false}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-page-state",
            method: "POST",
            path: "/v1/browser/page-state".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-stop",
            method: "POST",
            path: "/v1/browser/stop".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-permissions",
            method: "POST",
            path: "/v1/browser/permissions".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-permissions-answer",
            method: "POST",
            path: "/v1/browser/permissions/answer".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-http-sign-in",
            method: "POST",
            path: "/v1/browser/http-sign-in".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-http-sign-in-answer",
            method: "POST",
            path: "/v1/browser/http-sign-in/answer".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-element-notes",
            method: "POST",
            path: "/v1/browser/element-notes".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-element-notes-take",
            method: "POST",
            path: "/v1/browser/element-notes/take".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-element-notes-change",
            method: "POST",
            path: "/v1/browser/element-notes/change".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-sign-in",
            method: "POST",
            path: "/v1/browser/sign-in".into(),
            body: json!({"tabId": "t1", "cookies": []}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-sign-in-storage",
            method: "POST",
            path: "/v1/browser/sign-in/storage".into(),
            body: json!({"tabId": "t1", "cookies": []}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-view-sessions",
            method: "POST",
            path: "/v1/browser/view/sessions".into(),
            body: json!({"tabId": "t1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-view-sessions-delete",
            method: "DELETE",
            path: "/v1/browser/view/sessions/sim-session".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-secrets-respond-and-save",
            method: "POST",
            path: "/v1/browser-secrets/respond-and-save".into(),
            body: json!({"requestId": "r1", "agentId": agent_id, "secret": "s"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-client-browser-presence",
            method: "POST",
            path: "/v1/client-browser/presence".into(),
            body: json!({"sharing": false, "tabs": []}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-client-browser-result",
            method: "POST",
            path: "/v1/client-browser/result".into(),
            body: json!({"id": "c1", "ok": false, "error": "gone", "code": "closed"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-client-activity",
            method: "POST",
            path: "/v1/client/activity".into(),
            body: json!({"idleSeconds": 42}),
            status: 200,
            key: "phones",
            extra: None,
        },
        // Browser profiles (§5.7): real store over the `browser_profiles`
        // table. See src/browser_profiles.rs.
        RouteCheck {
            name: "extras-browser-profiles",
            method: "POST",
            path: "/v1/admin/browser-profiles".into(),
            body: json!({}),
            status: 200,
            key: "profiles",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-profiles-create",
            method: "POST",
            path: "/v1/admin/browser-profiles/create".into(),
            body: json!({"name": "Sim Profile"}),
            status: 200,
            key: "id",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-profiles-update",
            method: "POST",
            path: "/v1/admin/browser-profiles/update".into(),
            body: json!({"profileId": "00000000000000000000000000000000", "name": "Nope"}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-profiles-clear",
            method: "POST",
            path: "/v1/admin/browser-profiles/clear".into(),
            body: json!({"profileId": "00000000000000000000000000000000"}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-profiles-delete",
            method: "POST",
            path: "/v1/admin/browser-profiles/delete".into(),
            body: json!({"profileId": "00000000000000000000000000000000"}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-browser-profile",
            method: "POST",
            path: "/v1/admin/agents/browser-profile".into(),
            body: json!({"agentId": agent_id}),
            status: 200,
            key: "kind",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-browser-profile-update",
            method: "POST",
            path: "/v1/admin/agents/browser-profile/update".into(),
            body: json!({"agentId": agent_id, "profile": {"kind": "profile", "profileId": "00000000000000000000000000000000"}}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-tab-profiles",
            method: "POST",
            path: "/v1/browser/tab-profiles".into(),
            body: json!({}),
            status: 200,
            key: "tabs",
            extra: None,
        },
        // Browser proxies (§5.7): real store over the `browser_proxies`
        // tables. See src/browser_proxies.rs.
        RouteCheck {
            name: "extras-browser-proxies",
            method: "POST",
            path: "/v1/admin/browser-proxies".into(),
            body: json!({}),
            status: 200,
            key: "proxies",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-proxies-save",
            method: "POST",
            path: "/v1/admin/browser-proxies/save".into(),
            body: json!({"address": "http://proxy.example:8080"}),
            status: 200,
            key: "id",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-proxies-delete",
            method: "POST",
            path: "/v1/admin/browser-proxies/delete".into(),
            body: json!({"proxyId": "00000000000000000000000000000000", "profileIds": []}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-profiles-proxy",
            method: "POST",
            path: "/v1/admin/browser-profiles/proxy".into(),
            body: json!({"profileId": "00000000000000000000000000000000", "proxyId": null}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-proxies-computer",
            method: "POST",
            path: "/v1/admin/browser-proxies/computer".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // Remote screen (§5.7): `setup` answers the real unavailable
        // status, the session actions refuse. See src/remote_screen.rs.
        RouteCheck {
            name: "extras-remote-screen-setup",
            method: "POST",
            path: "/v1/remote-screen/setup".into(),
            body: json!({}),
            status: 200,
            key: "platform",
            extra: None,
        },
        RouteCheck {
            name: "extras-remote-screen-test",
            method: "POST",
            path: "/v1/remote-screen/test".into(),
            body: json!({"sessionId": "s1", "action": "start"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-remote-screen-sessions",
            method: "POST",
            path: "/v1/remote-screen/sessions".into(),
            body: json!({"displayId": "d1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-remote-screen-display",
            method: "PUT",
            path: "/v1/remote-screen/display".into(),
            body: json!({"displayId": "d1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-remote-screen-sessions-delete",
            method: "DELETE",
            path: "/v1/remote-screen/sessions/sim-session".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workspace-directory",
            method: "POST",
            path: "/v1/workspace-directory".into(),
            body: json!({"agentId": "sim-agent", "path": "."}),
            status: 200,
            key: "entries",
            extra: None,
        },
        RouteCheck {
            name: "extras-hosted-sites-list",
            method: "POST",
            path: "/v1/hosted-sites/list".into(),
            body: json!({}),
            status: 200,
            key: "sites",
            extra: None,
        },
        RouteCheck {
            name: "extras-hosted-sites-delete",
            method: "POST",
            path: "/v1/hosted-sites/delete".into(),
            body: json!({"siteId": "missing"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-skills-list",
            method: "POST",
            path: "/v1/admin/skills/list".into(),
            body: json!({"agentId": agent_id}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-skills-install",
            method: "POST",
            path: "/v1/admin/skills/install".into(),
            body: json!({"agentId": agent_id, "skillId": "workspace:no-such-skill"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-skills-uninstall",
            method: "POST",
            path: "/v1/admin/skills/uninstall".into(),
            body: json!({"agentId": agent_id, "skillId": "no-such-skill"}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-skills-set-enabled",
            method: "POST",
            path: "/v1/admin/skills/set-enabled".into(),
            body: json!({"agentId": agent_id, "skillId": "no-such-skill", "enabled": true}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-skill-library-list",
            method: "POST",
            path: "/v1/admin/skills/library/list".into(),
            body: json!({}),
            status: 200,
            key: "skills",
            extra: None,
        },
        RouteCheck {
            name: "extras-skill-library-delete",
            method: "POST",
            path: "/v1/admin/skills/library/delete".into(),
            body: json!({"skillIds": []}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-skill-learning",
            method: "POST",
            path: "/v1/admin/host/skill-learning".into(),
            body: json!({}),
            status: 200,
            key: "mode",
            extra: None,
        },
        RouteCheck {
            name: "extras-skill-learning-update",
            method: "POST",
            path: "/v1/admin/host/skill-learning/update".into(),
            body: json!({"mode": "always"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-skill-suggestions-save",
            method: "POST",
            path: "/v1/skill-suggestions/save".into(),
            body: json!({"agentId": agent_id, "messageId": "m-1"}),
            status: 200,
            key: "saved",
            extra: None,
        },
        RouteCheck {
            name: "extras-skills-github-read",
            method: "POST",
            path: "/v1/admin/skills/github/read".into(),
            body: json!({"link": "https://example.com/acme/widgets"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-library-folders-read",
            method: "POST",
            path: "/v1/library-folders".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-library-folders-actions",
            method: "POST",
            path: "/v1/library-folders/actions".into(),
            body: json!({"type": "create", "id": "f1", "agentId": "no-such-agent", "name": "Docs"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflow-folders-read",
            method: "POST",
            path: "/v1/workflow-folders".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-workflow-folders-actions",
            method: "POST",
            path: "/v1/workflow-folders/actions".into(),
            body: json!({"type": "delete", "folderId": "nope"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-access-read",
            method: "POST",
            path: "/v1/mcp-access".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-access-set",
            method: "POST",
            path: "/v1/mcp-access/set".into(),
            body: json!({"revision": 0, "mcpServerId": "no-such-server", "access": {"agents": null, "everyone": "use", "roles": {}}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-usage-credits",
            method: "POST",
            path: "/v1/usage-credits/list".into(),
            body: json!({}),
            status: 200,
            key: "accounts",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-overview",
            method: "POST",
            path: "/v1/crm/overview".into(),
            body: json!({}),
            status: 200,
            key: "statuses",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-customers",
            method: "POST",
            path: "/v1/crm/customers".into(),
            body: json!({}),
            status: 200,
            key: "customers",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-payments",
            method: "POST",
            path: "/v1/crm/payments".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-activity",
            method: "POST",
            path: "/v1/crm/activity".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-apply",
            method: "POST",
            path: "/v1/crm/apply".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-source-connect",
            method: "POST",
            path: "/v1/crm/source-connect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-source-disconnect",
            method: "POST",
            path: "/v1/crm/source-disconnect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-sync",
            method: "POST",
            path: "/v1/crm/sync".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-source-sync",
            method: "POST",
            path: "/v1/crm/source-sync".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-settings",
            method: "POST",
            path: "/v1/crm/settings".into(),
            body: json!({}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-crm-set-settings",
            method: "POST",
            path: "/v1/crm/set-settings".into(),
            body: json!({"enabled": false}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-settings",
            method: "POST",
            path: "/v1/email/settings".into(),
            body: json!({}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-set-settings",
            method: "POST",
            path: "/v1/email/set-settings".into(),
            body: json!({"enabled": false}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-overview",
            method: "POST",
            path: "/v1/email/overview".into(),
            body: json!({}),
            status: 200,
            key: "accounts",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-list",
            method: "POST",
            path: "/v1/email/list".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-detect",
            method: "POST",
            path: "/v1/email/detect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-add",
            method: "POST",
            path: "/v1/email/add".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-update",
            method: "POST",
            path: "/v1/email/update".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-remove",
            method: "POST",
            path: "/v1/email/remove".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-thread",
            method: "POST",
            path: "/v1/email/thread".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-apply",
            method: "POST",
            path: "/v1/email/apply".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-send",
            method: "POST",
            path: "/v1/email/send".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-enhance",
            method: "POST",
            path: "/v1/email/enhance".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-save-draft",
            method: "POST",
            path: "/v1/email/save-draft".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-delete-draft",
            method: "POST",
            path: "/v1/email/delete-draft".into(),
            body: json!({"ref": {"uid": 1}}),
            status: 200,
            key: "ok",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-templates",
            method: "POST",
            path: "/v1/email/templates".into(),
            body: json!({}),
            status: 200,
            key: "templates",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-save-template",
            method: "POST",
            path: "/v1/email/save-template".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-remove-template",
            method: "POST",
            path: "/v1/email/remove-template".into(),
            body: json!({"id": "nope"}),
            status: 200,
            key: "ok",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-save-signature",
            method: "POST",
            path: "/v1/email/save-signature".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-remove-signature",
            method: "POST",
            path: "/v1/email/remove-signature".into(),
            body: json!({"id": "nope"}),
            status: 200,
            key: "ok",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-add-account",
            method: "POST",
            path: "/v1/email/add-account".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-update-account",
            method: "POST",
            path: "/v1/email/update-account".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-remove-account",
            method: "POST",
            path: "/v1/email/remove-account".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-suggest",
            method: "POST",
            path: "/v1/email/suggest".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-attachment",
            method: "POST",
            path: "/v1/email/attachment".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-set-default-signature",
            method: "POST",
            path: "/v1/email/set-default-signature".into(),
            body: json!({"accountId": "acc-1", "signatureId": null}),
            status: 200,
            key: "ok",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-signature-cards",
            method: "POST",
            path: "/v1/email/signature-cards".into(),
            body: json!({}),
            status: 200,
            key: "cards",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-save-signature-card",
            method: "POST",
            path: "/v1/email/save-signature-card".into(),
            body: json!({"id": null, "name": "Cartão", "card": {"color": "#00ff88", "logo": null, "fullName": "Deivi Santana", "jobTitle": "Analista de Sistemas", "lines": [], "links": []}}),
            status: 200,
            key: "ok",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-add-picture",
            method: "POST",
            path: "/v1/email/add-picture".into(),
            body: json!({"type": "image/png", "data": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="}),
            status: 200,
            key: "ok",
            extra: None,
        },
        RouteCheck {
            name: "extras-email-picture",
            method: "POST",
            path: "/v1/email/picture".into(),
            body: json!({"id": "0123456789abcdef0123456789abcdef"}),
            status: 200,
            key: "ok",
            extra: None,
        },
        RouteCheck {
            name: "extras-media-approval-credits-settings",
            method: "POST",
            path: "/v1/admin/host/media-approval-credits".into(),
            body: json!({}),
            status: 200,
            key: "credits",
            extra: None,
        },
        RouteCheck {
            name: "extras-media-approval-credits-update",
            method: "POST",
            path: "/v1/admin/host/media-approval-credits/update".into(),
            body: json!({"credits": 50}),
            status: 200,
            key: "credits",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-accounts",
            method: "POST",
            path: "/v1/admin/providers/accounts/list".into(),
            body: json!({}),
            status: 200,
            key: "providers",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-usage",
            method: "POST",
            path: "/v1/admin/providers/accounts/usage".into(),
            body: json!({}),
            status: 200,
            key: "limits",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-account-models",
            method: "POST",
            path: "/v1/admin/providers/accounts/models".into(),
            body: json!({}),
            status: 200,
            key: "providers",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-account-pool",
            method: "POST",
            path: "/v1/admin/providers/accounts/pool".into(),
            body: json!({}),
            status: 200,
            key: "pools",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-account-pool-strategy",
            method: "POST",
            path: "/v1/admin/providers/accounts/pool/strategy".into(),
            body: json!({}),
            status: 200,
            key: "strategies",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-usage-reset-list",
            method: "POST",
            path: "/v1/admin/providers/usage-reset/list".into(),
            body: json!({"provider": "opencode"}),
            status: 200,
            key: "accounts",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-account-sign-in",
            method: "POST",
            path: "/v1/admin/providers/accounts/sign-in/start".into(),
            body: json!({"provider": "codex", "accountId": null}),
            status: 400,
            key: "",
            extra: None,
        },
        // Sign-in relay (honest 400s — no relay engine on this host):
        // the MCP start carries the contract's full config shape, the
        // provider start takes one of codex/claude/antigravity/muse, the
        // link start an agent id + URL, status/complete/cancel a flow id.
        // The deep-link start is GET (a deep link arrives from the OS).
        RouteCheck {
            name: "extras-sign-in-relay-mcp-start",
            method: "POST",
            path: "/v1/admin/sign-in-relay/mcp/start".into(),
            body: json!({"config": {
                "id": "mcp-routecheck",
                "name": "RouteCheck MCP",
                "transport": "stdio",
                "enabled": true,
                "command": "/bin/false",
                "args": [],
                "env": [],
                "envPassthrough": [],
                "workingDirectory": "",
                "url": "",
                "headers": [],
            }}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-sign-in-relay-provider-start",
            method: "POST",
            path: "/v1/admin/sign-in-relay/provider/start".into(),
            body: json!({"provider": "codex"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-sign-in-relay-link-start",
            method: "POST",
            path: "/v1/admin/sign-in-relay/link/start".into(),
            body: json!({"agentId": "agent-routecheck", "url": "https://example.invalid/cb"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-sign-in-relay-status",
            method: "POST",
            path: "/v1/admin/sign-in-relay/status".into(),
            body: json!({"flowId": "flow-routecheck"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-sign-in-relay-complete",
            method: "POST",
            path: "/v1/admin/sign-in-relay/complete".into(),
            body: json!({"flowId": "flow-routecheck", "query": "code=abc&state=flow-routecheck"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-sign-in-relay-cancel",
            method: "POST",
            path: "/v1/admin/sign-in-relay/cancel".into(),
            body: json!({"flowId": "flow-routecheck"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-sign-in-relay-deep-link",
            method: "GET",
            path: "/v1/admin/sign-in-relay/mcp/start-deep-link".into(),
            body: json!({"config": {
                "id": "mcp-routecheck",
                "name": "RouteCheck MCP",
                "transport": "stdio",
                "enabled": true,
                "command": "/bin/false",
                "args": [],
                "env": [],
                "envPassthrough": [],
                "workingDirectory": "",
                "url": "",
                "headers": [],
            }}),
            status: 400,
            key: "",
            extra: None,
        },
        // Provider sign-in relay v2 (devin only) and provider host
        // sign-in (antigravity only): honest 400s, same as the v1 relay.
        RouteCheck {
            name: "extras-provider-sign-in-relay-v2-start",
            method: "POST",
            path: "/v1/admin/sign-in-relay/provider/v2/start".into(),
            body: json!({"provider": "devin"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-host-sign-in-start",
            method: "POST",
            path: "/v1/admin/providers/host-sign-in/start".into(),
            body: json!({"provider": "antigravity"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-host-sign-in-status",
            method: "POST",
            path: "/v1/admin/providers/host-sign-in/status".into(),
            body: json!({"provider": "antigravity"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-host-sign-in-cancel",
            method: "POST",
            path: "/v1/admin/providers/host-sign-in/cancel".into(),
            body: json!({"provider": "antigravity"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Provider sign-out: honest 400 — no provider session to end.
        RouteCheck {
            name: "extras-provider-sign-out",
            method: "POST",
            path: "/v1/admin/providers/sign-out".into(),
            body: json!({"provider": "opencode"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Custom providers: the list answers a bare array (key ""), the
        // mutations answer {providers, restart}. The save creates the
        // provider the update and delete below act on, so the order
        // matters; the config is isolated to the run dir by remote-e2e.
        RouteCheck {
            name: "extras-custom-harness-choice-list",
            method: "POST",
            path: "/v1/admin/providers/custom-harness-choice/list".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-custom-edit-list",
            method: "POST",
            path: "/v1/admin/providers/custom-edit/list".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-custom-harness-list",
            method: "POST",
            path: "/v1/admin/providers/custom-harness/list".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-custom-list",
            method: "POST",
            path: "/v1/admin/providers/custom/list".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-custom-harness-choice-save",
            method: "POST",
            path: "/v1/admin/providers/custom-harness-choice/save".into(),
            body: json!({
                "id": "sim-custom",
                "name": "Sim",
                "baseUrl": "https://api.example.com/v1",
                "apiKey": "sk-sim",
                "models": [{"id": "sim-model", "name": "Sim Model"}],
                "headers": [],
                "harness": "opencode",
            }),
            status: 200,
            key: "providers",
            extra: None,
        },
        RouteCheck {
            name: "extras-custom-harness-choice-update",
            method: "POST",
            path: "/v1/admin/providers/custom-harness-choice/update".into(),
            body: json!({
                "id": "sim-custom",
                "name": "Sim Updated",
                "baseUrl": "https://api.example.com/v2",
                "models": [{"id": "sim-model", "name": "Sim Model"}],
                "harness": "pi",
            }),
            status: 200,
            key: "providers",
            extra: None,
        },
        RouteCheck {
            name: "extras-custom-harness-choice-delete",
            method: "POST",
            path: "/v1/admin/providers/custom-harness-choice/delete".into(),
            body: json!({"id": "sim-custom"}),
            status: 200,
            key: "providers",
            extra: None,
        },
        // API keys: state/set/clear for v1, state for v5/v8 (their
        // set/clear differ only in provider validation, covered by the
        // unit tests).
        RouteCheck {
            name: "extras-api-key-state",
            method: "POST",
            path: "/v1/admin/providers/api-key/state".into(),
            body: json!({"provider": "codex"}),
            status: 200,
            key: "status",
            extra: None,
        },
        RouteCheck {
            name: "extras-api-key-set",
            method: "POST",
            path: "/v1/admin/providers/api-key/set".into(),
            body: json!({"provider": "codex", "key": "sk-sim"}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-api-key-clear",
            method: "POST",
            path: "/v1/admin/providers/api-key/clear".into(),
            body: json!({"provider": "codex"}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-api-key-v5-state",
            method: "POST",
            path: "/v1/admin/providers/v5/api-key/state".into(),
            body: json!({"provider": "muse"}),
            status: 200,
            key: "status",
            extra: None,
        },
        RouteCheck {
            name: "extras-api-key-v8-state",
            method: "POST",
            path: "/v1/admin/providers/v8/api-key/state".into(),
            body: json!({"provider": "sim-provider"}),
            status: 200,
            key: "status",
            extra: None,
        },
        // Provider runtimes: status for v1/v5/v8 (object vs list form),
        // check and cancel for v1, download as the honest 400.
        RouteCheck {
            name: "extras-runtimes-status",
            method: "POST",
            path: "/v1/admin/providers/runtimes/status".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-runtimes-v5-status",
            method: "POST",
            path: "/v1/admin/providers/v5/runtimes/status".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-runtimes-v8-status",
            method: "POST",
            path: "/v1/admin/providers/v8/runtimes/status".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-runtimes-check",
            method: "POST",
            path: "/v1/admin/providers/runtimes/check-updates".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-runtimes-cancel",
            method: "POST",
            path: "/v1/admin/providers/runtimes/cancel".into(),
            body: json!({"provider": "codex"}),
            status: 200,
            key: "revision",
            extra: None,
        },
        RouteCheck {
            name: "extras-runtimes-download",
            method: "POST",
            path: "/v1/admin/providers/runtimes/download".into(),
            body: json!({"provider": "codex"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Code-login: honest 400 on v1 and v8 (the other versions share
        // the same answer, covered by the unit tests).
        RouteCheck {
            name: "extras-code-login-start",
            method: "POST",
            path: "/v1/admin/providers/code-login/start".into(),
            body: json!({"provider": "codex"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-code-login-v8-start",
            method: "POST",
            path: "/v1/admin/providers/v8/code-login/start".into(),
            body: json!({"provider": "codex"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-messaging-overview",
            method: "POST",
            path: "/v1/admin/connectors/messaging/overview".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-password-managers",
            method: "POST",
            path: "/v1/admin/password-managers/list".into(),
            body: json!({}),
            status: 200,
            key: "managers",
            extra: None,
        },
        // Vault (vault-v1..v4, vault-import-v1, not announced: the list
        // answers the honest unavailable state; every mutation is an
        // honest 400 — this host has no encrypted vault store).
        RouteCheck {
            name: "extras-vault-list",
            method: "POST",
            path: "/v1/admin/vault/list".into(),
            body: json!({}),
            status: 200,
            key: "status",
            extra: None,
        },
        RouteCheck {
            name: "extras-vault-save",
            method: "POST",
            path: "/v1/admin/vault/save".into(),
            body: json!({"kind": "login", "website": "example.com", "username": "u", "notes": "", "password": "p"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-vault-delete",
            method: "POST",
            path: "/v1/admin/vault/delete".into(),
            body: json!({"id": "x"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-vault-reveal",
            method: "POST",
            path: "/v1/admin/vault/reveal".into(),
            body: json!({"id": "x", "field": "password"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-vault-reset",
            method: "POST",
            path: "/v1/admin/vault/reset".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-vault-v4-list",
            method: "POST",
            path: "/v1/admin/vault/v4/list".into(),
            body: json!({}),
            status: 200,
            key: "status",
            extra: None,
        },
        RouteCheck {
            name: "extras-vault-v4-codes",
            method: "POST",
            path: "/v1/admin/vault/v4/codes".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-vault-import",
            method: "POST",
            path: "/v1/admin/vault/import".into(),
            body: json!({"csv": "website,username,password\nexample.com,u,p"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Secret flows (not announced): password-manager connect/cancel/
        // disconnect, routine webhook secrets, browser secret vault.
        RouteCheck {
            name: "extras-password-managers-connect",
            method: "POST",
            path: "/v1/admin/password-managers/connect".into(),
            body: json!({"manager": "onepassword", "method": {"kind": "browser"}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-password-managers-cancel",
            method: "POST",
            path: "/v1/admin/password-managers/cancel".into(),
            body: json!({"manager": "onepassword"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-password-managers-disconnect",
            method: "POST",
            path: "/v1/admin/password-managers/disconnect".into(),
            body: json!({"manager": "onepassword"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-webhook-give-secret",
            method: "POST",
            path: "/v1/admin/events/routines/give-secret-to-agent".into(),
            body: json!({"id": "r1", "owner": {"kind": "owner"}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-webhook-set-secret",
            method: "POST",
            path: "/v1/admin/events/routines/set-secret".into(),
            body: json!({"id": "r1", "owner": {"kind": "owner"}, "secret": "s"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-secret-vault",
            method: "POST",
            path: "/v1/browser-secrets/respond-and-save".into(),
            body: json!({"requestId": "req-1", "agentId": "a1", "secret": "s"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Honest-400 zero-served capabilities (round 3, R3-A6, R3-A8,
        // R3-A9, not announced): `near-wallet-v1` (16),
        // `host-key-rotation-v1` (1), `browser-secret-handoff` (1). See
        // crates/openbot-features-c/src/honest_400.rs. The
        // `context-compact-v1` is announced instead. The compact probe
        // itself (`extras-context-compact`, expecting 200) runs earlier,
        // before the context clear: this table runs after clear zeroed
        // the session, so compact here would only refuse 409. What stays
        // in the table is compact-task with an unknown task: a 404 (an
        // open task would refuse 409 unavailable, Bun/opencode parity;
        // validation failures are 400).
        RouteCheck {
            name: "extras-near-wallet-status",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/status".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-create",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/create".into(),
            body: json!({"dailyBudgetUsd": "10"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-set-budget",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/set-budget".into(),
            body: json!({"dailyBudgetUsd": "10"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-set-agents",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/set-agents".into(),
            body: json!({"allAgents": true, "agentIds": []}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-renew-grant",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/renew-grant".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-freeze",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/freeze".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-unfreeze",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/unfreeze".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-deposit",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/deposit".into(),
            body: json!({"assetId": "usd"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-save-rule",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/save-rule".into(),
            body: json!({"domain": "example.invalid", "recipients": [], "dailyUsd": 10}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-remove-rule",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/remove-rule".into(),
            body: json!({"domain": "example.invalid"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-allow-payment",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/allow-payment".into(),
            body: json!({"requestId": "r1", "dailyUsd": 10}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-cancel-signing",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/cancel-signing".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-check-backup",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/check-backup".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-disconnect",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/disconnect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-signing-page",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/signing-page".into(),
            body: json!({"returnTo": "app"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-near-wallet-signature",
            method: "POST",
            path: "/v1/admin/near-wallet/v1/signature".into(),
            body: json!({"nonce": "n1", "data": "d"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-context-compact-task",
            method: "POST",
            path: "/v1/agent-context/compact-task".into(),
            body: json!({"agentId": agent_id, "taskId": "t1"}),
            status: 404,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-key-rotate",
            method: "POST",
            path: "/v1/admin/host/key/rotate".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-browser-secret-respond",
            method: "POST",
            path: "/v1/browser-secrets/respond".into(),
            body: json!({"requestId": "req-1", "agentId": agent_id, "decision": "cancel"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-analytics",
            method: "GET",
            path: "/v1/analytics".into(),
            body: json!(null),
            status: 200,
            key: "totals",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-analytics",
            method: "GET",
            path: format!("/v1/agents/{agent_id}/analytics"),
            body: json!(null),
            status: 200,
            key: "agentId",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-servers",
            method: "GET",
            path: "/v1/mcp-servers".into(),
            body: json!(null),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-servers-save",
            method: "POST",
            path: "/v1/mcp-servers/save".into(),
            body: json!({"config": {
                "id": "mcp-routecheck",
                "name": "RouteCheck MCP",
                "transport": "stdio",
                "enabled": true,
                "command": "/bin/true",
                "args": [],
                "env": [],
                "envPassthrough": [],
                "workingDirectory": "",
                "url": "",
                "headers": [],
            }}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-servers-toggle",
            method: "POST",
            path: "/v1/mcp-servers/toggle".into(),
            body: json!({"mcpServerId": "mcp-routecheck", "enabled": false}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-servers-delete",
            method: "POST",
            path: "/v1/mcp-servers/delete".into(),
            body: json!({"mcpServerId": "mcp-routecheck"}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-servers-test",
            method: "POST",
            path: "/v1/mcp-servers/test".into(),
            body: json!({"config": {
                "id": "mcp-routecheck-test",
                "name": "RouteCheck MCP test",
                "transport": "stdio",
                "enabled": true,
                "command": "/bin/false",
                "args": [],
                "env": [],
                "envPassthrough": [],
                "workingDirectory": "",
                "url": "",
                "headers": [],
            }}),
            status: 200,
            key: "toolCount",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-sign-ins",
            method: "POST",
            path: "/v1/admin/mcp-servers/sign-ins".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-sign-out",
            method: "POST",
            path: "/v1/admin/mcp-servers/sign-out".into(),
            body: json!({"mcpServerId": "mcp-routecheck"}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-sign-in-start",
            method: "POST",
            path: "/v1/admin/mcp-servers/sign-in/start".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // MCP sign-in app (honest 400s — no OAuth app store on this
        // host): get/save/remove of a server's OAuth app credentials.
        // The save body carries a client secret that is never read.
        RouteCheck {
            name: "extras-mcp-sign-in-app",
            method: "POST",
            path: "/v1/admin/mcp-servers/sign-in-app".into(),
            body: json!({"mcpServerId": "mcp-routecheck"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-sign-in-app-save",
            method: "POST",
            path: "/v1/admin/mcp-servers/sign-in-app/save".into(),
            body: json!({"mcpServerId": "mcp-routecheck", "clientId": "client-routecheck", "clientSecret": "not-a-real-secret", "scope": "read"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-mcp-sign-in-app-remove",
            method: "POST",
            path: "/v1/admin/mcp-servers/sign-in-app/remove".into(),
            body: json!({"mcpServerId": "mcp-routecheck"}),
            status: 400,
            key: "",
            extra: None,
        },
        // ACP registry (honest 400s — no registry engine on this host):
        // search/installed/status are reads in the contract but answer
        // 400 here, because an empty list would claim a search ran
        // against an index that does not exist.
        RouteCheck {
            name: "extras-acp-registry-search",
            method: "POST",
            path: "/v1/admin/acp-registry/search".into(),
            body: json!({"query": "codex"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-acp-registry-installed",
            method: "POST",
            path: "/v1/admin/acp-registry/installed".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-acp-registry-status",
            method: "POST",
            path: "/v1/admin/acp-registry/status".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-acp-registry-install",
            method: "POST",
            path: "/v1/admin/acp-registry/install".into(),
            body: json!({"registryId": "acp-agent", "customAgentId": "agent-routecheck", "name": "Agent", "distribution": "binary"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-acp-registry-cancel",
            method: "POST",
            path: "/v1/admin/acp-registry/cancel".into(),
            body: json!({"registryId": "acp-agent"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-acp-registry-remove",
            method: "POST",
            path: "/v1/admin/acp-registry/remove".into(),
            body: json!({"registryId": "acp-agent"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-personality",
            method: "POST",
            path: "/v1/host/personality".into(),
            body: json!({}),
            status: 200,
            key: "responseStyle",
            extra: None,
        },
        RouteCheck {
            name: "extras-client-focus",
            method: "POST",
            path: "/v1/client/focus".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-status",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/link/state".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-github-status",
            method: "POST",
            path: "/v1/admin/connectors/github/status".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-onepassword-status",
            method: "POST",
            path: "/v1/admin/connectors/onepassword/status".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-bitwarden-status",
            method: "POST",
            path: "/v1/admin/connectors/bitwarden/status".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // Connectors group B (not announced): the reads and every flow
        // are honest 400s (round 3, R3-B1 — no connector subsystem on
        // this host; no WhatsApp link engine, no GitHub OAuth, no
        // messaging bot token, no Discord guild access, no vault
        // access). See crates/openbot-features-c/src/connectors.rs.
        RouteCheck {
            name: "extras-whatsapp-overview",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/overview".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-link-start",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/link/start".into(),
            body: json!({"method": "qr", "phoneNumber": null, "ownNumber": false}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-link-cancel",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/link/cancel".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-disconnect",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/disconnect".into(),
            body: json!({"workspaceId": "ws-test"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-reconnect",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/reconnect".into(),
            body: json!({"workspaceId": "ws-test"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-enabled",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/enabled".into(),
            body: json!({"workspaceId": "ws-test", "enabled": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-orchestrator",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/orchestrator".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-groups",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/groups".into(),
            body: json!({"workspaceId": "ws-test"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-sender-add",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/senders/add".into(),
            body: json!({"workspaceId": "ws-test", "sender": {"id": "s1", "kind": "contact", "name": "Test"}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-sender-remove",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/senders/remove".into(),
            body: json!({"workspaceId": "ws-test", "senderId": "s1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-request-answer",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/requests/answer".into(),
            body: json!({"workspaceId": "ws-test", "code": "123456", "approve": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-own-number",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/own-number".into(),
            body: json!({"workspaceId": "ws-test", "ownNumber": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-every-message",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/every-message".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-every-message-update",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/every-message/update".into(),
            body: json!({"workspaceId": "ws-test", "groupId": "g1", "everyMessage": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-read-only",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/read-only".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-read-only-update",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/read-only/update".into(),
            body: json!({"workspaceId": "ws-test", "senderId": "s1", "readOnly": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-status-reactions",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/status-reactions".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-status-reactions-update",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/status-reactions/update".into(),
            body: json!({"workspaceId": "ws-test", "statusReactions": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-working-message",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/working-message".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-whatsapp-working-message-update",
            method: "POST",
            path: "/v1/admin/connectors/whatsapp/working-message/update".into(),
            body: json!({"workspaceId": "ws-test", "workingMessage": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-github-connect",
            method: "POST",
            path: "/v1/admin/connectors/github/connect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-github-cancel",
            method: "POST",
            path: "/v1/admin/connectors/github/cancel".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-github-disconnect",
            method: "POST",
            path: "/v1/admin/connectors/github/disconnect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-github-repositories",
            method: "POST",
            path: "/v1/admin/connectors/github/repositories".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-messaging-connect",
            method: "POST",
            path: "/v1/admin/connectors/messaging/connect".into(),
            body: json!({"platform": "discord", "place": null}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-messaging-complete",
            method: "POST",
            path: "/v1/admin/connectors/messaging/complete".into(),
            body: json!({"platform": "discord", "nonce": "n1", "grant": "g1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-messaging-disconnect",
            method: "POST",
            path: "/v1/admin/connectors/messaging/disconnect".into(),
            body: json!({"platform": "discord", "workspaceId": "ws-test"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-messaging-reconnect",
            method: "POST",
            path: "/v1/admin/connectors/messaging/reconnect".into(),
            body: json!({"platform": "discord", "workspaceId": "ws-test"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-messaging-enabled",
            method: "POST",
            path: "/v1/admin/connectors/messaging/enabled".into(),
            body: json!({"platform": "discord", "workspaceId": "ws-test", "enabled": true}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-messaging-orchestrator",
            method: "POST",
            path: "/v1/admin/connectors/messaging/orchestrator".into(),
            body: json!({"platform": "discord", "workspaceId": null}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-discord-access",
            method: "POST",
            path: "/v1/admin/connectors/discord/access".into(),
            body: json!({"workspaceId": "ws-test"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-discord-access-update",
            method: "POST",
            path: "/v1/admin/connectors/discord/access/update".into(),
            body: json!({"workspaceId": "ws-test", "allowedRoles": []}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-discord-roles",
            method: "POST",
            path: "/v1/admin/connectors/discord/roles".into(),
            body: json!({"workspaceId": "ws-test"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-bitwarden-connect",
            method: "POST",
            path: "/v1/admin/connectors/bitwarden/connect".into(),
            body: json!({"serverUrl": "https://example.invalid", "clientId": "id", "clientSecret": "secret", "masterPassword": "pw"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-bitwarden-disconnect",
            method: "POST",
            path: "/v1/admin/connectors/bitwarden/disconnect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-onepassword-connect",
            method: "POST",
            path: "/v1/admin/connectors/onepassword/connect".into(),
            body: json!({"token": "token"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-onepassword-disconnect",
            method: "POST",
            path: "/v1/admin/connectors/onepassword/disconnect".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-restart",
            method: "POST",
            path: format!("/v1/agents/{agent_id}/providers/restart"),
            body: json!({"provider": "opencode"}),
            status: 200,
            key: "deliveries",
            extra: Some(provider_restart_hold_ok),
        },
        RouteCheck {
            name: "extras-provider-cancel-restart",
            method: "POST",
            path: format!("/v1/agents/{agent_id}/providers/cancel-restart"),
            body: json!({}),
            status: 200,
            key: "deliveries",
            extra: Some(provider_cancel_restart_ok),
        },
        RouteCheck {
            name: "extras-channels-list",
            method: "GET",
            path: "/v1/channels".into(),
            body: json!({}),
            status: 200,
            key: "",
            extra: Some(channels_list_ok),
        },
        // Full channel page (`channel-chats-v1` / `channel-delete-v1` /
        // `channel-task-cancel-v1`): one row per route. The channel-level
        // routes run against a channel this table creates
        // (`sim-channel-1`, member = the seeded agent); the routes that
        // need a server-generated id (memory, routine, task) prove wiring
        // with a 404 on a missing id — the 200 paths live in the unit
        // tests in src/channels.rs.
        RouteCheck {
            name: "channels-page-save",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "save", "operationId": "sim-op-1", "channelId": "sim-channel-1", "draft": {"name": "Sim", "title": "Sim channel", "instructions": "Sim.", "members": [{"agentId": agent_id}], "leadAgentId": agent_id}}),
            status: 200,
            key: "id",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-read",
            method: "POST",
            path: "/v1/channels/read".into(),
            body: json!({"channelId": "sim-channel-1"}),
            status: 200,
            key: "channel",
            extra: None,
        },
        // Archive/restore run before any send, so no task can be running
        // yet (archive refuses while a task runs).
        RouteCheck {
            name: "channels-page-archive",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "archive", "operationId": "sim-op-4", "channelId": "sim-channel-1"}),
            status: 200,
            key: "archived",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-restore",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "restore", "operationId": "sim-op-5", "channelId": "sim-channel-1"}),
            status: 200,
            key: "archived",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-send",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "send", "operationId": "sim-op-2", "channelId": "sim-channel-1", "text": "hello", "recipientAgentId": null, "replyToMessageId": null, "attachmentDraftIds": []}),
            status: 200,
            key: "id",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-mark-read",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "read", "operationId": "sim-op-3", "channelId": "sim-channel-1", "throughSequence": 1}),
            status: 200,
            key: "id",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-task-stop-missing",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "stop", "operationId": "sim-op-6", "channelId": "sim-channel-1", "taskId": "missing-task", "recipientAgentId": null}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-task-resume-missing",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "resume", "operationId": "sim-op-7", "channelId": "sim-channel-1", "taskId": "missing-task", "recipientAgentId": null}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-task-reassign-missing",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "reassign", "operationId": "sim-op-8", "channelId": "sim-channel-1", "taskId": "missing-task", "recipientAgentId": agent_id}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-task-cancel-missing",
            method: "POST",
            path: "/v1/channels/commands".into(),
            body: json!({"type": "cancel", "operationId": "sim-op-9", "channelId": "sim-channel-1", "taskId": "missing-task", "recipientAgentId": null}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-memories",
            method: "POST",
            path: "/v1/channels/memories".into(),
            body: json!({"channelId": "sim-channel-1"}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-memory-create",
            method: "POST",
            path: "/v1/channels/memories/create".into(),
            body: json!({"channelId": "sim-channel-1", "text": "Sim memory."}),
            status: 201,
            key: "id",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-memory-update-missing",
            method: "POST",
            path: "/v1/channels/memories/update".into(),
            body: json!({"channelId": "sim-channel-1", "memoryId": "missing-memory", "text": "Nope."}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-memory-delete-missing",
            method: "POST",
            path: "/v1/channels/memories/delete".into(),
            body: json!({"channelId": "sim-channel-1", "memoryId": "missing-memory"}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-memory-clear",
            method: "POST",
            path: "/v1/channels/memories/clear".into(),
            body: json!({"channelId": "sim-channel-1"}),
            status: 204,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-routines",
            method: "POST",
            path: "/v1/channels/routines".into(),
            body: json!({"channelId": "sim-channel-1"}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-routine-create",
            method: "POST",
            path: "/v1/channels/routines/create".into(),
            body: json!({"channelId": "sim-channel-1", "name": "Sim routine", "instruction": "Say hi.", "active": true, "timezone": "UTC", "schedule": {"kind": "interval", "amount": 60, "unit": "minutes", "anchorAt": "2030-01-01T00:00:00Z"}}),
            status: 201,
            key: "id",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-routine-update-missing",
            method: "POST",
            path: "/v1/channels/routines/update".into(),
            body: json!({"channelId": "sim-channel-1", "routineId": "missing-routine", "name": "Nope"}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-routine-delete-missing",
            method: "POST",
            path: "/v1/channels/routines/delete".into(),
            body: json!({"channelId": "sim-channel-1", "routineId": "missing-routine"}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-routine-test-missing",
            method: "POST",
            path: "/v1/channels/routines/test".into(),
            body: json!({"channelId": "sim-channel-1", "routineId": "missing-routine"}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-routine-runs-missing",
            method: "POST",
            path: "/v1/channels/routines/runs".into(),
            body: json!({"channelId": "sim-channel-1", "routineId": "missing-routine", "limit": 10}),
            status: 404,
            key: "error",
            extra: None,
        },
        RouteCheck {
            name: "channels-page-delete",
            method: "POST",
            path: "/v1/channels/delete".into(),
            body: json!({"channelId": "sim-channel-1"}),
            status: 204,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-update-status",
            method: "POST",
            path: "/v1/admin/host/update/status".into(),
            body: json!({}),
            status: 200,
            key: "phase",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-update-check",
            method: "POST",
            path: "/v1/admin/host/update/check".into(),
            body: json!({}),
            status: 200,
            key: "phase",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-update-start",
            method: "POST",
            path: "/v1/admin/host/update/start".into(),
            body: json!({"restart": "when-idle"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-update-cancel",
            method: "POST",
            path: "/v1/admin/host/update/cancel".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-update-settings",
            method: "POST",
            path: "/v1/admin/host/update/settings".into(),
            body: json!({}),
            status: 200,
            key: "phase",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-member-update-status",
            method: "POST",
            path: "/v1/host/update/status".into(),
            body: json!({}),
            status: 200,
            key: "phase",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-member-update-check",
            method: "POST",
            path: "/v1/host/update/check".into(),
            body: json!({}),
            status: 200,
            key: "phase",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-member-update-start",
            method: "POST",
            path: "/v1/host/update/start".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-release-status",
            method: "POST",
            path: "/v1/host/release/status".into(),
            body: json!({}),
            status: 200,
            key: "phase",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-release-check",
            method: "POST",
            path: "/v1/host/release/check".into(),
            body: json!({}),
            status: 200,
            key: "phase",
            extra: None,
        },
        RouteCheck {
            name: "extras-pending-prompt-respond",
            method: "POST",
            path: "/v1/prompts/respond".into(),
            body: json!({"requestId": "no-such-request", "answers": {}}),
            status: 409,
            key: "",
            extra: None,
        },
        // Provider settings (provider-default-v1, provider-use-v1,
        // provider-environment-v1, provider-detection-v1,
        // provider-model-source-v1).
        RouteCheck {
            name: "extras-provider-default",
            method: "POST",
            path: "/v1/admin/host/default-provider".to_string(),
            body: json!({}),
            status: 200,
            key: "provider",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-default-update",
            method: "POST",
            path: "/v1/admin/host/default-provider/update".to_string(),
            body: json!({"provider": "opencode", "model": null}),
            status: 200,
            key: "provider",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-use-list",
            method: "POST",
            path: "/v1/admin/provider-use/list".to_string(),
            body: json!({}),
            status: 200,
            key: "off",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-use-set",
            method: "POST",
            path: "/v1/admin/provider-use/set".to_string(),
            body: json!({"provider": "opencode", "on": true}),
            status: 200,
            key: "off",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-environment",
            method: "POST",
            path: "/v1/admin/host/provider-environment".to_string(),
            body: json!({"provider": "claude"}),
            status: 200,
            key: "variables",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-environment-update",
            method: "POST",
            path: "/v1/admin/host/provider-environment/update".to_string(),
            body: json!({"provider": "claude", "variables": []}),
            status: 200,
            key: "variables",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-detection-settings",
            method: "POST",
            path: "/v1/admin/provider-detection/settings".to_string(),
            body: json!({}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-detection-settings-update",
            method: "POST",
            path: "/v1/admin/provider-detection/settings/update".to_string(),
            body: json!({"enabled": true, "addresses": [], "folders": [], "hiddenIds": []}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-detection-scan-servers",
            method: "POST",
            path: "/v1/admin/provider-detection/scan-model-servers".to_string(),
            body: json!({}),
            status: 200,
            key: "servers",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-detection-scan-agents",
            method: "POST",
            path: "/v1/admin/provider-detection/scan-agents".to_string(),
            body: json!({}),
            status: 200,
            key: "agents",
            extra: None,
        },
        // A closed port fails the probe with 409, like the Bun route
        // (`discovery_failed`); the error frame carries the status.
        RouteCheck {
            name: "extras-provider-detection-discover-models",
            method: "POST",
            path: "/v1/admin/provider-detection/discover-models".to_string(),
            body: json!({"baseUrl": "http://127.0.0.1:1/v1", "apiKey": null, "headers": []}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-appearance",
            method: "POST",
            path: "/v1/admin/host/appearance".into(),
            body: json!({"appearance": {"shape": "squircle", "color": "#00ff88"}}),
            status: 200,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-provider-model-sources",
            method: "POST",
            path: "/v1/providers/model-sources".to_string(),
            body: json!({}),
            status: 200,
            key: "sources",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-personality-update",
            method: "POST",
            path: "/v1/admin/host/personality/update".into(),
            body: json!({"responseStyle": "classic"}),
            status: 200,
            key: "responseStyle",
            extra: Some(personality_classic_ok),
        },
        RouteCheck {
            name: "extras-host-identity",
            method: "POST",
            path: "/v1/admin/host/identity".into(),
            body: json!({"serverName": "DeiviCel"}),
            status: 200,
            key: "",
            extra: None,
        },
        // Server audit log (server-audit-v1): the newest entries of the
        // `server_audit_entries` table, written by `agent-access/set`.
        RouteCheck {
            name: "extras-server-audit-read",
            method: "POST",
            path: "/v1/admin/host/audit".into(),
            body: json!({}),
            status: 200,
            key: "entries",
            extra: None,
        },
        // Host voice model (host-voice-model-v1, not announced: settings
        // is a real snapshot with every local model `missing`; `change`
        // is an honest 400 — this host has no voice engine).
        RouteCheck {
            name: "extras-host-voice-model-settings",
            method: "POST",
            path: "/v1/admin/host/voice-model".into(),
            body: json!({}),
            status: 200,
            key: "modelId",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-voice-model-change",
            method: "POST",
            path: "/v1/admin/host/voice-model/change".into(),
            body: json!({"action": "download", "modelId": "parakeet-tdt-0.6b-v3"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Host admin settings B (host-turn-limits-v1,
        // host-turn-limits-events-v1, host-agent-limit-v1,
        // host-signal-home-v1, host-update-early-access-v1).
        RouteCheck {
            name: "extras-host-turn-limits",
            method: "POST",
            path: "/v1/admin/host/turn-limits".to_string(),
            body: json!({}),
            status: 200,
            key: "defaultAgentTaskLimit",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-turn-limits-update",
            method: "POST",
            path: "/v1/admin/host/turn-limits/update".to_string(),
            body: json!({"turnLimit": 10, "agentTaskLimit": 4}),
            status: 200,
            key: "turnLimit",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-agent-limit",
            method: "POST",
            path: "/v1/admin/host/agent-limit".to_string(),
            body: json!({}),
            status: 200,
            key: "defaultLimit",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-agent-limit-update",
            method: "POST",
            path: "/v1/admin/host/agent-limit/update".to_string(),
            body: json!({"limit": 50}),
            status: 200,
            key: "limit",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-signal-home",
            method: "POST",
            path: "/v1/admin/host/signal-home".to_string(),
            body: json!({}),
            status: 200,
            key: "preferred",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-signal-home-update",
            method: "POST",
            path: "/v1/admin/host/signal-home/update".to_string(),
            body: json!({"home": null}),
            status: 200,
            key: "preferred",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-update-early-access",
            method: "POST",
            path: "/v1/admin/host/update/early-access".to_string(),
            body: json!({}),
            status: 200,
            key: "earlyAccess",
            extra: None,
        },
        RouteCheck {
            name: "extras-host-update-early-access-set",
            method: "POST",
            path: "/v1/admin/host/update/early-access/set".to_string(),
            body: json!({"earlyAccess": true}),
            status: 200,
            key: "earlyAccess",
            extra: None,
        },
        // An explicit list prevents implicit baseline capabilities in
        // the official client (the presence of `absent` is a codec switch).
        RouteCheck {
            name: "extras-compatibility-flat",
            method: "GET",
            path: "/v1/compatibility".into(),
            body: json!({}),
            status: 200,
            key: "capabilities",
            extra: Some(compatibility_flat_ok),
        },
        // Batch unread for every agent (`agent-thread-unread-v1`): one
        // request for the sidebar badges.
        RouteCheck {
            name: "extras-agent-thread-unread",
            method: "POST",
            path: "/v1/agent-threads/unread".into(),
            body: json!({}),
            status: 200,
            key: "agents",
            extra: None,
        },
        // Quiet routine answers: scheduled runs are quiet (per-run, from
        // the run record), so the capability is announced.
        RouteCheck {
            name: "extras-compatibility-quiet-answers",
            method: "GET",
            path: "/v1/compatibility".into(),
            body: json!({}),
            status: 200,
            key: "capabilities",
            extra: Some(compatibility_quiet_answers_ok),
        },
        // Agent transfer (L6): import/install/publish have no producer on
        // this host, so all fifteen routes answer an honest 400 (expected
        // 4xx rows go through xreject). Marketplace install/publish is a
        // refused family (ROADMAP P1.5); none of the six capabilities is
        // announced.
        RouteCheck {
            name: "extras-agent-import-stage",
            method: "POST",
            path: "/v1/agent-import/stage".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-import-apply",
            method: "POST",
            path: "/v1/agent-import/apply".into(),
            body: json!({"token": "tok-1", "keys": ["agent-a"], "channelKeys": [], "timezone": "America/Fortaleza"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-import-discard",
            method: "POST",
            path: "/v1/agent-import/discard".into(),
            body: json!({"token": "tok-1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-import-v2-open",
            method: "POST",
            path: "/v1/agent-import/v2/open".into(),
            body: json!({"size": 1024}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-import-v2-chunk",
            method: "POST",
            path: "/v1/agent-import/v2/chunk?upload=u1&offset=0".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-import-v2-stage",
            method: "POST",
            path: "/v1/agent-import/v2/stage".into(),
            body: json!({"uploadId": "u1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-hermes-import-read",
            method: "POST",
            path: "/v1/hermes-import/read".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-hermes-import-apply",
            method: "POST",
            path: "/v1/hermes-import/apply".into(),
            body: json!({"token": "tok-1", "profiles": [{"key": "profile-1", "allow": []}]}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-hermes-import-discard",
            method: "POST",
            path: "/v1/hermes-import/discard".into(),
            body: json!({"token": "tok-1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-install-marketplace",
            method: "POST",
            path: "/v1/admin/agents/install-marketplace".into(),
            body: json!({"listingId": "l1", "timezone": "America/Fortaleza", "receiptId": "r1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-install-template",
            method: "POST",
            path: "/v1/admin/agents/install-template".into(),
            body: json!({"templateId": "t1", "timezone": "America/Fortaleza", "expectedUpdatedAt": "2026-12-11T00:00:00Z"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-publish-preview",
            method: "POST",
            path: "/v1/admin/agents/template-preview".into(),
            body: json!({"agentId": "a1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-publish-publish",
            method: "POST",
            path: "/v1/admin/agents/template-publish".into(),
            body: json!({"agentId": "a1", "card": null}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-publish-unpublish",
            method: "POST",
            path: "/v1/admin/agents/template-unpublish".into(),
            body: json!({"agentId": "a1"}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-agent-update-marketplace",
            method: "POST",
            path: "/v1/admin/agents/update-marketplace".into(),
            body: json!({"agentId": "a1", "listingId": "l1", "timezone": "America/Fortaleza"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Host events (`events-v1`, 7 routes): honest 400s — no events
        // service on this host. Not announced.
        RouteCheck {
            name: "extras-events-status",
            method: "POST",
            path: "/v1/admin/events/status".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-events-routines-list",
            method: "POST",
            path: "/v1/admin/events/routines/list".into(),
            body: json!({"owner": {"kind": "agent", "id": agent_id}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-events-routines-save",
            method: "POST",
            path: "/v1/admin/events/routines/save".into(),
            body: json!({"owner": {"kind": "agent", "id": agent_id}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-events-routines-delete",
            method: "POST",
            path: "/v1/admin/events/routines/delete".into(),
            body: json!({"id": "r1", "owner": {"kind": "agent", "id": agent_id}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-events-routines-test",
            method: "POST",
            path: "/v1/admin/events/routines/test".into(),
            body: json!({"id": "r1", "owner": {"kind": "agent", "id": agent_id}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-events-routines-rotate-secret",
            method: "POST",
            path: "/v1/admin/events/routines/rotate-secret".into(),
            body: json!({"id": "r1", "owner": {"kind": "agent", "id": agent_id}}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-events-activity",
            method: "POST",
            path: "/v1/admin/events/activity".into(),
            body: json!({"owner": {"kind": "agent", "id": agent_id}, "routineId": "r1"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Dashboard (`dashboard-v1`, 2 routes): honest 400s — no
        // dashboard store. Not announced.
        RouteCheck {
            name: "extras-dashboard-read",
            method: "POST",
            path: "/v1/dashboard".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-dashboard-actions",
            method: "POST",
            path: "/v1/dashboard/actions".into(),
            body: json!({"type": "remove", "cardId": "card-1"}),
            status: 400,
            key: "",
            extra: None,
        },
        // Routine check scripts (`routine-check-scripts-v1`, 2 routes):
        // the list is the true empty; remove of an unknown routine is 404.
        // Not announced.
        RouteCheck {
            name: "extras-routine-check-scripts",
            method: "POST",
            path: "/v1/routine-check-scripts".into(),
            body: json!({"agentId": agent_id}),
            status: 200,
            key: "routines",
            extra: None,
        },
        RouteCheck {
            name: "extras-routine-check-scripts-remove",
            method: "POST",
            path: "/v1/routine-check-scripts/remove".into(),
            body: json!({"agentId": agent_id, "routineId": "routine-nope"}),
            status: 404,
            key: "",
            extra: None,
        },
        // Server safe-mode POST (`server-safe-mode-v1`): the contract's
        // POST answers the same honest 400 as the GET (the host never
        // enters safe mode). Not announced.
        RouteCheck {
            name: "extras-server-safe-mode-post",
            method: "POST",
            path: "/v1/server/safe-mode".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // Webhook tests (`webhook-tests-v1`): honest 400 — no events
        // service. Not announced.
        RouteCheck {
            name: "extras-webhook-tests-send",
            method: "POST",
            path: "/v1/admin/webhook-tests/send".into(),
            body: json!({"id": "r1", "owner": {"kind": "agent", "id": agent_id}}),
            status: 400,
            key: "",
            extra: None,
        },
        // Channel picture (`channel-picture-v1`): no channelId is 400.
        // Not announced.
        RouteCheck {
            name: "extras-channel-picture",
            method: "GET",
            path: "/v1/channels/image".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // History extent (`history-extent-v1`): the direct-conversation
        // page is an honest 400 — no DM store. Not announced.
        RouteCheck {
            name: "extras-history-extent-direct-page",
            method: "GET",
            path: "/v1/direct/conversations/member-1/page".into(),
            body: json!({}),
            status: 400,
            key: "",
            extra: None,
        },
        // Media approval choice (`media-approval-choice-v1`, 5 routes):
        // read is the true empty, respond/hold are 409 (nothing pending),
        // muted is a real preference. Not announced.
        RouteCheck {
            name: "extras-media-approval-read",
            method: "POST",
            path: "/v1/agent-approvals/media/read".into(),
            body: json!({"agentId": agent_id, "requestId": "req-1"}),
            status: 200,
            key: "media",
            extra: None,
        },
        RouteCheck {
            name: "extras-media-approval-respond",
            method: "POST",
            path: "/v1/agent-approvals/media/respond".into(),
            body: json!({"agentId": agent_id, "requestId": "req-1", "choice": {"model": "m1", "aspect": null, "resolution": null, "duration": null, "audio": false}}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-media-approval-hold",
            method: "POST",
            path: "/v1/agent-approvals/media/hold".into(),
            body: json!({"agentId": agent_id, "requestId": "req-1", "action": "skip"}),
            status: 409,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-media-approval-muted-askwhenblocked",
            method: "POST",
            path: "/v1/agent-approvals/media/muted".into(),
            body: json!({"muted": false}),
            status: 204,
            key: "",
            extra: None,
        },
        RouteCheck {
            name: "extras-media-approval-muted-read-askwhenblocked",
            method: "POST",
            path: "/v1/agent-approvals/media/muted/read".into(),
            body: json!({}),
            status: 200,
            key: "muted",
            extra: None,
        },
        // Remote chat content (`remote-chat-content-v1`, 2 routes): the
        // real `{enabled}` snapshot. Announced.
        RouteCheck {
            name: "extras-remote-chat-content",
            method: "POST",
            path: "/v1/host/remote-chat-content".into(),
            body: json!({}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        RouteCheck {
            name: "extras-remote-chat-content-update",
            method: "POST",
            path: "/v1/admin/host/remote-chat-content/update".into(),
            body: json!({"enabled": true}),
            status: 200,
            key: "enabled",
            extra: None,
        },
        // Sidebar layout (`local-providers` family): the real UI-state
        // snapshot. Announced.
        RouteCheck {
            name: "extras-sidebar-layout",
            method: "GET",
            path: "/v1/sidebar-layout".into(),
            body: json!({}),
            status: 200,
            key: "revision",
            extra: None,
        },
        // Agent duplication (`local-providers` family): a real copy,
        // 201 `{agent, layout}`. Announced.
        RouteCheck {
            name: "extras-agent-duplicate",
            method: "POST",
            path: format!("/v1/agents/{agent_id}/duplicate"),
            body: json!({"operationId": "123e4567-e89b-42d3-a456-426614174000"}),
            status: 201,
            key: "agent",
            extra: None,
        },
        // Agent duplication replay: the same `operationId` replays
        // the committed copy (201, same agent), no second copy.
        RouteCheck {
            name: "extras-agent-duplicate-replay",
            method: "POST",
            path: format!("/v1/agents/{agent_id}/duplicate"),
            body: json!({"operationId": "123e4567-e89b-42d3-a456-426614174000"}),
            status: 201,
            key: "agent",
            extra: None,
        },
        // Instance transfer (`instance-transfer-v1`): summary and the
        // export v1 are served, neither announced. Summary carries real
        // per-agent counts; export is served without settings, so
        // `includeSettings: true` is refused per request (400, probed
        // below with a body that is otherwise fully valid — a real
        // `agentIds` selection and `includeFiles` — so the 400 proves
        // the settings refusal, not a missing-field rejection).
        // Import/apply stay unserved.
        RouteCheck {
            name: "extras-instance-transfer-summary",
            method: "POST",
            path: "/v1/instance-transfer/summary".into(),
            body: json!({}),
            status: 200,
            key: "agents",
            extra: Some(instance_transfer_summary_ok),
        },
        RouteCheck {
            name: "extras-instance-transfer-export-settings",
            method: "POST",
            path: "/v1/instance-transfer/export".into(),
            body: json!({
                "agentIds": [agent_id],
                "includeFiles": false,
                "includeSettings": true,
            }),
            status: 400,
            key: "",
            extra: None,
        },
    ];
    run_route_checks(checks, rpc, rx, &mut failures).await;

    // History delete runs last on purpose: it drops this agent's threads, so
    // nothing below may depend on them.
    let history = xreq(
        rpc,
        rx,
        "sim-x-history",
        "POST",
        "/v1/agent-history/delete",
        json!({"agentId": agent_id}),
    )
    .await;
    let ok = xstatus(&history) == Some(200);
    xverdict(
        &mut failures,
        "extras-chat-history",
        &history,
        ok,
        format!(
            "status={:?} (last step, drops the threads)",
            xstatus(&history)
        ),
    );

    if failures > 0 {
        bail!("extras failed: {failures} step(s)");
    }
    Ok(())
}
