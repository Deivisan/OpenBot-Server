// Package voicecheck is the hermetic check for the voice surface (P3
// item 5, Server #16), the Go equivalent of
// packages/server-headless/scripts/voice-check.ts (fork pin e65d5921e7).
//
// The Bun check wires the real services behind the real TeamApiServer
// on scratch userData. The Go Team API is not wired yet, so this check
// exercises the real voice Service and clients in-process, with
// httptest servers and a fake realtime socket standing in for Groq,
// ElevenLabs and the Scribe stream: no network, no API keys, no model
// files, no sherpa-onnx addon.
//
// What it proves:
//  1. No model configured refuses with the named not-set-up error
//     (409), never a bare 500.
//  2. Every local model refuses with the named runtime-unavailable
//     error (409); an unknown model refuses with model-unavailable.
//  3. A Groq model without a key refuses naming the missing Groq key.
//  4. Groq batch transcription against a mock server: the multipart
//     shape (audio/wav file, model, response_format, language only
//     when not automatic), the 44-byte WAV header strip, trimmed
//     text, and the error mapping (401 key-rejected, 429
//     rate-limited, 5xx provider-failed, unreachable).
//  5. The ElevenLabs TTS adapter (adapter only — no team-API route
//     consumes it yet): raw PCM and JSON-audio answers, voice/model
//     validation, and the error mapping; the local speech adapter
//     always refuses runtime-unavailable.
//  6. The Scribe realtime session against a fake socket: ready,
//     partial/committed join, finish, cancel, failure on an unknown
//     server message; the key is required before any dial, and a 401
//     handshake maps to key-rejected through the real DialWS.
//  7. The API key stores round-trip (sealed with the obk1 file key)
//     and a missing/corrupt key file means "no key", never a boot
//     failure.
package voicecheck
