# Adendo ao prompt de migração Go — escopo pós-wave2 (decisão do dono, 2026-12-08)

> Leia junto com [`docs/go-migration-prompt.md`](go-migration-prompt.md) — o
> briefing completo da migração. Este adendo acrescenta o escopo que a wave2
> do Bun deixou fora ou provou depois que o prompt foi escrito. O resto do
> prompt (fases P0–P4, compatibilidade obk1/SQLite, bridge P0+P1, gates,
> trailer DeiviBot, push só na branch `go`, sem deploy) vale integralmente.
> Issues de acompanhamento no Server: #22 (TTS), #23 (live voice),
> #24 (badge), #25 (higiene).

## Itens que entram no Go desde o início

### 1) Speech/TTS (item 3 — Server #22)

- Implemente o backend de speech **completo** no Go: serviço de síntese +
  rota definida pela API do host Go. Referência do comportamento provado no
  Bun: `spawnVoiceSpeechHostBun` em
  `packages/server-headless/src/headless-voice-host.ts` (adapter IPC com
  `fork(..., {serialization:"advanced"})`, responde
  `runtime-unavailable` nomeado sem runtime).
- ATENÇÃO: no pin atual **não existe** contrato/rota de speech na team API
  (`grep speech` em `packages/contracts/src/team-protocol/` = vazio) e o app
  ainda não consome. Regra: implemente serviço+rota prontos, mas só ANUNCIE a
  capability quando houver consumidor real no contrato; até lá a rota
  responde forma honesta documentada. Se a rota exigir contrato novo,
  proponha o desenho no Progresso do prompt principal antes de inventar
  campo (fork é somente-leitura nesta missão).

### 2) Live voice via Codex (item 5 — Server #23) — EXCEÇÃO REGISTRADA À REGRA "SÓ OPENCODE"

- O dono tem conta **ChatGPT Go (BR)** com Codex incluído (limitado) e modo
  voz. O relay de live voice do OpenBot delega para uma sessão **Codex**
  (`thread/realtime/*` com SDP, via app-server do Codex, autenticado com
  "Entrar com o ChatGPT") — **não** é API key avulsa.
- Implemente no Go: relay completo (start/appendSpeech/stop, transcript
  deltas, SDP offer/answer WebRTC) delegando à sessão Codex; credencial OAuth
  da conta no credential store obk1-compatível (P1); sign-in é ação do dono
  no aparelho, não tua.
- Escopo do provider codex: **somente a delegação de voz**. Codex não vira
  provider de agente/chat neste host (agentes continuam opencode/Rodin).
- Cota: voz no Codex consome a franquia do plano (~US$ 0,05/min de
  referência); erro de cota = erro honesto nomeado, nunca sessão muda.
  Documente o consumo estimado no fechamento da fase.
- Sem conta/cota: capability **não** anunciada (regra de ouro continua).

### 3) Badge numérico de notificação (item 7 — Server #24)

- O sender de push do Go deve carregar a **contagem de não-lidas** no payload
  selado (campo aditivo; o app atual monta `number=0` por não receber o
  dado). Se o contrato atual não comportar campo novo no payload, desenhe a
  extensão aditiva mínima e registre no Progresso para decisão do
  orquestrador — não force campo silenciosamente que quebre o decode de
  clientes velhos.
- Aceite do teu lado: payload com a contagem correta em teste hermético (o
  número em si é renderizado pelo app Android, fora do host).

### 4) Contas reais (item 8) — só confirmação de escopo

- Já está na P3 do prompt principal (vault Bitwarden/1Password/ProtonPass,
  GitHub, messaging, STT cloud). Nada novo a implementar: estrutural
  completo; o exercício com a conta viva é do dono, depois do deploy.
  Status desconectado honesto continua sendo PASS estrutural.

### 5) Higiene pós-implantação (itens 9+10 — Server #25) — NÃO é código novo

- 9) Push com tela bloqueada por tempo longo (latência do Doze) e
  10) reamostra RAM assentada plugado: são medições do **orquestrador** no
  aparelho depois do deploy. Da tua parte, só garanta que o host Go exponha
  metrics/status fiéis (mesmos campos do Bun) para `scripts/ram-idle-sample.sh`
  e `scripts/memory-check.sh` funcionarem contra o Go sem adaptação. Ao
  fechar a P4, reporte teus números herméticos de idle (host-only em tmp)
  para comparação.

## Ordem sugerida dentro da P3

push + badge (item 7 junto, mesmo sender) → speech (item 3) →
live voice/Codex (item 5). Cada item com check hermético próprio no estilo
dos `*-check.ts` do Bun e runner equivalente em `scripts/verify-go.sh`.
Registre progresso datado em `docs/go-migration-prompt.md` a cada fase.
Dúvida de produto (contrato novo, provider além do escopado acima):
`PERGUNTA ao orquestrador:` no Progresso — não decida sozinho.

## Atualização 2026-12-08 (noite) — item 2 (live voice/Codex) REMOVIDO do escopo

Decisão do dono, após teste real no aparelho POCO X7 Pro: a conta ChatGPT Go
não tem direito ao endpoint de realtime do Codex
(`POST /backend-api/codex/realtime/calls` → 404 Not Found; a doc oficial
limita ChatGPT Voice a Plus/Pro/Business/Edu/Enterprise). O wiring Bun foi
implantado, gated e provado até a recusa da OpenAI; ainda assim o dono
decidiu **não usar**: Codex desinstalado do aparelho, credencial apagada,
envs removidas do conf.

Portanto: **o item 2 acima está superseded — não implemente delegação Codex
nem live voice no host Go.** A exceção à regra "só opencode" está revogada.
Os demais itens (1 speech/TTS, 3 badge, 4 contas reais, 5 higiene) seguem
valendo. Issue Server #23 fechada como removida do escopo.
