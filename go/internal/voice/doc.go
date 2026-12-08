// Package voice is the Go host's voice surface (P3 item 5, Server #16):
// transcription (Groq batch + ElevenLabs Scribe realtime) and cloud
// speech/TTS (ElevenLabs), plus the local speech adapter that honestly
// reports runtime-unavailable.
//
// Sources of truth (see docs/go-migration-prompt.md, P3 item 5):
//   - Bun reference: packages/server-headless/src/headless-voice-host.ts
//     and the wiring in packages/server-headless/src/main.ts (fork, pin
//     e65d5921e7). The transcription route is POST /v1/voice/transcribe
//     (capability voice-transcription-v1,
//     packages/contracts/src/team-protocol/voice-transcription-v1.ts).
//   - Groq batch: src/main/voice-transcription-service.ts
//     (GROQ_API_ADDRESS, GROQ_MODELS) + src/main/voice-server-service.ts
//     (transcribeRecording: multipart file/model/response_format/language).
//   - ElevenLabs Scribe realtime: src/main/voice-cloud-stream.ts
//     (ScribeRealtimeSession, SCRIBE_REALTIME_URL, timeouts, failure
//     categories, segment joining).
//   - Cloud TTS: src/main/voice-cloud-speech.ts (speakInCloud, ElevenLabs
//     models/voices, 24 kHz PCM out).
//   - Key stores: src/main/voice-api-key-store.ts — the file is JSON
//     {version: 1, key: <base64 of the obk1 envelope>} (groq-api-key.json,
//     voice-api-key.json under userData); read through internal/store.
//   - Local engines: src/main/voice-model-service.ts (phases
//     missing/downloading/ready/error) and the sherpa-onnx model tables in
//     packages/contracts/src/speech-models.ts. The Go host ships no
//     sherpa-onnx addon, so every local model honestly reports
//     runtime-unavailable — the Bun host answers the same without the
//     addon (headless-voice-host.ts).
//
// Honest-unavailable rules (brief decision 6 — capability only with a
// real producer):
//   - No model configured -> not-set-up. Groq model without a key ->
//     key-required. Local model -> runtime-unavailable (no addon here).
//     The Bun "preparing" path (background model download) does not exist
//     in Go: there is no model downloader, so a local model is refused
//     directly instead of pretending a download is running.
//   - TTS is served by SpeechService (speak) plus the team-API route
//     POST /v1/voice/speak (teamapi.WithSpeech): the route is defined
//     by the Go host API because the pin has no speech/TTS contract
//     or route (grep speech in packages/contracts/src/team-protocol/
//     is empty) and the app does not consume it yet, so no capability
//     is announced for it. The cloud path renders through the
//     ElevenLabs adapter; the local path honestly reports
//     runtime-unavailable.
//   - Live voice is the Codex relay in livevoice.go (P3 addendum item
//     5, Server #23): one `codex app-server` process per session,
//     thread/realtime/* with the phone's SDP, transcript deltas, and
//     the ask_agent bridge to the opencode agent. Codex is voice-only
//     here — never an agent/chat provider. The routes stay honest-400
//     and live-voice-v1 unannounced until LiveVoice.Ready reports a
//     signed-in ChatGPT account (see Router.WithLiveVoice).
//   - Voice-server remote dictation is unwired (no settings surface
//     here) — same as the Bun host.
//
// This package is stdlib only. It imports internal/store only for the
// obk1 key stores; it never touches the SQLite database.
package voice
