# Handoff — branch `go` após as ondas 5–7 (2026-12-09)

Ponto de retomada para continuar do PC. As ondas 6/7 estão na árvore e o
gate `--full` fechou **verde** com dump real: **249 capabilities** anunciadas
(+`sync-v1` com bridge = 250), p9 **120/135 (88,9%)**, p10 **170/194
(87,6%)**. Os snapshots 228/243 abaixo ficam como histórico das auditorias
intermediárias; o estado atual é o gate verde.

- Branch: `go` (worktree PC); wave 5 commitada em `943ae44`, waves 6/7 no
  commit da frente
- Worktree: `~/Projetos/.wt/server-go` no celular; no PC
  `~/Projetos/OpenBot-Server-worktrees/go` (árvore Go em `go/`)
- Base shipped (rollback): branch `bun` @ `2db64f5`
- Pin dos contratos: fork `Deivisan/openbot` @ `5221b9a222` (clone local
  `~/Projetos/openbot-0850`, read-only)

## Estado medido

| Métrica | Valor |
|---|---|
| **Atual (waves 6/7, gate verde)** | **249** anunciadas sem conta (+1 só-bridge = 250); p9 **120/135 (88,9%)**, missing 15; p10 **170/194 (87,6%)**, missing 24 |
| Base commitada (`943ae44`, wave 5) | **211** anunciadas; p9 95/135; p10 138/194; gate verde naquela árvore |
| Snapshot audit_wave6 (histórico) | **228**; p9 109/135; p10 155/194 |
| Snapshot audit_wave7 (histórico) | **243**; p9 117/135; p10 166/194 |
| Inventário 287 codecs | wave-4: 155/58/74 → wave-6: **175/50/62** → wave-7: **184/47/56** (+7 ELECTRON-ONLY); zero regressões de anúncio |
| Gate (árvore atual) | **VERDE** — `./scripts/go-gate.sh --full`, dump real de 249 |
| Host idle (auditoria anterior) | ~30 MB RSS, ~0,1 s startup |

`-race` não roda no aparelho: ThreadSanitizer aborta com `unsupported VMA
range` (kernel/proot ARM64). É limitação de ambiente; os testes normais cobrem
a concorrência exercitada. No PC (linux/amd64) `-race` é possível, mas o gate
oficial continua sem ele.

### Gate atual — verde

`./scripts/go-gate.sh --full` fechou **verde** (gofmt limpo, vet limpo,
todos os pacotes ok, dump real de **249**). Os snapshots 228/243 foram
medições intermediárias de árvore móvel e ficam como histórico nas
auditorias `docs/lanes/audit_wave6.md` e `audit_wave7.md`.

Próximos alvos para 100%: produtores que faltam (media generator,
workflow media ×11, host destrutivo com decisão do dono, providers reais
sob o lock opencode-only, live-activity nativa, queue-hold sign-in,
memory/delta writers sem fonte) e smoke on-device dos overrides de
conector/browser.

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
orquestrador roda o gate completo e a régua nas duas máquinas. Lanes só
criam arquivos novos com prefixo único; arquivos compartilhados
(`daemon.go`, `turns.go`, `teamapi.go`, `routes.go`, `go.mod`) são do
orquestrador — a lane devolve as “linhas do coordenador” exatas em vez de
editar esses arquivos.

Gate em um comando (detecta PC/celular: `/sys/class/thermal` + `nproc ≤ 8`
⇒ phone `GOMAXPROCS=2` com `taskset -c 0-3`; senão PC `GOMAXPROCS=8`):
`scripts/go-gate.sh` (= `--fast`: `gofmt -l ./cmd ./internal` deve ser
vazio, `go mod verify`, `go vet ./...`, `go test ./... -count=1`) ou
`scripts/go-gate.sh --full` (acrescenta build do hostd com `-trimpath`,
`--dump-capabilities` com userData/workdir temporários e a régua
`scripts/go-capability-coverage.py`). O exit é não-zero no primeiro step
que falha — por isso, com gate vermelho, o dump do `--full` não existe e
qualquer medição é dump manual equivalente, rotulada como snapshot.

## Comandos para retomar (PC)

```sh
# PC
cd ~/Projetos/OpenBot-Server-worktrees/go
git fetch origin && git status -sb        # ATENÇÃO: hoje NÃO está limpo —
                                          # ondas 6/7 WIP não commitadas sobre
                                          # 943ae44 (wave 5). Não dar reset/checkout.

./scripts/go-gate.sh --full               # gofmt + vet + test + build + dump + régua
                                          # (esperado vermelho até zerar § Gate pendente)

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
`docs/lanes/`. Por camada:

- **Commitado (wave 5, `943ae44`):** 211 anunciadas com gate verde naquela
  árvore; detalhe em `docs/lanes/wave-2026-12-09e.md` (baseline 170 em
  `221cf93` → 211).
- **WIP ondas 6/7 (anunciado nos snapshots 228/243, ainda não commitado):**
  onda 6 (`docs/lanes/wave-2026-12-09f.md`, 20 lanes listadas) + fila onda 7;
  +15 caps novas entre wave-6 e wave-7 (`browser-control`, `email-files-v1`,
  `email-suggest-v1`, `feedback-withdraw-v1`, `mcp-access-v1`,
  `mcp-servers-v1`, `media-approval-choice-v1`, `routine-event-markers`,
  `routine-run-event-markers`, facets ui-block ×5, `whatsapp-working-message-v1`)
  — pelos relatórios das lanes, com produtor/attach real, mas **sem** o
  gate verde nem o commit que transformam isso em estado promovido.
  Verificação de qualidade honesto-vazia vs produtor real, linha a linha,
  não foi feita pelas auditorias e segue pendente antes do commit.

## Próxima onda (ordem das auditorias wave-6/7)

1. **Zerar o vermelho e committar a wave** — fonte única de stamp dos
   markers de rotina; seam Publisher para `agent-publish-v1` signed-in;
   gate `--full` verde com dump; dedup de attaches sobrepostos
   (`chat-history-v1`, `media-approval-choice-v1`, welcome/queue-welcome,
   `installed-skills`, `agent-usage-limit-v1` duplo) e scrub de
   comentários stale no `daemon.go` (ui-block, whatsapp, markers).
2. **Fiar producers prontos mas não chamados no daemon** — `channel-picture-v1`/
   `file-request-id-v1` (REF), live-activity (`live=false` no dump),
   workflow-presence hook, `routine-flow-stop` (Stopper).
3. **Produtores que não existem** (não é fiação; não anunciar sem fonte) —
   media generator/registry de workflows (11 MISSING), `context-usage-v1`
   (ACP não reporta), conversation-delta writer, `memory-changes-v1` writer,
   CentralAuth sites, NEAR wallet/payment, sender de `phone-feedback-v1`,
   produtor de `queue-hold*`, folders agent/channel.
4. **Decisão do dono** — host destrutivo/lifecycle (9 MISSING em admin/host:
   restart/update/release/owner-transfer/safe-mode/audit/member-update +
   hosted-sites) e providers/MCP reais vs lock gated opencode-only
   (28 PARTIAL/MISSING).
5. **Smoke on-device** para sair dos overrides PARTIAL do inventário:
   connectors/WhatsApp transport + working-message, browser-view stream,
   chat/context com sessão ACP longa viva.

## Regras que continuam valendo

- Capability só se anuncia com rota + produtor real + teste hermético.
- `git fetch` antes do push; push só da branch `go`.
- Não reiniciar o host Bun de produção nem tocar `~/.secrets/api.env`.
- Build/gate com `GOMAXPROCS=2 taskset -c 0-3` no aparelho; compilar na nuvem
  para o artefato do aparelho.
- Relatórios de lane em `docs/lanes/<prefixo>.md`; ondas em
  `docs/lanes/wave-2026-12-09e.md` (wave 5) / `wave-2026-12-09f.md`
  (onda 6 + fila onda 7); medições em `docs/lanes/audit_wave6.md` e
  `audit_wave7.md` (snapshot posterior, mesma árvore WIP).
- Número anunciado em dump com gate vermelho é snapshot, não promoção:
  só vira estado depois de gate `--full` verde + commit da wave.
