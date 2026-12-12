//! Headless host feature routes, chunk A.
//!
//! Channels, providers, skills, routines, agent folders, tasks and the
//! agent-access / server-audit pair (kept together: they reference each
//! other).

pub mod agent_access;
pub mod agent_folders;
pub mod agent_memories;
pub mod channels;
pub mod library_folders;
pub mod provider_settings;
pub mod routine_flows;
pub mod server_audit;
pub mod skills;
pub mod tasks;

#[cfg(test)]
mod test_support {
    use openbot_core::{db_path, now_rfc3339_millis, Ctx};
    use serde_json::json;
    use std::path::PathBuf;

    pub(super) fn make_agent(ctx: &Ctx, agent_id: &str) -> PathBuf {
        let workspace = ctx.workdir.join("Agents").join(agent_id);
        std::fs::create_dir_all(&workspace).expect("agent workspace");
        let db = rusqlite::Connection::open(db_path(&ctx.user_data)).expect("open fixture DB");
        db.execute_batch(
            "CREATE TABLE IF NOT EXISTS projection_agents (
                agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT NOT NULL,
                updated_at TEXT, sort_order INTEGER NOT NULL, agent_json TEXT NOT NULL,
                last_event_sequence INTEGER NOT NULL
            );",
        )
        .expect("create agent projection");
        db.execute(
            "INSERT INTO projection_agents VALUES (?1, 't-test', 'opencode/test', ?2, 0, ?3, 0)",
            rusqlite::params![
                agent_id,
                now_rfc3339_millis(),
                json!({"id": agent_id}).to_string()
            ],
        )
        .expect("seed agent");
        workspace
    }
}
