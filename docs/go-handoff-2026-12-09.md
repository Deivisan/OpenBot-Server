# Handoff — branch `go` após as ondas 5–8 (2026-12-09)

> **Status compacto:** [`go-status-2026-12-09.md`](go-status-2026-12-09.md).
> **Escopo e execução no celular:** decisões do dono (sem gerador de mídia, browser/sites/wallet/phone fora de escopo, sem auto-update) e runbook no celular em [`go-scope-and-phone-2026-12-09.md`](go-scope-and-phone-2026-12-09.md).

Ponto de retomada para continuar do PC. As ondas 6/7 foram commitadas
(`57e9dcc`/`de68bd6`) e pushadas em `a794947` (`HEAD == origin/go`); a onda 8
(`docs/lanes/wave-2026-12-09g.md`, 10 lanes sobre `a794947`) está em curso
sobre essa base. O gate `--full` fechou **verde** na medição da lane
`gate_verify` (2026-12-09T16:00:24-03:00) com dump real: **256 capabilities**
anunciadas (+1 bridge-only, +2 absent markers no log do gate), p9
**124/135 (91,9%)**, missing 11; p10 **177/194 (91,2%)**, missing 17; extras
82. Com conta signed-in são **266** (`account_caps_proof`). Os snapshots 228/243/249/250 abaixo ficam como histórico das auditorias
intermediárias. Ressalva: o HEAD commitado dizia "249 capabilities green"
(`a794947`) e o dump de 250 (gate-wave7c, 15:58 -03:00) já era pós-close; os
253 do `gate_verify` foram medidos sobre a árvore **com WIP de lanes irmãs da
onda 8 em voo** — o verde vale para a árvore no momento da execução, e o
orquestrador deve re-rodar o gate sobre a árvore final antes de commitar esse
WIP (ver `docs/lanes/gate_verify.md`).
- Worktree: `~/Projetos/.wt/server-go` no celular; no PC
  `~/Projetos/OpenBot-Server-worktrees/go` (árvore Go em `go/`)
- Base shipped (rollback): branch `bun` @ `2db64f5`
- Pin dos contratos: fork `Deivisan/openbot` @ `5221b9a222` (clone local
  `~/Projetos/openbot-0850`, read-only)

## Estado medido

| Métrica | Valor |
|---|---|
| **Atual (onda 8, `gate_verify`, gate verde)** | **253** anunciadas sem conta (+1 bridge-only, +2 absent markers); p9 **121/135 (89,6%)**, missing 14; p10 **174/194 (89,7%)**, missing 20; extras 82 |
| Commitado e pushado (`a794947`, ondas 6/7) | **249** anunciadas no commit; dump pós-close gate-wave7c = **250** (+`queue-hold-v1`); p9 120/135 (88,9%), missing 15; p10 171/194 (88,1%), missing 23 (22 server-mode) |
| Base commitada (`943ae44`, wave 5) | **211** anunciadas; p9 95/135; p10 138/194; gate verde naquela árvore |
| Snapshot audit_wave6 (histórico) | **228**; p9 109/135; p10 155/194 |
| Snapshot audit_wave7 (histórico) | **243**; p9 117/135; p10 166/194 |
| Inventário 287 codecs | wave-4: 155/58/74 → wave-6: **175/50/62** → wave-7: **184/47/56** → medição 250: **190/51/46** (+7 ELECTRON-ONLY, `docs/lanes/inventory_250.md`); zero regressões de anúncio. Re-medição do inventário sobre o dump 253 ainda pendente do commit da onda 8 |
| Gate (árvore medida por `gate_verify`) | **VERDE** — `./scripts/go-gate.sh --full` em 2026-12-09T16:00:24-03:00, 1ª execução, exit 0; dump real de 253 (árvore com WIP da onda 8 — re-rodar antes do commit, ver ressalva acima) |
| Host idle (auditoria anterior) | ~30 MB RSS, ~0,1 s startup |

`-race` não roda no aparelho: ThreadSanitizer aborta com `unsupported VMA
range` (kernel/proot ARM64). É limitação de ambiente; os testes normais cobrem
a concorrência exercitada. No PC (linux/amd64) `-race` é possível, mas o gate
oficial continua sem ele.

### Gate atual — verde

`./scripts/go-gate.sh --full` fechou **verde na 1ª execução** na medição de
`gate_verify` (2026-12-09T16:00:24-03:00 → 16:00:55-03:00): host=pc
(`nproc=16`, `GOMAXPROCS=8`), `gofmt -l` vazio, `go mod verify` ok,
`go vet ./...` ok, `go test ./... -count=1` ok (**30 pacotes `ok`, 0
`FAIL`**, 1 pacote sem testes: `cmd/openbot-go-hostd`), build do hostd ok,
capability dump ok (253 linhas em `caps.txt`), parity coverage ok:
p9 121/135 (89,6%), missing 14; p10 174/194 (89,7%), missing 20; extras 82
(saída literal em `docs/lanes/gate_verify.md`). Os snapshots 228/243/249/250
foram medições intermediárias de árvore móvel e ficam como histórico nas
auditorias `docs/lanes/audit_wave6.md`, `audit_wave7.md` e no dump
gate-wave7c (`docs/lanes/inventory_250.md`).

Próximos alvos para 100%: os 20 missing do p10 abaixo (produtores que faltam,
não fiação trivial), o commit da onda 8 após gate fresco sobre a árvore
final, e smoke on-device dos overrides de conector/browser.

### Missing restantes (p10: 20; p9: 14)

Lista literal da régua no gate `gate_verify`: `agent-analytics`,
`agent-error-link-v1`, `agent-publish-v1`, `browser-secret-vault-v1`,
`browser-vault-skip-v1`, `context-usage-v1`, `conversation-delta-item-type-v1`,
`host-analytics`, `hosted-site-event-markers`, `near-payment-v1`,
`openbot-credits-events-v1`, `phone-feedback-v1`, `queue-hold-sign-in-v1`,
`remote-desktop`, `setting-link-markers-v1`, `video-generation-v1`,
`workflows-media-account-v1`, `workflows-media-clips-v1`,
`workflows-media-size-v1`, `workflows-media-transparent-v1`.
São honestos — **nenhum dos 20 anuncia sem fonte** (regra do repo); a régua
conta 20, mas **19 são server-mode** e 1 é ELECTRON-ONLY (abaixo):

- **Produtor/fonte ausente (14):**
  - schema v15 não satisfeito sob as condições do dump (DB descartável sem
    v15): `agent-analytics`, `host-analytics` (inventário §4/§10.8; lane
    `analytics_schema` da onda 8 trabalha as migrations v8..v15).
  - seam/fonte ACP não suprida: `agent-error-link-v1` (`ErrorLinkSource`
    ninguém supre; fonte Codex-only), `context-usage-v1` (ACP não reporta
    token usage — projeção pura em `teamapi/usage_ext.go`), `openbot-credits-events-v1`
    (sem accounting ACP de créditos), `queue-hold-sign-in-v1` (cliente ACP
    não expõe sinal de auth; o irmão `queue-hold-v1` já anuncia pelo
    produtor provider-restart).
  - `agent-publish-v1`: seam `Publisher` ausente (signed-in marketplace);
    rota servida, capability não anunciada (PARTIAL no inventário).
  - browser vault **não** é ELECTRON-ONLY (Bun headless passa `vault`; é
    escopo server-mode): `browser-secret-vault-v1` (sem pending-secret
    registry seam), `browser-vault-skip-v1` (projeção pronta declarada não
    anunciada; ativação exige o produtor de takeover).
  - `conversation-delta-item-type-v1`: emitter/projetor prontos, mas a
    ativação exige a fonte de streaming de turns (Lote C) com
    messageId/createdAt/itemType/revision — anunciar antes inventaria
    identidade de mensagem.
  - markers sem produtor: `setting-link-markers-v1`, `hosted-site-event-markers`
    (cliente CentralAuth sem método de sites autorizado / produtor desktop),
    `phone-feedback-v1` (sem sender), `near-payment-v1` (sem serviço
    wallet/payment NEAR).
- **Media generator/gateway ausente (5):** `video-generation-v1`,
  `workflows-media-account-v1`, `workflows-media-clips-v1`,
  `workflows-media-size-v1`, `workflows-media-transparent-v1` — nenhum
  media generator/registry produtor existe; os seams `wf_media` seguem nil
  e `media_tail` declara sem anunciar (inventário §10.1; lane
  `media_gateway` da onda 8 é o adaptador HTTP em curso). Só
  `workflows-media-v1` (keep-picture) anuncia hoje.
- **ELECTRON-ONLY (1):** `remote-desktop` — Sunshine (captura KMS/X11/Wayland)
  é vendorizado pelo app desktop; o Bun headless nunca passa a opção
  `remoteScreen`. Facility de desktop: não é missing de server-mode
  (inventário §7) — por isso o missing server-mode efetivo é 19, não 20.
- **Decisão do dono: nenhum dos 20.** As decisões do dono registradas no
  inventário (§10.2 host destrutivo/lifecycle; par live-voice PARTIAL
  honest-400 owner-declined, §12) **não** estão nesta lista da régua p10 —
  não confundir ausência de produtor com bloqueio por decisão.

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
git fetch origin && git status -sb        # ondas 6/7 commitadas e pushadas em
                                          # a794947; a árvore pode ter WIP da onda 8
                                          # em voo — não dar reset/checkout.

./scripts/go-gate.sh --full               # gofmt + vet + test + build + dump + régua
                                          # (verde na medição gate_verify; re-rodar
                                          # sobre a árvore final antes do commit)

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
- **Commitado e pushado (ondas 6/7, `57e9dcc`/`de68bd6`/`a794947`):** HEAD
  descrito como "249 capabilities green" (`a794947`); dump pós-close
  gate-wave7c = 250 (único delta vs 249 = `queue-hold-v1`, produtor
  provider-restart, commitado em `de68bd6`); detalhe em
  `docs/lanes/wave-2026-12-09f.md`, `docs/lanes/audit_wave6.md`,
  `audit_wave7.md` e `docs/lanes/inventory_250.md` (inventário 287 re-medido
  no dump 250: DONE 190 · PARTIAL 51 · MISSING 46).
- **Onda 8 em curso (sobre `a794947`, ainda não commitada):**
  `docs/lanes/wave-2026-12-09g.md` (10 lanes: agent-events/context-usage/
  conversation-delta/setting-link/analytics-schema/media-gateway/dedup/
  gate-verify/docs-progress/inventory-250). A medição `gate_verify` (253
  anunciadas, gate verde) foi feita sobre a árvore com WIP dessas lanes em
  voo; a promoção a estado commitado exige gate fresco do orquestrador sobre
  a árvore final + commit (regra ao fim deste arquivo).

## Próxima onda (ordem das auditorias wave-6/7)

1. **Committar a onda 8** — gate `--full` fresco do orquestrador sobre a
   árvore final (a medição 253 do `gate_verify` foi sobre WIP em voo),
   re-medição do inventário 287 sobre esse dump e commit/push da branch
   `go`. Pendências que as auditorias wave-6/7 já pediram e seguem na fila:
   fonte única de stamp dos markers de rotina; seam Publisher para
   `agent-publish-v1` signed-in; dedup de attaches sobrepostos
   (`chat-history-v1`, `media-approval-choice-v1`, welcome/queue-welcome,
   `installed-skills`, `agent-usage-limit-v1` duplo) e scrub de
   comentários stale no `daemon.go` (ui-block, whatsapp, markers).
2. **Fiar producers prontos mas não chamados no daemon** — `channel-picture-v1`/
   `file-request-id-v1` (REF), live-activity (`live=false` no dump),
   workflow-presence hook, `routine-flow-stop` (Stopper).
3. **Produtores que não existem** (não é fiação; não anunciar sem fonte) —
   é o grosso dos 19 missing server-mode do p10 listados acima: media
   generator/registry de workflows, `context-usage-v1` (ACP não reporta),
   fonte de streaming de conversation-delta, CentralAuth sites, NEAR
   wallet/payment, sender de `phone-feedback-v1`, sinal de auth ACP para
   `queue-hold-sign-in-v1` (o irmão `queue-hold-v1` já anuncia), folders
   agent/channel.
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
  (onda 6 + fila onda 7) / `wave-2026-12-09g.md` (onda 8); medições em
  `docs/lanes/audit_wave6.md`, `audit_wave7.md`, `inventory_250.md` (dump
  250) e `gate_verify.md` (dump 253, gate verde sobre WIP da onda 8).
- Número de dump com gate vermelho é snapshot, não promoção; e dump com
  gate verde sobre árvore WIP de lanes irmãs (caso dos 253) só vira estado
  promovido depois de gate `--full` fresco sobre a árvore final + commit
  da wave pelo orquestrador.
