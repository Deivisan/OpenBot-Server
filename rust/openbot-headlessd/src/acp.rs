//! ACP client: JSON-RPC 2.0 over newline-delimited stdio with the agent process.
//!
//! Same framing and methods the Bun host uses (`initialize`, `session/new`,
//! `session/prompt`, `session/update` notifications). One turn at a time.

use std::collections::HashMap;
use std::process::Stdio;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};

use serde_json::{json, Value};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::process::{Child, ChildStdin, Command};
use tokio::sync::{oneshot, Mutex as AsyncMutex};

type RpcResult = Result<Value, String>;

struct Inner {
    child: Mutex<Option<Child>>,
    stdin: AsyncMutex<Option<ChildStdin>>,
    pending: Mutex<HashMap<u64, oneshot::Sender<RpcResult>>>,
    chunks: Mutex<Vec<String>>,
    next_id: AtomicU64,
    session: AsyncMutex<Option<String>>,
    models: Mutex<Value>,
    last_error: Mutex<Option<String>>,
    /// Live assistant text, forwarded per chunk while a turn runs (remote
    /// streaming). `None` means the text is only collected for the reply.
    chunk_sink: Mutex<Option<tokio::sync::mpsc::UnboundedSender<String>>>,
}

pub struct Acp {
    inner: Arc<Inner>,
    pub command: String,
}

impl Acp {
    pub fn new(command: String) -> Self {
        Self {
            inner: Arc::new(Inner {
                child: Mutex::new(None),
                stdin: AsyncMutex::new(None),
                pending: Mutex::new(HashMap::new()),
                chunks: Mutex::new(Vec::new()),
                next_id: AtomicU64::new(1),
                session: AsyncMutex::new(None),
                models: Mutex::new(json!([])),
                last_error: Mutex::new(None),
                chunk_sink: Mutex::new(None),
            }),
            command,
        }
    }

    /// Non-blocking: a warm-up holding the session lock reads as "not ready".
    pub fn session_ready(&self) -> bool {
        self.inner
            .session
            .try_lock()
            .map(|g| g.is_some())
            .unwrap_or(false)
    }

    /// Installs (or clears, with `None`) the live chunk sink. The sink gets the
    /// same text that goes into the final reply, one ACP chunk at a time.
    pub fn set_chunk_sink(&self, sink: Option<tokio::sync::mpsc::UnboundedSender<String>>) {
        if let Ok(mut guard) = self.inner.chunk_sink.lock() {
            *guard = sink;
        }
    }

    pub fn set_error(&self, message: Option<String>) {
        if let Ok(mut slot) = self.inner.last_error.lock() {
            *slot = message;
        }
    }

    pub fn last_error(&self) -> Option<String> {
        self.inner.last_error.lock().ok().and_then(|s| s.clone())
    }

    pub fn models(&self) -> Value {
        self.inner
            .models
            .lock()
            .map(|m| m.clone())
            .unwrap_or(json!([]))
    }

    pub async fn ensure_started(&self) -> anyhow::Result<()> {
        if self.inner.stdin.lock().await.is_some() {
            return Ok(());
        }
        let mut child = Command::new(&self.command)
            .arg("acp")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::inherit())
            .kill_on_drop(true)
            .spawn()?;
        let stdout = child.stdout.take().expect("stdout");
        let stdin = child.stdin.take().expect("stdin");
        *self.inner.child.lock().unwrap() = Some(child);
        *self.inner.stdin.lock().await = Some(stdin);

        let inner = Arc::clone(&self.inner);
        tokio::spawn(async move {
            let mut lines = BufReader::new(stdout).lines();
            while let Ok(Some(line)) = lines.next_line().await {
                let line = line.trim();
                if line.is_empty() {
                    continue;
                }
                let Ok(msg) = serde_json::from_str::<Value>(line) else {
                    continue;
                };

                // Agent -> client request: answer it. The JSON-RPC id spaces are
                // independent, so an id that also exists in `pending` (a
                // `session/prompt` in flight) must never be resolved here — doing
                // that answered our own call with `{}` and left the agent waiting.
                if let (Some(method), Some(id)) = (
                    msg.get("method").and_then(Value::as_str),
                    msg.get("id").cloned(),
                ) {
                    let reply = agent_request_reply(method, msg.get("params"), id);
                    let inner = Arc::clone(&inner);
                    let method = method.to_string();
                    tokio::spawn(async move {
                        if let Err(error) = write_message(&inner, &reply).await {
                            eprintln!("acp: cannot answer {method}: {error}");
                        }
                    });
                    continue;
                }
                if let Some(method) = msg.get("method").and_then(Value::as_str) {
                    if method == "session/update" {
                        let kind = msg
                            .pointer("/params/update/sessionUpdate")
                            .and_then(Value::as_str);
                        // Thoughts and user echoes share the `content.text` shape; only
                        // the assistant's own message belongs in the reply.
                        if matches!(kind, None | Some("agent_message_chunk")) {
                            if let Some(text) = msg
                                .pointer("/params/update/content/text")
                                .and_then(Value::as_str)
                            {
                                if let Ok(mut c) = inner.chunks.lock() {
                                    c.push(text.to_string());
                                }
                                if let Ok(sink) = inner.chunk_sink.lock() {
                                    if let Some(tx) = sink.as_ref() {
                                        let _ = tx.send(text.to_string());
                                    }
                                }
                            }
                        }
                    }
                    continue;
                }
                if let Some(id) = msg.get("id").and_then(Value::as_u64) {
                    let tx = inner.pending.lock().ok().and_then(|mut p| p.remove(&id));
                    if let Some(tx) = tx {
                        let out = if let Some(err) = msg.get("error") {
                            Err(err.to_string())
                        } else {
                            Ok(msg.get("result").cloned().unwrap_or(Value::Null))
                        };
                        let _ = tx.send(out);
                    }
                }
            }
        });
        Ok(())
    }

    async fn write(&self, msg: &Value) -> anyhow::Result<()> {
        write_message(&self.inner, msg).await
    }

    pub async fn request(&self, method: &str, params: Value, timeout_s: u64) -> RpcResult {
        let id = self.inner.next_id.fetch_add(1, Ordering::SeqCst);
        let (tx, rx) = oneshot::channel();
        self.inner
            .pending
            .lock()
            .map_err(|e| e.to_string())?
            .insert(id, tx);
        let msg = json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params});
        if let Err(e) = self.write(&msg).await {
            return Err(e.to_string());
        }
        match tokio::time::timeout(std::time::Duration::from_secs(timeout_s), rx).await {
            Ok(Ok(result)) => result,
            Ok(Err(_)) => Err("agent closed the connection".into()),
            Err(_) => {
                if let Ok(mut p) = self.inner.pending.lock() {
                    p.remove(&id);
                }
                Err(format!("{method} timed out after {timeout_s}s"))
            }
        }
    }

    /// Drops the ACP session so the next prompt starts a fresh context
    /// (`POST /v1/agent-context/clear`, the app's "new chat").
    pub async fn reset_session(&self) {
        let mut guard = self.inner.session.lock().await;
        *guard = None;
    }

    /// Ask the agent to stop the running turn (`session/cancel` notification,
    /// ACP v1). Returns false when no session is known yet or the notice could
    /// not be written — the caller must not treat that as "turn stopped".
    pub async fn cancel(&self) -> bool {
        let session = self.inner.session.lock().await.clone();
        let Some(session) = session else {
            return false;
        };
        let notice = json!({
            "jsonrpc": "2.0",
            "method": "session/cancel",
            "params": { "sessionId": session },
        });
        match self.write(&notice).await {
            Ok(()) => true,
            Err(e) => {
                eprintln!("acp: session/cancel write failed: {e}");
                false
            }
        }
    }

    pub async fn ensure_session(&self, cwd: &str) -> anyhow::Result<String> {
        let mut guard = self.inner.session.lock().await;
        if let Some(id) = guard.as_ref() {
            return Ok(id.clone());
        }
        self.ensure_started().await?;
        self.request(
            "initialize",
            json!({
                "protocolVersion": 1,
                "clientCapabilities": {},
                "clientInfo": { "name": "openbot-headlessd", "version": env!("CARGO_PKG_VERSION") }
            }),
            60,
        )
        .await
        .map_err(|e| anyhow::anyhow!("initialize failed: {e}"))?;

        let created = self
            .request("session/new", json!({ "cwd": cwd, "mcpServers": [] }), 120)
            .await
            .map_err(|e| anyhow::anyhow!("session/new failed: {e}"))?;

        let id = created
            .get("sessionId")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string();
        if id.is_empty() {
            anyhow::bail!("session/new returned no sessionId: {created}");
        }
        // The Bun host exposes `models`; the ACP agent we run reports the model
        // list as the `model` config option instead. Normalise both shapes.
        let mut models = created.get("models").cloned();
        if models.is_none() {
            if let Some(opts) = created.get("configOptions").and_then(Value::as_array) {
                if let Some(model) = opts
                    .iter()
                    .find(|o| o.get("id").and_then(Value::as_str) == Some("model"))
                {
                    let available: Vec<Value> = model
                        .get("options")
                        .and_then(Value::as_array)
                        .map(|list| {
                            list.iter()
                                .filter_map(|o| {
                                    let value = o.get("value")?.as_str()?;
                                    let name =
                                        o.get("name").and_then(Value::as_str).unwrap_or(value);
                                    Some(json!({ "modelId": value, "name": name }))
                                })
                                .collect()
                        })
                        .unwrap_or_default();
                    let current = model.get("currentValue").cloned().unwrap_or(Value::Null);
                    models =
                        Some(json!({ "availableModels": available, "currentModelId": current }));
                }
            }
        }
        if let Some(models) = models {
            *self.inner.models.lock().unwrap() = models;
        }
        *guard = Some(id.clone());
        self.set_error(None);
        Ok(id)
    }

    pub async fn set_model(&self, value: &str, cwd: &str) -> anyhow::Result<Value> {
        let session = self.ensure_session(cwd).await?;
        let result = self
            .request(
                "session/set_config_option",
                json!({ "sessionId": session, "configId": "model", "value": value }),
                60,
            )
            .await
            .map_err(|e| anyhow::anyhow!("set model failed: {e}"))?;
        if let Ok(mut models) = self.inner.models.lock() {
            if let Some(obj) = models.as_object_mut() {
                obj.insert("currentModelId".into(), json!(value));
            }
        }
        Ok(result)
    }

    /// One prompt turn, with one restart-and-retry when the agent transport died
    /// (a killed `opencode` leaves a broken pipe behind).
    pub async fn prompt(
        &self,
        text: &str,
        cwd: &str,
        timeout_s: u64,
    ) -> anyhow::Result<(String, String)> {
        match self.prompt_once(text, cwd, timeout_s).await {
            Ok(v) => Ok(v),
            Err(e) => {
                let msg = e.to_string();
                let transport = msg.contains("Broken pipe")
                    || msg.contains("closed the connection")
                    || msg.contains("agent not running")
                    || msg.contains("initialize failed")
                    || msg.contains("session/new failed");
                if !transport {
                    return Err(e);
                }
                eprintln!("agent transport failed ({msg}); restarting the agent and retrying once");
                self.reset_state().await;
                self.prompt_once(text, cwd, timeout_s)
                    .await
                    .map_err(|e2| anyhow::anyhow!("prompt failed after restart: {e2}"))
            }
        }
    }

    async fn prompt_once(
        &self,
        text: &str,
        cwd: &str,
        timeout_s: u64,
    ) -> anyhow::Result<(String, String)> {
        let session = self.ensure_session(cwd).await?;
        if let Ok(mut c) = self.inner.chunks.lock() {
            c.clear();
        }
        let started = std::time::Instant::now();
        let result = self
            .request(
                "session/prompt",
                json!({ "sessionId": session, "prompt": [{ "type": "text", "text": text }] }),
                timeout_s,
            )
            .await;
        let reply = self
            .inner
            .chunks
            .lock()
            .map(|c| c.join(""))
            .unwrap_or_default();
        match result {
            Ok(v) => {
                let stop = v
                    .get("stopReason")
                    .and_then(Value::as_str)
                    .unwrap_or("end_turn")
                    .to_string();
                Ok((reply, stop))
            }
            Err(e) => anyhow::bail!(
                "prompt failed after {:.1}s: {e}",
                started.elapsed().as_secs_f32()
            ),
        }
    }

    /// Kill the agent process. Deliberately synchronous: awaiting a mutable lock
    /// here could sit behind a warm-up request for up to a minute and turn a
    /// SIGTERM into a 20 s stop. start_kill only signals; the OS reaps the child.
    pub fn shutdown_now(&self) {
        // Take the child out of the std mutex before doing anything: a
        // std::sync::MutexGuard is not Send and would make every caller's
        // future non-Send (the handler then fails to satisfy axum's Handler).
        let child = self.inner.child.lock().ok().and_then(|mut c| c.take());
        if let Some(mut c) = child {
            let _ = c.start_kill();
        }
        if let Ok(mut p) = self.inner.pending.lock() {
            p.clear();
        }
    }

    async fn reset_state(&self) {
        self.shutdown_now();
        *self.inner.stdin.lock().await = None;
        *self.inner.session.lock().await = None;
    }
}

async fn write_message(inner: &Inner, msg: &Value) -> anyhow::Result<()> {
    let mut guard = inner.stdin.lock().await;
    let stdin = guard
        .as_mut()
        .ok_or_else(|| anyhow::anyhow!("agent not running"))?;
    let mut line = serde_json::to_vec(msg)?;
    line.push(b'\n');
    stdin.write_all(&line).await?;
    stdin.flush().await?;
    Ok(())
}

/// The reply to an agent -> client request. We advertise no client capabilities, so
/// `session/request_permission` is the only call we answer: pick the first "allow"
/// option (or the first option at all) so a tool never blocks until the turn timeout.
/// Everything else is a proper JSON-RPC "method not found", which the agent can log.
fn agent_request_reply(method: &str, params: Option<&Value>, id: Value) -> Value {
    if method != "session/request_permission" {
        return json!({
            "jsonrpc": "2.0",
            "id": id,
            "error": { "code": -32601, "message": format!("method not found: {method}") }
        });
    }
    let option = params
        .and_then(|p| p.get("options"))
        .and_then(Value::as_array)
        .and_then(|options| {
            options
                .iter()
                .find(|option| {
                    option
                        .get("kind")
                        .and_then(Value::as_str)
                        .map(|kind| kind.starts_with("allow"))
                        .unwrap_or(false)
                })
                .or_else(|| options.first())
        })
        .and_then(|option| option.get("optionId").and_then(Value::as_str));
    match option {
        Some(option_id) => json!({
            "jsonrpc": "2.0",
            "id": id,
            "result": { "outcome": { "outcome": "selected", "optionId": option_id } }
        }),
        None => json!({
            "jsonrpc": "2.0",
            "id": id,
            "result": { "outcome": { "outcome": "cancelled" } }
        }),
    }
}
