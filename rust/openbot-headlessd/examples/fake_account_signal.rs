//! fake_account_signal — offline stand-in for the OpenBot account API + Signal
//! gateway, used by `tests/remote-e2e.sh`.
//!
//! Nothing here talks to the internet or to a real account. It serves exactly
//! the endpoints the Rust host needs for the remote path:
//!
//!   POST /v1/auth/access-token            -> { accessToken }
//!   POST /v2/remote/hosts/register        -> { machineToken }
//!   POST /v2/remote/hosts/{id}/ticket     -> { ticket, signalUrl }  (host JWT)
//!   GET  /.well-known/jwks.json           -> JWKS of the ES256 ticket key
//!   GET  /sim/ticket                      -> client ticket + identity for app_sim
//!
//! and a Signal websocket (`/signal`) in single-host/single-client mode: it
//! accepts the host `hello`, sends `ready`, and on the first client `offer`
//! sends `peer-ready` and relays `offer`/`answer`/`ice-candidate`/`disconnect`
//! between the two sockets, keyed by the offer's `connectionId`.
//!
//! `--write-session <userData> <token>` is a small helper: it writes the
//! `openbot-central-auth-v1.bin` obk1 blob the host decrypts at startup, using
//! the already-present `secret-storage.key`. That keeps AES-256-GCM out of the
//! shell orchestrator.

use std::io::Read as _;
use std::sync::Arc;

use aes_gcm::aead::{Aead, KeyInit};
use aes_gcm::{Aes256Gcm, Nonce};
use anyhow::{Context, Result};
use axum::extract::{Path, State};
use axum::routing::{get, post};
use axum::{Json, Router};
use base64::engine::general_purpose::{STANDARD as B64, URL_SAFE_NO_PAD as B64URL};
use base64::Engine as _;
use ed25519_dalek::SigningKey;
use futures_util::{SinkExt, StreamExt};
use jsonwebtoken::{encode, Algorithm, EncodingKey, Header};
use serde_json::{json, Value};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::mpsc;
use tokio::sync::Mutex;
use tokio_tungstenite::tungstenite::Message;

const KID: &str = "sim-key-1";
const AUDIENCE: &str = "openbot-remote";
const ICE_SERVERS: &str = r#"[{"urls":"stun:127.0.0.1:3478"}]"#;

// Test-only ES256 key (P-256). Public by construction; never used outside tests.
const EC_PRIVATE_PEM: &str = "-----BEGIN PRIVATE KEY-----\n\
MIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgsMvorzihWS0kGwpd\n\
svwhA1RsCO0j+tpyo79/CQkBEFqhRANCAAS7NSZ1PaCD+3wunQHr3Z4Trfis9ajW\n\
0aRcSSwkVTw9pPBeqBFrhwHCsZRNfY19GuA/Lw1DGHnVLd1nizyGfRmv\n\
-----END PRIVATE KEY-----\n";

const EC_PUBLIC_PEM: &str = "-----BEGIN PUBLIC KEY-----\n\
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEuzUmdT2gg/t8Lp0B692eE634rPWo\n\
1tGkXEksJFU8PaTwXqgRa4cBwrGUTX2NfRrgPy8NQxh51S3dZ4s8hn0Zrw==\n\
-----END PUBLIC KEY-----\n";

fn rand_bytes(n: usize) -> Vec<u8> {
    let mut buf = vec![0u8; n];
    if let Ok(mut f) = std::fs::File::open("/dev/urandom") {
        let _ = f.read_exact(&mut buf);
    }
    buf
}

fn rand_hex(n: usize) -> String {
    rand_bytes(n).iter().map(|b| format!("{b:02x}")).collect()
}

/// SPKI PEM for a raw Ed25519 public key, byte-identical to app_sim's helper.
fn spki_pem(pubkey: &[u8; 32]) -> String {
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

fn ec_jwk_xy() -> (String, String) {
    let body: String = EC_PUBLIC_PEM
        .lines()
        .filter(|l| !l.starts_with("-----"))
        .collect();
    let der = B64.decode(body).expect("ec public der");
    let point = &der[der.len() - 65..];
    assert_eq!(point[0], 4, "uncompressed EC point");
    (B64URL.encode(&point[1..33]), B64URL.encode(&point[33..65]))
}

fn now_secs() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

fn sign_jwt(claims: &Value) -> Result<String> {
    let key = EncodingKey::from_ec_pem(EC_PRIVATE_PEM.as_bytes()).context("ec private key pem")?;
    let mut header = Header::new(Algorithm::ES256);
    header.kid = Some(KID.to_string());
    encode(&header, claims, &key).context("encode jwt")
}

#[derive(Clone)]
struct Config {
    host_id: String,
    host_name: String,
    session_id: String,
    user_id: String,
    membership_id: String,
    role: String,
    session_expires_s: u64,
    client_pub_pem: String,
    client_seed_b64: String,
}

impl Config {
    fn new(host_id: String) -> Self {
        let seed = rand_bytes(32);
        let mut arr = [0u8; 32];
        arr.copy_from_slice(&seed);
        let signing = SigningKey::from_bytes(&arr);
        Self {
            host_id,
            host_name: "SimHost".to_string(),
            session_id: format!("sess-{}", rand_hex(8)),
            user_id: format!("user-{}", rand_hex(6)),
            membership_id: format!("member-{}", rand_hex(6)),
            role: "owner".to_string(),
            session_expires_s: now_secs() + 3600,
            client_pub_pem: spki_pem(signing.verifying_key().as_bytes()),
            client_seed_b64: B64URL.encode(seed),
        }
    }

    fn base_claims(&self, role: &str) -> Value {
        json!({
            "aud": AUDIENCE,
            "jti": format!("jti-{}", rand_hex(8)),
            "sessionId": self.session_id,
            "hostId": self.host_id,
            "userId": self.user_id,
            "membershipId": self.membership_id,
            "role": role,
            "authEpoch": 0,
            "protocolMinimum": 1,
            "protocolMaximum": 1,
            "sessionExpiresAt": self.session_expires_s,
            "iat": now_secs(),
            "exp": self.session_expires_s,
        })
    }

    fn host_ticket(&self) -> Result<String> {
        sign_jwt(&self.base_claims("host"))
    }

    fn client_ticket(&self) -> Result<String> {
        let mut claims = self.base_claims(&self.role);
        claims["clientPublicKey"] = json!(self.client_pub_pem);
        sign_jwt(&claims)
    }
}

struct Peers {
    host: Option<mpsc::UnboundedSender<String>>,
    client: Option<mpsc::UnboundedSender<String>>,
    peer_ready_sent: bool,
}

struct AppState {
    cfg: Config,
    ws_url: String,
    peers: Mutex<Peers>,
}

async fn access_token() -> Json<Value> {
    Json(json!({ "accessToken": "sim-bearer-token" }))
}

async fn register() -> Json<Value> {
    Json(json!({ "machineToken": "sim-machine-token" }))
}

async fn ticket(State(st): State<Arc<AppState>>, Path(host_id): Path<String>) -> Json<Value> {
    let ticket = st.cfg.host_ticket().unwrap_or_default();
    Json(json!({
        "ticket": ticket,
        "signalUrl": st.ws_url,
        "hostId": host_id,
    }))
}

async fn jwks() -> Json<Value> {
    let (x, y) = ec_jwk_xy();
    Json(json!({
        "keys": [{
            "kty": "EC",
            "crv": "P-256",
            "alg": "ES256",
            "use": "sig",
            "kid": KID,
            "x": x,
            "y": y,
        }]
    }))
}

async fn sim_ticket(State(st): State<Arc<AppState>>) -> Json<Value> {
    let ticket = st.cfg.client_ticket().unwrap_or_default();
    Json(json!({
        "ticket": ticket,
        "signalUrl": st.ws_url,
        "hostId": st.cfg.host_id,
        "hostName": st.cfg.host_name,
        "hostPublicKey": "",
        "sessionId": st.cfg.session_id,
        "userId": st.cfg.user_id,
        "membershipId": st.cfg.membership_id,
        "role": st.cfg.role,
        "sessionExpiresAt": st.cfg.session_expires_s * 1000,
        "clientPublicKey": st.cfg.client_pub_pem,
        "clientSeed": st.cfg.client_seed_b64,
    }))
}

async fn health() -> Json<Value> {
    Json(json!({ "ok": true }))
}

fn peer_ready_frame(cfg: &Config, connection_id: &str) -> String {
    json!({
        "type": "peer-ready",
        "version": 1,
        "connectionId": connection_id,
        "sessionId": cfg.session_id,
        "userId": cfg.user_id,
        "membershipId": cfg.membership_id,
        "role": cfg.role,
        "sessionExpiresAt": cfg.session_expires_s * 1000,
        "resumed": false,
    })
    .to_string()
}

fn ready_frame(connection_id: Value) -> String {
    json!({
        "type": "ready",
        "version": 1,
        "connectionId": connection_id,
        "resumeToken": "sim-resume-token",
        "iceServers": serde_json::from_str::<Value>(ICE_SERVERS).unwrap_or(Value::Null),
        "reconnectGraceMs": 30000,
    })
    .to_string()
}

async fn handle_ws(stream: TcpStream, st: Arc<AppState>) -> Result<()> {
    let ws = tokio_tungstenite::accept_async(stream)
        .await
        .context("ws accept")?;
    let (mut sink, mut source) = ws.split();
    let (tx, mut rx) = mpsc::unbounded_channel::<String>();
    let writer = tokio::spawn(async move {
        while let Some(text) = rx.recv().await {
            if sink.send(Message::Text(text)).await.is_err() {
                break;
            }
        }
    });

    let mut role: Option<&'static str> = None;
    while let Some(msg) = source.next().await {
        let msg = match msg {
            Ok(msg) => msg,
            Err(_) => break,
        };
        let text = match msg {
            Message::Text(text) => text,
            Message::Close(_) => break,
            _ => continue,
        };
        let value: Value = match serde_json::from_str(&text) {
            Ok(value) => value,
            Err(_) => continue,
        };
        let ty = value.get("type").and_then(Value::as_str).unwrap_or("");
        if ty == "hello" {
            let peer = value.get("peer").and_then(Value::as_str).unwrap_or("");
            if peer == "host" {
                role = Some("host");
                st.peers.lock().await.host = Some(tx.clone());
                let _ = tx.send(ready_frame(Value::Null));
                eprintln!("[fake-signal] host hello");
            } else if peer == "client" {
                role = Some("client");
                st.peers.lock().await.client = Some(tx.clone());
                let _ = tx.send(ready_frame(Value::Null));
                eprintln!("[fake-signal] client hello");
            }
            continue;
        }

        match role {
            Some("client") => {
                let (host_tx, need_peer_ready) = {
                    let mut peers = st.peers.lock().await;
                    let need = !peers.peer_ready_sent;
                    if need {
                        peers.peer_ready_sent = true;
                    }
                    (peers.host.clone(), need)
                };
                if let Some(host_tx) = host_tx {
                    if need_peer_ready {
                        let cid = value
                            .get("connectionId")
                            .and_then(Value::as_str)
                            .unwrap_or("sim-connection")
                            .to_string();
                        let _ = host_tx.send(peer_ready_frame(&st.cfg, &cid));
                    }
                    let _ = host_tx.send(text);
                }
            }
            Some("host") => {
                let client_tx = st.peers.lock().await.client.clone();
                if let Some(client_tx) = client_tx {
                    let _ = client_tx.send(text);
                }
            }
            _ => {}
        }
    }

    writer.abort();
    Ok(())
}

async fn run_server(host_id: String, info_path: String) -> Result<()> {
    let ws_listener = TcpListener::bind("127.0.0.1:0").await?;
    let ws_port = ws_listener.local_addr()?.port();
    let ws_url = format!("ws://127.0.0.1:{ws_port}/signal");

    let http_listener = TcpListener::bind("127.0.0.1:0").await?;
    let http_port = http_listener.local_addr()?.port();

    let cfg = Config::new(host_id.clone());
    let st = Arc::new(AppState {
        cfg,
        ws_url: ws_url.clone(),
        peers: Mutex::new(Peers {
            host: None,
            client: None,
            peer_ready_sent: false,
        }),
    });

    let info = json!({
        "httpPort": http_port,
        "wsUrl": ws_url,
        "hostId": host_id,
    });
    std::fs::write(&info_path, info.to_string())
        .with_context(|| format!("write info file {info_path}"))?;
    eprintln!("[fake-signal] http=127.0.0.1:{http_port} ws={ws_url}");

    {
        let st = st.clone();
        tokio::spawn(async move {
            loop {
                match ws_listener.accept().await {
                    Ok((stream, _)) => {
                        let st = st.clone();
                        tokio::spawn(async move {
                            if let Err(e) = handle_ws(stream, st).await {
                                eprintln!("[fake-signal] ws error: {e:#}");
                            }
                        });
                    }
                    Err(e) => {
                        eprintln!("[fake-signal] accept error: {e}");
                        break;
                    }
                }
            }
        });
    }

    let router = Router::new()
        .route("/v1/auth/access-token", post(access_token))
        .route("/v2/remote/hosts/register", post(register))
        .route("/v2/remote/hosts/{id}/ticket", post(ticket))
        .route("/.well-known/jwks.json", get(jwks))
        .route("/sim/ticket", get(sim_ticket))
        .route("/health/ready", get(health))
        .with_state(st);

    tokio::select! {
        served = axum::serve(http_listener, router) => served?,
        _ = shutdown_signal() => {}
    }
    Ok(())
}

async fn shutdown_signal() {
    use tokio::signal::unix::{signal, SignalKind};
    let mut term = match signal(SignalKind::terminate()) {
        Ok(term) => term,
        Err(_) => return,
    };
    let mut int = match signal(SignalKind::interrupt()) {
        Ok(int) => int,
        Err(_) => return,
    };
    tokio::select! {
        _ = term.recv() => {}
        _ = int.recv() => {}
    }
}

fn write_session(dir: &str, token: &str) -> Result<()> {
    let key_text = std::fs::read_to_string(format!("{dir}/secret-storage.key"))
        .context("read secret-storage.key")?;
    let key = B64
        .decode(key_text.trim())
        .context("secret-storage.key base64")?;
    if key.len() != 32 {
        anyhow::bail!("secret-storage.key must be 32 bytes");
    }
    let cipher = Aes256Gcm::new_from_slice(&key).context("aes key")?;
    let nonce_bytes = rand_bytes(12);
    let nonce = Nonce::from_slice(&nonce_bytes);
    let plaintext = json!({
        "sessionToken": token,
        "teamHostTokens": {},
    })
    .to_string();
    let sealed = cipher
        .encrypt(nonce, plaintext.as_bytes())
        .map_err(|_| anyhow::anyhow!("encrypt failed"))?;
    if sealed.len() < 16 {
        anyhow::bail!("sealed output too short");
    }
    let split = sealed.len() - 16;
    let (ct, tag) = sealed.split_at(split);
    let mut blob = Vec::with_capacity(4 + 12 + 16 + ct.len());
    blob.extend_from_slice(b"obk1");
    blob.extend_from_slice(&nonce_bytes);
    blob.extend_from_slice(tag);
    blob.extend_from_slice(ct);
    std::fs::write(
        format!("{dir}/openbot-central-auth-v1.bin"),
        B64.encode(&blob),
    )
    .context("write session blob")?;
    Ok(())
}

#[tokio::main]
async fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    if args.first().map(String::as_str) == Some("--write-session") {
        if args.len() != 3 {
            eprintln!("usage: fake_account_signal --write-session <userData> <token>");
            std::process::exit(2);
        }
        if let Err(e) = write_session(&args[1], &args[2]) {
            eprintln!("fake_account_signal: {e:#}");
            std::process::exit(1);
        }
        return;
    }

    let mut host_id = String::new();
    let mut info_path = String::new();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--host-id" => {
                i += 1;
                host_id = args.get(i).cloned().unwrap_or_default();
            }
            "--info" => {
                i += 1;
                info_path = args.get(i).cloned().unwrap_or_default();
            }
            other => {
                eprintln!("fake_account_signal: unknown argument: {other}");
                std::process::exit(2);
            }
        }
        i += 1;
    }
    if host_id.is_empty() || info_path.is_empty() {
        eprintln!("usage: fake_account_signal --host-id <id> --info <json path>");
        std::process::exit(2);
    }

    let result = run_server(host_id, info_path).await;
    if let Err(e) = result {
        eprintln!("fake_account_signal: {e:#}");
        std::process::exit(1);
    }
}
