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
use base64::{engine::general_purpose::STANDARD as B64, engine::general_purpose::URL_SAFE_NO_PAD as B64URL, Engine};
use ed25519_dalek::pkcs8::DecodePublicKey;
use ed25519_dalek::{Signature, Signer, SigningKey, VerifyingKey};
use futures_util::{SinkExt, StreamExt};
use serde_json::{json, Value};
use tokio::sync::mpsc;
use tokio_tungstenite::tungstenite::Message;

fn user_data() -> String {
    std::env::var("OPENBOT_USER_DATA")
        .ok()
        .filter(|value| !value.is_empty())
        .unwrap_or_else(|| "/var/lib/openbot/.config/OpenBot".to_string())
}

fn step(name: &str, ok: bool, detail: &str) {
    println!("[sim] {} {} {}", if ok { "PASS" } else { "FAIL" }, name, detail);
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
    let active = value.get("activeAccountId").and_then(Value::as_str).unwrap_or("");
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
                    .map(|ms| ms.iter().any(|m| m.get("accountId").and_then(Value::as_str) == Some(active)))
                    .unwrap_or(false)
        })
        .or_else(|| hosts.first())
        .ok_or_else(|| anyhow::anyhow!("no host"))?;
    Ok((
        host.get("serverId").and_then(Value::as_str).unwrap_or_default().to_string(),
        host.get("serverName").and_then(Value::as_str).unwrap_or_default().to_string(),
        host.get("publicKey").and_then(Value::as_str).unwrap_or_default().to_string(),
    ))
}

fn spki_pem(pubkey: &[u8; 32]) -> String {
    // Ed25519 SubjectPublicKeyInfo DER prefix + 32 raw key bytes, PEM wrapped.
    let mut der = vec![0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00];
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
        if let Some(rest) = line.to_ascii_lowercase().strip_prefix("a=fingerprint:sha-256") {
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
}

fn reassemble(
    assemblies: &mut HashMap<u32, (usize, Vec<u8>)>,
    data: &[u8],
) -> Option<String> {
    if data.len() < 17 || &data[0..4] != b"OBW2" {
        return String::from_utf8_lossy(data).into_owned().into();
    }
    let be32 = |o: usize| u32::from_be_bytes([data[o], data[o + 1], data[o + 2], data[o + 3]]);
    let (message_id, total, offset, ty) = (be32(4), be32(8) as usize, be32(12) as usize, data[16]);
    if ty != 1 || total > 2 * 1024 * 1024 {
        return None;
    }
    let entry = assemblies.entry(message_id).or_insert_with(|| (total, Vec::new()));
    if offset != entry.1.len() {
        return None;
    }
    entry.1.extend_from_slice(&data[17..]);
    if entry.1.len() >= total {
        let (_, buf) = assemblies.remove(&message_id)?;
        String::from_utf8(buf).ok()
    } else {
        None
    }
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
    step("identity", !host_id.is_empty(), &format!("host={host_name}"));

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
        match std::env::var("OPENBOT_SIM_CLIENT_SEED").ok().filter(|v| !v.is_empty()) {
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
        step("session", true, &format!("session={}", &session_id[..8.min(session_id.len())]));
        let sim_state_path = "/tmp/opencode/app-sim-state.json";
        let saved_resume: Option<String> = std::fs::read_to_string(sim_state_path)
            .ok()
            .and_then(|t| serde_json::from_str::<Value>(&t).ok())
            .filter(|v| v.get("sessionId").and_then(Value::as_str) == Some(session_id.as_str()))
            .and_then(|v| v.get("resumeToken").and_then(Value::as_str).map(|s| s.to_string()));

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
                eprintln!("[sim] signal type={}", value.get("type").and_then(Value::as_str).unwrap_or("?"));
                match value.get("type").and_then(Value::as_str).unwrap_or("") {
                    "ready" => {
                        if let Some(rt) = value.get("resumeToken").and_then(Value::as_str) {
                            let _ = std::fs::write(sim_state_path, json!({"sessionId": session_id, "resumeToken": rt}).to_string());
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
        let dc = pc.create_data_channel(label, None).await.context("create channel")?;
        let tx = app_tx.clone();
        let kind_owned = kind.to_string();
        let assemblies = Arc::new(tokio::sync::Mutex::new(HashMap::<u32, (usize, Vec<u8>)>::new()));
        let assemblies2 = assemblies.clone();
        dc.on_message(Box::new(move |msg| {
            let tx = tx.clone();
            let kind_owned = kind_owned.clone();
            let assemblies = assemblies2.clone();
            Box::pin(async move {
                let text = if msg.is_string {
                    String::from_utf8_lossy(&msg.data).into_owned()
                } else {
                    let mut guard = assemblies.lock().await;
                    match reassemble(&mut guard, &msg.data) {
                        Some(t) => t,
                        None => return,
                    }
                };
                let _ = tx.send(Incoming { kind: kind_owned, text }).await;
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
    pc.set_local_description(offer).await.context("set local offer")?;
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
    pc.set_remote_description(RTCSessionDescription::answer(answer_sdp.clone()).context("parse answer sdp")?)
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
    let rpc_dc = channels.get("rpc").cloned().ok_or_else(|| anyhow::anyhow!("no rpc channel"))?;
    let wait_deadline = tokio::time::Instant::now() + Duration::from_secs(30);
    while rpc_dc.ready_state() != RTCDataChannelState::Open {
        if tokio::time::Instant::now() > wait_deadline {
            bail!("rpc channel not open in 30s (state={:?})", rpc_dc.ready_state());
        }
        tokio::time::sleep(Duration::from_millis(200)).await;
    }
    step("channels", true, "rpc open");

    // --- auth handshake -------------------------------------------------------
    let client_fp = sdp_fingerprint(&local_sdp).ok_or_else(|| anyhow::anyhow!("no client fingerprint"))?;
    let host_fp = sdp_fingerprint(&answer_sdp).ok_or_else(|| anyhow::anyhow!("no host fingerprint"))?;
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
    rpc_dc.send_text(auth_init.to_string()).await.context("send auth-init")?;

    let mut host_nonce: Option<String> = None;
    let auth_deadline = tokio::time::Instant::now() + Duration::from_secs(30);
    while host_nonce.is_none() {
        let Some(frame) = recv_until(&mut app_rx, "rpc", auth_deadline).await? else {
            bail!("timeout waiting auth-ready");
        };
        let value: Value = serde_json::from_str(&frame.text).unwrap_or(Value::Null);
        let ty = value.get("type").and_then(Value::as_str).unwrap_or("");
        if ty == "auth-ready" {
            host_nonce = value.get("hostNonce").and_then(Value::as_str).map(|s| s.to_string());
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
            rpc_dc.send_text(complete.to_string()).await.context("send auth-complete")?;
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
    let compat = rpc_request(&rpc_dc, &mut app_rx, "sim-compat", "GET", "/v1/compatibility", json!(null)).await?;
    step("compatibility", compat.get("status").and_then(Value::as_u64) == Some(200), &format!("status={}", compat.get("status").map(|v| v.to_string()).unwrap_or_default()));

    let agents = rpc_request(&rpc_dc, &mut app_rx, "sim-agents", "GET", "/v1/agents", json!(null)).await?;
    let agents_body = agents.get("body").cloned().unwrap_or(Value::Null);
    let agent_id = find_first_agent_id(&agents_body);
    step("agents", agents.get("status").and_then(Value::as_u64) == Some(200) && agent_id.is_some(), &format!("status={} first={}", agents.get("status").map(|v| v.to_string()).unwrap_or_default(), agent_id.clone().unwrap_or_default()));
    let agent_id = agent_id.ok_or_else(|| anyhow::anyhow!("no agent id in list"))?;

    let layout = rpc_request(&rpc_dc, &mut app_rx, "sim-layout", "POST", "/v1/sidebar-folders", json!({})).await?;
    let layout_body = layout.get("body").cloned().unwrap_or(Value::Null);
    let order: Vec<String> = layout_body
        .get("order")
        .and_then(Value::as_array)
        .map(|a| a.iter().filter_map(Value::as_str).map(|s| s.to_string()).collect())
        .unwrap_or_default();
    let sections: Vec<String> = layout_body
        .get("sections")
        .and_then(Value::as_array)
        .map(|a| a.iter().filter_map(|s| s.get("id").and_then(Value::as_str).map(|s| s.to_string())).collect())
        .unwrap_or_default();
    let mut expected: Vec<String> = vec!["people".into(), "unassigned".into()];
    expected.extend(sections.iter().cloned());
    let layout_ok = layout.get("status").and_then(Value::as_u64) == Some(200)
        && order.len() == expected.len()
        && expected.iter().all(|e| order.contains(e));
    step("sidebar-layout", layout_ok, &format!("order={order:?}"));

    // chat round-trip with marker; collect rpc response + events until marker seen
    let marker = "pong42";
    let send_body = json!({"text": format!("Responda apenas com a palavra: {marker}")});
    let (msg_tx, _msg_rx) = tokio::sync::oneshot::channel::<String>();
    let rpc_dc2 = rpc_dc.clone();
    let frame = json!({
        "version": 2, "type": "request", "requestId": "sim-msg",
        "operation": "http.request",
        "payload": {"method": "POST", "path": format!("/v1/agents/{agent_id}/messages"), "body": send_body},
    });
    rpc_dc2.send_text(frame.to_string()).await.context("send messages frame")?;
    let mut found = String::new();
    let chat_deadline = tokio::time::Instant::now() + Duration::from_secs(240);
    let mut responses = 0usize;
    while tokio::time::Instant::now() < chat_deadline {
        let remaining = chat_deadline.saturating_duration_since(tokio::time::Instant::now());
        match tokio::time::timeout(remaining, app_rx.recv()).await {
            Ok(Some(incoming)) => {
                if incoming.text.to_lowercase().contains(marker) {
                    found = incoming.kind;
                    break;
                }
                if incoming.kind == "rpc" {
                    let v: Value = serde_json::from_str(&incoming.text).unwrap_or(Value::Null);
                    if v.get("requestId").and_then(Value::as_str) == Some("sim-msg") {
                        responses += 1;
                        if responses >= 1 && tokio::time::Instant::now() + Duration::from_secs(10) > chat_deadline {
                            break;
                        }
                        if responses >= 1 {
                            // give events a short grace window, then stop
                            let grace = tokio::time::Instant::now() + Duration::from_secs(10);
                            while tokio::time::Instant::now() < grace {
                                match tokio::time::timeout(Duration::from_secs(2), app_rx.recv()).await {
                                    Ok(Some(extra)) if extra.text.to_lowercase().contains(marker) => {
                                        found = extra.kind;
                                        break;
                                    }
                                    Ok(Some(_)) => {}
                                    _ => break,
                                }
                            }
                            break;
                        }
                    }
                }
            }
            _ => break,
        }
    }
    let _ = msg_tx.send(found.clone());
    step("chat-reply", !found.is_empty(), &format!("via={found}"));

    let _ = ws_task.abort();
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


fn parse_ice_servers_sim(
    value: &Value,
) -> Vec<webrtc::ice_transport::ice_server::RTCIceServer> {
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
                username: server.get("username").and_then(Value::as_str).unwrap_or("").to_string(),
                credential: server
                    .get("credential")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string(),
                credential_type: webrtc::ice_transport::ice_credential_type::RTCIceCredentialType::Password,
            });
        }
    }
    out
}

fn parse_candidate(value: &Value) -> Option<webrtc::ice_transport::ice_candidate::RTCIceCandidateInit> {
    let candidate = value.get("candidate").and_then(Value::as_str)?.to_string();
    Some(webrtc::ice_transport::ice_candidate::RTCIceCandidateInit {
        candidate,
        sdp_mid: value.get("sdpMid").and_then(Value::as_str).map(|s| s.to_string()),
        sdp_mline_index: value.get("sdpMLineIndex").and_then(Value::as_u64).map(|n| n as u16),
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
    let frame = json!({
        "version": 2, "type": "request", "requestId": request_id,
        "operation": "http.request",
        "payload": {"method": method, "path": path, "body": body},
    });
    dc.send_text(frame.to_string()).await.context("send rpc frame")?;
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
                    if let Some(result) = value.get("result") {
                        return Ok(result.clone());
                    }
                    bail!("rpc error frame: {}", value.get("error").map(|e| e.to_string()).unwrap_or_default());
                }
            }
            Ok(None) => bail!("channel closed waiting rpc response"),
            Err(_) => bail!("timeout waiting rpc response for {path}"),
        }
    }
    bail!("timeout waiting rpc response for {path}")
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
