---
lane: publish_signedin
status: in_progress
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T00:00:00-03:00
---

# publish_signedin — agent-publish/install/update gated por conta signed-in

Objetivo: provar/garantir que `agent-publish-v1`, `agent-install-v1` e
`agent-update-v1` anunciam quando existe conta signed-in + marketplace remoto,
e ficam gated sem conta. Só arquivos novos `publish_signedin_` em
`go/internal/teamapi/`. Fakes de account/token/http, sem rede/token real.
Sem produtor fabricado.

## Início (2026-12-09)

- Host: PC declarado na tarefa (nproc=16, x86_64 deivihome; `/sys/class/thermal`
  existe neste PC também, então o teste simples acusaria phone — vale a
  declaração da tarefa + uname).
- Inventário (§4/§6/§11): `agent-publish-v1` PARTIAL announced?/served-unannounced,
  "Publisher seam absent", fora do dump; `agent-install-v1` PARTIAL gated-off
  (`extras/service.go:112`); `agent-update-v1` PARTIAL gated-off (sem âncora).
  §11: "sign-in sibling residual", "marketplace account attach (import/hermes DONE)".
- A investigar: `extras/service.go` (Publisher/Installer/Updater seams),
  `agent_marketplace_producers.go`, conta em `internal/account`, como as
  capabilities são anunciadas (teamapi caps), e a semântica no fork Bun
  (`~/Projetos/openbot-0850`): quando o Bun anuncia publish/install/update.

## Marcos

- [ ] relatório inicial (este)
- [ ] leitura de código/fork concluída
- [ ] helper + testes criados
- [ ] gofmt/build/vet/test focado executado
- [ ] relatório final
