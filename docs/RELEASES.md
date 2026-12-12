# Releases — three hosts, three releases

OpenBot-Server ships **one host per release**. The Releases page is kept to exactly
**three pinned releases** — one per host implementation — each with its binaries and a
short, honest description. Everything else was consolidated into these three.

> **Self-hosted.** Every release here runs the OpenBot server **locally on your own
> hardware** (phone, PC, container). There is no hosted or cloud service involved; your
> device is the server and your data stays on it.

| Release | Tag | Host | State | Artifacts |
|---|---|---|---|---|
| **Bun** | `v0.1.0-bun` | `bun` branch + fork pin | **Reference + rollback** (consolidated wave2) | KernelSU module `.zip` + controller `.tar.gz` |
| **Go** | `v0.3-go` | `go` branch | **Primary host** — the server | `openbot-go-hostd-v0.3-linux-{arm64,amd64}` + `sha256sums.txt` |
| **Rust** | `v0.0.4-rust` | `rust` branch | **Archived blueprint** — *half Bun surface, Rust implementation* | Archives unchanged (host + controller) |

## Hosts

- **Bun** — the shipped headless host (`packages/server-headless` in the pinned fork
  `Deivisan/openbot`, branch `headless-server-mode-0850`). The release attaches the
  on-device KernelSU module and the lifecycle controller; the host itself is installed from
  the fork at the pin. Idle host ≈ **236 MB**.
- **Go** — the successor host, a single static binary. It speaks the same control socket,
  Team API, Signal/WebRTC and ACP contracts and serves the real `openbot.db`. Idle
  **23–28 MB RSS** on the phone (39.7 MB PSS on the PC), cold start **53 ms** on the PC and
  **58–62 ms** on the device. Benchmarks:
  [`benchmarks-pc-2026-12-09.md`](benchmarks-pc-2026-12-09.md); device validation:
  [`go-validation-2026-12-09-device.md`](go-validation-2026-12-09-device.md).
- **Rust** — archived intermediate. It reached roughly **half** of the Bun host's surface in
  Rust (host + controller, local control socket, ACP), then was superseded by Go. Kept
  **exactly as published** for reference and rollback; not production.

## Version rules

1. **One version constant per artifact.** The Go host stamp lives in `go/VERSION`
   (`0.3`); CI and `scripts/go-phone-build.sh` inject it with
   `-ldflags "-X main.version=…"`, and `OPENBOT_HEADLESS_VERSION` still overrides it at
   runtime. The release tag must be `v<go/VERSION>-go` (asserted by the workflow).
2. **The status says who answered.** `/v1/status` carries `version` and, for Go,
   `host_impl=go`.
3. **No tag without a green gate.** A release only exists after the PC gate
   (`scripts/go-gate.sh --full` for Go, `scripts/verify-headless.sh --fork` for Bun) is
   green and the device report is attached.
4. **A capability is only advertised when a real producer exists.** Otherwise the host
   answers honestly (400/404/empty) and the parity inventory records it.

## Building the artifacts

```sh
# Go — both targets, static, stripped (CI does this on every push to `go`)
cd go
version=$(cat VERSION)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
  -ldflags "-s -w -X main.version=$version" \
  -o "openbot-go-hostd-v${version}-linux-arm64" ./cmd/openbot-go-hostd
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=$version" \
  -o "openbot-go-hostd-v${version}-linux-amd64" ./cmd/openbot-go-hostd

# Bun — module zip (module.prop at the zip root) + controller tarball
(cd module && zip -r ../OpenBot-Server-0.1.zip . -x '.*')
# controller tarball: openbot-headless-0.1/{install.sh,bin/openbot-headless,etc/…,VERSION}
```

## Install (Go, phone)

```sh
# copy openbot-go-hostd-v0.3-linux-arm64 into the Arch chroot
cp openbot-go-hostd-v0.3-linux-arm64 /data/arch/usr/local/bin/openbot-go-hostd
chmod 755 /data/arch/usr/local/bin/openbot-go-hostd
openbot-host-mode go          # switch the controller to the Go host
openbot-headless status --json
curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/status
# rollback: openbot-host-mode bun
```

There is **no auto-update**; deployment is manual. Production execution is authorized by the owner (2026-12-12): deploy, restart, host switch and sending messages via the official app may run on the production device — do not treat production as read-only. Scope decisions and the device runbook:
[`go-scope-and-phone-2026-12-09.md`](go-scope-and-phone-2026-12-09.md).
