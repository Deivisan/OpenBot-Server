//! Headless host feature routes, chunk C.
//!
//! Admin, chat, providers, MCP, CRM, voice, host surface and the
//! remaining feature routes.

pub mod acp_registry;
pub mod active_queues;
pub mod admin_lists;
pub mod agent_transfer;
pub mod backup_models;
pub mod browser;
pub mod channel_folders;
pub mod chat_colors;
pub mod chat_history;
pub mod connectors;
pub mod crm_email;
pub mod custom_agents;
pub mod custom_providers;
pub mod honest_400;
pub mod host_admin;
pub mod host_surface;
pub mod host_voice_model;
pub mod instance_transfer;
pub mod instructions;
pub mod live_voice;
pub mod mcp_access;
pub mod mcp_servers;
pub mod media_approval_credits;
pub mod pending_prompts;
pub mod plan_card;
pub mod provider_accounts;
pub mod provider_admin;
pub mod push_notifications;
pub mod queue_hold;
pub mod remote_screen;
pub mod round3_real_caps;
pub mod routine_actions;
pub mod routine_quiet;
pub mod routine_results;
pub mod secrets;
pub mod side_question;
pub mod thread_requests;
pub mod thread_send;
pub mod unread_from;
pub mod user_files;
pub mod vault;
pub mod waits;
pub mod workflow_folders;
pub mod zip_store;

/// Shared serialization for tests that point process-wide environment
/// variables (`OPENCODE_CONFIG`, `OPENCODE_CONFIG_DIR`) at scratch
/// paths. The variables are process-wide and config resolution reads
/// both, so every such test in this crate must hold the one lock for
/// its whole run; per-module locks (or none) let parallel tests
/// overwrite each other's config path mid-flight.
#[cfg(test)]
pub(crate) mod test_env {
    static ENV_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

    /// Sets `key` to `value` while holding the shared test env lock;
    /// restores the previous value (or removes the variable) on drop,
    /// still holding the lock.
    pub(crate) struct EnvGuard {
        key: &'static str,
        previous: Option<String>,
        _lock: std::sync::MutexGuard<'static, ()>,
    }

    impl EnvGuard {
        pub(crate) fn set(key: &'static str, value: &str) -> Self {
            // Recover from poisoning: a panicked test must not cascade
            // into every later env test.
            let lock = ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
            let previous = std::env::var(key).ok();
            std::env::set_var(key, value);
            Self {
                key,
                previous,
                _lock: lock,
            }
        }
    }

    impl Drop for EnvGuard {
        fn drop(&mut self) {
            match &self.previous {
                Some(previous) => std::env::set_var(self.key, previous),
                None => std::env::remove_var(self.key),
            }
        }
    }
}
