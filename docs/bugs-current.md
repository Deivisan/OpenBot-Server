# Bugs atuais do host Go / app OpenBot — tracker para a próxima sessão

Estado em **2026-12-11 ~04:25 -03**, após os fixes B6 (plano ao vivo +
salto no envio/final) e B7 (bolinha de não-lido), com gate `--fast`
verde e retestes no virtual-display + uso físico do dono.
Corrigir **um a um, ponta a ponta**. Cada bug tem sintoma, evidência, hipótese,
arquivos e próximo passo.

## Ambiente
- Host: `openbot-go-hostd 0.0.1-go-headless`, binário **sha256 `bba1e2e7…`** (Actions 48835846988; anterior `3343b9f4…` em `.bak-auditwave-20261211`)
  (logs de debug gateados por env — ver §Debug), branch `go`.
  Backups: `openbot-go-hostd.bak-ingressfix-20261210` (pré-ingress),
  `openbot-go-hostd.bak-e1fix-20261211` (pré-B1/B2).
- Conf do módulo: `/etc/openbot-headless.conf → openbot-headless-go.conf`
  (`HOST_BIN=/usr/local/bin/openbot-go-hostd`). KSU em `/data/adb/modules/OpenBot`.
- Aparelho: POCO X7 Pro (DeiviCel), Android 16, root (KernelSU).
- Modelos testados: `opencode-go/deepseek-v4.1-flash` (expõe raciocínio) e
  `opencode/muse-ember-1.1-free` (NÃO expõe raciocínio).

## O que já está CORRIGIDO (não regredir)
- **K1 — peer cai após auth**: snapshot de conexão saía com `agentId` e o app
  exige `botId` → `malformed` → queda. Corrigido (normalização na projeção).
  Evidência: 0 `malformed`, `remote_peers=1` estável.
- **K2 — leitura de commentary**: a página filtrava `:thought`, escondendo o
  pensamento que o Bun grava. Corrigido (serve `item_type='commentary'`,
  projeta `itemType`). Commit `0debe58`.
- **K2 — escrita de commentary**: o stream de `agent_thought_chunk` agora
  acumula em segmentos e persiste `<turnId>:thought[:N]` (commit `4619527`).
  DB confirma linhas `assistant|commentary|completed`.
- **K3 — lista de tarefas (todowrite)**: o opencode entrega a lista em
  **`rawInput.todos`** (não `rawOutput.metadata.todos`), em status
  `pending/in_progress`. Parser agora aceita `rawInput` (commit `e017bca`).
  DB confirma linhas `assistant|plan|completed` com checklist. **O usuário viu
  o cartão correto.** (Falta só estabilidade visual — ver B1.)
- **KSU — rótulo**: `openbotctl status` reportava `host_impl=bun` mesmo em Go;
  agora `host_impl=go` e `HOST_MATCH` reconhece `openbot-go-hostd` (arquivo
  `module/bin/openbotctl`, instalado no módulo ativo).
- **Ingress Signal em loop de reconnect** (achado fora do tracker,
  2026-12-10): o socket de ingress dos conectores caía a cada ~28s
  (**3.152** `ingress: socket ended` em ~25h de log). Causa: o port Go
  armava o read-deadline com `PongTimeout` (10s) no connect, mas o
  primeiro ping só sai um `PingInterval` (30s) depois — todo socket
  ocioso morria antes do primeiro ping, e o backoff resetava a cada
  `ready`. Correção com paridade Bun (`#startPing`): deadline armado
  no envio do ping, pong renova um ciclo cheio (`PingInterval +
  PongTimeout`). Commit `1ec46b6`, testes
  `TestIngressPingPongKeepsIdleSocketAlive`/`TestIngressMissingPongDropsSocket`.
  No aparelho (sha `93b40c10…`): **0 quedas em 164s** pós-restart.
- **B11 — todos os modelos pararam com "Invalid credential"** (2026-12-12):
  não foi regressão dos fixes B8/B10. O host arrancou às 01:38 com a chave
  `opencode-go` então vigente; o dono regravou `~/.secrets/env` às 01:59
  (chave nova, a antiga revogada) e o host seguiu com a chave velha no env
  do ACP — os turnos das 02:24–02:25 morreram com `Failed to drain
  Session ... error="Invalid credential"` no `opencode.log`. Correção:
  `provider["opencode-go"].options.apiKey` do
  `/var/lib/openbot/.config/opencode/opencode.json` atualizado com a chave
  corrente e restart do host (env do ACP também renovado; nenhum valor
  impresso). Prova: NetHunter (`opencode-go/deepseek-v4.1-flash`)
  respondeu **MODELO OK.** em ~6 s e a prévia da lista virou `MODELO OK.`
  (B10 junto). O nemotron free do Banco API (`opencode/nemotron…`) aceitou
  o turno mas pensou ~3 min e terminou só com commentary, sem resposta
  final — comportamento do modelo/provedor, não do host; trocar para um
  modelo `opencode-go/*` resolve. Ao subir, o host herda a chave do env de
  quem chama o controller; o boot deve ler a chave do próprio config do
  Rodin (já atualizado).
- **B12 — bolinha de não-lido presa na lista de agentes** (2026-12-12,
  `ba3d707`): o `readVisibleFilter` do Go contava como não-lidas as linhas
  que o app nunca usa como cursor de leitura — prompt de rotina
  (author user), `routine_quiet_answer`, `plan`, `subagents`,
  `memory-changes`, marcadores `routine-event:`/`routine-run-event:`,
  `context-reset`, etc. O Bun exclui exatamente esses tipos/prefixos
  (`conversation-read.ts` / `itemTypeCountsAsUnread`). Resultado: uma
  thread só com rotina/quiet answer tinha unread > 0, mas o app marcava
  como lido o último **assistant normal** antigo — o cursor não avançava e
  o ponto ficava fixo. O filtro agora espelha a lista do contrato (tipos e
  prefixos) e o teste `TestReadStateIgnoresMarkersAndQuietAnswers` cobre
  marcador/quiet/plan sem contar e uma resposta real contando 1. No
  aparelho os pontos de Mensageiro e Comandante Droid sumiram após
  reabrir. Falta a validação física do dono no uso real.
- **B13 — prompt de rotina visível e resposta na "parte do pensamento"**
  (2026-12-12, `3fe25cb` + `51e4cfe`): duas causas. (1) Antes de
  `da84413`, o executor persistia a instrução da rotina como mensagem
  `user` comum (sem `itemType`/`routine`), então o app mostrava a instrução
  inteira como bolha; rodadas novas já nascem carimbadas em
  `InsertRoutinePromptMessage`. O reparo de startup
  (`RepairLegacyRoutinePrompts`, casamento exato instrução+agente+janela
  de 10 min, aditivo e idempotente) carimbou **6 mensagens** legadas no
  aparelho; a chat do Mensageiro passou a mostrar só as linhas "Rotina
  aciona…", sem as bolhas de instrução. (2) Respostas quiet de rotina
  guardavam a narração do provider ("I'll start by checking…") junto do
  relatório, porque o cliente ACP concatenava todos os
  `agent_message_chunk`; Bun descarta a narração no settle quiet
  (`routine-quiet-runs.ts`). O cliente agora rastreia o texto após a
  última tool call (`finalTextTracker`, `LastFinalText`) e o turno quiet
  persiste só a resposta final (`TestQuietRoutineKeepsOnlyTheFinalAnswer`).
  O texto já gravado em respostas quiet antigas não é reescrito; novas
  rodadas saem limpas. **Seguimento (2026-12-12, `4d47e9e`, pós-deploy do
  primeiro fix):** a rotina das 11:00 do aparelho AINDA gravou a narração
  ("I'll start by checking the helper script…"). Causa: o tracker zerava o
  texto final em **qualquer** frame de tool — e um `tool_call_update`
  tardio (completion emitida depois do texto da resposta) apagava o
  relatório e o fallback repunha o texto completo. O tracker agora guarda
  os segmentos de texto e só abre segmento novo em `tool_call` (start) ou
  update `pending`/`in_progress`; completion/failed tardios são ignorados.
  Provado num host separado sobre **cópia** do DB do aparelho, com o
  provider real: prompt que narra ("Vou executar o comando agora."), roda
  `printf ok` na shell e responde "RESULTADO: ok" gravou como quiet answer
  só `RESULTADO: ok`. Testes: `TestFinalTextTracker` (inclui update tardio
  e update in-progress) e `TestQuietRoutineKeepsOnlyTheFinalAnswer` com
  stub que emite completion depois da resposta.
- **B10 — resumo do último turno não atualiza na lista de agentes** (2026-12-12,
  `9acfaeb`): o host Go nunca gravava o `preview` do `agent_json`; a lista
  mostrava o último texto escrito pelo Bun (9/dez). Bun atualiza em
  `turn-lifecycle.ts:3879` (`store.updatePreview(agentId, latestAssistant.text)`,
  corte de 180 unidades UTF-16) e emite `agents-changed` **antes** do
  `turn-completed`. O Go agora faz o mesmo: `UpdateAgentPreview` no
  `SQLStore` (preview + `updatedAt`, campos preservados),
  `publishAgentPreview` no `finishTurn` (só chat principal, só turno
  completo, sem marcador `[[no-update]]`/`[silent]`, nunca quiet) e o hook
  `AttachAgentChangedHook` → `emitAgentsChanged` (broadcast + sync
  `agents.v1`). Evidência no VD: antes, turno `PREVIEW VD 456` deixou a prévia
  antiga ("Estado atual da bateria…"); depois do deploy, `PREVIEW VD 789`
  atualizou a linha para **PREVIEW VD 789 / 01:38** na lista, com
  `agents-changed` seq 26 antes de `conversation-invalidated` 28 e
  `turn-completed` 29. Testes: `TestPublishAgentPreview` (principal vs quiet,
  marcadores e thread lateral) e `TestUpdateAgentPreview` (corte UTF-16 180,
  campos preservados, 404) + e2e do plano agora exige prévia no roster.
- **B1/B2 — sinal de completion (`conversation-invalidated`) + ordem Bun**
  (2026-12-11, commits `6f1282f` + `757855a`): o host agora emite, por
  peer, `conversation-invalidated{botId,revision}` (peer com
  `agent-runtime-snapshots`) ou o snapshot `conversation` cheio (legado),
  **antes** de `turn-completed`; e limpa o `activeTurnId` **antes** do
  persist+notify da resposta, como o Bun — um reload só, já com a página
  final, sem reserve extra (reserve forçava 2º reload e perdia a âncora).
  Retestes hands-off no virtual-display (turnos `a42c5318`, V3 `AB*`,
  final `a8d13e86`): **stop limpa sem reabrir o chat, sem pulo pro topo**;
  âncora de scroll estável no completion (drift residual leve = layout
  do app ao fechar o teclado). Veredito detalhado em B1/B2 abaixo.
- **E3 — logs temporários removidos/gateados** (`e9780d8`): `evt seq=`
  só com `OPENBOT_HEADLESS_DEBUG_FRAMES=1` (o ring `/v1/debug/events`
  sempre grava); dump `turns: todo-update` removido do binário shipped.
- **E4 — `/v1/status` vivo** (`e9780d8`): `agent_state`/`config_loaded`/
  `models`/`model` agora vêm da sonda ACP do driver (ready sticky após
  a 1ª sessão; boot sem turno = `starting` honesto). Medido no aparelho:
  `ready`, `config_loaded=1`, `models=513`.
- **Voz — race no `sendChunk`** (`867a39b`): erro de envio após a sessão
  já falhada retornava `stream-ended` mascarando a falha latched
  (`transcription-failed`); agora retorna a falha latched. Flake de 1×
  no gate `--full`, `count=5` verde após o fix.
- **E5 — file-transfer do app** (2026-12-11, `d75054c` + `79b0069`): tocar
  num anexo do bot respondia `host/404/not_found` ("route not found").
  Causa: o chip markdown abre via `GET /v1/workspace-files` (e
  `/v1/shared-files` p/ refs shared) — rotas inexistentes no Go. Agora:
  resolvers Bun-parity em `teamapi/workspace_files.go` (escopo
  workspace/shared, fallback pro workDir p/ relativos — o cwd do ACP é
  a raiz do workDir), REF dispatch no remote com framing correto
  (file-open+sha256, chunks de 60 KiB, complete; inline ≤192 KiB quando
  reivindicado) e o fix do framing legado no download de anexos (sem
  file-open, chunks de 64 KiB > frame máx). **Provado no aparelho**:
  chip `teste-e5.txt` abre o viewer com o conteúdo. Push pós-turno:
  registro OK no disco; relay agora usa a URL da conta (fix
  `4da909e`, antes "base URL is not configured"); envio continua
  gated pela semântica held/away (peer conectado = sem push, correto).
- **RAM ociosa assentada (2026-12-11)**: host-only **33,9 MiB / 9
  threads** (`scripts/ram-idle-sample.sh`, alvo ≤80 MiB; baseline Bun
  ~450 MiB assentado).
- **Régua renormalizada (2026-12-11, gate `--full` verde)**: dump sem
  conta = **252 anunciadas (+1 bridge-only `sync-v1`)**, p9 124/135
  (91,9%), p10 177/194 (91,2%), 17 missing unsigned. Signed-in medido no
  aparelho = **261** (252 + 9 flips: proof-five + `sync-v1` +
  `host-admin-v1` + `host-appearance-v1` + `workflow-presence-v1`).
  O antigo "266" era artefato (265 hermético + 1 bridge double-count);
  `crm-v1`/`email-v1`/`email-drafts-v1` ficam **unannounced por política**
  (`teamapi/crm_email.go`). **Atualização 2026-12-12 (snapshot anterior
  superseded):** gate `--full` = **257** anunciadas sem conta, **266**
  signed-in, p10 **179/196 (91,3%)**; `26`/`261`/`177/194` acima são o
  snapshot de 2026-12-11. Missing **signed-in em escopo** = só 3:
  `agent-error-link-v1`, `openbot-credits-events-v1`,
  `queue-hold-sign-in-v1` (o resto dos 14 é fora de escopo/ELECTRON).

- **B6 — Plano invisível até concluir + tela sobe no envio/final**
  (2026-12-11, commits `7625aad` + `281da5f` + `6720b1d`, binário
  `5e7a5dfb…`): três causas somadas no caminho do todowrite.
  (1) `persistPlanMessage` gravava a linha mas **não notificava**
  o sync — o app só via o plano no refresh do completion, tudo
  marcado de uma vez. (2) `UpsertPlanMessage` era DELETE+INSERT:
  a linha ia pra cauda a cada update e o reload do completion
  ganhava linha nova no meio da lista → âncora de scroll perdida
  (tela sobe pro histórico ao enviar/finalizar, quase todo chat,
  observado no NetHunTech). (3) O flush de sync sozinho não faz
  o app recarregar a página mid-turn — paridade Bun exige o
  evento de conversa a cada mudança (#applyPlan emite snapshot).
  Correção: upsert **in-place** (preserva ordinal/created_at,
  revisão estritamente crescente), notify de sync **só quando o
  texto muda** (dedupe = signature gate do Bun), emissão de
  `conversation-invalidated` via hook do daemon a cada mudança,
  e a linha no formato exato do Bun: `plan` estruturado +
  status `streaming` durante o turno → `completed/failed/
  interrupted` no finish (antes do snapshot do completion).
  Reteste VD (Dev, todowrite c/ sleep): DB atualiza in-place
  item a item (seq 72669→72672), app busca a página a cada
  mudança (`hasPlan=true` nas respostas, medido com log
  temporário já removido), card 3/3 no fim **sem salto**.
  Ressalva honesta: nos screenshots VD o cartão só é **visível**
  no completion — a página chega completa mid-turn, então a
  renderização atrasada é do app (SDK instalado), não do host;
  se no físico ainda aparecer tudo de uma vez, é app-side.
- **B7 — Bolinha de não-lido presa em todos os bots** (2026-12-11,
  commit `8b26a34`): threads principais de agente **não têm** linha
  em `projection_agent_threads` (só tópicos registram; 1 linha no
  DB), e `markConversationRead` + `agentReadState` exigiam uma
  task encontrada — sem task, **pulavam a marcação em silêncio**.
  O cursor congelava na era Bun (08–09/dez) e o POST
  `conversation/read` respondia 200 sem persistir. Some-se o
  rollup `agent-threads/unread` contando a thread legada de
  5.750 msgs do Comandante (não-registrada, não-atual). Correção
  (paridade Bun: `listStates`/`markRead` chaveiam em
  `agent.threadId`): fallback p/ thread id como rótulo de task,
  `ListReadStates` com escopo = tasks registradas + thread atual,
  `memberForThread` determinístico (latest). Prova no aparelho:
  reads do NetHunter e do tópico Dev atualizaram no mesmo dia;
  na lista, Dev/NetHunter sem badge e demais com contagem real
  (3/2/1) até abrir uma vez — comportamento correto.
- **Auditoria de padrão (aspas/vírgula/travessão/literal)** (2026-12-11,
  commits `870735c`, `02994f9`, `1188b36`, `086a76f`, `165c7d8`,
  `1c561f8`, `615b254`; binário `e393a53d…`): onda de 5 frentes
  (eventos remotos, sync, rotinas/canais, limites UTF-16,
  erros/anúncios) + fixes do coordenador. Achados corrigidos:
  **frames fora do contrato** (`agent_message_chunk` por token e
  `turn/subagents/updated` iam pro ar; agora dropados na fronteira
  remota — chunks seguem via conversation-delta); **quiet-turn**
  nunca emitia apesar de anunciada (projetor morto + origin
  `bot`→`agent` restaurado) e **retry** vazava p/ peer sem claim;
  **schedule frouxo** no save recursivo envenenava a lista inteira
  (validador estrito espelhando o codec + `hourly` sem minute
  rejeitado); **once/recurring em runes** → UTF-16;
  **`channel-messages.v1` nunca sujava** (log vivo stale);
  **meta sem readState** e contagem com linhas invisíveis;
  **mensagens sem reply/attachments/delivery/sender/reactions/
  source** na projeção (bubbles texto-puro); **erros com prosa
  inventada/literais `error.backend.*`** — o app casa o **texto EN
  da template** (`matchingSourceKeys`), nunca a chave: workspace/
  shared refusals, gates pending/push, roles, memory, channel,
  `Agent not found.`, access-stale 409, mapa email completo —
  todos com os textos exatos do catálogo EN; **limites UTF-16**
  em pins (texto/título), erro de task, registry (msg/nome),
  vault (validators + core + import-skip), identifiers do
  instance-transfer, budgets 1M em unidades (não bytes) e guard
  de frame em bytes (cap 2MiB do transporte); **rotas
  live-activity** registradas (400 honesto vs 404) e **envs do Go**
  repassadas pelo controller. Verificado limpo: `botId` no
  contrato v2, literais de status, enums de task, SQL
  parametrizado + `escapeLike`, split por vírgula, markers de
  rotina (triple-filter do `once`), cursores/envelopes sync.
  Gate `--full` verde pós-onda; turno VD de sanidade limpo.
- **APK/canais de notificação — OK** (2026-12-11, pedido do dono):
  app `run.openbot.mobile` v1.4.15 (37), targetSdk 36,
  `POST_NOTIFICATIONS` granted=true, canal
  `openbot.sound.openbot.v2` importance 4 (HIGH) + badge,
  notificações postando (16 records ativos acumulados = artefato
  de VD/background), **0 erros** no support-log do app (só warns
  de DNS STUN/TURN transitórios) e nada no logcat. Sem ação.

---

## BUGS ABERTOS

### B1 — Scroll para o topo + flicker ao enviar / a cada interação (ALTA)
- **Veredito da auditoria (2026-12-10 23:04, turno `2133e90b…`, captura
  `cap-b1b2-230410`: host.delta + frames 1,4s + poll `/v1/debug/turns` 1s)**:
  - **Throttle provado no host**: turno inteiro com **1 único
    `runtime-snapshot`** (seq 166, 10,5 KB, às 23:05:00) — antes eram
    4–5 por turno. O flood do B4 acabou.
  - **O pulo pro topo persiste**, 1–2s após o `turn-completed`
    (23:05:00, seq 167): frame 23:05:00 = cauda da conversa
    ("Respondendo…"); frame 23:05:02 = **topo da conversa**
    ("Boa tarde! Em que posso ajudar hoje?"). Nesse segundo o host emite
    só `sync-changes` (seq 163) + snapshot (166) + completed (167) —
    **zero `conversation`**. O pulo é o reload (`loadConversation`) que
    o app faz no completed/sync, perdendo o scroll —
    `maintainVisibleContentPosition` não segura a posição quando a
    lista é reconstruída. **Client-side**, com gatilho no completion.
  - Durante o streaming (frames 23:04:51–23:05:00) o app mostra só
    "Enviando…/Respondendo…" — o texto do delta não renderiza como
    corpo da mensagem; a resposta **piscou inteira** no reload das
    23:05:02 (é o "flicker").
  - **Próximo passo (comparativo Bun×Go)**: auditar no fork o que o
    Bun emite no completed (ex.: `conversation`/delta final
    reconciliável sem reload) vs o trio do Go; se houver diferença de
    contrato, portar a emissão — sem diferença, fecha como bug do app.
  - **Comparativo feito (2026-12-10 23:16, fork `turn-lifecycle.ts`)**:
    o Bun emite `emitConversation(snapshot, "turn.completed",
    {turnId, status})` **antes** do evento `turn-completed`
    (linha 3927→3944; idem interrupted 4295→4303) e `emitConversation`
    durante o streaming todo. O Go emite **zero `conversation`** no
    turno (só deltas + `sync-changes`/snapshot/completed). Hipótese de
    trabalho: sem o snapshot `conversation` final, o app só reconcilia
    via reload — daí o pulo de scroll e a atividade presa. **Próxima
    implementação**: portar a emissão `conversation` no completion do
    Go (e checar o streaming), reaplicando o teste do virtual-display.
  - **Tour hands-off no virtual-display (2026-12-10 23:15, turno
    `e10f253b…`)** reproduziu o B2 sem o dono tocar no aparelho:
    resposta renderizou 23:15:54, mas "Pensando…" + botão parar presos
    em 23:16:06 (host completed 23:15:51). Nesta rodada o pulo pro
    topo **não** ocorreu (teclado aberto durante todo o turno) —
    correlação a observar: na captura das 23:04 (teclado fechado no
    completion) o pulo ocorreu 1–2s após o completed.
  - **FIX V3 (2026-12-11, `6f1282f`+`757855a`)**: ordem do Bun completa —
    limpar `activeTurnId` antes do persist+notify, `conversation-invalidated`
    na revisão do insert (sem reserve) antes do `turn-completed`.
    Reteste final no virtual (turno `a8d13e86`, frames `AB*`/`AD*` em
    `vd-retest-e1`): âncora estável AB-sent→post (mesmo item no topo),
    resposta renderiza, **sem pulo pro topo/histórico**. Drift residual
    leve de layout ao fechar o teclado = comportamento do app
    (`maintainVisibleContentPosition`), igual ao desenho do Bun.
    **B1 encerrado no host** (comparativo Bun×Go pós-fix = paridade).
- **Sintoma**: ao enviar, o chat "sobe pra cima totalmente" e fica piscando;
  a mensagem enviada some por um instante; ao descer reaparece; a cada passo
  do agente a tela volta ao topo. Depois responde e o cartão de tarefas
  aparece certo.
- **Evidência (captura `cap3-233703`)**:
  - Host **não** emite `conversation`/`conversation-invalidated` (0 no log).
  - Emite **1 runtime-snapshot (~10 KB) por mudança de passo do plano**
    (seq 35, 41, 47, 53 num turno de 4 passos) + `sync-changes` (~500 B) em
    seq 96/103/106; `turn-started` seq 20, `turn-completed` seq 101.
  - Dumps de tela: o texto "Crie uma lista…" aparece em **7 de 11** frames,
    "Check git branch" (passo do plano) em **1**, "Pensando" em **1** →
    **render intermitente** (flicker), não ausência total.
- **Hipótese**: o app re-renderiza/reposiciona a lista a cada
  `runtime-snapshot`/`sync-changes`; o `maintainVisibleContentPosition` do
  `chat-message-list.tsx` pode resetar quando o conteúdo é reordenado e a
  mensagem otimista é reconciliada com a linha do servidor. `runtime-snapshot`
  a cada passo do plano é o maior suspeito de "cada interação sobe".
- **Arquivos**: `apps/mobile/src/features/chat/components/chat-message-list.tsx`
  (`maintainVisibleContentPosition={KEEP_VISIBLE_POSITION}`);
  `apps/mobile/src/features/workspace/context/mobile-workspace-context.tsx`
  (handlers de `conversation`/`turn-completed`/sync → `loadConversation`);
  `packages/team-client/src/sync-client.ts:565` (roteia `sync-changes`);
  host: `go/internal/turns/agent_events_final_producer.go` (snapshot hook a
  cada mudança de plano).
- **Próximo passo**:
  1. Medir no app: quantos `loadConversation`/re-renders por turno; adicionar
     um contador/log no cliente (ou usar o debug APK).
  2. Testar reduzir/limitar o **runtime-snapshot por passo** (o runtime-snapshot
     é para o dynamic island, não para o chat; talvez o app não devesse
     re-renderizar a lista por ele).
  3. Confirmar se `notifySyncMessageAppended` (2/turno: user+resposta) já basta
     e se os `sync-changes` extras (seq 96/103/106) vêm de outro site.
  4. Verificar `maintainVisibleContentPosition` + reconciliação da mensagem
     otimista (id do cliente vs id do servidor = turnId).

### B2 — Linha de "pensando" não fecha (Muse) (ALTA)
- **PROVADO client-side (2026-12-10, turno `7bb4b844…`)**: após
  `turn-completed` (seq 50) o host serve `activeTurns: []`
  (`/v1/debug/turns` → `active:[]`, `lastStatus:completed`), DB
  `active_turn_id` NULL e nenhum snapshot posterior — e mesmo assim o app
  manteve "pensando" + botão parar ativo. Fix do host aplicado (flag
  `finished` antes do emit) está verificado no dump; o que falta é no app
  (`agent-activity.ts`/`turn-thinking.ts`). Workaround: refresh/reabrir o
  chat limpa o estado preso.
- **Segunda prova (2026-12-10 23:04–23:05, turno `2133e90b…`)**: poll
  1s do `/v1/debug/turns` — `active:[turno]` até 23:05:00, **`active:[]`
  + `lastStatus:completed` às 23:05:01**; DB `active_turn_id` NULL;
  frames 23:05:02 e 23:05:05 ainda mostram o **botão parar ativo** (e
  uma linha de pensamento residual) após a resposta completa renderizar.
  Usuário confirma: a sessão só encerra ao fechar e reabrir o chat
  (reload limpa o estado). Host limpo, app preso — caso encerrado no host.
- **FIX (2026-12-11, `6f1282f`+`757855a`) — era o host sim**: sem o sinal
  de completion, a página que o app buscava no sync-log vinha com
  `activeTurnId` stale e a revisão guard impedia o retry. Com
  `conversation-invalidated` (pós-clear, revisão do insert) + ordem Bun,
  o botão parar limpa sozinho em 3 turnos seguidos no virtual-display
  (`a42c5318`, V3, `a8d13e86`) **sem reabrir o chat**. **B2 encerrado.**
- **Sintoma**: com **Muse** (sem raciocínio), a linha de "pensando" **não
  fecha** mesmo após a resposta; o turno responde e encerra no host.
- **Evidência**: `turn-completed` é emitido (seq 101/182). Muse não emite
  `agent_thought_chunk` (logo não há commentary — esperado). O app deveria
  fechar a atividade no `turn-completed` + refresh com `activeTurnId=null`.
- **Hipótese**: o app mantém a atividade porque o `conversation-meta` /
  `runtime-snapshot` pós-turno ainda lista `activeTurns`, ou o refresh não
  chega. Conferir o `activeTurnId` que o host serve após `turn-completed`.
- **Arquivos**: host `go/internal/turns/turns.go` (finishTurn limpa active-turn
  antes do `turn-completed`); app `agent-activity.ts` (turn-completed apaga se
  `turnId` bate), `turn-thinking.ts`.
- **Próximo passo**: capturar, num turno Muse, o `conversation-meta`/
  `runtime-snapshot` logo após o `turn-completed` (activeTurns deve estar
  vazio). Se estiver vazio, o problema é 100% client-side.

### B3 — Texto de raciocínio ao vivo (DeepSeek) inconsistente (MÉDIA)
- **RESOLVIDO o mistério (2026-12-10, gateway `/v1/debug/peer`)**: o APK
  (protocolo 10) reivindica **74 claims crus → 329 expandidas e NÃO contém
  `conversation-delta-item-type-v1`**. Confirmado: o delta ao vivo de
  pensamento chega sem `itemType` → o app o trata como resposta; o
  pensamento correto só aparece na página após o refresh (que já serve
  commentary — K2). Não é bug do host: é capability não reivindicada pelo
  APK. Opções: (a) aceitar (refresh mostra tudo — comportamento atual,
  honesto); (b) atualizar o app. Nada a mudar no host.
- **Sintoma**: o pensamento aparece "só no começo" / some durante o turno;
  às vezes só depois do refresh. A DB tem o commentary correto.
- **Evidência**: o delta ao vivo de pensamento só leva `itemType:"commentary"`
  até o peer se ele **reivindicar** `conversation-delta-item-type-v1` (gate de
  envio por peer). O host anuncia a capability (log: "conversation delta
  attached"). Falta confirmar se o APK instalado a reivindica.
- **Hipótese**: o APK não reivindica a capability → o delta chega sem
  `itemType` → o app trata como resposta; o pensamento só aparece na página
  após o refresh (que agora serve commentary).
- **Próximo passo**: **gateway de debug no control socket** para dump dos claims
  do peer (é o item da "Camada 1" que ficou pendente). Com ele, confirmar em 1
  request. Se não reivindica, decidir: (a) persistir/abrir antes do refresh, ou
  (b) atualizar o app.

### B4 — Flood de runtime-snapshot por passo do plano (MÉDIA, ligado a B1)
- **Sintoma**: ~10 KB × 4-5 por turno só para atualizar a contagem de passos.
- **Implementado** em `796bed1` (`SnapshotThrottler`: change-only do Bun +
  intervalo mínimo de 1s, `Flush` no turn-completed), deployado no binário
  `cebf4ae8…` (2026-12-10 00:24). **Veredito visual dado (2026-12-10
  23:04)**: 1 snapshot no turno inteiro (provado em `host.delta`), mas o
  pulo de scroll persiste no completion → é o reload do app, não o flood.
  Ver B1.

### B5 — Teste flaky por fuso (BAIXA, não-runtime)
- **Corrigido** em `796bed1` (teste usa `EndDate` = hoje UTC). Gate verde.

### B8 — Checklist appears only at turn completion (fixed on device with the keyboard hidden)

- **Device A/B test, 2026-12-12.** Android 1.4.15 (build 37), DeiviCel,
  virtual display only, with its IME disabled. The first build with ordered
  events sent four plan pages during the turn, without a gap, but
  `POST /v1/agents/{id}/messages` held its 202 for **32.690 s** until
  the agent finished. The app stayed at “Enviando…” and revealed the
  completed checklist only after the receipt. This reproduces B8
  independently of the keyboard and the old event-gap defect.
- **Second host fix, `30d4960`.** A remote chat send now returns the
  message/active-delivery receipt when the driver starts the turn,
  rather than waiting for the agent outcome. The outcome stays on the
  event stream. Local socket behavior is unchanged. An e2e regression
  holds the fake ACP turn open and requires HTTP 202 and the live plan
  pages before it releases the turn.
- **Retest passed.** HTTP 202 at **1.530 s** from dispatch; four ordered
  pages (seq 31/40/49/58), then invalidation (65) and completion (66).
  Captures show 0, 1, 2, and 3 completed items while the turn is still
  active. “Pensando…” clears, `VD B8 OK` appears, and there is no return
  to the top of the chat. The checklist opens and closes, and the
  finished thinking panel shows 31 seconds and seven steps. The
  second trace has 117 inbound application frames, 45 authenticated
  RPC responses (44 HTTP 200 and one 202), and 66 successfully sent
  events without a sequence gap. The app support log has no gap or
  malformed event in that window. External APK traffic was not
  intercepted; push registration was exercised, not push delivery.
- **Keyboard-open retest, 2026-12-12 12:35 (-03).** Same APK 1.4.15,
  DeiviCel, virtual display with the IME **enabled** (scrcpy
  `--display-ime-policy=local`; the harness wrapper normally forces
  `hide`). Gboard is visible and the composer sits at y≈1825. Two turns:
  a plain one (active 0→9 s) showed the user bubble and “Pensando…”
  immediately, then the 5-line answer while the keyboard stayed open;
  a `todowrite` turn (active 0→6 s) showed “Pensando…” live, then the
  Tarefas card with all **3** rows and the `OK3` answer, still with the
  keyboard open. `remote_peers=1`, `remote_signal=ready` throughout and
  `agent_state=ready` after. B8 did **not** reproduce; the earlier
  keyboard-open freeze was the harness hiding the IME, not the app.
  Device keyboard settings and the APK were not changed (the
  `show_ime_with_hard_keyboard` setting was already 1). Loopback ADB and
  the virtual display were turned off afterwards.
- **Still open:** the mobile checklist header renders `0/`, `1/`, `2/`,
  `3/` instead of including the denominator, while all three rows and
  their states are correct (app-side; reproduced again as `3/`). The
  expanded thinking panel shows the full duration and step count, but
  its inline summary truncates them. Each live update
  still sends a full ~108 KB page; the short sync diff is also sent.
- **Final deploy:** `ae2dcba`, SHA-256 prefix `71943adbfa4c`, gate
  `--full` green with 255 capabilities. Temporary trace, virtual
  display, and loopback ADB listener are off. The Android keyboard's
  global settings and the APK were not changed. Trace logs and video
  stay in the private local debug directory.

**Earlier analysis (before the send receipt fix):**

- **Host defect found on 2026-12-12.** The Android support log for DeiviCel
  records `event-gap: expected 275, got 276` at 09:37:09 (-03) on
  Dec 11, in the B8 virtual-display test window. The app rejected the
  stream and reset it at 09:37:10, before screenshot N1 at 09:37:15.
  The host debug ring records attempted sends, not receipt. The app's
  `remote-peer.ts` rejects a gap before it decodes or applies the payload.
- **Cause and fix.** `sendEvent` reserved a sequence before it sent
  the frame. A concurrent send could reach the bridge first, including
  while a large page was being framed or the channel was draining.
  Auth also exposed the peer to broadcasts before its reset was sent.
  The host now serializes sequence assignment and event writes per
  peer, including the initial reset, without holding `Glue.mu` during
  transport I/O. A marshal failure no longer consumes a sequence.
  The blocked-bridge regression reproduced both races before the fix.
  `TestRemoteDaemonPlanStreamingSyncPeer` now checks a contiguous
  stream, an initial sync window, live pages, and runtime plan progress
  for the same turn.
- **Runtime and Bun comparison.** The last observed protocol-10 peer
  claims `agent-plan-steps-v1`. The app's chat card comes from the
  conversation message (`projectPlan`), not from `runtime-snapshot.planSteps`;
  the latter also feeds the live-activity coordinator. Bun's `#applyPlan`
  calls `emitConversation(snapshot)` and emits a runtime snapshot when the
  step count changes. It does not send a special `conversation-delta`
  for the card, so Go does not add one.
- **What was still unverified at handoff.** The gap explains an interruption during
  the tests, not every keyboard-open failure. The released chat list
  follows the end only in limited states. Upstream `f19e199451` adds
  arrival following, and `3fe32d19b2` changes send/finish placement;
  neither is in the Android 1.4.15 build-37 source tag. These changes
  are candidates, not proof of an APK fix. Re-run on the device with
  the fixed host and the keyboard open and closed. Check whether each
  row is visible after scrolling to the tail, and check the client log
  for gaps. Run the same control on Bun before attributing what remains
  to the app. At that point, no device changes were made.

**Historical observations from 2026-12-11 (before the event ordering fix):**
- **Sintoma confirmado (físico, dono, 2026-12-11, binário `bba1e2e7…`)**:
  a tela **não sobe mais** (parte do salto resolvida), mas a lista de
  tarefas **só aparece depois que o agente conclui o turno** — o
  modelo cria a tabela e fecha todos os itens de uma vez na tela,
  sem concluir um por um ao vivo.
- **Host send observations**:
  turno 16e6ab77 emitiu **6 `conversation-page` mid-turn, zero
  `conversation-invalidated` no meio** (ring seq367–439);
  `sync-log-changes` ~1,1KB por flip + `runtime-snapshot`. No DB só
  resta o estado final (`completed`, todos `[x]`) — esperado: o
  upsert é in-place por desenho, não há histórico no banco.
  Regressão e2e `TestRemoteDaemonPlanStreamingSyncPeer` verde.
  This confirms frame production, not receipt by the app.
- **Correlação mais forte (VD, shots N1/J4 vs K/M)**: com o
  **teclado aberto** durante todo o turno a view congela (nenhum
  flip renderiza); com o teclado **fechado** o cartão aparece ao
  vivo (N1: 4/5 com omega pendente, turno ativo; J4: 5/5 ainda
  `streaming`). Método em [`virtual-display.md`](virtual-display.md).
- **Hipóteses levantadas no handoff** (respostas acima):
  (a) o cartão ao vivo depende de `planSteps` do runtime-snapshot
  (thinking-row), não da página — checar se `planSteps` chegam
  populados mid-turn e se o peer reclama `agent-plan-steps-v1`;
  (b) paridade fina com o Bun: conferir se o Bun emite
  `conversation-delta` p/ a mensagem do plano além do snapshot;
  (c) freeze da view com teclado aberto é app-side puro (APK
  1.4.15) — sem sinal de teclado no protocolo, não há workaround
  host confiável; confirmar no Bun e registrar como bug do app.
  (Hipótese antiga do `applyPage` perdendo âncora por invalidated
  mid-turn está SUPERADA: não há mais invalidated mid-turn.)
- **Evidência histórica (pré-`9c6ced5`, mantida p/ contexto)**:
- **Resolução (host, 2 commits no aparelho, binário `3343b9f4…`)**:
  1. PC (`9c6ced5`, branch `go`): o plano mid-turn sai como **upsert
     de sync-log** (diff via journal Bun quando o DB tem o journal
     v71 — o do aparelho tem; senão window reset), **sem**
     `conversation-invalidated` mid-turn (o salto), dedupe por steps
     estruturados (pending→inProgress não se perde mais), escrita
     ordenada (todowrite síncrono na read-loop do ACP), sink de
     `session/update == plan` nativo. Detalhe metodológico em
     [go-server-mode-review-2026-12-11.md](go-server-mode-review-2026-12-11.md).
  2. Aparelho (`30e97f4`): o peer sync do app 1.4.15 recebe o upsert
     mas a cadeia sync-read/loadLatest dele **não aplica a linha
     streaming ao vivo** (provado: wire correto em harness Go
     reset+journal e em simulação Node com o sync-client +
     conversation-store reais do fork; no device só aparecia no
     completion). O `emitPlanConversation` agora entrega também
     `conversation-page` a todo peer com `conversation-pagination`
     (apply direto no store, sem loadLatest/settle); legacy sem
     pagination recebe snapshot completo (shape do completion).
     Regressão: `TestRemoteDaemonPlanStreamingSyncPeer` (journal,
     janela parcial) + `TestRemoteDaemonPlanStreaming` (PC).
- **Evidência VD pós-fix**: ring sem `conversation-invalidated`
  mid-turn (só no completion); frames por flip = sync-changes +
  sync-log-changes (~1,1KB) + conversation-page (~57KB) +
  runtime-snapshot. Cartão **visível mid-turn com steps pendentes**
  (shot N1: 4/5, omega pendente, turno ativo) e em 5/5 ainda
  streaming (J4). Final correto sem salto (B8-end2/L1/P1).
- **Historical keyboard observation (the owner confirmed the symptom)**:
  salto não ocorre mais; com o **teclado aberto** durante todo o
  turno, a view do chat no APK 1.4.15 não re-renderiza os flips
  (todas as shots de teclado-aberto: sem cartão; teclado
  fechado/reabrir o chat: cartão ao vivo). Vale presumivelmente
  também pro host Bun — hipótese ainda sem teste direto.
- **Sintoma (físico, dono, pós-fix B6, binário `e393a53d…`)**: pedir
  "Use todowrite pra criar uma lista de 5 tarefas e vá concluindo
  elas. É só um teste" → **a tela sobe toda vez que ele tenta
  atualizar o checklist**, o checklist **não aparece** durante o
  turno e no fim aparece **tudo de uma vez** — idêntico ao pré-B6.
- **Evidência encadeada (VD + DB, turnos S/T)**:
  1. Linha do plano atualiza **in-place ao vivo** no DB (seq sobe,
     itens viram um por um, status `streaming`→`completed`).
  2. `conversation-invalidated` sai a cada mudança (dedupe por texto).
  3. O app **busca a página** a cada invalidated e a resposta
     **contém** a linha do plano (`hasPlan=true`, `active=true`,
     medido com log temporário já removido).
  4. Mesmo assim o cartão **não renderiza mid-turn** nos
     screenshots VD (só no completion), e no físico cada reload
     mid-turn **reseta o scroll pro topo** (o sintoma relatado).
- **Hipóteses p/ retomar (não investigadas — pausa do dono)**:
  (a) o app instalado só projeta o cartão no estado não-streaming
  (projeção ao vivo via thinking-row/`planSteps` do runtime-
  snapshot, não via página) — verificar se os `planSteps` chegam
  populados mid-turn e se o peer reclama `agent-plan-steps-v1`;
  (b) o `applyPage` mid-turn perde a âncora porque a linha nova
  entra no meio da lista visível — mitigação possível: não emitir
  invalidated mid-turn (troca salto por invisibilidade, ruim);
  (c) paridade fina com o Bun: conferir se o Bun emite
  `conversation-delta` p/ a mensagem do plano (delta-buffer) além
  do snapshot — se emite, esse é o canal que renderiza ao vivo.
- **Não regredir**: B6 (DB in-place + fim sem salto no VD) vale;
  não reintroduzir DELETE+INSERT nem flood de sync por update.

### B9 — Prompts de rotina aparecendo no chat principal (ALTA, FIX NO HOST — validar no device)
- **Sintoma (físico, dono, 2026-12-11)**: instruções de rotinas
  agendadas ("Manutenção diária dos clones git…", "Resumo diário
  dos grupos…") aparecem como bolhas de usuário no chat principal
  do agente, como se o dono tivesse pedido aquilo.
- **Causa**: `Driver.Execute` roda a instrução via `RunOnceAgent` →
  `beginTurn`, que persistia a prompt **sempre** como user message
  plana (`itemType ""`, sem payload). O Bun carimba a mesma linha
  com `itemType "routine"` + identidade
  `{routineId,runId,name,scheduledFor}` (drain-scheduler.ts) e o
  app então mostra só uma linha compacta de marcador (`if
  (message.routine) continue` pula a bolha em chat-messages.ts);
  sem o payload, cai no caminho de bolha normal. O resto do host
  já esperava o shape Bun (analytics `turns_ext.go` exclui
  `item_type='routine'`).
- **Fix**: `RunOptions.RoutinePrompt` + `InsertRoutinePromptMessage`
  (coluna `item_type='routine'`, JSON com o payload validado) +
  `RunContext.ScheduledFor` (scheduler, webhook e manual-test passam
  o mesmo valor do InsertRun) + projeção `routine` em
  `ConversationMessage` (chave omitida se inválida → fallback bolha
  plana, nunca drop). Testes: `TestValidRoutinePromptRef`,
  `TestRoutinePayloadProjection`,
  `TestInsertRoutinePromptMessageRoundTrip`,
  `TestPersistRoutinePromptMessage{Stamped,PlainWithoutRef}`.
- **Validação**: hermético `TestExecuteStampsRoutinePrompt` verde
  (turn real via stub ACP persiste a prompt com a shape); tentativa
  de disparo manual no aparelho recusada com 404 honesto porque a
  rotina-alvo (zram) está inativa — sem efeitos colaterais forçados.
  Device live pendente da próxima rotina agendada (ex.: git-sync
  diário 10h): deve renderizar só a linha de marcador.
  Sanity pós-deploy (binário `bba1e2e7…`, turno `90076e19` via VD):
  envio ✓ resposta `ok` ✓ cauda estável, sem salto.
- **Status 2026-12-11 (onda de auditoria)**: commitado em `da84413`
  (+ refinamento `ScheduledFor` real no manual-test). Deploy + gate
  pendentes no fechamento da onda (ver §Onda de auditoria).

### Onda de auditoria 2026-12-11 — varredura total do host Go vs Bun
Quatro frentes paralelas (contrato wire, sync/turn-lifecycle,
textos de erro + capabilities, higiene), todas lidas dos dois lados.
Achados HIGH/MED corrigidos em `7b241c8` (sync/turn), `d277194`
(wire), `ff19599` (textos EN), `db8bd56`/`2e1ab54` (higiene):

- **Sync/turn (todos HIGH, corrigidos)**:
  (a) failed/interrupted sem resposta deixavam `activeTurnId` stale
  + plano streaming para sempre → `finishTurn` sempre faz flush
  (sync-log, não evento; quiet preservado);
  (b) `turn-started` sem flush pós-`SetActiveTurn` → flush adicionado
  (indicador de digitação para clientes sync-only);
  (c) `SetActiveTurn` ignorava erro → `setActiveTurn` loga;
  (d) cartões de feedback e marcadores de rotina persistiam sem
  flush → `emitFeedbackCard` resolve agente via `AgentForThread` +
  hook `OnConversationChanged` do scheduler ligado ao flush;
  (e) `OnTurnFailure` (queue timeout) emitia `retry` para peer sem
  `agent-turn-retry-v1` → via `EmitMapForPeers` com strip;
  (f) webhook runs eram loud (`Quiet:false`) → `Quiet:true`
  (quietRoutineRun: source==webhook; teste manual segue loud);
  (g) one-shot completava o trigger antes de inserir o run (run
  perdido se o insert falhasse) → insert primeiro, `RetireOnce`
  depois (`executeInsertedRun` compartilhado);
  (h) log de canal `since` sempre resetava (flicker/rebuild) →
  diff via journal `sync_channel_message_*` (triggers existem no
  DB do aparelho);
  (i) linha over-1MB matava a inscrição sync → `fitSyncValue`
  corta o texto (fittedMessage parity, budget 768KB).
- **Wire (corrigidos)**:
  (a) `validIdentifier` contava bytes com teto 160 + regra de
  charset sem par no contrato → `utf16Len ≤ 128`, sem charset
  (idem `files.isIdentifier`, `skills.validIdentifier`); campos de
  provider usam novo `isProviderRef` (`^[a-z][a-z0-9-]{0,63}$`);
  testes que fixavam a regra antiga atualizados para o contrato
  (ids com espaço são legais; inválido = >128 unidades);
  (b) truncamentos de texto do wire em runes → `truncateUTF16`
  (mensagem, feedback, markers, setting-link);
  (c) plano sem clamp (texto/id/explanation over-limit ou id
  duplicado derrubava a mensagem inteira) → `clampPlanSteps`
  espelhando `clampConversationPlan`;
  (d) reactions aceitavam qualquer objeto como actor → shape
  estrito (user | agent+id | bot+id) + emoji precisa de
  não-ASCII (heurística RGI); elemento inválido cai, nunca a msg.
- **Textos de erro (corrigidos, lote mecânico)**: file chips,
  email-files, instance-transfer admin, mapa do vault, canais,
  message-delete, queue-edit, compaction/reset, channel-context,
  turn-retry, agent-settings, workflow-node, routine
  flows/recovery/run-command/run-places/pause-reasons/check-scripts/
  workspace-directory/recap, email IMAP sem suporte. Verificado
  byte-exato contra `packages/i18n/src/messages/en/*`.
- **Higiene (corrigidos)**: `newRequestID` sem panic (fallback
  timestamp+counter); log de Slack-answer undeliverable;
  notes de conector com contexto destacado + timeout 15s;
  panic de hook do vault logado; timestamps de handler em
  millis; erros de AcquireTurn/Wait logados.
- **Higiene (verificado limpo, sem mudança)**: tzdata — já é
  embarcado (`_ "time/tzdata"`), então `LoadLocation` só falha
  em nome inválido e aposentar a rotina continua correto
  (teste `TestSchedulerTickRetiresPassedSchedule` mantido);
  push send-path sem data race (campos lidos são write-once);
  subagents tracker thread-safe; extras staged-save.
- **Verificados limpos (sem mudança)**: status literals, delivery
  statuses, plan steps, routine markers, task/subagent/memory
  enums, attachment bounds, delivery position, readState, order
  format/cursor/barrier, frame guards em bytes; push send-path
  sem data race (campos lidos são write-once); tracker
  thread-safe (todowrite segue síncrono); extras staged-save
  (falha aparece na próxima chamada mutante).
- **Re-verificados na onda (falso-positivo do audit, sem mudança)**:
  notification-rules enforcement — o gate JÁ está ligado
  (`push.Options.Rules` via `newPushNotificationRulesGate`,
  consultado em `reachesLocked` e no send path); o comentário
  de cabeçalho que dizia o contrário está defasado. WhatsApp
  agent caps JÁ são gateadas por transporte live
  (`len(announcedWA) > 0`); só extra/status anunciam por engine
  existente (superfícies de leitura; sem driver de envio).
- **Conhecidos, documentados, NÃO corrigidos (decisão explícita)**:
  (a) esquema de cursor `thread-journal` vs Bun `thread` + falta
  de queue-mark — divergência só afeta migração entre hosts;
  trocar agora forçaria reset de todos os clientes; aceitar;
  (b) `itemType` em `agent-task-conversation-delta` é descartado
  pelo decoder do app (thinking não resolve na trilha de task) —
  corrigir exige mudar o decoder do app, fora do host;
  (c) `senderMember`/`senderAgentId` no path IPC (Go emite só
  `senderBotId`, válido no V1) — falta tradução per-peer tipo
  `toWireAgentKeys`; sem ela, nome/avatar do sender não rende
  no IPC. Direção registrada;
  (d) skip-policy com usage-limit + live-deliveries (Bun usa
  `hasLiveRun`, não contagem de linhas) e skipped-occurrence
  accounting em vez de run `cancelled` — redesenho com risco;
  (e) RPC sem bound por peer (DoS teórico; phone é o único
  cliente) — precisa desenho (semáforo com drop, sem deadlock);
  (f) `subagents` updates fora de ordem entre goroutines —
  tracker é thread-safe; só todowrite tem garantia de ordem
  (suficiente para o plan card);
  (g) textos sem fonte EN no Bun (key rotation, browser
  headless, nil-seam muted, step-execution/secret-rotation) —
  mantidos honestos, sem paridade inventada;
  (h) comentários PT-BR em código (convenção EN) — cosmético,
  fora do escopo da onda.

### Reboot — PROVADO (2026-12-10)
- Aparelho reiniciou ~14:08 -03; log do host registra
  `2026-12-10 14:08:12 start:` no mesmo minuto do boot (KSU → Go
  auto-start), `host_impl=go`, `signed_in`, peers conectando depois.
  Item encerrado — não repetir o teste sem motivo.

---

## Debug/instrumentação (RESOLVIDO em `e9780d8`)
- `evt seq=…` (`go/internal/remote/events.go`): gateado por
  `OPENBOT_HEADLESS_DEBUG_FRAMES=1` no conf (default desligado);
  inclui `conversation-invalidated` quando ligado. O ring
  `/v1/debug/events` sempre grava (limitado, em memória).
- `turns: todo-update …`: **removido** (parser provado + testes).

## Como reproduzir/capturar (celular)
- Probe: `bash ~/.cache/openbot-debug/capture.sh <outdir>` (tails do log do
  host, dump de tela a cada 6s). Saída em `~/.cache/openbot-debug/cap*`.
- Eventos: `grep 'evt seq=' /var/lib/openbot/openbot-headless.log`
  (só com `OPENBOT_HEADLESS_DEBUG_FRAMES=1` no conf) ou
  `curl --unix-socket /run/openbot-headless/control.sock http://openbot/v1/debug/events`.
- DB: `sqlite3 /var/lib/openbot/.config/OpenBot/openbot.db "SELECT turn_id,
  author, item_type, status FROM projection_thread_messages ORDER BY
  created_at DESC LIMIT 20;"`.
- Reiniciar app do zero: `adb shell am force-stop run.openbot.mobile &&
  adb shell monkey -p run.openbot.mobile -c android.intent.category.LAUNCHER 1`.
