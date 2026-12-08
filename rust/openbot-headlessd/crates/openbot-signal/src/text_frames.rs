//! Convert `(kind, text)` frames to signal payloads.
//!
//! Extracted from `rpc.rs` in the 2026-12-08 crate split; it only touches
//! the signal `Payload` type, so it lives in `openbot-signal`.

pub fn text_frames(frames: Vec<(String, String)>) -> Vec<(String, crate::signal::Payload)> {
    frames
        .into_iter()
        .map(|(kind, text)| (kind, crate::signal::Payload::Text(text)))
        .collect()
}
