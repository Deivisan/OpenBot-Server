---
lane: baseline_extras
status: in_progress
model: Muse Ember 1.1 Free
session: unknown
host: pc
updated: 2026-12-09T15:16:34-03:00
---

# Lane baseline_extras — auditoria dos extras do dump vs Bun-proposed p10

## Estado inicial (2026-12-09 15:16 -03:00)

- Host detectado: PC (brief do orquestrador; Ryzen 7 5700G, 16 cores — o
  teste `test -d /sys/class/thermal` do brief também é verdade em PC x86,
  prevalece o brief + `uname`/CPU). Worktree
  `/home/deivi/Projetos/OpenBot-Server-worktrees/go`, branch `go`.
- Dump consumido: `/tmp/opencode/caps.txt` (195 caps, 15:15:37 -03:00).
  `scripts/go-capability-coverage.py` sobre ele: **195 anunciados**,
  p9 88/135, p10 130/194, **extras vs p10 = 68** (não 66).
  Hipótese a confirmar: o inventário §4 mediu 193 caps/66 extras às 15:13;
  os 2 extras a mais no dump das 15:15 seriam `routine-flows-v1` e
  `routine-recovery-v1` ( §6 ainda os marca "attach não chamado" —
  divergência a auditar). Tabela desta lane cobre os **68** do dump atual
  (conjunto de 66 + esses 2), congelada nesta data/hora.
- Árvore já suja por outras lanes (`direct_wire`, `push_wire`,
  `browser_secret_*`, inventário) — não tocar; só arquivos novos
  `baseline_extras_` em `go/internal/teamapi/` se houver flip seguro.
- Fontes a cruzar por extra: tabela Bun-proposed p9/p10
  (`docs/bun-proposed-capabilities.md`, pin 5221b9a), registry
  `current.ts` no fork (string existe? `since`?), switch
  `#servedCapabilities` (gate/option do headless), e no Go o sítio de
  anúncio + rotas/produtor (`capabilityDefs`, attaches `With*Ext`,
  `daemon/*.go`) e teste hermético existente.
- Vereditos planejados: `Bun-proposed-outro-protocolo` |
  `baseline-literal` | `extra-Go-indevido` | `marker-intencional` |
  (sub-leitura: extra legítimo "à frente do Bun headless" quando há
  produtor real — o inventário §1.1 registra extras como ahead, não erro).

## Marcos

- [x] Início + recomputação dos extras (68 no dump atual vs 66 do inventário)
- [ ] Cruzamento fork (registry/switch/headless options) dos 68
- [ ] Cruzamento Go (anúncio/produtor/teste) dos 68
- [ ] Tabela de vereditos no relatório
- [ ] Flip seguro (se houver) em arquivo novo `baseline_extras_*` + teste focado
- [ ] gofmt/build/vet/test focados; relatório final PT-BR

## Achados (Bun, fork @ 5221b9a — cruzamento independente da tabela)

- Dump atual: 195 caps (15:15:37). HEAD avançou para `7cb226d` (wave 4,
  195 capabilities) às 15:15:47 durante esta auditoria; a árvore segue
  suja com lanes paralelas. Extras vs Bun-proposed p10 (tabela
  `bun-proposed-capabilities.md`, 194): **68** = 66 do inventário §4
  (dump 193, 15:13) + `routine-flows-v1` + `routine-recovery-v1`.
- p9-proposed ⊂ p10-proposed (135 ⊂ 194, verificado por script): **nenhum**
  extra é proposto pelo headless em p9 ou p10.
- **68/68** estão no `TEAM_CAPABILITY_REGISTRY` (374 strings parseadas de
  `current.ts`): nenhum fabricado pelo Go. **0/68** são literais baseline
  (todos são consts de módulos `-vN`); since: 1→4, 7→20, 9→22, 10→22.
- **68/68** têm case explícito em `#servedCapabilities`
  (`src/main/team-api-server.ts:3595`) gateado numa option que o headless
  (`packages/server-headless/src/main.ts:1088` e bloco `admin:`) **não**
  passa — e que o desktop passa (`src/main/application-services.ts`,
  objeto do `HostService`/`TeamApiServer`: todas as 32 leaves de gate
  presentes, incl. compostos `storage+channels`,
  `workflows+workflowFolders`, `attachmentPreviews.thumbhash`
  — método real em `attachment-previews.ts:158`). Logo: **Bun desktop
  anuncia os 68; Bun headless anuncia 0**. Veredito-base de todos:
  legítimo "à frente" (§1.1 do inventário), restando só auditar o
  produtor Go por string.
- Go: inventário §6 (dump 193) marca 63 DONE+gated-off; exceções:
  `email-{order,templates,signature-cards}-v1` PARTIAL no módulo
  `email-v1` (as três strings têm produtor próprio — ver abaixo) e
  `routine-flows-v1`/`routine-recovery-v1` MISSING no §6 por
  "attach não chamado" — **stale**: hoje `daemon.go` (~888) chama
  `routinesWiring.Attach` e os dois estão no dump com produtor real
  (store + webhook store; ressalva: sweep de execução dos steps do
  flows deferido, `routines_rest_caps.go:13-16`).
- Markers zero-route intencionais (6), todos com produtor verificado:
  `agent-task-ui-blocks-v1` (projeção sobre agent-tasks/read,
  `uiblocks_ext.go`; daemon chama `WithUiBlocksExt`),
  `host-turn-limits-events-v1` (evento; emitter fiado em
  `daemon/admin.go:227`→`events.go:193`),
  `attachment-thumbhash-v1` (port fiel do encoder,
  `attachment_thumbhash.go`), `workflows-{channels,answers,agent-files}-v1`
  (markers sobre superfícies já servidas, `wf_misc_caps.go:44-50`).
  `attachment-preview-v1` não é zero-route: REF em
  `remote/bridge_binary.go` (fora da Router).
- Sem flip: nenhum extra anunciado sem produtor; remover anúncio não
  tem evidência. Artefato: tabela-pinada em código
  (`baseline_extras_caps.go`) + teste de integridade hermético.
- Observação fora de escopo (registrar ao coordenador):
  `Router.Compatibility()` não filtra por `since` do peer — caps
  since=10 vão a peers p9 (vale p/ propostos também; design host-wide).
