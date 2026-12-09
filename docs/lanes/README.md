# Relatórios de lane (`docs/lanes/`)

Cada lane write-only grava aqui o seu relatório, **no início e a cada marco**
(não só no fim), para o orquestrador recuperar contexto se o subagente for
cancelado, trocar de modelo ou bater rate limit.

Convenção:

- Um arquivo por lane: `docs/lanes/<prefixo-da-lane>.md` (o mesmo prefixo dos
  arquivos Go). Nunca sobrescreva o relatório de outra lane.
- Cabeçalho obrigatório:

```md
---
lane: <prefixo>
status: in_progress | done | blocked
model: opencode-go/muse-ember-1.1-free   # ou o fallback usado
session: <sessionID do subagent, quando conhecido>
updated: <ISO-8601>
---
```

- Seções: objetivo, arquivos criados (caminho + 1 linha), implementado vs
  adiado/bloqueado (com evidência do fork Bun), linhas exatas do coordenador,
  testes escritos, riscos/divergências.
- O orquestrador lê este arquivo + o transcript da sessão
  (`/api/session/<id>/context`) antes de retomar ou respawnar um lane.
- Relatórios são artefatos de trabalho: podem ser commitados junto do lote
  (úteis no histórico) ou removidos depois; o orquestrador decide.
