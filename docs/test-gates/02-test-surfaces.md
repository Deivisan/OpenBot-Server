# Test gates — superfícies de teste (rascunho 02)

> Inventário feito por subagente em 2026-12-07 sobre o worktree do fork já sincronizado
> com `upstream/main`. Nenhum teste foi inventado: os nomes de script e os números de
> checks vêm do código. Complementa [`01-device-inventory.md`](01-device-inventory.md).

## 0. O achado que muda o desenho

**Os dois hosts não compartilham o contrato do socket.** O único contrato comum é
`/v1/status` + ciclo de vida.

| Superfície | Rust | Bun (ServerMode) |
|---|---|---|
| `/v1/status` | sim | sim |
| `/v1/health`, `/v1/metrics`, `/v1/models`, `/v1/model`, `/v1/chat`, `/v1/logs` | sim | **não** |
| `/v1/login/*`, `/v1/name`, `/v1/mobile-connect`, `/v1/logout` | **não** | sim |
| Team API HTTP em `127.0.0.1` | **não** | sim |
| WebRTC/Signal | **não** | sim |

Consequência: `tests/smoke.sh` do Rust não pode ser reaproveitado como está para o Bun;
um gate de status precisa separar "core comum", "extensões Rust" e "extensões Bun".

## 1. Inventário (o que já existe e não usa LLM)

### Repo A — `openbot-android-server`

| Harness | Cobre | LLM |
|---|---|---|
| `ci.yml` job `syntax` | shell `-n`, `module.prop`, painel auto-contido, assets, zip do módulo, pares PT/EN | não |
| `ci.yml` job `rust` | build x86, `smoke.sh`, `acp.sh`, build aarch64 + smoke sob qemu (best effort) | não |
| `tests/smoke.sh` | CLI, socket 600, pidfile, segundo daemon, status/health/metrics/models, chat 502, SIGTERM | não |
| `tests/acp.sh` + `fake-agent.py` | request agente→cliente respondido, id colidente, thought filtrado, stopReason | não |
| `tests/e2e-agent.sh` | turno real, turnos paralelos, recuperação, RSS | **sim** |
| `bun/openbot-headless` | ciclo de vida, pidfile, flock, status cache/stale, métricas | não (fora do CI) |
| `module/bin/openbotctl` | fallback sem chroot, getprop, bateria, `--bg` | não (Android) |

### Repo B — fork `headless-server-mode-0850`

| Harness | Cobre | LLM |
|---|---|---|
| `quality-gates.ts` | 12 gates: pin do Bun, 8 módulos reais, cipher, restore, boot, paridade, latência, segunda instância, SIGTERM, adapters, credenciais, tabelas | não |
| `webrtc-bridge-check.ts` | bridge werift: Signal fake, hello/ready/peer-ready, 4 canais, framing, 200 KB | não |
| `headless-remote-host-check.ts` | `HeadlessRemoteHost` + gateway reais, register/ticket/hello/ready/reconnect | não |
| `team-api-routes-e2e.ts` | **921 checks**, TeamApiServer real em loopback, TeamStore/DB reais | não |
| `mobile-native-team-transport-e2e.ts` | **transporte real do app** (`native-team-transport.ts`), `libdatachannel`, Signal local, TeamApiServer+host peer; connect/agents/stream/reconnect/refresh/close | não |
| `signal-security-e2e.ts` / `signal-cross-home-e2e.ts` | Signal real local, TURN UDP fake, go-away, resume, cross-home | não |
| `free-model-turn.ts` | turno real do `main.ts` com o modelo free | **sim** |
| `team-api-routes-e2e.ts` (wiring) | passa **mais** dependências do que o `main.ts` headless injeta | não |

Estado: rodados localmente após o sync de 2026-12-07 — `quality-gates` 12/12,
`webrtc-bridge-check` PASS, `headless-remote-host-check` PASS, `team-api-routes` 921
checks, `mobile-native` 7 steps.

**Nenhum deles (exceto `mobile-native` por acidente de lane) rodava no CI do fork.**
Corrigido com `.github/workflows/headless.yml` (commit `be29084afa`).

## 2. Fronteira x86_64 × Android ARM

Roda no PC: Rust (build/testes), Bun headless + 12 gates, Team API, Signal local, WebRTC
com `node-datachannel`, fakes de ACP, opencode real + modelo fake local.

Exige aparelho: `openbotctl` (`getprop`, bateria, thermal), controller (chroot,
`runuser`, tmpfs), `service.sh`/watchdog/SELinux, WebUI (bridge KSU), métricas reais
(zram, LMK), `react-native-webrtc`/Hermes, rede móvel.

`qemu-aarch64` prova ABI/binário e contrato de socket — **não** prova `/proc` do Android,
chroot, toybox, bateria, LMK.

## 3. Gates por camada e o que falta

| Camada | Existe | Falta |
|---|---|---|
| (a) control socket + status | smoke (Rust), gates 5–9 (Bun) | schema canônico compartilhado; negativos (404/405/400); controller (`status --json` uma linha, escape de `=`, `stale`); divergência de `memory_level` e de `server` |
| (b) ACP fake | `acp.sh` + `fake-agent.py` (Rust); 52 fakes no fork | modos do fake (2 modelos, permission reject, crash, linha inválida, stall); turno determinístico no Bun via opencode real + endpoint OpenAI fake local |
| (c) Team API | 921 checks no e2e grande | subconjunto real do app contra o **wiring do `main.ts`**; snapshot de capabilities; `/v1/browser/*` 200 vazio |
| (d) WebRTC loopback | bridge isolada; remote-host isolado; mobile-native | **host + cliente + Team API + Signal local juntos**; TURN relay real; `resumed`; desktop não fatal; backpressure |
| (e) Signal fake | 4+ harnesses, cada um com seu `Bun.serve` | extrair `signal-fake.ts` com cenários (`host-waiting`, `go-away`, `sessions-ended`, `turn-refresh`, códigos de erro) |
| (f) painel | CI só olha "auto-contido" | sintaxe do JS, IDs do DOM, i18n completo, contrato de campos, estados (online/starting/offline/stale), proibição de `innerHTML` |
| (g) aparelho | nada | `module/bin/selftest.sh` + wrapper `adb` (ver `01-device-inventory.md`) |

## 4. App Android sem LLM

O melhor caminho já existe: `bun run test:mobile-native-transport` — transporte real do
app, `libdatachannel`, Signal stand-in local, Team API + host peer reais, eventos
sintéticos. Declara explicitamente o que **não** verifica: `react-native-webrtc`/Hermes,
conta e Signal de produção, upload/download, browser view, remote desktop, estado React.

Para o app real contra host local: account fake
(`apps/auth-api/scripts/mobile-connected-devices-server.ts`) + Signal local
(`signal-security-e2e.ts`) + `adb reverse`; e um turno sem LLM com opencode real +
`opencode-agent-harness.ts` (endpoint OpenAI fake em `127.0.0.1`).

**Mobile Connect está quebrado no headless**: `getMobileConnectHost` retorna `null` e
`isPublishedHost` exige `ws/wss`, mas o host reporta `http://localhost` (ver §6.10).

## 5. Prioridade

| Fase | Item | Esforço |
|---|---|---|
| P0 | job de CI com os gates herméticos (feito) + `scripts/verify-headless.sh` no repo A + rodar `mobile-native` e `team-api-routes` no PR | S |
| P0 | typecheck do pacote `server-headless` (hoje 41 erros; a maioria em Effect/werift e `src/backend` por causa do stub do Electron) | M |
| P1 | `status-contract` compartilhado + `panel-contract` | M |
| P1 | `signal-fake.ts` + conformance (`resumed`, `go-away`, `turn-refresh`) e implementar `turn-refresh` no bridge | M |
| P2 | `team-loopback-check` (host+cliente+Team API+Signal+TURN) | L |
| P2 | `fake-model-turn` no Bun e `team-api-headless-check` | L |
| P3 | `selftest.sh` no aparelho + integração com app real via `adb reverse` | L |

## 6. Evidências que justificam os gates

1. Bun não tem `/v1/chat` no socket (`server-mode.ts` roteia só status/login/name/
   mobile-connect/logout).
2. Rust não emite `remote_signal/remote_peers/threads/cpu_pct/host_rss_mb` — o painel só
   os vê porque o controller faz merge.
3. `server=online` no Rust é constante; no Bun reflete a fase.
4. `memory_level` usa fórmulas diferentes (`monitor.rs` × `main.ts`).
5. `quality-gates.ts` não estava no CI; o pacote não estava em nenhum `tsconfig`.
6. `mobile-native` declara o que não cobre (ver §4).
7. O e2e de rotas injeta muito mais que o `main.ts`: 921 checks verdes não provam o host.
8. `headless-webrtc-bridge.ts` não trata `turn-refresh` (o cliente envia).
9. `permission_denied` é terminal no bridge; a auditoria diz que, para host, é relay
   velho.
10. Mobile Connect: `apiUrl` `http://` + `isPublishedHost` exigindo `ws/wss`.
11. `docs/measured.md` é medição manual; `selftest.sh` fecha a reprodutibilidade.
