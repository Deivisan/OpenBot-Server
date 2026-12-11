//! Side question (`side-question-v1`): `POST /v1/side-questions/ask`
//! (`{agentId, question, earlier, taskId?}` -> `{answer}`), answered
//! out-of-band — the question and the answer never enter the chat.
//!
//! Wire shape and limits follow the fork contracts
//! (`packages/contracts/src/team-protocol/side-question-v1.ts`,
//! `ipc-agent-side-question.ts`, `input-limits.ts`): `question` and each
//! earlier question up to 100_000 UTF-16 units, each earlier answer up
//! to 32_000, at most 20 earlier turns, identifiers up to 128. Parse
//! failure is a 400, an unknown agent a 404, and a busy or failed
//! generation a 409 with the Bun messages (`error.agent.sideQuestionBusy`
//! / `error.agent.sideQuestionFailed`).
//!
//! Generation mirrors `AgentService.askSideQuestion` +
//! `generateTextWithoutTools`: the transcript is the latest 60 messages
//! of the agent's thread (or of the `taskId` task's thread), filtered
//! and budgeted exactly like `src/backend/agent/side-question.ts`
//! (4_000 per message, 60_000 chat, 60_000 earlier), and the prompt is
//! the Bun `sideQuestionPrompt` verbatim. The answer comes from a
//! disposable second `opencode acp` process
//! (`Acp::new_profile_generation`): tool-denying
//! `OPENCODE_CONFIG_CONTENT`, every `session/request_permission`
//! answered `cancelled`, fresh temporary cwd (also the spawn's
//! `current_dir`, with inherited `OPENCODE_CONFIG` /
//! `OPENCODE_CONFIG_DIR` stripped), the agent's model set
//! before the prompt, 120 s timeout, process group killed and reaped
//! and tmp removed afterwards — on every path, including the ask
//! future being dropped mid-generation (`GenerationGuard`). At most
//! 3 generations run at once (Bun
//! `ProfileClients`); a fourth answers the busy 409. Nothing is
//! persisted: no projection row, no turn on the main session.
//!
//! Both capabilities are announced (`side-question-v1` and
//! `side-question-threads-v1`, the `taskId` thread selection). Risks
//! are documented on `Acp::new_profile_generation` (config merge not yet evidenced on
//! this host, disposable session may persist in opencode storage,
//! cold start per question).
//!
//! Module of the `openbot-features-c` crate; it reuses the dispatch
//! helpers (`Ctx`, `RpcError`, `load_agents`, `sqlite_json_rows`).

use std::path::PathBuf;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use openbot_core::acp::Acp;
use openbot_core::threads::resolve_task_thread;
use openbot_core::*;
#[cfg(test)]
use openbot_rpc::rpc::handle_text;
use serde_json::{json, Value};

/// `SIDE_QUESTION_TEXT_LIMIT` / `INPUT_LIMITS.messageText`.
const TEXT_LIMIT: usize = 100_000;
/// `INPUT_LIMITS.sideQuestionAnswer`.
const EARLIER_ANSWER_LIMIT: usize = 32_000;
/// `INPUT_LIMITS.sideQuestionTurns`.
const EARLIER_TURNS_LIMIT: usize = 20;
/// `INPUT_LIMITS.identifier`.
const IDENTIFIER_LIMIT: usize = 128;
/// `SIDE_QUESTION_CHAT_MESSAGES`.
const CHAT_MESSAGES: usize = 60;
/// `INPUT_LIMITS.sideQuestionEarlierText`: per-message slice.
const MESSAGE_CHARACTERS: usize = 4_000;
/// Transcript budget (`CHAT_CHARACTERS`).
const CHAT_CHARACTERS: usize = 60_000;
/// Earlier-turns budget (`EARLIER_CHARACTERS`).
const EARLIER_CHARACTERS: usize = 60_000;
/// `PROFILE_CLIENT_LIMIT`: concurrent tool-less generations.
const GENERATION_LIMIT: usize = 3;
/// `GENERATION_TIMEOUT_MS`.
const GENERATION_TIMEOUT: Duration = Duration::from_secs(120);

const BUSY_MESSAGE: &str = "Too many side questions are running. Try again shortly.";
const FAILED_MESSAGE: &str = "The agent could not answer the side question. Try again.";
const NO_MODEL_MESSAGE: &str = "The selected provider has no available model.";
const THREAD_NOT_FOUND_MESSAGE: &str = "This thread is not available.";

/// One earlier side-question turn (`SideQuestionTurn`).
#[derive(Clone, Debug, PartialEq)]
struct Turn {
    question: String,
    answer: String,
}

/// Parsed `ask` input (`AskSideQuestionInput`); `question` is trimmed,
/// earlier turns are kept verbatim, exactly like `parseAskSideQuestion`.
#[derive(Debug, PartialEq)]
struct Input {
    agent_id: String,
    question: String,
    earlier: Vec<Turn>,
    task_id: Option<String>,
}

/// UTF-16 units: every wire limit is a JS `.length`.
fn utf16_len(text: &str) -> usize {
    text.chars().map(char::len_utf16).sum()
}

/// Bun `isIdentifier`: a non-empty string of at most 128 units. (The
/// shared `is_identifier` also restricts the charset; the Bun codec
/// does not, and the limits here are the codec's.)
fn is_wire_identifier(text: &str) -> bool {
    !text.is_empty() && utf16_len(text) <= IDENTIFIER_LIMIT
}

/// Bun `isBoundedString`.
fn is_bounded(text: &str, maximum: usize) -> bool {
    utf16_len(text) <= maximum
}

/// `parseAskSideQuestion`: any shape or limit violation is the route's
/// 400 (`error.team.requestFailed`).
fn parse_input(body: &Value) -> Result<Input, RpcError> {
    let invalid = || invalid_request("Request failed.");
    let Some(object) = body.as_object() else {
        return Err(invalid());
    };
    let agent_id = object
        .get("agentId")
        .and_then(Value::as_str)
        .filter(|id| is_wire_identifier(id))
        .ok_or_else(invalid)?;
    let question = object
        .get("question")
        .and_then(Value::as_str)
        .filter(|text| is_bounded(text, TEXT_LIMIT) && !text.trim().is_empty())
        .ok_or_else(invalid)?;
    let earlier_raw = object
        .get("earlier")
        .and_then(Value::as_array)
        .filter(|list| list.len() <= EARLIER_TURNS_LIMIT)
        .ok_or_else(invalid)?;
    let mut earlier = Vec::with_capacity(earlier_raw.len());
    for turn in earlier_raw {
        let Some(turn) = turn.as_object() else {
            return Err(invalid());
        };
        let turn_question = turn
            .get("question")
            .and_then(Value::as_str)
            .filter(|text| is_bounded(text, TEXT_LIMIT))
            .ok_or_else(invalid)?;
        let turn_answer = turn
            .get("answer")
            .and_then(Value::as_str)
            .filter(|text| is_bounded(text, EARLIER_ANSWER_LIMIT))
            .ok_or_else(invalid)?;
        earlier.push(Turn {
            question: turn_question.to_string(),
            answer: turn_answer.to_string(),
        });
    }
    let task_id = match object.get("taskId") {
        None => None,
        Some(raw) => Some(
            raw.as_str()
                .filter(|id| is_wire_identifier(id))
                .ok_or_else(invalid)?
                .to_string(),
        ),
    };
    Ok(Input {
        agent_id: agent_id.to_string(),
        question: question.trim().to_string(),
        earlier,
        task_id,
    })
}

/// One transcript row, reduced to the fields `chatMessage` /
/// `chatTranscript` read.
#[derive(Clone, Debug)]
struct ChatMessage {
    author: String,
    text: String,
    item_type: Option<String>,
    sender_name: Option<String>,
    sender_agent: bool,
}

/// Bun `chatMessage`: user/assistant/agent rows with real text, minus
/// the card/plan/visual/quiet item types that are not conversation.
fn is_chat_message(message: &ChatMessage) -> bool {
    if !matches!(message.author.as_str(), "user" | "assistant" | "agent") {
        return false;
    }
    if message.text.trim().is_empty() {
        return false;
    }
    match message.item_type.as_deref() {
        None => true,
        Some(item_type) => {
            !matches!(
                item_type,
                "commentary"
                    | "question_prompt"
                    | "agent_attachment"
                    | "agent_welcome"
                    | "channel_resume"
                    | "plan"
                    | "subagents"
                    | "routine_quiet_answer"
            ) && !item_type.starts_with("visual-reply:")
        }
    }
}

/// Bun `chatTranscript`: newest first under the budget, each message
/// sliced to 4_000 units, then back to chronological order. The first
/// message that does not fit ends the walk (older ones are dropped,
/// not skipped to).
fn chat_transcript(agent_name: &str, messages: &[ChatMessage]) -> Vec<(String, String)> {
    let mut entries: Vec<(String, String)> = Vec::new();
    let mut characters = 0usize;
    for message in messages.iter().filter(|m| is_chat_message(m)).rev() {
        let text = truncate_utf16(&message.text, MESSAGE_CHARACTERS);
        if characters + utf16_len(&text) > CHAT_CHARACTERS {
            break;
        }
        characters += utf16_len(&text);
        let from = if message.author == "user" {
            message
                .sender_name
                .clone()
                .unwrap_or_else(|| "User".to_string())
        } else if message.sender_agent {
            "Another agent".to_string()
        } else {
            agent_name.to_string()
        };
        entries.push((from, text));
    }
    entries.reverse();
    entries
}

/// Bun `earlierTurns`: same newest-first budget walk over the earlier
/// side questions.
fn earlier_turns(earlier: &[Turn]) -> Vec<Turn> {
    let mut turns: Vec<Turn> = Vec::new();
    let mut characters = 0usize;
    for turn in earlier.iter().rev() {
        let question = truncate_utf16(&turn.question, MESSAGE_CHARACTERS);
        let answer = truncate_utf16(&turn.answer, MESSAGE_CHARACTERS);
        if characters + utf16_len(&question) + utf16_len(&answer) > EARLIER_CHARACTERS {
            break;
        }
        characters += utf16_len(&question) + utf16_len(&answer);
        turns.push(Turn { question, answer });
    }
    turns.reverse();
    turns
}

/// Bun `tagSafe`: `<` can never close the prompt's own tags.
fn tag_safe(json_text: String) -> String {
    json_text.replace('<', "\\u003c")
}

/// One JSON string literal, tag-safe.
fn prompt_string(text: &str) -> String {
    tag_safe(serde_json::to_string(text).unwrap_or_else(|_| "\"\"".to_string()))
}

/// Bun `sideQuestionPrompt`, byte for byte: profile, chat transcript,
/// earlier turns (only when any survive the budget), the question.
fn build_prompt(
    name: &str,
    title: &str,
    description: &str,
    messages: &[ChatMessage],
    earlier: &[Turn],
    question: &str,
) -> String {
    let title = title.trim();
    let title = if title.is_empty() {
        "General assistant"
    } else {
        title
    };
    let description = description.trim();
    let description = if description.is_empty() {
        "No additional description configured."
    } else {
        description
    };
    let profile = tag_safe(format!(
        "{{\"name\":{},\"title\":{},\"description\":{}}}",
        prompt_string(name),
        prompt_string(title),
        prompt_string(description)
    ));
    let chat = chat_transcript(name, messages)
        .iter()
        .map(|(from, text)| {
            format!(
                "{{\"from\":{},\"text\":{}}}",
                prompt_string(from),
                prompt_string(text)
            )
        })
        .collect::<Vec<_>>()
        .join(",");
    let earlier = earlier_turns(earlier);
    let mut lines: Vec<String> = vec![
        "You are the agent in this profile. The user asks a side question about your chat with them. The question and your answer stay out of the chat, and you cannot use tools here. Answer from the chat and from what you know. Give the shortest complete answer in plain text or Markdown.".to_string(),
        "<agent_profile>".to_string(),
        profile,
        "</agent_profile>".to_string(),
        "<chat>".to_string(),
        tag_safe(format!("[{chat}]")),
        "</chat>".to_string(),
    ];
    if !earlier.is_empty() {
        let turns = earlier
            .iter()
            .map(|turn| {
                format!(
                    "{{\"question\":{},\"answer\":{}}}",
                    prompt_string(&turn.question),
                    prompt_string(&turn.answer)
                )
            })
            .collect::<Vec<_>>()
            .join(",");
        lines.push("<earlier_side_questions>".to_string());
        lines.push(tag_safe(format!("[{turns}]")));
        lines.push("</earlier_side_questions>".to_string());
    }
    lines.push("<side_question>".to_string());
    lines.push(prompt_string(question));
    lines.push("</side_question>".to_string());
    lines.join("\n")
}

/// The latest 60 messages of one thread, chronological. Thought rows
/// are excluded in SQL (they are not conversation messages in the Bun
/// store either); every other filter is `is_chat_message`, applied
/// after the page exactly like the Bun transcript builder.
async fn load_transcript(ctx: &Ctx, thread_id: &str) -> Result<Vec<ChatMessage>, RpcError> {
    let rows = sqlite_json_rows(
        ctx,
        &format!(
            "SELECT author, item_type, message_json FROM projection_thread_messages \
             WHERE thread_id = {} AND message_id NOT LIKE '%:thought:%' \
             AND message_id NOT LIKE '%:thought' \
             ORDER BY {PAGE_ORDER_KEY_DESC} LIMIT {CHAT_MESSAGES};",
            sql_lit(thread_id)
        ),
    )
    .await?;
    let mut messages: Vec<ChatMessage> = rows
        .iter()
        .map(|row| {
            let parsed: Value = row
                .get("message_json")
                .and_then(Value::as_str)
                .and_then(|text| serde_json::from_str::<Value>(text).ok())
                .unwrap_or(Value::Null);
            let author = row
                .get("author")
                .and_then(Value::as_str)
                .filter(|author| !author.is_empty())
                .or_else(|| parsed.get("author").and_then(Value::as_str))
                .unwrap_or("")
                .to_string();
            let item_type = row
                .get("item_type")
                .and_then(Value::as_str)
                .filter(|item_type| !item_type.is_empty())
                .or_else(|| parsed.get("itemType").and_then(Value::as_str))
                .map(str::to_string);
            ChatMessage {
                author,
                text: parsed
                    .get("text")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_string(),
                item_type,
                sender_name: parsed
                    .pointer("/senderMember/name")
                    .and_then(Value::as_str)
                    .map(str::to_string),
                sender_agent: parsed
                    .get("senderAgentId")
                    .and_then(Value::as_str)
                    .is_some_and(|id| !id.is_empty()),
            }
        })
        .collect();
    messages.reverse();
    Ok(messages)
}

/// The process-wide generation slots (Bun `ProfileClients`, limit 3).
/// An `Arc` so the permit can be owned (`try_acquire_owned`) and held
/// by the `GenerationGuard` until cleanup finishes.
fn generation_slots() -> Arc<tokio::sync::Semaphore> {
    static SLOTS: OnceLock<Arc<tokio::sync::Semaphore>> = OnceLock::new();
    Arc::clone(SLOTS.get_or_init(|| Arc::new(tokio::sync::Semaphore::new(GENERATION_LIMIT))))
}

/// RAII owner of one generation's lifecycle: the slot permit, and —
/// once attached — the disposable process and its tmp cwd.
///
/// Created as soon as the permit is acquired, before any further
/// await, and the process/cwd are attached before `generate`'s first
/// await. Dropping the ask future at any point after that (client
/// disconnect, handler abort, panic unwind) therefore still kills
/// the process group, removes the tmp cwd and only then releases
/// the permit: the cleanup runs in a spawned task that owns all
/// three, so the slot is never handed to the next question while
/// the previous process is still dying. Before anything is attached
/// (validation failures) the drop just releases the permit, which
/// is correct — there is no process yet.
struct GenerationGuard {
    permit: Option<tokio::sync::OwnedSemaphorePermit>,
    acp: Option<Acp>,
    cwd: Option<PathBuf>,
}

impl GenerationGuard {
    fn new(permit: tokio::sync::OwnedSemaphorePermit) -> Self {
        Self {
            permit: Some(permit),
            acp: None,
            cwd: None,
        }
    }

    /// Hand the disposable process and its tmp cwd to the guard.
    /// Called synchronously, before the generation's first await.
    fn attach(&mut self, acp: Acp, cwd: PathBuf) {
        self.acp = Some(acp);
        self.cwd = Some(cwd);
    }

    /// Normal-path cleanup, awaited by `generate`: kill + reap the
    /// process, then remove the tmp cwd. The permit stays with the
    /// guard and is released when the caller drops it, after this
    /// has finished. If this future itself is dropped mid-cleanup,
    /// the guard still holds process+cwd and its `Drop` re-runs the
    /// same cleanup (both steps are idempotent).
    async fn cleanup(&mut self) {
        if let Some(acp) = &self.acp {
            acp.shutdown_and_wait().await;
        }
        if let Some(cwd) = &self.cwd {
            let _ = std::fs::remove_dir_all(cwd);
        }
        self.acp = None;
        self.cwd = None;
    }
}

impl Drop for GenerationGuard {
    fn drop(&mut self) {
        let (Some(acp), Some(cwd)) = (self.acp.take(), self.cwd.take()) else {
            // Nothing spawned (or cleanup already ran): releasing
            // the permit with the guard is the whole job.
            return;
        };
        let permit = self.permit.take();
        match tokio::runtime::Handle::try_current() {
            Ok(handle) => {
                // Own permit+process+cwd until the process is reaped
                // and the tmp is gone; only then does the slot free.
                handle.spawn(async move {
                    acp.shutdown_and_wait().await;
                    let _ = std::fs::remove_dir_all(&cwd);
                    drop(permit);
                });
            }
            Err(_) => {
                // No runtime to reap in (drop during shutdown): at
                // least signal the group and remove the tmp now.
                acp.shutdown_now();
                let _ = std::fs::remove_dir_all(&cwd);
                drop(permit);
            }
        }
    }
}

/// One tool-less generation on a disposable agent process. Every
/// failure (spawn, session, model, prompt, timeout, empty or
/// cancelled answer) collapses to the caller's 409, like the Bun
/// `ProfileGenerationFailed` mapping; the process group is killed
/// and reaped and the tmp cwd removed on every path, including this
/// future being dropped (see `GenerationGuard`).
async fn generate(
    ctx: &Ctx,
    model: &str,
    prompt: &str,
    timeout: Duration,
    guard: &mut GenerationGuard,
) -> Result<String, ()> {
    let cwd: PathBuf = std::env::temp_dir().join(format!("openbot-profile-{}", new_uuid()));
    std::fs::create_dir_all(&cwd).map_err(|_| ())?;
    let cwd_text = cwd.to_string_lossy().into_owned();
    // Attached before the first await: from here on, dropping this
    // future cannot leak the process or the tmp dir.
    guard.attach(
        Acp::new_profile_generation(ctx.acp.command.clone(), cwd),
        PathBuf::from(&cwd_text),
    );
    let acp = guard.acp.as_ref().expect("just attached");
    let run = async {
        acp.set_model(model, &cwd_text).await.map_err(|_| ())?;
        let (answer, stop) = acp
            .prompt(prompt, &cwd_text, timeout.as_secs().max(1))
            .await
            .map_err(|_| ())?;
        // A cancelled turn or an empty answer is a failed generation,
        // never a 200 with `answer: ""`.
        if stop == "cancelled" || answer.trim().is_empty() {
            return Err(());
        }
        Ok::<String, ()>(answer)
    };
    // The 120 s cap covers cold start + model + prompt, like the Bun
    // `timeoutOrElse` around the whole toolless turn.
    let result = tokio::time::timeout(timeout, run).await.unwrap_or(Err(()));
    guard.cleanup().await;
    result
}

/// `POST /v1/side-questions/ask` with explicit slots/timeout (the
/// tests drive their own semaphore and a short timeout; production
/// uses `generation_slots` + `GENERATION_TIMEOUT`).
async fn ask_with(
    ctx: &Ctx,
    body: &Value,
    slots: &Arc<tokio::sync::Semaphore>,
    timeout: Duration,
) -> Result<Value, RpcError> {
    let input = parse_input(body)?;
    let agents = load_agents(ctx).await?;
    let Some(agent) = agents.iter().find(|row| row.id == input.agent_id) else {
        return Err(RpcError::new("agent_not_found", "Agent not found.", 404));
    };
    // Busy before model/task validation, like `askSideQuestion`; the
    // permit is held through the generation. The guard owns it from
    // here on, before any further await, so dropping this future
    // cannot free the slot under a still-running process.
    let permit = Arc::clone(slots)
        .try_acquire_owned()
        .map_err(|_| RpcError::new("conflict", BUSY_MESSAGE, 409))?;
    let mut guard = GenerationGuard::new(permit);
    let bot = &agent.bot;
    let model = bot.get("model").and_then(Value::as_str).unwrap_or("");
    if model.is_empty() {
        return Err(RpcError::new("conflict", NO_MODEL_MESSAGE, 409));
    }
    let thread_id = match &input.task_id {
        // A task that is not this agent's is the Bun 409
        // `error.backend.threadNotFound`, not a 404.
        Some(task_id) => Some(
            resolve_task_thread(ctx, &input.agent_id, task_id, None)
                .await
                .map_err(|_| RpcError::new("conflict", THREAD_NOT_FOUND_MESSAGE, 409))?,
        ),
        None => agent.thread_id.clone(),
    };
    let messages = match &thread_id {
        Some(thread_id) => load_transcript(ctx, thread_id).await?,
        None => Vec::new(),
    };
    let prompt = build_prompt(
        bot.get("name").and_then(Value::as_str).unwrap_or(""),
        bot.get("title").and_then(Value::as_str).unwrap_or(""),
        bot.get("description").and_then(Value::as_str).unwrap_or(""),
        &messages,
        &input.earlier,
        &input.question,
    );
    let answer = generate(ctx, model, &prompt, timeout, &mut guard)
        .await
        .map_err(|_| RpcError::new("conflict", FAILED_MESSAGE, 409))?;
    // Cleanup already ran inside `generate`; dropping the guard now
    // releases the slot.
    drop(guard);
    Ok(json!({ "answer": truncate_utf16(&answer, TEXT_LIMIT) }))
}

/// `POST /v1/side-questions/ask`: see the module header.
pub async fn ask(ctx: &Ctx, body: &Value) -> Result<Value, RpcError> {
    ask_with(ctx, body, &generation_slots(), GENERATION_TIMEOUT).await
}

// ---------------------------------------------------------------------------
// Tests (fixture DB + inline fake ACP agent; no network, no real provider)
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::Path;

    fn scratch(prefix: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("{prefix}-{}", new_uuid()));
        std::fs::create_dir_all(&dir).expect("create scratch dir");
        dir
    }

    /// True while `pid` exists. `kill(pid, 0)` probes without
    /// delivering a signal and works on every Unix; `/proc/<pid>`
    /// exists only on Linux, so probing it on macOS would report
    /// every process dead — a false pass for the drop test below.
    #[cfg(unix)]
    fn process_alive(pid: &str) -> bool {
        let Ok(pid) = pid.parse::<i32>() else {
            return false;
        };
        if pid <= 1 {
            return false;
        }
        extern "C" {
            fn kill(pid: i32, sig: i32) -> i32;
        }
        // SAFETY: signal 0 only checks existence/permission and
        // delivers nothing. Success means alive, ESRCH means gone,
        // and EPERM (1 on every Unix) also means it exists.
        unsafe { kill(pid, 0) == 0 || std::io::Error::last_os_error().raw_os_error() == Some(1) }
    }

    fn ctx_for(dir: &Path, command: String) -> Ctx {
        Ctx {
            acp: Arc::new(Acp::new(command)),
            workdir: dir.to_path_buf(),
            user_data: dir.to_path_buf(),
            turn: Arc::new(tokio::sync::Mutex::new(())),
            events: None,
            files: Arc::new(openbot_core::files::Store::new(dir)),
        }
    }

    /// agent-1 (model `opencode/x`) on thread `t-1` with a small
    /// transcript, plus task `task-1` pointing at the same thread.
    fn side_question_fixture(dir: &Path) {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.execute_batch(
            "CREATE TABLE projection_agents (agent_id TEXT PRIMARY KEY, thread_id TEXT, \
             model TEXT NOT NULL, updated_at TEXT, sort_order INTEGER NOT NULL, \
             agent_json TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             title TEXT NOT NULL, active_turn_id TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, last_event_sequence INTEGER NOT NULL);\
             CREATE TABLE projection_thread_messages (thread_id TEXT NOT NULL, message_id TEXT NOT NULL, \
             turn_id TEXT, author TEXT NOT NULL, status TEXT NOT NULL, item_type TEXT, \
             created_at TEXT NOT NULL, ordinal INTEGER NOT NULL, message_json TEXT NOT NULL, \
             last_event_sequence INTEGER NOT NULL, group_start TEXT, group_first INTEGER, \
             group_id TEXT, turn_rank INTEGER, PRIMARY KEY(thread_id, message_id));\
             CREATE TABLE projection_agent_threads (thread_id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, \
             legacy_task_id TEXT UNIQUE, origin TEXT NOT NULL, title TEXT NOT NULL, \
             title_source TEXT NOT NULL, outcome TEXT, error TEXT, created_at TEXT NOT NULL, \
             updated_at TEXT NOT NULL, archived_at TEXT, last_event_sequence INTEGER NOT NULL, \
             branch_source_thread_id TEXT, branch_source_message_id TEXT, \
             branch_through_message_id TEXT, routine_id TEXT);\
             INSERT INTO projection_agents VALUES ('agent-1','t-1','opencode/x',\
             '2026-01-03T00:00:00.000Z',0,\
             '{\"id\":\"agent-1\",\"name\":\"Deivi Bot\",\"title\":\"\",\"description\":\"\",\
             \"model\":\"opencode/x\",\"threadId\":\"t-1\"}',0);\
             INSERT INTO projection_threads VALUES ('t-1','agent-1','Conversa',NULL,\
             '2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',3);\
             INSERT INTO projection_thread_messages VALUES \
             ('t-1','m-1',NULL,'user','completed',NULL,'2026-01-01T00:00:00.000Z',1,\
             '{\"id\":\"m-1\",\"text\":\"qual o plano?\"}',1,NULL,NULL,NULL,NULL),\
             ('t-1','m-2',NULL,'assistant','completed','commentary',\
             '2026-01-01T00:00:30.000Z',2,\
             '{\"id\":\"m-2\",\"text\":\"pensando alto\"}',2,NULL,NULL,NULL,NULL),\
             ('t-1','m-3',NULL,'assistant','completed','final_answer',\
             '2026-01-01T00:01:00.000Z',3,\
             '{\"id\":\"m-3\",\"text\":\"o plano e migrar\"}',3,NULL,NULL,NULL,NULL);\
             INSERT INTO projection_agent_threads VALUES ('t-1','agent-1','task-1','user',\
             'Conversa','user',NULL,NULL,'2026-01-01T00:00:00.000Z','2026-01-03T00:00:00.000Z',\
             NULL,3,NULL,NULL,NULL,NULL);",
        )
        .expect("side question fixture");
    }

    fn message_count(dir: &Path) -> i64 {
        let conn = rusqlite::Connection::open(dir.join("openbot.db")).expect("open fixture db");
        conn.query_row(
            "SELECT COUNT(*) FROM projection_thread_messages;",
            [],
            |row| row.get(0),
        )
        .expect("count messages")
    }

    /// Inline fake ACP agent. `mode` is `answer` (asks permission,
    /// records the outcome, replies), `hang` (never answers the
    /// prompt), `grandchild` (spawns a `sleep` child, then hangs),
    /// `empty` / `cancelled` (the two failed-answer shapes) or
    /// `wrong-model` (set_config_option reports another model).
    /// Everything it sees is appended to `log`: spawn env, process
    /// cwd, session cwd, model set, prompt text, permission outcome.
    fn fake_agent(dir: &Path, mode: &str) -> (String, PathBuf) {
        let log = dir.join(format!("fake-{mode}.log"));
        let script = dir.join(format!("fake-agent-{mode}.py"));
        let source = format!(
            r#"import json, os, subprocess, sys, time
LOG = {log:?}
MODE = {mode:?}
def note(text):
    with open(LOG, "a", encoding="utf-8") as handle:
        handle.write(text + "\n")
def emit(message):
    sys.stdout.write(json.dumps(message) + "\n")
    sys.stdout.flush()
note("env=" + os.environ.get("OPENCODE_CONFIG_CONTENT", "<absent>"))
note("config_env=" + os.environ.get("OPENCODE_CONFIG", "<absent>") + "," + os.environ.get("OPENCODE_CONFIG_DIR", "<absent>"))
note("proc_cwd=" + os.getcwd())
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    message = json.loads(raw)
    method = message.get("method")
    if method == "initialize":
        emit({{"jsonrpc": "2.0", "id": message["id"], "result": {{"protocolVersion": 1}}}})
    elif method == "session/new":
        note("cwd=" + message["params"]["cwd"])
        emit({{"jsonrpc": "2.0", "id": message["id"], "result": {{"sessionId": "fake-1", "configOptions": [{{"id": "model", "currentValue": "opencode/x", "options": [{{"value": "opencode/x", "name": "X"}}]}}]}}}})
    elif method == "session/set_config_option":
        note("model=" + str(message["params"].get("value")))
        current = "other/model" if MODE == "wrong-model" else message["params"].get("value")
        emit({{"jsonrpc": "2.0", "id": message["id"], "result": {{"configOptions": [{{"id": "model", "currentValue": current}}]}}}})
    elif method == "session/prompt":
        note("prompt=" + message["params"]["prompt"][0]["text"].replace("\n", "\\n"))
        if MODE == "hang":
            time.sleep(60)
            continue
        if MODE == "grandchild":
            child = subprocess.Popen(["sleep", "60"])
            note("grandchild=" + str(child.pid))
            time.sleep(60)
            continue
        if MODE == "empty":
            emit({{"jsonrpc": "2.0", "id": message["id"], "result": {{"stopReason": "end_turn"}}}})
            continue
        if MODE == "cancelled":
            emit({{"jsonrpc": "2.0", "method": "session/update", "params": {{"sessionId": "fake-1", "update": {{"sessionUpdate": "agent_message_chunk", "content": {{"type": "text", "text": "partial"}}}}}}}})
            emit({{"jsonrpc": "2.0", "id": message["id"], "result": {{"stopReason": "cancelled"}}}})
            continue
        emit({{"jsonrpc": "2.0", "id": 999, "method": "session/request_permission", "params": {{"sessionId": "fake-1", "toolCall": {{"toolCallId": "t1", "kind": "execute"}}, "options": [{{"optionId": "allow-1", "name": "Allow", "kind": "allow_once"}}, {{"optionId": "reject-1", "name": "Reject", "kind": "reject_once"}}]}}}})
        reply = json.loads(sys.stdin.readline())
        outcome = reply["result"]["outcome"]["outcome"]
        note("permission=" + outcome)
        emit({{"jsonrpc": "2.0", "method": "session/update", "params": {{"sessionId": "fake-1", "update": {{"sessionUpdate": "agent_message_chunk", "content": {{"type": "text", "text": "resposta:" + outcome}}}}}}}})
        emit({{"jsonrpc": "2.0", "id": message["id"], "result": {{"stopReason": "end_turn"}}}})
"#,
            log = log.to_string_lossy(),
            mode = mode,
        );
        std::fs::write(&script, source).expect("write fake agent");
        let wrapper = dir.join(format!("fake-agent-{mode}"));
        std::fs::write(
            &wrapper,
            format!("#!/bin/sh\nexec python3 {} \"$@\"\n", script.display()),
        )
        .expect("write fake wrapper");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&wrapper, std::fs::Permissions::from_mode(0o755))
                .expect("chmod fake wrapper");
        }
        (wrapper.to_string_lossy().into_owned(), log)
    }

    #[test]
    fn parse_enforces_the_exact_wire_limits() {
        let ok = parse_input(&json!({
            "agentId": "agent-1",
            "question": "  e ai?  ",
            "earlier": [{"question": "antes?", "answer": "sim"}],
            "taskId": "task-1",
        }))
        .expect("valid input");
        assert_eq!(ok.question, "e ai?");
        assert_eq!(ok.task_id.as_deref(), Some("task-1"));
        assert_eq!(ok.earlier.len(), 1);

        let at_limit = "x".repeat(TEXT_LIMIT);
        assert!(parse_input(&json!({
            "agentId": "a", "question": at_limit, "earlier": []
        }))
        .is_ok());
        // Astral characters count as two UTF-16 units, like JS length.
        let astral = "\u{1F600}".repeat(TEXT_LIMIT / 2 + 1);
        let invalid_bodies = [
            json!(null),
            json!([]),
            json!({"question": "q", "earlier": []}),
            json!({"agentId": "", "question": "q", "earlier": []}),
            json!({"agentId": "x".repeat(IDENTIFIER_LIMIT + 1), "question": "q", "earlier": []}),
            json!({"agentId": "a", "question": "   ", "earlier": []}),
            json!({"agentId": "a", "question": "x".repeat(TEXT_LIMIT + 1), "earlier": []}),
            json!({"agentId": "a", "question": astral, "earlier": []}),
            json!({"agentId": "a", "question": "q"}),
            json!({"agentId": "a", "question": "q", "earlier": {}}),
            json!({"agentId": "a", "question": "q", "earlier":
                vec![json!({"question": "q", "answer": "a"}); EARLIER_TURNS_LIMIT + 1]}),
            json!({"agentId": "a", "question": "q", "earlier":
                [{"question": "q", "answer": "x".repeat(EARLIER_ANSWER_LIMIT + 1)}]}),
            json!({"agentId": "a", "question": "q", "earlier":
                [{"question": "x".repeat(TEXT_LIMIT + 1), "answer": "a"}]}),
            json!({"agentId": "a", "question": "q", "earlier": [{"question": "q"}]}),
            json!({"agentId": "a", "question": "q", "earlier": [], "taskId": null}),
            json!({"agentId": "a", "question": "q", "earlier": [], "taskId": ""}),
        ];
        for body in invalid_bodies {
            let error = parse_input(&body).expect_err("invalid body must 400");
            assert_eq!(error.status, 400, "{body}");
            assert_eq!(error.code, "invalid_request", "{body}");
        }
    }

    #[test]
    fn prompt_filters_the_transcript_and_respects_the_budgets() {
        let msg = |author: &str, text: &str, item_type: Option<&str>| ChatMessage {
            author: author.to_string(),
            text: text.to_string(),
            item_type: item_type.map(str::to_string),
            sender_name: None,
            sender_agent: false,
        };
        let mut named = msg("user", "oi <b>", None);
        named.sender_name = Some("Deivi".to_string());
        let mut other_agent = msg("agent", "eco", None);
        other_agent.sender_agent = true;
        let messages = vec![
            named,
            msg("assistant", "comentario", Some("commentary")),
            msg("assistant", "plano", Some("plan")),
            msg("assistant", "visual", Some("visual-reply:chart")),
            msg("system", "sistema", None),
            msg("assistant", "   ", None),
            other_agent,
            msg("assistant", "resposta", Some("final_answer")),
        ];
        let prompt = build_prompt(
            "Deivi Bot",
            " ",
            "",
            &messages,
            &[Turn {
                question: "antes?".to_string(),
                answer: "sim".to_string(),
            }],
            "e agora?",
        );
        assert!(
            prompt.starts_with("You are the agent in this profile."),
            "{prompt}"
        );
        assert!(
            prompt.contains(
                "{\"name\":\"Deivi Bot\",\"title\":\"General assistant\",\
                 \"description\":\"No additional description configured.\"}"
            ),
            "{prompt}"
        );
        // Filtered out: commentary, plan, visual, system, blank.
        for dropped in ["comentario", "plano", "visual", "sistema"] {
            assert!(!prompt.contains(dropped), "{dropped} leaked: {prompt}");
        }
        // Sender attribution + tag-safe escaping of the user text.
        assert!(
            prompt.contains("{\"from\":\"Deivi\",\"text\":\"oi \\u003cb>\"}"),
            "{prompt}"
        );
        assert!(
            prompt.contains("{\"from\":\"Another agent\",\"text\":\"eco\"}"),
            "{prompt}"
        );
        assert!(
            prompt.contains("{\"from\":\"Deivi Bot\",\"text\":\"resposta\"}"),
            "{prompt}"
        );
        assert!(
            prompt.contains(
                "<earlier_side_questions>\n[{\"question\":\"antes?\",\"answer\":\"sim\"}]"
            ),
            "{prompt}"
        );
        assert!(
            prompt.ends_with("<side_question>\n\"e agora?\"\n</side_question>"),
            "{prompt}"
        );

        // Budget: 20 messages of 4_000 sliced units fill 60_000 with
        // the newest 15; the walk breaks at the first overflow.
        let big: Vec<ChatMessage> = (0..20)
            .map(|i| msg("assistant", &format!("{i:02}{}", "x".repeat(5_000)), None))
            .collect();
        let transcript = chat_transcript("Bot", &big);
        assert_eq!(transcript.len(), 15);
        assert!(transcript[0].1.starts_with("05"));
        assert!(transcript.iter().all(|(_, text)| utf16_len(text) == 4_000));

        // Earlier budget: each turn costs 8_000 sliced units, so the
        // newest 7 of 20 survive (7*8_000 <= 60_000 < 8*8_000).
        let earlier: Vec<Turn> = (0..20)
            .map(|i| Turn {
                question: format!("{i:02}{}", "q".repeat(5_000)),
                answer: "a".repeat(5_000),
            })
            .collect();
        let kept = earlier_turns(&earlier);
        assert_eq!(kept.len(), 7);
        assert!(kept[0].question.starts_with("13"));
    }

    #[tokio::test]
    async fn unknown_agent_is_404_and_a_full_semaphore_is_busy_409() {
        let dir = scratch("side-question-404-busy");
        side_question_fixture(&dir);
        let ctx = ctx_for(&dir, "/nonexistent-acp-agent".to_string());
        let slots = Arc::new(tokio::sync::Semaphore::new(GENERATION_LIMIT));
        let body = json!({"agentId": "agent-1", "question": "oi?", "earlier": []});

        let error = ask_with(
            &ctx,
            &json!({"agentId": "ghost", "question": "oi?", "earlier": []}),
            &slots,
            GENERATION_TIMEOUT,
        )
        .await
        .expect_err("unknown agent");
        assert_eq!(error.status, 404);
        assert_eq!(error.code, "agent_not_found");

        // All three slots held: busy, before any generation attempt.
        let mut permits = Vec::new();
        for _ in 0..GENERATION_LIMIT {
            permits.push(slots.try_acquire().expect("slot"));
        }
        let error = ask_with(&ctx, &body, &slots, GENERATION_TIMEOUT)
            .await
            .expect_err("busy");
        assert_eq!(error.status, 409);
        assert_eq!(error.message, BUSY_MESSAGE);
        drop(permits);

        // A task that is not this agent's is a 409, not a 404.
        let error = ask_with(
            &ctx,
            &json!({"agentId": "agent-1", "question": "oi?", "earlier": [], "taskId": "nope"}),
            &slots,
            GENERATION_TIMEOUT,
        )
        .await
        .expect_err("unknown task");
        assert_eq!(error.status, 409);
        assert_eq!(error.message, THREAD_NOT_FOUND_MESSAGE);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn fake_agent_answers_cancelled_and_nothing_is_persisted() {
        let dir = scratch("side-question-fake");
        side_question_fixture(&dir);
        let (command, log) = fake_agent(&dir, "answer");
        let ctx = ctx_for(&dir, command);
        let slots = Arc::new(tokio::sync::Semaphore::new(GENERATION_LIMIT));
        let before = message_count(&dir);

        let answer = ask_with(
            &ctx,
            &json!({
                "agentId": "agent-1",
                "question": "resumo?",
                "earlier": [{"question": "antes?", "answer": "sim"}],
                "taskId": "task-1",
            }),
            &slots,
            GENERATION_TIMEOUT,
        )
        .await
        .expect("side question answered");
        // The fake asked permission with an allow option on offer and
        // still got `cancelled`: tool-less by construction.
        assert_eq!(answer, json!({"answer": "resposta:cancelled"}));

        let log_text = std::fs::read_to_string(&log).expect("fake log");
        assert!(
            log_text.contains(
                "env={\"permission\":{\"*\":\"deny\",\"bash\":\"ask\",\"read\":\"ask\"}}"
            ),
            "{log_text}"
        );
        assert!(log_text.contains("model=opencode/x"), "{log_text}");
        // Spawn isolation: inherited config pointers stripped, and
        // the process cwd is the disposable session cwd.
        assert!(
            log_text.contains("config_env=<absent>,<absent>"),
            "{log_text}"
        );
        let proc_cwd = log_text
            .lines()
            .find_map(|line| line.strip_prefix("proc_cwd="))
            .expect("proc cwd logged");
        let session_cwd = log_text
            .lines()
            .find_map(|line| line.strip_prefix("cwd="))
            .expect("cwd logged");
        assert_eq!(
            proc_cwd.rsplit('/').next(),
            session_cwd.rsplit('/').next(),
            "spawn cwd is the tmp cwd: {log_text}"
        );
        assert!(log_text.contains("permission=cancelled"), "{log_text}");
        // Transcript in the prompt, commentary filtered out.
        assert!(log_text.contains("qual o plano?"), "{log_text}");
        assert!(log_text.contains("o plano e migrar"), "{log_text}");
        assert!(!log_text.contains("pensando alto"), "{log_text}");
        assert!(log_text.contains("resumo?"), "{log_text}");
        // The disposable cwd is gone afterwards.
        let cwd = log_text
            .lines()
            .find_map(|line| line.strip_prefix("cwd="))
            .expect("cwd logged");
        assert!(cwd.contains("openbot-profile-"), "{cwd}");
        assert!(!Path::new(cwd).exists(), "tmp cwd removed: {cwd}");

        // Nothing persisted, main session never started.
        assert_eq!(message_count(&dir), before);
        assert!(!ctx.acp.session_ready());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn a_hanging_generation_times_out_as_failed_409() {
        let dir = scratch("side-question-timeout");
        side_question_fixture(&dir);
        let (command, log) = fake_agent(&dir, "hang");
        let ctx = ctx_for(&dir, command);
        let slots = Arc::new(tokio::sync::Semaphore::new(GENERATION_LIMIT));

        let started = std::time::Instant::now();
        let error = ask_with(
            &ctx,
            &json!({"agentId": "agent-1", "question": "oi?", "earlier": []}),
            &slots,
            // 5 s, not sub-second: under load the python spawn alone
            // can eat 750 ms before `session/new` is even logged, and
            // the test then fails on the missing cwd line, not on
            // the timeout behaviour it exists to prove.
            Duration::from_secs(5),
        )
        .await
        .expect_err("timeout");
        assert_eq!(error.status, 409);
        assert_eq!(error.message, FAILED_MESSAGE);
        assert!(
            started.elapsed() < Duration::from_secs(20),
            "timeout must not wait for the agent: {:?}",
            started.elapsed()
        );
        // Tmp cwd removed even on the timeout path.
        let log_text = std::fs::read_to_string(&log).expect("fake log");
        let cwd = log_text
            .lines()
            .find_map(|line| line.strip_prefix("cwd="))
            .expect("cwd logged");
        assert!(!Path::new(cwd).exists(), "tmp cwd removed: {cwd}");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn empty_cancelled_and_wrong_model_are_failed_409() {
        let dir = scratch("side-question-failed-shapes");
        side_question_fixture(&dir);
        let slots = Arc::new(tokio::sync::Semaphore::new(GENERATION_LIMIT));
        for mode in ["empty", "cancelled", "wrong-model"] {
            let (command, _log) = fake_agent(&dir, mode);
            let ctx = ctx_for(&dir, command);
            let error = ask_with(
                &ctx,
                &json!({"agentId": "agent-1", "question": "oi?", "earlier": []}),
                &slots,
                GENERATION_TIMEOUT,
            )
            .await
            .expect_err("failed generation shape");
            assert_eq!(error.status, 409, "{mode}");
            assert_eq!(error.message, FAILED_MESSAGE, "{mode}");
        }
        // Every failure released its slot after cleanup.
        assert_eq!(slots.available_permits(), GENERATION_LIMIT);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn dropping_the_ask_kills_the_group_removes_tmp_and_frees_the_slot_last() {
        let dir = scratch("side-question-drop");
        side_question_fixture(&dir);
        let (command, log) = fake_agent(&dir, "grandchild");
        let ctx = Arc::new(ctx_for(&dir, command));
        let slots = Arc::new(tokio::sync::Semaphore::new(GENERATION_LIMIT));
        let body = json!({"agentId": "agent-1", "question": "oi?", "earlier": []});
        let task = {
            let ctx = Arc::clone(&ctx);
            let slots = Arc::clone(&slots);
            tokio::spawn(async move { ask_with(&ctx, &body, &slots, GENERATION_TIMEOUT).await })
        };
        // Wait until the generation is really running (grandchild
        // up). 15 s, not 5: spawning python3 under a loaded CI
        // runner can take seconds, and a slow start is not a
        // failure of the drop path under test.
        let mut cwd = String::new();
        let mut grandchild = String::new();
        for _ in 0..1500 {
            if let Ok(text) = std::fs::read_to_string(&log) {
                cwd = text
                    .lines()
                    .find_map(|line| line.strip_prefix("cwd="))
                    .unwrap_or("")
                    .to_string();
                grandchild = text
                    .lines()
                    .find_map(|line| line.strip_prefix("grandchild="))
                    .unwrap_or("")
                    .to_string();
                if !cwd.is_empty() && !grandchild.is_empty() {
                    break;
                }
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        assert!(
            !cwd.is_empty() && !grandchild.is_empty(),
            "generation started"
        );
        assert_eq!(slots.available_permits(), GENERATION_LIMIT - 1);

        // Drop the ask future mid-generation: the guard's cleanup
        // must kill the whole group (grandchild included), remove
        // the tmp cwd, and only then free the slot.
        task.abort();
        let _ = task.await;
        let mut cleaned = false;
        for _ in 0..500 {
            if !Path::new(&cwd).exists()
                && !process_alive(&grandchild)
                && slots.available_permits() == GENERATION_LIMIT
            {
                cleaned = true;
                break;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        assert!(
            cleaned,
            "tmp {cwd} removed, grandchild {grandchild} dead, slot freed"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[tokio::test]
    async fn rpc_route_answers_404_for_an_unknown_agent() {
        let dir = scratch("side-question-rpc");
        side_question_fixture(&dir);
        let ctx = ctx_for(&dir, "/nonexistent-acp-agent".to_string());
        let request = json!({
            "version": 2,
            "type": "request",
            "requestId": format!("side-question-{}", new_uuid()),
            "operation": "http.request",
            "payload": {
                "method": "POST",
                "path": "/v1/side-questions/ask",
                "body": {"agentId": "ghost", "question": "oi?", "earlier": []},
                "capabilities": ["capability-baseline-v1"],
            },
        });
        let frames = handle_text(&ctx, "rpc", &request.to_string()).await;
        let rpc: Vec<&(String, String)> = frames.iter().filter(|(k, _)| k == "rpc").collect();
        assert_eq!(rpc.len(), 1, "exactly one rpc frame, got {frames:?}");
        let frame: Value = serde_json::from_str(&rpc[0].1).expect("rpc frame is JSON");
        assert_eq!(frame["error"]["code"], "agent_not_found", "{frame}");
        assert_eq!(frame["error"]["status"], 404, "{frame}");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
