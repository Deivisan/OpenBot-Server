//! Headless host feature routes, chunk B.
//!
//! Agent settings, browser, workflows, opencode config, host analytics,
//! models, archives, search and host lifecycle / update.

pub mod agent_settings;
pub mod browser_profiles;
pub mod browser_proxies;
pub mod cache_settings;
pub mod channel_extras;
pub mod file_search;
pub mod host_admin_settings;
pub mod host_analytics;
pub mod host_files;
pub mod host_lifecycle;
pub mod host_update;
pub mod models;
pub mod opencode_config;
pub mod pending_registry;
pub mod routine_recovery;
pub mod routines_once;
pub mod thread_archive;
pub mod thread_search;
pub mod workflows;
