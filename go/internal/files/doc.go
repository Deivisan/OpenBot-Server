// Package files is the Go half of the OpenBot file-transfer producer.
//
// It ports Rust openbot-core/src/files.rs (branch `rust`): file transfers
// over the `files` data channel (openbot-team-v2-files) plus attachment
// drafts. The wire contract is docs/rust-remote-protocol.md §3.5: control
// frames are JSON text; chunks are raw binary.
//
// Binary chunk frame:
//
//	u8      version = 2
//	u8      transferId byte length
//	...     transferId (UTF-8)
//	u64 BE  byte offset within the file
//	...     payload bytes (non-empty)
//
// Uploads (phone -> host) are staged under <base>/file-transfers, verified
// by size and sha256 on file-complete, and either consumed as an attachment
// draft (SaveAttachment moves them under <base>/attachment-drafts/<id>/)
// or dropped by the 60 s idle sweep. Downloads (host -> phone) are served
// from the drafts: DownloadFrames builds the file-open + chunks +
// file-complete sequence and SendDownload pushes it through a Sender.
//
// The bridge delivers complete payloads on the files channel; Dispatch
// routes them: a string is a JSON control frame, a []byte is a binary
// chunk. The coordinator wires Dispatch into the bridge's files-channel
// handler and adapts Bridge.Send(peerID, ChannelFiles, data) to the
// Sender interface for downloads.
//
// Limits mirror the contracts package: 100 MiB per file, 250 MiB per
// transfer set, 60 KiB per download chunk, 255 bytes for name and mime
// type, 64 concurrent uploads.
//
// The Team API routes POST /v1/agent-threads/start-with-files and
// send-with-files (capability agent-thread-files-v1) take
// attachmentDraftIds: the drafts this package stages. DecodeStartWithFiles
// and DecodeSendWithFiles validate those requests per the pinned contract
// (packages/contracts/src/team-protocol/agent-thread-files-v1.ts). The
// routes stay honest 400 for the turn itself until agent-tasks start/send
// exist (they need the ACP client); this package is the binary-transfer
// producer those routes delegate to, not the turn.
package files
