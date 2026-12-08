//! Shared types, helpers, storage and infra for the OpenBot headless host.
//!
//! This crate holds the pieces every other crate needs: the `Ctx` request
//! context, `RpcError`, the SQLite helpers, the agent/thread/routine
//! helpers, and the storage, files, ACP, settings, threads and routine
//! modules. It depends only on external crates, so it is the foundation
//! of the workspace (split 2026-12-08 to stop the 69,205-line single
//! crate from OOM-killing the 7 GB CI runners).

pub mod acp;
pub mod files;
pub mod hostinfo;
pub mod monitor;
pub mod routines;
pub mod rpc_shared;
pub mod settings;
pub mod storage;
pub mod storage_quotas;
pub mod threads;

// Re-export the shared RPC types/helpers at the crate root so feature
// crates import them as `openbot_core::Ctx`, `openbot_core::RpcError`, ...
pub use rpc_shared::*;
