---
lane: inventory_250
status: done
model: muse-ember-1.1-free
session: ses_da3d2c42cffejDlsAwlfexBk0e
host: pc
updated: 2026-12-09T19:01:44Z
---

# inventory_250 — atualização 249 → 250 caps (docs-only)

## Início (2026-12-09T19:00:03Z)

- Objetivo: atualizar `docs/go-parity-inventory.md` de 249 para o estado atual
  (gate mais recente: 250 anunciadas, p9 120/135, p10 171/194; `queue-hold-v1` entrou).
- Escopo: §1/§1.1/§4/§5/§6/§10/§11 onde número/status mudou (`queue-hold-v1` DONE; demais inalterados). Só docs; sem commit.
- Antes (inventário lido): 249 dump, p9 120/135 (88,9%), p10 170/194 (87,6%), DONE 189 · PARTIAL 51 · MISSING 47 (287); `queue-hold-v1` MISSING (linha 252).
- WIP pré-existente no worktree (não tocar): `go/internal/turns/uiblocks_ext.go` modificado, `docs/lanes/agent_events_wire_final.md` e `docs/lanes/analytics_schema.md` untracked.
- Próximo: rodar `./scripts/go-gate.sh --full` se possível; se WIP bloquear, usar `/tmp/opencode/gate-wave7c.log`/`caps.txt`.

## Gate — números obtidos (2026-12-09 ~19:02Z)

- **Gate fresco NÃO rodado**: WIP concorrente ativo no mesmo worktree durante esta lane
  (`go/internal/acp/client.go`, `go/internal/turns/uiblocks_ext.go`, `go/internal/remote/sync_transport.go`
  modificados por lanes irmãs, incl. `gate_verify` em paralelo) — um `--full` agora colidiria em
  `/tmp/opencode/caps.txt` e correria sobre arquivos sendo editados. Fallback do brief aplicado.
- Evidência usada: `/tmp/opencode/gate-wave7c.log` (15:58 -03:00, `gate ok (pc, --full)`):
  announced (dump) **250** (+1 bridge-only, +2 absent markers), **p9 120/135 = 88,9% missing 15**,
  **p10 171/194 = 88,1% missing 23**, extras p10 **82**; log `queue hold provider attached: [queue-hold-v1]`.
- `/tmp/opencode/caps.txt` = **250 linhas**; `diff` vs `caps_inv_final_gate249.txt` (249) =
  **exatamente `+queue-hold-v1` (linha 174), zero remoções**. `queue-hold-sign-in-v1` ausente do dump (0 matches).
- Produtor conferido no código: `go/internal/turns/queue_hold_provider.go` (braço provider-restart
  anuncia `queue-hold-v1`; braço sign-in exige seam de auth que o cliente ACP não expõe → fica fora).
- Decisão DONE×PARTIAL: brief manda `queue-hold-v1` DONE → linha §6 vira DONE e §5 tasks&queue
  10/0/0, totais DONE 190 · PARTIAL 51 · MISSING 46. Divergência honesta registrada no inventário
  (§6 nota pós-249 + §10 item 12d) e aqui: pela regra estrita §3 (string irmã não anunciada, precedente
  `email-v1` 8/9 PARTIAL) o módulo seria PARTIAL (189/52/46) — coordenador pode reverter com 1 linha.

## Conclusão (2026-12-09T19:01:44Z)

### Arquivos

- `docs/go-parity-inventory.md` (editado, +19/−18): 249→250 em cabeçalho/§1/§1.1/§4/§5/§6/§10/§11; `queue-hold-v1` MISSING→DONE.
- `docs/lanes/inventory_250.md` (este relatório). Nenhum arquivo Go tocado; sem commit (regra da lane).

### Números antes → depois

| Métrica | Antes | Depois |
|---|---|---|
| Dump sem conta / com bridge | 249 / 250 | **250 / 251** |
| p9 | 120/135 (88,9%), missing 15 | **inalterado** |
| p10 | 170/194 (87,6%), missing 24 | **171/194 (88,1%), missing 23** (server-mode: 22, sem `remote-desktop` ELECTRON-ONLY) |
| Totais §1/§5 (287) | DONE 189 · PARTIAL 51 · MISSING 47 | **DONE 190 · PARTIAL 51 · MISSING 46** |
| tasks & queue (§5/§6) | 9/0/1 | **10/0/0** |
| Delta vs dump 193 (§4) | +56 | **+57** (zero remoções) |
| Extras p10 / p9 (§1.1) | 82 / 129 | **82 / 130** (p9 derivado 250−120; p10 do log do gate) |
| Covered-if-PARTIAL p10 (§1.1) | 172 (88,7%) | **173 (89,2%)** (derivado: base +1, delta PARTIAL inalterado) |

### Linhas alteradas (inventário)

Cabeçalho (l.3); §1 total (l.18); §1.1 tabela (l.31–35); §4 headline+progressão+missing-23 (l.77) e delta +57 (l.79); §5 tasks&queue (l.98); §6 nota pós-249 nova (l.125), cabeçalho tasks&queue (l.240), linha `queue-hold-v1` DONE c/ evidência `turns/queue_hold_provider.go` (l.253); §10 título/intro (l.626–628), item 5 (l.638), item 9 sem queue-hold + residual sign-in (l.646), item 12c/d (l.652); §11 parágrafo final (l.658: attach na lista DONE, sai "queue-hold provider-restart producer", entra "ACP sign-in auth signal"). Citações "(dump 249)" por linha em §6/§8 mantidas de propósito (historicamente verdadeiras; "demais inalterados").

### Linhas do coordenador

Nenhuma fiação de código (docs-only). Única decisão reversível: se preferir a regra estrita §3,
trocar a linha §6 de `queue-hold-v1` DONE→PARTIAL e os totais para DONE 189 · PARTIAL 52 · MISSING 46
(§1, §5 tasks&queue 9/1/0, §10 título) — caveat já escrito no inventário (§6 nota, §10 item 12d).

### Testes/verificação executados

- Gate fresco **não** rodado (WIP concorrente de lanes irmãs no worktree — ver seção Gate acima); fallback do brief aplicado.
- Evidência: `gate-wave7c.log` (`gate ok (pc, --full)`, 250, p9 120/135, p10 171/194 missing 23, extras 82) + `diff caps_inv_final_gate249.txt caps.txt` = só `+queue-hold-v1`.
- Conferência local (python3): somas §5 = 190/51/46/7/294 ✓; percentuais 88,1/88,9/89,2 ✓; lista missing-23 sem `queue-hold-v1` ✓. Sem testes Go (lane docs-only).

### Rascunho p/ `docs/go-migration-prompt.md` (Progresso)

> 2026-12-09 — inventário de paridade atualizado 249→250 caps (gate-wave7c `--full` verde, dump `caps.txt` 250 linhas): p10 171/194 (88,1%), p9 120/135 inalterado; único delta vs 249 = `queue-hold-v1` (produtor provider-restart fiado) MISSING→DONE, totais 190/51/46. Resíduo honesto: `queue-hold-sign-in-v1` segue fora (sem sinal de auth no ACP) e consta nos missing-23.

### Riscos/divergências honestas

1. DONE de `queue-hold-v1` segue o brief; pela regra estrita §3 (precedente `email-v1` 8/9 PARTIAL) seria PARTIAL — divergência explicitada no inventário e reversível em 1 linha (acima).
2. Células §1.1 "covered-if-PARTIAL 173" e "extras p9 130" são derivadas aritmeticamente (o log do gate só publica p10 171/extras 82); se o ruler divergir, são as duas células a revisar.
3. Números do dump 15:58 podem derivar com as lanes irmãs em voo no worktree (acp/turns/remote) até o próximo gate do orquestrador.

