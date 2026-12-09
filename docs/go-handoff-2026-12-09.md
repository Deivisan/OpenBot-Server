# Handoff — branch `go` após a onda 2 (2026-12-09)

Ponto de retomada para continuar do PC. Tudo abaixo está commitado e pushado.

- Branch: `go` @ `3aee882` (= `origin/go`)
- Worktree: `~/Projetos/.wt/server-go` no celular; no PC
  `~/Projetos/OpenBot-Server-worktrees/go` (árvore Go em `go/`)
- Base shipped (rollback): branch `bun` @ `2db64f5`
- Pin dos contratos: fork `Deivisan/openbot` @ `5221b9a222` (clone local
  `~/Projetos/openbot-0850`, read-only)

## Estado medido

| Métrica | Valor |
|---|---|
| Capabilities anunciadas (sem conta / com ponte) | **170 / 171** (após onda 3) |
| Régua do dono, protocolo 9 (celular) | **84/135 (62,2%)**, faltam 51 |
| Régua do dono, protocolo 10 | **123/194 (63,4%)**, faltam 71 |
| Inventário 287 codecs | **DONE 134 · PARTIAL 49 · MISSING 104** (onda 3 em `docs/lanes/wave-2026-12-09d.md`) |
| Gate | `gofmt` limpo, `go vet ./...` limpo, `go test ./...` 30 pacotes ok |
| Host idle (auditoria anterior) | ~30 MB RSS, ~0,1 s startup |

`-race` não roda no aparelho: ThreadSanitizer aborta com `unsupported VMA
range` (kernel/proot ARM64). É limitação de ambiente; os testes normais cobrem
a concorrência exercitada. No PC (linux/amd64) `-race` é possível, mas o gate
oficial continua sem ele.

## Checkpoint PC (2026-12-09)

O PC foi validado para a frente Go e passou a ser o ambiente de paralelismo:

| Item | Valor medido |
|---|---|
| Máquina | 16 cores, 30 GB RAM, `/home` ~84 GB livres |
| Go | 1.27.4-X:nodwarf5 linux/amd64, `CGO_ENABLED=1` |
| Apoio | Python 3.14.10, git 2.56.1, jq 1.8.2, sqlite3 3.54.1, curl 8.23.0, protoc |
| Módulos | `go mod verify` ok, cache ~529 MB, build/teste offline ok |
| Lint extra | `golangci-lint`/`staticcheck` ausentes; não fazem parte do gate |
| Worktree | `~/Projetos/OpenBot-Server-worktrees/go` |
| Fork Bun | `~/Projetos/openbot-0850` @ `5221b9a` (shallow, 392 MB) |
| Skills | 46 `golang-*` em `~/.config/opencode/skills` |

**Contrato adaptado por máquina:** no PC, até **10 lanes simultâneas** com
reposição de fila; a lane pode `gofmt`, `go vet` e `go test` focados na própria
package (`GOMAXPROCS=4`) e corrigir o que quebrou. No celular, 4 lanes no
máximo, write-only, `GOMAXPROCS=2 taskset -c 0-3` e gate térmico. O
orquestrador roda o gate completo e a régua nas duas máquinas.

Gate em um comando (detecta PC/celular): `scripts/go-gate.sh` (rápido) ou
`scripts/go-gate.sh --full` (inclui build do hostd, dump e cobertura).

## Comandos para retomar (PC)

```sh
# PC
cd ~/Projetos/OpenBot-Server-worktrees/go
git fetch origin && git status -sb        # deve estar limpo em go/origin

./scripts/go-gate.sh --full               # gofmt + vet + test + régua

# equivalente manual (celular: GOMAXPROCS=2 taskset -c 0-3)
cd go
gofmt -l ./cmd ./internal
GOMAXPROCS=8 go vet ./...
GOMAXPROCS=8 go test ./... -count=1

# medição da régua (userData descartável, não toca produção)
GOMAXPROCS=8 go build -trimpath -o /tmp/opencode/go-hostd ./cmd/openbot-go-hostd
D=$(mktemp -d); OPENBOT_HEADLESS_USER_DATA=$D OPENBOT_HEADLESS_WORKDIR=$(mktemp -d) \
  /tmp/opencode/go-hostd --dump-capabilities > /tmp/opencode/caps.txt
cd .. && python3 scripts/go-capability-coverage.py /tmp/opencode/caps.txt
```

O dump usa o wiring real do daemon; `agent-analytics`/`host-analytics` só
aparecem contra um DB que carregue o schema v15 do Bun (o `mktemp -d` não
tem, então eles entram como missing — é o gate honesto, não regressão).

## O que está fechado

Ver `docs/go-migration-prompt.md` (entradas 2026-12-09) e os relatórios em
`docs/lanes/`. Resumo das duas ondas: 39 capabilities novas com produtor real
e teste hermético (baseline de conversa/anexos, canais+queue window, usage
com reader OpenCode Go, ui-blocks a partir do tool call ACP, rotinas
quiet/thread-turn, model-switch, library-folders events, server-recap,
sidebar-layout, agent waits/voices/voice-model, analytics com schema Bun).

## Próxima onda (candidatos, ordem sugerida)

1. **password-managers-v1 / onepassword-connector-v1 / bitwarden-connector-v1**
   (3) — Bun tem serviço real (Proton Pass CLI, 1Password, Bitwarden); no Go
   o vault só responde manager desconectado. Exige driver + store cifrado.
2. **discord-access-v1 + whatsapp-agent-connector-v1 + whatsapp-status-reactions-v1
   + whatsapp-working-message-v1** (4) — o engine WhatsApp já persiste as duas
   preferências seladas, mas falta o consumidor (status post/reação); Discord
   access precisa de `DiscordCall` + store de roles.
3. **ui-block facets** (5: vault/health/location/auto-answer/preview-edit) —
   a projeção por claim existe; falta o consumidor de resposta
   (`respond-and-save`, timers, aplicação de edit) e as ui-tools no MCP bridge.
4. **context-usage-v1 + openbot-credits-events-v1** — falta emissor de
   `runtime-snapshot`/`usage-changed`; o reader de usage já existe.
5. **prompts/chat-history**: `prompt-detail`/`prompt-multi-select` e
   `context-compact/reset` dependem do ACP carregar detail e compactação (o
   opencode é handoff: compactar = rotacionar sessão de provider). `chat-history`
   depende do seam de contexto.
6. **markers sem produtor** (`opencode`, `local-providers*`, `open-providers`,
   `routine-event-markers`, `hosted-site-event-markers`, `near-payment`,
   `reasoning-efforts`, `workflows-media-*`) — só anunciar quando houver fonte;
   hoje ficam como extras honestos.
7. **queue-hold / agent-welcome / member-leave** — dependem de lifecycle
   (restart/sign-in de provider) e do caller de criação de agente (não existe
   `INSERT projection_agents` no Go).

## Regras que continuam valendo

- Capability só se anuncia com rota + produtor real + teste hermético.
- `git fetch` antes do push; push só da branch `go`.
- Não reiniciar o host Bun de produção nem tocar `~/.secrets/api.env`.
- Build/gate com `GOMAXPROCS=2 taskset -c 0-3` no aparelho; compilar na nuvem
  para o artefato do aparelho.
- Relatórios de lane em `docs/lanes/<prefixo>.md`; onda atual em
  `docs/lanes/wave-2026-12-09c.md`.
