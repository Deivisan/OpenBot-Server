#![recursion_limit = "256"]

/// RPC dispatcher and HTTP surface for the OpenBot headless host.
pub mod limits;
pub mod procs;
pub mod rpc;

/// HTTP-surface tests for openbot-core modules, moved here from
/// openbot-core (dev-dep cycle); see the file header.
#[cfg(test)]
mod core_http_tests;
