# Prompt — Deivinho: migração do host para Go (100%)

> Para: **Deivinho Home** (agente de nuvem/build do dono, via DeiviBot).
> De: orquestrador DeiviCel (sessão principal no aparelho).
> Repo: `Deivisan/OpenBot-Server`, branch **`go`**. Código/comentários/commits
> em **inglês** (convenção do repo); este prompt em PT-BR (teu contrato DeiviBot).
> Ao fim de cada fase: apende uma seção datada em **Progresso** (fim deste
> arquivo) no mesmo commit da fase — este doc é o canal vivo da migração.

## Missão

Transformar o esqueleto `go/` (hoje 24 linhas, sidecar atrás do Rust) no
**host headless completo em Go**: mesmo contrato do host Bun atual
(control socket, Team API, Signal/WebRTC, ACP, SQLite), incluindo **todas**
as superfícies da wave2 que acabaram de entrar no Bun. Quando a suíte final
estiver verde, o orquestrador faz pull aqui, deploya no aparelho com
`openbot-host-mode go` e testa — tu **não** deploya nem reinicia host nenhum.

## Decisões travadas do dono (não reabrir)

1. **Go total**: o Go substitui o Bun como host shipped quando estiver verde
   nos mesmos gates. Nada de sidecar híbrido Bun+Go por família.
2. **Só provider `opencode`** (OpenCode-Rodin via ACP, binário externo,
   shim `--version` já existe em `/var/lib/openbot/bin/opencode-rodin` no
   aparelho). Nenhum outro provider, nenhuma conta de provider no app.
3. **Sem browser Electron** (RAM). Browser = extensão futura do Rodin para
   Chrome externo (Server #21) — fora desta missão, exceto responder os
   shapes honestos de recusa como o `HeadlessBrowserHost` do Bun.
4. **Módulo KSU continua `0.1`** — não bumpar versão por migração.
5. **Nunca dois hosts no mesmo `control.sock`.** Troca só via
   `openbot-host-mode` (ela já conhece `go`: confira `scripts/openbot-host-mode`
   na branch `bun` e reuse o conf `openbot-headless-go.conf`).
6. **Capability só com produtor real**: nada de anunciar rota sem fonte de
   dados viva por trás (regra que sempre valeu no Rust/Bun).
7. **Compatibilidade de dados é P0**: o Go lê os MESMOS arquivos de userData
   que o Bun escreve — SQLite das projeções team-API e os stores JSON
   cifrados (credenciais, vault, conectores). O formato de cifra é o envelope
   **obk1** de `secret-storage-cipher.ts` no fork: implemente compatível
   (ler **e** escrever) e prove com fixture escrita pelo Bun. Store ilegível
   = migração reprovada, não é detalhe.

## Fontes de verdade (nesta ordem)

1. **Contratos** (o que o app fala): fork `Deivisan/openbot`,
   `packages/contracts/src/team-protocol/*.ts` — pin atual na branch viva
   `headless-server-mode-0850` @ `e65d5921e7` (ver `docs/REPOS.md` deste repo).
   O fork é **somente-leitura** nesta missão: gap de contrato se anota no
   Progresso, não se edita o fork.
2. **Comportamento de referência**: host Bun
   (`packages/server-headless/src/` no fork, mesma branch) — é a
   implementação que o app usa hoje, wave2 incluída.
3. **Blueprint de rotas/ACP/SQLite**: branch `rust` deste repo
   (`rust/openbot-headlessd`, ~82 capabilities, suíte remote-e2e offline).
   Porte a lógica revalidando contra os contratos atuais (v0.87) — nomes de
   campos mudaram desde lá (ex.: `botId` em rotinas, limites em unidades
   UTF-16 do JS, `kind:"once"` fora da lista recorrente; lições em
   `docs/device-bugs-2026-12-08.md` nos dois repos).
4. **Medições**: `docs/bun-ram-idle-2026-12-08.md` (baseline Bun e estimativa
   Go: host idle alvo **≤80 MB**, threads sob controle) e
   `docs/measured.md`; orçamento em `scripts/memory-check.sh` (host ≤450 MB
   era teto do Bun — o Go deve ficar muito abaixo; reporte teu número).

## Fases (exit criteria por fase, commits atômicos `tipo(escopo): resumo` em inglês)

### P0 — Daemon e contrato de controle
- `openbot-go-hostd` sobe, escuta o control socket em
  `/run/openbot-headless/control.sock` e responde `/v1/status`,
  `/v1/metrics`, `/v1/models`, `/v1/logs` com os **mesmos campos** que
  `bun/openbot-headless` e o painel consomem (`host_impl=go`).
- Ciclo de vida via controller sem fork de contrato: start/stop/status
  funcionam com o host Go no lugar do Bun (teste local com socket em tmp).
- Exit: `go vet` + `go test` verdes; status JSON lado a lado com o do Bun
  (diff de chaves anexo ao Progresso).

### P1 — ACP + identidade + SQLite
- Cliente ACP v1 p/ o binário `opencode` (caminho via `OPENBOT_OPENCODE_PATH`,
  default shim do aparelho): initialize, probe de modelos/efforts, sessão por
  agente, streaming de turno, interrupt — espelhando o cliente Rust arquivado.
- Leitura/escrita award-compatible dos stores SQLite existentes (mesmos
  paths de userData; fixture Bun→Go e Go→Bun nos dois sentidos).
- Exit: turno real pelo CLI local (sem app) com o agente Rodin limpo em
  ambiente de teste; stores cruzados legíveis.

### P2 — Team API core + bridge Signal/WebRTC
- Dispatch das rotas core (auth/pares, agents, threads/tasks, fila, rotinas,
  anexos, buscas, pins/reações, settings por agente) conforme os codecs do
  pin atual; guard equivalente ao `check-capability-routes.py` (capability
  anunciada ⇒ rota com handler) — adapte o script ou gere o manifesto de rotas
  a partir do código Go, com teste que falha em rota faltante.
- Bridge WebRTC com **pion**, reproduzindo os comportamentos P0+P1 já
  provados no Bun (audite no bridge-check do fork):
  backpressure com drain (bufferedAmount ≤1MiB, falha após 60s),
  `resumed` re-key por sessionId sem recriar peer saudável, Signal serializado
  com falha só do peer (candidato duplicado/atrasado ignorado), hello com
  `goAway:true`, retry de publicação com backoff+jitter (60s em rate-limit/1008),
  `permission_denied` **não**-terminal (busy é), TURN renewal 45min com
  `setConfiguration` nos peers vivos, deadline `ready` 30s, `turn-refresh` 4min,
  re-confirmação de cliente pós-reconnect (ghost derrubado), drop de half-open
  no moveSignal, frame pelo `maxMessageSize` negociado do SCTP.
- Exit: suíte hermética própria espelhando `webrtc-bridge-check.ts`,
  `headless-remote-host-check.ts` e um remote-e2e offline estilo Rust
  (Signal falso + simulador de app: parear→auth→rpc→chat streaming→anexo→interrupt).

### P3 — Superfícies da wave2 (todas, sem exceção)
Na mesma ordem de entrega do Bun, cada uma com check hermético estilo
`packages/server-headless/scripts/*-check.ts` do fork:
1. **Skills** (#12): biblioteca local (`SKILL.md` bundles), marketplace service,
   tools do agente, managed skills, preference de skill-learning e o learner
   (via MemoryReview equivalente ou o writer de skills do ACP — produtor real
   ou não anuncia).
2. **Push** (#17): registro android preservado + sender pelo **relay central**
   (mesma API `sendPushNotification` que o Bun usa — sem credencial FCM local),
   evento fim-de-turno com semântica held/away e **falha sempre logada**.
3. **Vault** (#13): vault local + Bitwarden/1Password/ProtonPass sobre o obk1
   compatível do P1; CLI de conector externa quando presente, status honesto
   desconectado quando ausente.
4. **Conectores** (#14): GitHub (device flow, URL só logada) + messaging
   (Slack/Discord/Telegram/WhatsApp drivers; ingress pelo relay central como
   no Bun) + channels pass-through.
5. **Voz** (#16): transcrição real — cloud Groq batch + ElevenLabs realtime
   (websocket), e local **somente** se houver runtime/arm64 funcional senão
   erro nomeado honesto. Speech/TTS: só ligue se houver rota team-API
   consumidora no pin atual (hoje não há — adapter pronto, rota não).
6. **Extras** (#18): dashboard, sidebar pins/layout, library folders,
   templates (preview/publish), import de agente + Hermes. Install-from-
   template depende do slot `marketplaceAgents` — igual ao Bun, gated honesto.

### P4 — Gates, medição e handoff
- `scripts/verify-go.sh`: shell syntax dos scripts novos + `go vet` +
  `go test ./...` + checks herméticos da P2/P3 + guard de capabilities
  (espelho do papel do `verify-headless.sh --fork`).
- Amostragem idle com `scripts/ram-idle-sample.sh` contra host Go em tmp
  (host-only, sem turno): reporte host RSS/threads vs baseline Bun
  (host-only assentado ~150MB, boot ~450MB; alvo Go ≤80MB).
- Binário: só fonte no git. O orquestrador cross-compila/usa teu artefato
  `linux/arm64` do CI ou build local dele no pull — **não deploye no aparelho**.

## Restrições operacionais tuas (DeiviBot)

- Trabalho só na branch **`go`**; push dela é liberado (ciclos: commit pequeno
  e frequente, conventional commits, trailer
  `Co-authored-by: OpenBot <335604065+openbotgit[bot]@users.noreply.github.com>`).
- **Não** tocar `bun`/`master`/`rust`, **não** editar o fork, **não** relesase,
  **não** reiniciar/deployar nada no DeiviCel, **não** commitar segredo.
- Achou segredo em repo: avisa o dono e remove na mesma sessão (regra DeiviBot).
- Build local: `go build`/`go test` funcionam em qualquer Linux; se tua
  máquina não for arm64, cross-compile `GOOS=linux GOARCH=arm64` só p/ smoke
  de inicialização quando der.
- Dúvida de produto (ex.: ligar TTS sem rota, provider além de opencode):
  **pare e registre `PERGUNTA ao orquestrador:` no Progresso** — não decida sozinho.

## Progresso

<!-- Deivinho: anexe datado por fase. Última entrada do orquestrador: 2026-12-08,
     suíte Bun completa verde no aparelho (wave2 em produção). Go parte do esqueleto. -->

### 2026-12-08 — P0: daemon e contrato de controle (Deivinho)

**Implementado** (`go/internal/host`, `go/cmd/openbot-go-hostd`):
- `openbot-go-hostd` sobe, escuta o control socket Unix (default
  `/run/openbot-headless/control.sock`, `OPENBOT_HEADLESS_CONTROL_DIR` para
  teste em tmp) e serve `/v1/status`, `/v1/health`, `/v1/metrics`,
  `/v1/models`, `/v1/logs`.
- `/v1/status` em key=value, dialeto Bun (`text/plain`, `formatLines`: valor
  vazio é omitido, CR/LF colapsa para um espaço). Campos: `version`,
  `host_impl=go`, `account`, `server`, `server_name`, `server_message`,
  `memory_level`, `memory_limit`, `memory_available`, `turn_limit`, `agent`,
  `agent_state`, `config_loaded`, `models`, `model`, `uptime_s`.
- `/v1/metrics` JSON campo a campo igual ao Rust (`pid`, `host_impl`,
  `rss_mb`, `threads`, `uptime_s`, `ram_total_mb`, `ram_available_mb`,
  `load1` string, `cores`, `version`, `agent`, `config_loaded`).
- `/v1/models` devolve `[]` (o `Acp::models()` do Rust sem sessão); `/v1/logs`
  é o tail do Rust (`?n=` default 60, max 2000, últimos 256 KiB, descarta a
  primeira linha parcial, 404 `no log configured` sem `OPENBOT_HEADLESS_LOG`).
- Ciclo de vida espelhado do Rust: recusa socket de host vivo (pidfile +
  probe de conexão), remove socket obsoleto, socket 0600, pidfile 0644,
  `--version`/`--help` antes de bindar, SIGINT/SIGTERM/SIGHUP removem socket
  e pidfile. `OPENBOT_HEADLESS_VERSION` default: the build stamp from `go/VERSION` (`0.3`; CI injects `-X main.version`), overridable at runtime.
- Controller (`bun/openbot-headless`): `bun_pid` reconhece o comm truncado
  `openbot-go-host` (15 chars) e `host_impl` passa a detectar Go pelo cmdline
  e pelo `HOST_BIN` (antes, parado com `HOST_BIN` setado, dizia `rust`).
- `scripts/openbot-host-mode` ganhou o modo `go`: `ensure_confs` cria
  `openbot-headless-go.conf` com `HOST_BIN` + `HOST_MATCH=openbot-go-hostd`.

**Recon (o que o Bun realmente serve):** o `ServerMode` do fork pinado
(`src/main/server-mode.ts` @ `e65d5921e7`) só serve `/v1/status` no control
socket (+ login/name/mobile-connect/logout); **não existem `/v1/metrics`,
`/v1/models` nem `/v1/logs` no Bun** — o controller calcula métricas do
`/proc` e faz tail do arquivo de log. Os três endpoints seguem o blueprint
Rust, único host que os serve no socket. Diff de chaves do `/v1/status`
**ao vivo** (host Bun rodado nesta VM com o alias Electron documentado do
fork, revertido depois; host Go no mesmo tmp):
- Bun ao vivo: `version=0.0.4-headless`, `account=loading` (transiente;
  depois `signed_out`), `server=online`,
  `server_name=openbot-headless-test` (identidade do team store),
  `server_message=the remote host is not published`,
  `memory_level=critical`, `memory_limit=8386400256`,
  `memory_available=443641856`, `turn_limit=8`.
- Go ao vivo: mesmas 9 chaves (`version`, `account`, `server`,
  `server_name`, `memory_level`, `memory_limit`, `memory_available`,
  `turn_limit`, + `server_message` presente no código e omitida por estar
  vazia), `memory_limit` e `turn_limit` idênticos; `account=signed_out`;
  `server_name=openbot` (hostname — o team store chega no P2).
- Só no Go (extras do Rust que controller/painel já leem): `host_impl`,
  `agent`, `agent_state`, `config_loaded`, `models`, `uptime_s`.
- Só no Bun: `email`, `account_issue`, `account_message` — dependem da
  sessão CentralAuth, que não existe no P0 (P2); o Go responde
  `account=signed_out` honesto.

**Decisões registradas (não são PERGUNTA, seguem o blueprint Rust):**
- `server=online` (paridade Rust). O Bun diria `idle` pré-Team-API; o P2
  revisita quando a Team API existir.
- `agent_state=starting`, `config_loaded=0`, `models=0`, sem `model` — sem
  cliente ACP no P0 (P1).
- `formatLines` omite vazios (semântica Bun); o Rust emite `model=` vazio.

**Correções ao brief:** `scripts/openbot-host-mode` na branch `bun` **não**
conhecia `go` (só `rust|bun`) e não existia `openbot-headless-go.conf` —
ambos foram criados aqui. O header do script ainda diz que rust é o padrão;
a reescrita do framing fica para o orquestrador.

**Verificação:** `gofmt` limpo, `go vet ./...` verde, `go test ./...` verde
(11 testes: thresholds de memória/turno, `formatLines`, shape do status,
endpoints sobre socket Unix real incl. tail de log e 404/405). Ciclo de vida
via controller em runtime tmp: `start` online em 1s, `status` e
`status --json` com `host_impl=go`, `metrics`, `is-active` 0/3, `stop` em 1s
e `status` offline com `manual_stop=1`. Segunda instância recusa
(`another host is running`). RSS ocioso **8 MB**, 8 threads (alvo P4 ≤80 MB;
baseline Bun host-only ~150 MB assentado, boot ~450 MB).

**PERGUNTA ao orquestrador:** nenhuma nesta fase.

### 2026-12-08 — P1: ACP + identidade + SQLite (Deivinho)

**Implementado** (`go/internal/acp`, `go/internal/store`):
- Cliente ACP v1 (`client.go`): NDJSON/JSON-RPC 2.0 sobre stdio com
  `opencode acp`; `initialize` (sem client capabilities, como o Rust),
  `session/new` (`mcpServers: []` honesto), `session/prompt` (coleta de
  chunks + chunk sink ao vivo), `session/cancel` (não-bloqueante via
  TryLock — nunca trava atrás de warm-up), `session/set_config_option`
  (marcador `"type": "boolean"`), `set_model`, `reset_session`, `shutdown`.
- Hold de permissões (`pending.go`): `session/request_permission` segura
  p/ o usuário (TTL 600s, janela de hold 600s), distinção approval vs
  question, `bestPermissionOption` (allow_once → allow_always / reject_once
  → reject_always), `RespondToApproval` / `RespondToPrompt`,
  `CancelAllPending`, expiração como `cancelled`.
- Settings (`settings.go`): `SessionSettingsSnapshot` portado do Rust
  (filtra model/effort/mode/security, achata selects agrupados com `group`).
- Path (`path.go`): `ResolvePath()` espelha o Bun (`OPENBOT_OPENCODE_PATH`
  → shim `/var/lib/openbot/bin/opencode-rodin` → runtime scan com sort
  numérico → `"opencode"`); construtor limpo p/ o daemon:
  `New(command, version)` e `NewFromEnv(version)`.
- Cifra obk1 (`obk1.go`): envelope `"obk1"` + IV(12) + tag(16) +
  ciphertext, AES-256-GCM; key file `<userData>/secret-storage.key`
  (base64 de 32 bytes + `\n`, 0600, criado atomicamente via temp + hard
  link + fsync, igual ao TS); `Encrypt`/`Decrypt`, `Seal`/`Open` em base64
  (forma dos JSON stores); não-obk1 → `ErrNotObk1` (sem safeStorage no
  headless).
- SQLite (`db.go`): `modernc.org/sqlite` v1.64.0 (Go puro, cross-compila);
  `DBPath` com as regras do Rust (`<userData>/openbot.db`, fallback
  `.config/OpenBot/openbot.db`, userData-arquivo é o próprio DB); conexão
  única serializada; `busy_timeout` 5 s; `foreign_keys` ON (igual ao
  `DatabaseSync` do Bun); `CheckSchemaVersion` (recusa `user_version > 1`,
  carimba 1 em DB gravável); `Query` genérica (BLOBs como base64), `Exec`,
  `TableExists`.
- Paths (`paths.go`): `UserDataDir()` (env `OPENBOT_HEADLESS_USER_DATA`,
  default `~/.config/openbot-headless-test`, igual ao Bun), `KeyPath`.
- JSON stores (`jsonstore.go`): `ReadJSON` / `WriteJSONAtomic` (temp +
  fsync + rename + fsync do dir, perm à escolha, 0600 p/ segredos).
- Merges em `go`: SQLite `e03082b` (`f4ad8bd` + `985bd40`), ACP `83cb417`
  (`f174762` + `bc39650`). ACP é stdlib puro (sem dependência nova,
  `go.mod` intocado); SQLite adiciona `modernc.org/sqlite v1.64.0` (+
  `golang.org/x/sys v0.49.0`, `modernc.org/libc v1.80.1`, `mathutil
  v1.7.1`, `memory v1.12.1`).

**Bugs achados e corrigidos no caminho:**
- `cmd.Env` não era passado ao filho — o stub rodava a suíte inteira
  aninhada (fork-bomb, 388 órfãos, EAGAIN). Corrigido (e os órfãos foram
  mortos).
- `resetLocked`/`Shutdown` apagavam o turn context — o primeiro
  `EnsureStarted` limpava o contexto que o chat path setou antes do
  `Prompt`, então nada era segurado. Agora o turn context é do chamador
  (só `ClearTurnContext` limpa); sobrevive a restart dentro do mesmo
  turno — desvio deliberado do Rust, que perdia o hold no retry.
- Data race no mapa `held` — `resetLocked`/`Shutdown` o trocavam sob `mu`,
  mas `PendingRequests`/`takeHeld` leem sob `heldMu`. Agora a troca é sob
  `heldMu` (ordem `mu`→`heldMu`, sem ciclo reverso). Criação do timer de
  expiração movida para antes da inserção no mapa (outro race).

**Decisões registradas (não são PERGUNTA, seguem as fontes):**
- `busy_timeout` 5 s (valor provado do Rust) em vez dos 2 s default do
  `agent-database-host` do Bun.
- `foreign_keys = ON` (igual ao `DatabaseSync` do Bun).
- BLOBs voltam como base64 em `Query` (shape JSON do Rust).

**Verificação:** `gofmt` limpo, `go vet ./...` verde, `go test` verde
(`-race -count=3` no acp; `./...` verde). Smoke cross-compile
`GOOS=linux GOARCH=arm64` OK (store com `GOMAXPROCS=1 -p 1`; acp stdlib
puro). Testes: 19 funções no acp (stub ACP via re-exec do próprio binário
de teste, modos basic/permission/question/hang/exit-early/garbage; cobrem
turno, sink, auto-answer, hold+resposta, cancel, reset, timeout, morte do
agente com retry, linhas malformadas, snapshot, normalização de models,
chaves e opções); 11 funções no store (round-trip obk1, prova de layout
contra o TS, key file, erros, `Seal`/`Open`, `DBPath`, open/query/write,
`user_version`, recusa de schema 2, read-only). Prova de layout
(`TestEnvelopeLayoutMatchesTS`): reconstrói o envelope a partir da
construção do TS com chave/IV fixos e compara byte a byte + offsets +
abertura cruzada com GCM cru. Merge final (`83cb417`) com `go vet` +
`go test` verdes (acp, host, store, teamapi ok), push `e03082b..83cb417`.

**O que falta (para fechar P1):** turno real pelo CLI local com o agente
Rodin em ambiente de teste (o binário opencode só existe no aparelho; sem
teste contra o opencode real ainda); prova com fixture escrita pelo Bun —
o codec + self-test de layout estão feitos, mas a fixture Bun→Go e Go→Bun
nos dois sentidos depende do orquestrador fornecer uma fixture escrita
pelo host Bun (anotado no `doc.go` do pacote). Sem ela, a compatibilidade
é provada contra o código-fonte do TS, não contra bytes reais do Bun. Sem
wiring no daemon/dispatcher (integração é no merge, pelo coordenador).

**PERGUNTA ao orquestrador:** nenhuma nesta fase.

### 2026-12-08 — P2: Team API core + bridge Signal/WebRTC (Deivinho)

**Implementado** (`go/internal/teamapi`, `go/internal/webrtc`):
- Dispatcher Team API (`teamapi.go`): por método+segmentos de path
  (`{name}` captura 1 segmento); resultado `{status, body}` espelhando o
  Rust (`http_result`); erro no formato do frame de erro Rust
  (`{error:{code, message, retryable, status}}`); `Compatibility()`
  (`{appVersion, protocol:{minimum:9, maximum:10}, capabilities, absent}`);
  `Validate()` (guard) e `Capabilities()` gerados a partir da tabela de
  rotas.
- Store mínima (`store.go`): interface `Store` (`ListAgents`, `Agent`,
  `ListTasks`), tipo `Task` no shape do `task_value` Rust, sentinela
  `ErrAgentNotFound`, `truncateUTF16` (limites do wire em unidades UTF-16
  do JS, com descarte de high surrogate órfão) e `validIdentifier`.
- Primeiras rotas (`agents.go`, `tasks.go`): `GET /v1/agents` (array dos
  `bot` JSONs de `projection_agents`; vazio responde `[]`), `GET
  /v1/agents/{id}` (404 `agent_not_found`), `POST /v1/agent-tasks/list`
  (`{agentId}` exato, como o decoder `exact` do contrato) →
  `{agentId, tasks, limit: 1}`, só tarefas vivas, cap 50; validação de
  corpo (400 `invalid_request`); rotas declaradas sem produtor.
- Rotas restantes (`threads.go`, `conversation.go`, `pages.go`, `pins.go`,
  `reads.go`, `search.go`, `sqlstore.go`): **35 rotas servidas com produtor
  real** — threads rename/delete (`agent-threads-v1`: rename valida título
  ≤120 runes, sem controle; delete faz repoint do agente p/ outra thread
  viva ou rotate `openbot-thread-<uuid>` quando é a última; limpa
  pins/reads/mensagens/tabelas do agente + anexos); tasks read/close/reopen
  (`agent-tasks-v1` parcial: read devolve snapshot de conversa, 100 msgs,
  ~1,2M chars, oldest-first, projeção Rust; close/reopen atualizam
  `status`/`closed_at`/`updated_at`); thread reads list/mark
  (`agent-thread-reads-v1`: unread = visíveis não-usuário após o cursor;
  cursor inválido → null, cursor sumido → última mensagem, sem cursor →
  tudo não lido; mark só avança, nunca retrocede); read-older
  (`agent-thread-pages-v1`: limit 0..=100, cursor base64url `{version:1,
  offset}`, guarda de 1,2M chars); thread-message-search
  (`thread-message-search-v1`: LIKE pré-filtro no termo mais longo +
  checagem in-Go dos demais termos, exclusão de ruído de eventos e threads
  arquivadas/canal, cursor de paginação, orçamento de 2 MiB); message-pins
  list/set/read-thread (`message-pins-v1`: cap de 50 pins, read-thread
  devolve a página terminando no pin com `hasOlder`/`hasNewer`).
- SQLStore (`sqlstore.go`): adaptador da interface `Store` (~20 métodos)
  sobre `internal/store` (SQLite modernc). Queries parametrizadas,
  transações p/ escritas multi-statement, tolerância a tabelas ausentes
  (lê como vazio).
- Capabilities anunciadas (7, guard `Validate()` verde): markers baseline
  + `agent-threads-v1`, `agent-thread-reads-v1`, `agent-thread-pages-v1`,
  `thread-message-search-v1`, `message-pins-v1`. `agent-tasks-v1` continua
  **não** anunciada (start/send/stop sem ACP). `absent` =
  `mac-apps-limit-v1`, `workspace-only-process-limit-v1` (igual ao Rust).
- Honest 400 (sem produtor, não anunciados): tasks start/send/stop
  (precisam do cliente ACP — P1); queue list/reorder, active-queues,
  from-queued-message (precisam do runtime de fila em memória); routines
  REST + routines-once (precisam da validação do store de rotinas +
  scheduler); agent-thread-files start/send (precisam do ACP + caminho
  binário de transferência); session-settings read/set/reset (precisam do
  `configOptions` do ACP — P1); auth/peers (não existe rota de auth na Team
  API; pareamento/auth é a camada Signal/WebRTC).
- Framing v2 (`framing.go`): OBW2, header 17 B, string curta = 1 text
  frame, resto chunkado (cap 64 KiB), >2 MiB rejeita, `PayloadDecoder` (16
  assemblies, 8 MiB, expiração 30 s, UTF-8 fatal),
  `NegotiatedMaximumFrameBytes` (remote SDP → local → 64 KiB).
- Signal (`signal.go`): decode estrito por tipo (desconhecido = ignorado,
  delivery = ignorado), hello com `goAway:true` + resume-token-first,
  encoders answer/ice-candidate/turn-refresh, backoff exponencial cap 30 s
  + jitter, hold 60 s em rate-limit/1008 (+spread 5 s), terminal =
  `{session_revoked, authentication_required, host_busy}` —
  `permission_denied` **não** é terminal.
- Bridge (`bridge.go` + `peer.go`): host-only answerer (pion), 4 canais
  (rpc/events/files/desktop, egress recusado), Signal serializado com falha
  só do peer (handler 30 s, decode → falha o signal), `resumed` re-key por
  sessionId sem recriar peer, ready deadline 30 s, TURN refresh 45 min,
  re-confirmação pós-reconnect com ghost-drop (relógio só conta tempo
  online), `moveSignal` (derruba half-open, resolve no ready, 30 s), send
  com drain (≤1 MiB, poll 50 ms, falha após 60 s), fingerprints SHA-256 no
  `connected`, `pathLost`/`pathRestored`.
- Merges em `go`: TeamAPI core `98239e2` (`38ed269` + `dad0a89`), WebRTC
  `b613ea9` (`2bdb137` + `2123364`), rotas restantes `65f8dbd`
  (`06c9436` + `0b845a2`). WebRTC adiciona `github.com/pion/webrtc/v4
  v4.2.29` e `github.com/gorilla/websocket v1.5.3`; o merge teve conflito
  em `go.mod`/`go.sum` (modernc + pion) — resolvido com `go mod tidy`.
  Rotas restantes sem dependência nova.

**Bugs achados e corrigidos no caminho:**
- Regex do fingerprint (`([^\r\n]+)$`) **nunca casava** SDP do pion (CRLF
  — `$` não casa antes de `\r`), então `connected` jamais dispararia nem
  no CI. Corrigido para `([^\s]+)` + teste `TestSDPFingerprintCRLF`.
- `tableExists` dentro da transação travava — o pool tem `MaxOpenConns=1`
  e a transação segura a única conexão (deadlock; existências agora
  resolvidas antes do `BeginTx`).
- `at.task_id` não existe — corrigido p/ `CASE WHEN at.thread_id IS NULL
  THEN NULL ELSE COALESCE(at.legacy_task_id, m.thread_id) END`.

**Decisões registradas (não são PERGUNTA, seguem as fontes):**
- `GET /v1/agents/{id}` não existe nem no Rust nem no Bun (o app lê via
  lista). Implementado como leitura baseline para não varrer a lista; é
  servido mas não pertence a nenhuma capability.
- "Threads list" = `POST /v1/agent-tasks/list`: no protocolo, threads
  **são** tasks (`projection_agent_threads` é o registry de tasks; o codec
  `agent-threads-v1` só tem rename/delete). A listagem de threads passa
  pelo snapshot de tasks.
- Erros de rota desconhecida/método errado seguem o daemon P0 (404
  `not_found` / 405 `method_not_allowed`); rota conhecida sem produtor é
  400 `unsupported` (regra do brief).
- `RestartICE` / `ice-restart` é no-op documentado — pion v4 não tem
  restart do lado answerer; o telefone re-offerta.
- Validação estrita dos corpos de delivery não portada (bridge nunca
  consome); sem chamada explícita de "start transports" (pion inicia no
  `SetLocalDescription`); sem polling do SDP aplicado (pion disponibiliza
  na hora, diferente do werift).

**Verificação:** `gofmt` limpo, `go vet ./...` verde, `go test -count=1
./...` verde. TeamAPI: 28 funções de teste no pacote (13 do core + 15 das
restantes; 50 testes no módulo na verificação das restantes = host 11 +
store 11 + teamapi 28, 0 fail/skip), incl. teste do guard
(`TestGuardFailsWhenAnnouncedCapabilityLacksHandler`: constrói registry
sintético que anuncia `agent-tasks-v1` com só `list` servido e assertiva
que `Validate()` retorna erro nomeando a capability). WebRTC: 35 testes
unitários (framing/signal) + e2e hermético com Signal falso + cliente pion
(`TestBridgeE2E_Basic`, `TestBridgeE2E_MoveAndReconfirm`) + Signal-level sem
ICE (handshake, erros, re-key, ghost-drop) + smoke de loopback. Smoke
cross-compile `GOOS=linux GOARCH=arm64` OK. Merge final (`65f8dbd`) com
`go vet` + `go test` verdes (acp, host, store, teamapi, webrtc ok), push
`83cb417..65f8dbd`. **E2E vivo com skip neste sandbox:** o sandbox bloqueia
`sendto` UDP (`operation not permitted`) — provado com teste de socket cru
(UDP conectado funciona, não-conectado falha). Sem UDP o ICE não conecta;
pion v4.2.29 **não tem ICE sobre TCP** (TCP4/TCP6 comentados como "Not
supported yet"). Os 3 testes vivos têm guarda de sonda UDP e dão skip
aqui, com mensagem explicando — **rodam no CI**, onde UDP funciona. A
lógica Signal/estado está coberta pelos testes que rodam aqui.

**O que falta (para fechar P2):** wiring no daemon P0 / dispatcher
(integração pelo coordenador — pacotes prontos, não conectados); remote-e2e
offline (Signal falso + simulador de app: parear → auth → rpc → chat com
streaming → anexo → interrupt) como gate de saída do P2; guard como step do
`verify-go.sh` (P4). Tasks start/send/stop, session-settings e
agent-thread-files precisam do cliente ACP conectado (P1); fila e rotinas
precisam de runtimes (ver PERGUNTA).

**PERGUNTA ao orquestrador:**
1. TURN "4min" vs 45 min — o prompt diz "`turn-refresh` 4min", mas o Bun
   arma `SIGNAL_TURN_REFRESH_INTERVAL_MS` = 45 min (75% do TTL 3600 s).
   Não existe intervalo de 4 min no bridge do Bun. A lane seguiu o Bun
   (45 min). Confirmar 45 min, ou existe outro intervalo de 4 min?
2. Loopback ICE em produção — a lane incluiu
   `SetIncludeLoopbackCandidate(true)` na factory do peer (host e app
   rodam no mesmo aparelho, e o ICE só adiciona um candidato, escolhendo o
   melhor par). Confirmar se mantém.
3. Confirmar que o CI roda os e2e vivos (eles são o gate P2; dão skip neste
   sandbox por bloqueio de UDP).
4. Routines/queue em P2 ou P3? As rotas de fila e rotinas ficaram honest
   400 por dependerem de runtimes (fila em memória, scheduler). Se o P2
   deve incluir o runtime mínimo de fila/scheduler em Go, isso é uma lane
   à parte — nenhum produtor foi inventado.
5. Fixture escrita pelo Bun para a prova obk1/SQLite (pendente desde P1) —
   ainda aguardando o orquestrador.

### 2026-12-08 — P2: turn driver — tasks start/send/stop + messages + interrupt + queue Runner + routines Executor (Deivinho)

**Implementado** (lane `deivinho/go-p2-turn-driver`, base `go@95c5cc0`;
**não verificado por build nesta lane (write-only); o coordenador roda
`go vet` + `go test` após o merge**):
- Driver de turno (`go/internal/turns/`, pacote novo — justificativa: o
  driver é um runtime distinto, usado pelas rotas, pelo `queue.Runner`,
  pelo `routines.Executor` e pelo relay de live voice; em `teamapi`
  arrastaria ACP/queue/routines para o dispatcher; em `daemon` ficaria
  intestável sem o daemon): `StartTurn` assíncrono + `Wait`, `RunOnce`,
  `Interrupt` (ACP `Cancel` + cancel do contexto, até 10 s), `StartTask`/
  `SendTask`/`StopTask`, `SendMessage`, `QueueList`/`QueueReorder`/
  `ActiveQueues`/`PromoteQueued`, `TurnLock`, `RunTurn`/`CancelTurn`/
  `ShutdownAgent` (`queue.Runner`), `Execute` (`routines.Executor`),
  `RunOnceAgent` (relay). 1 turno por agente (slot por mutex com
  `TryLock`); novo start com turno em voo responde 409 `turn_busy`, não
  enfileira; `send` com turno em voo **enfileira** (paridade Rust).
- Ciclo do turno (port do harness + `send_chat` do Rust): modelo do
  agente (`SetModel`, best-effort), `SetTurnContext` antes do `Prompt` e
  `ClearTurnContext` + `CancelAllPending` ao fim; mensagem do usuário
  persistida antes do prompt (id = turn id) e resposta do assistente só
  se `completed` e reply não vazio (id `<turnID>:assistant`,
  `final_answer`); `active_turn_id` setado no início e limpo no fim;
  timeout padrão 240 s (harness + `acpRelay`; Rust usa 180 s — desvio
  registrado), teto 600 s; status final pela regra do Rust
  (`cancelled` → `interrupted`; reply vazio + `stopReason != end_turn`
  → `failed`).
- Eventos (`turns.Event`, sink `Options.Emit`): `turn-started` (shape
  de produção do Rust) + `agent_message_chunk` + `turn-completed` (shapes
  do harness) + `error` verbatim de `queue.FailureEvents` (PT-BR +
  retry card) em falha não-quiet; corrida quiet só emite
  `turn-completed` com `quiet: true`. Frames com `agentId` e `botId`
  com o mesmo valor (`error` é `botId` só, verbatim).
- Store (`go/internal/teamapi/sqlstore.go`): `FirstTaskThread`,
  `CreateTask` (thread `openbot-thread-<uuid>` + registry com
  `legacy_task_id` = uuid da task, origin/title_source `user`,
  repoint do agente), `SetActiveTurn`, `InsertMessage` (port do
  `insertMessage` do harness), `RepointAgentThread` (wrapper do privado).
  Erros exportados novos em `store.go` (`ErrTurnBusy` 409,
  `ErrDeliveryNotFound`, `ErrQueueUnavailable`, `ErrInvalidText`) — o
  driver os retorna como aliases, então os handlers passam direto
  (`Dispatch` renderiza `*Error`).
- Seam (`go/internal/teamapi/turns.go`): interface `TurnDriver` +
  `Router.WithTurnDriver(...)` anexando start/send/stop, as 3 rotas de
  fila, from-queued-message e as 2 rotas novas `POST
  /v1/agents/{id}/messages` e `/interrupt` (adicionadas à tabela em
  `tasks.go`, sem capability — REF do harness, como `/v1/voice/speak`),
  e virando `agent-tasks-v1`, `agent-thread-queue-v1`,
  `agent-active-queues-v1`, `agent-queue-task-v1` para `Announced=true`
  (só com todas as rotas servidas; `Validate()` é o guard).
  Decodificação exata (UTF-16 nos limites; `clientMessageId` malformado
  descartado em silêncio; `deliveryIds` ≤ 100, `agentIds` ≤ 1000;
  timeout do body `timeout_s`/`timeout`/`timeoutSec`, inteiro, teto
  600 s). `/messages` responde `{id, status, text}` em
  completed/interrupted e 500 em falha (paridade harness);
  `attachmentDraftIds` não vazio → 400 `unsupported`;
  `/interrupt` responde `{cancelled: bool}` sem checar o agente.
- Fila (`go/internal/queue/mirror.go`, `runtime.go`):
  `Mirror.AgentIDs` (SELECT DISTINCT) + `Runtime.MirrorAgentIDs`
  (best-effort, vazio sem mirror ou em falha) para o drain no boot.
- Wiring (`go/internal/daemon/daemon.go`): driver construído em `New`
  (eventos no log), `WithTurnDriver`, `AttachQueue` + hooks da fila
  (`Runner`, `TurnLock`, `OnQueueChanged`/`OnTurnFailure` logando,
  `ResolveThread` via `RequireAgent`), drain no boot para agentes com
  entregas espelhadas, scheduler de rotinas (`Loop`, tick 30 s) com ctx
  do daemon, `Close()` cancelando o ctx e interrompendo os turnos, e
  `acpRelay` refatorado para delegar ao driver (`RunOnceAgent`).
  **Mudança de comportamento do relay:** o ask de live voice agora
  ocupa o slot do agente (busy → `turn_busy`), exige o agente no store
  e persiste a troca na thread atual — antes rodava um turno solto, sem
  persistência nem eventos.
- Testes herméticos (`go/internal/turns/turns_test.go`: stub ACP por
  re-exec do binário de teste, modos reply/hang/fail; start→chunks→
  completed, busy + interrupt, failed + retry frame, start/send/stop,
  send enfileirando com busy, Runner + drain, promote, Executor
  quiet; `go/internal/teamapi/turns_test.go`: seam com driver falso,
  shapes, 400 antes do wiring, mapeamento de erros;
  `go/internal/teamapi/sqlstore_test.go`: `TestSQLStoreTurnWrites` +
  fixture estendido com as colunas reais do registry —
  `last_event_sequence`, `branch_source_*`, `routine_id` — que os
  fixtures Go não tinham e o `CreateTask` (igual ao `start` do Rust)
  exige). `daemon_test.go` atualizado (`TestACPRelayEmptyRequest` com o
  relay novo; `TestNewWiresProducers` com as 4 capabilities anunciadas).

**Desvios registrados:**
- `turn-started` emitido além dos shapes do harness (shape de produção
  do Rust); o protocolo de eventos de produção ainda precisa ser
  assentado (ver PERGUNTA).
- Timeout padrão 240 s (harness), não 180 s (Rust `send_chat`).
- `clientMessageId`/`replyToMessageId` aceitos nas rotas mas sem uso:
  o id da mensagem é o turn id (paridade Rust); o `clientMessageId`
  válido vira o message id só no receipt de `send` enfileirado.
- `RunTurn` com falha ao *iniciar* o turno reporta `ReportedError:
  false` (o worker emite o frame; sem turno não há frame do driver);
  com turno iniciado, `ReportedError: true` (o driver já emitiu).
- `Wait` interrompe o registro do turno, nunca "o turno atual do
  agente" (um turno novo não é cancelado se o contexto expirar no mesmo
  instante em que o antigo termina).

**O que falta:** `go vet` + `go test` no merge (coordenador); prova
viva no aparelho (turno real, fila drenada após restart, rotina
disparando); o bridge precisa assentar o protocolo de eventos e
rotear o sink do driver + o `OnTurnFailure` do worker.

**PERGUNTA ao orquestrador:**
1. Timeout da resposta de `/messages`: bloquear até 240 s (padrão
   atual, como o harness) ou 202 + eventos? O teto de 600 s está ok?
2. 1 turno por agente vs fila por agente: o `start` com turno em voo
   dá 409 (ordem da tarefa, divergente do Rust, que enfileira o start
   também). Manter o 409?
3. `from-queued-message` promove e apaga a entrega (como o Rust; se o
   start falhar, restaura no fim da fila). Manter?
4. O que o `RunContext` de rotina executa quando a rotina não tem
   texto? O store exige `instruction`, então sempre há texto —
   confirmar que não existe rotina sem instrução.
5. Protocolo de eventos de produção: `conversation-delta` +
   `turn-started` do Rust, ou `agent_message_chunk` do harness? E
   `agentId` vs `botId` nos frames?
6. Em falha de turno no `send`, devolver receipt `failed` ou erro 500
   (o Rust devolve erro; hoje o driver devolve o erro do turno)?


### 2026-12-08 — P3: Speech/TTS — serviço + rota (adendo wave2 item 3, Server #22) (Deivinho)

**Implementado** (lane `deivinho/go-p3-speech`, sem merge ainda — o
coordenador verifica e mergeia): serviço de síntese completo +
rota, sobre o adapter TTS do `internal/voice/` (ElevenLabs), sem
anunciar capability.

- `go/internal/voice/speech_settings.go`: `SpeechSettings` e
  `speech-preference.json` (version 1, mesmos defaults e fallbacks
  por campo do `SpeechPreferenceStore` do Bun — voz inválida rejeita
  o arquivo inteiro); IDs de modelo (`supertonic-3` local,
  5 ElevenLabs + `xai-tts`); vozes faladas F1..M5 com resolução por
  gênero (`voiceForGender`: F2→jessica, M3→george, F4 volta a alice);
  31 línguas `SPEECH_LANGUAGES`; limite de texto 1000 unidades
  UTF-16 (`SPEECH_LIMITS.maximumTextLength`).
- `go/internal/voice/speech_service.go`: `SpeechService.Speak`,
  porte de `VoiceSpeechService.speak` — cloud ElevenLabs com chave
  (sem chave: `key-required`), `xai-tts` recusa `model-unavailable`
  (provider xAI não portado no Go, mesma lacuna do adapter),
  local recusa `runtime-unavailable` (sem addon sherpa-onnx;
  linguagem nula com o modelo local falha `speech-failed` antes de
  tocar o modelo, como o Bun), sem modelo: `not-set-up`, modelo
  desconhecido: `model-unavailable`. Local serializado com 1 permit
  e timeout 120 s (`SPEECH_TIMEOUT_MS`); cloud não serializado,
  como no Bun. `Status()` e `SetSettings()` (persiste e recarrega).
- `go/internal/teamapi/speech.go`: `POST /v1/voice/speak`
  (host-defined — o pin não tem contrato/rota de speech e o app não
  consome; `grep speech` em `packages/contracts/src/team-protocol/`
  = vazio, confirmado no pin `e65d5921e7`). Request
  `{text, language?, voice?}`; resposta
  `{pcm: "<base64>", sampleRate: 24000}` (PCM 24 kHz como base64,
  porque o frame Team API é JSON). Wiring por
  `Router.WithSpeech` (espelha `WithSessionSettings`); sem
  produtor, honest 400. **Nenhuma capability anunciada** — não há
  nome de capability no contrato; `Validate()` verde e
  `Capabilities()` sem nada de speech/voice.
- Testes herméticos (adapter mockado, sem rede real):
  `go/internal/voice/speech_service_test.go` (settings round-trip
  e fallbacks, resolução de voz, Speak: local/cloud/sem chave/xAI/
  validação/mapeamento de erro do provider),
  `go/internal/teamapi/speech_test.go` (rota sem produtor, sucesso
  base64, linguagem nula, mapeamento de erros, corpos inválidos) e
  `go/tests/checks/voice/speech_service_check_test.go` (serviço real
  + Router real + ElevenLabs mockado: 400 sem produtor, 409
  runtime-unavailable local, 409 key-required cloud sem chave, 200
  com PCM, nada anunciado; round-trip de settings). **Não
  verificado por build nesta lane (write-only); o coordenador roda
  `go vet` + `go test` após o merge.**

**O que falta:** wiring no daemon P0 (construir o `SpeechService`
a partir do userData e chamar `WithSpeech` no startup — tarefa do
coordenador); prova viva contra o ElevenLabs real (chave do dono,
depois do deploy); o contrato `voice-speech-v1` (ver PERGUNTA).

**PERGUNTA ao orquestrador:**
1. Desenho do contrato novo (fork é somente-leitura — não inventei
   campo): propor `voice-speech-v1` com a rota
   `POST /v1/voice/speak`, request
   `{text: string, language?: SpeechLanguage|null, voice?: SpeechVoice}`
   e resposta `{pcm: string (base64), sampleRate: number}`, espelhando
   os tipos `SpeechInput`/`SpeechAudio` de
   `packages/contracts/src/ipc-voice.ts`. Aceita esse desenho para o
   fork, ou a rota fica host-only (sem capability) até o app pedir?
2. `xai-tts`: o provider xAI (`api.x.ai/v1/tts`) não está portado no
   Go (lacuna herdada da lane de voz). Portar como lane à parte, ou
   manter `model-unavailable` honesto até haver demanda?
3. `speech-preference.json`: o Bun lê as preferências do arquivo em
   userData e o desktop as edita por IPC (`voice:set-speech-settings`,
   sem rota team API). No Go, `SetSettings` persiste o arquivo e o
   daemon o carrega no startup. Falta alguma rota team API de
   settings (get/set) para o app editar o modelo/voz, ou o arquivo
   + daemon bastam?

### 2026-12-08 — Account client (CentralAuth) — lane `deivinho/go-p2-account` (`dd1c277`)

Novo pacote `go/internal/account`: `Load(userData)` lê a sessão obk1
(`openbot-central-auth-v1.bin`, via `store.Cipher`) e a identidade
(`openbot-team-server-v2.json`: host pelos members do `activeAccountId`,
senão o primeiro; owner = member `role=="owner"`, senão o primeiro;
`secret_pem` = `privateKey` PKCS#8 Ed25519). `State()` signed_in só com
token + identidade; sem arquivo/token = signed out (`ErrSignedOut`,
nunca pânico). Bearer via `POST /v1/auth/access-token` com fallback p/
o session token; `Register` (`POST /v2/remote/hosts/register`,
`rotateCredential` iff sem token armazenado) persiste o machine token
novo de volta no arquivo de sessão (re-`Seal`, atômico, campos
desconhecidos preservados — paridade TS); `IssueTicket`
(`POST /v2/remote/hosts/{id}/ticket`, `signalHome: false` ou `true` +
`failedSignalUrl`) valida o signalUrl (wss, ws só loopback);
`VerifyClientTicket` verifica o JWT ES256 contra
`{api}/.well-known/jwks.json`, audience `openbot-remote`, JWKS em cache
+ refetch único quando o kid falta, e valida os claims
(`verifyRemoteSessionTicket` do `central-auth-manager.ts`). Timeout 15s
por request (10s no JWKS). Stdlib só; `HTTP *http.Client` injetável.
Nenhum token chega a erro ou log (status + 200 runes no máximo).
Testes herméticos (`account_test.go`): fixtures com o `store.Cipher`
real + `httptest` como CentralAuth (register/ticket/access-token,
401, token ausente, signalUrl inválido, signed-out, round-trip do
token persistido, PEM) e JWT ES256 assinado p/ a verificação (incl. o
refetch do JWKS). **Não verificado por build nesta lane (write-only);
o coordenador roda `go vet` + `go test` após o merge.**

**Desvios documentados (Rust vs TS vs Go):**
- Sessão presente sem `sessionToken`: o Go trata como signed out (brief);
  o Rust (`load_session`) erra. Arquivo ausente = signed out nos dois.
- Register persiste o token (TS); o Rust não persistia.
- `IssueTicket` com `failedSignalURL`: `signalHome: true` +
  `failedSignalUrl` (TS); o Rust sempre manda `signalHome: false`.
- Seleção de host: o Go/Rust aceitam QUALQUER member com
  `accountId == activeAccountId`; o TS (`team-store.ts`) compara o
  `accountId` do owner. Na prática o ativo é o owner, então concordam
  nos dados reais.
- `verify_ticket_jwt` do Rust diz "without verifying its signature" no
  comentário, mas o código VERIFICA (JWKS + ES256 + audience
  `openbot-remote`) — o Go segue o código, não o comentário.
- `VerifyClientTicket` NÃO confere o `hostId` do ticket contra o host
  local (igual ao TS): o bridge confere os claims contra o AuthContext,
  como o gateway faz.

**O que falta:** wiring no daemon/bridge (o lane do bridge coda contra
esta API); prova viva contra a CentralAuth real (depois do deploy).

**PERGUNTA ao orquestrador:**
1. O endpoint exato de verificação do ticket do cliente: confirmado
   como verificação local ES256 via `{api}/.well-known/jwks.json`
   (TS + Rust concordam no código) — sem chamada extra. Confirma que
   não há endpoint de verificação no servidor?
2. `rotateCredential` = true só quando não há token armazenado (TS e
   Rust concordam). Manter?
3. Vários hosts no team store: o Go pega o primeiro cujos members
   incluem o `activeAccountId`, senão o primeiro. Se houver mais de um
   host válido, qual vale — o ativo, ou precisa de seleção explícita?
4. `MachineToken()` retorna o token armazenado sem rede; o bridge deve
   chamar `Register` no startup (paridade Rust `prepare`) em vez de
   confiar só no armazenado?

### 2026-12-08 — Remoção do relay Codex / live voice — lane `deivinho/go-remove-codex`

Decisão do dono (`84d22ff`, `docs/go-wave2-scope-addendum.md`): teste no
aparelho POCO X7 Pro provou que a conta ChatGPT Go recebe 404 no endpoint
realtime do Codex (só Plus/Pro/Business/Edu/Enterprise têm direito).
Codex desinstalado do aparelho, credencial apagada, Server #23 fechada.
**A exceção à regra "só opencode" está revogada; o relay Codex saiu da
árvore do host Go.**

Removido (merges `dd74fc4` + `4634f11` revertidos em conteúdo):
`go/internal/voice/codex.go` (+ testes), `go/internal/voice/livevoice.go`
(+ teste), `go/internal/teamapi/livevoice.go` (+ teste) — o cliente
Codex app-server JSON-RPC, o relay de live voice e as rotas
`POST /v1/live-voice/start|stop` e
`GET|POST /v1/admin/providers/accounts/live-voice[/update]`. No
`teamapi`: entradas `live-voice-v1` e `live-voice-account-v1` fora do
manifesto de capabilities e as 4 rotas fora de `routes()`; o mapeamento
`*voice.Error` → `*teamapi.Error` FICA, porque vive em
`teamapi/speech.go` e serve a rota `POST /v1/voice/speak`, não o relay.
No daemon: campo `liveVoice`, `LiveVoiceReady()`, `probeLiveVoice()`,
o attach `WithLiveVoice` e o `acpRelay` inteiro (a delegação
`ask_agent` → `turns.RunOnceAgent` morre junto; o `turns.Driver` fica
— é o caminho de chat). No `daemon_test.go`: a checagem de
`live-voice-v1` não-anunciada, o bloco de settle do probe e o
`TestACPRelayEmptyRequest` (testavam código removido — apagados, não
adaptados). Comentários que citavam o relay/`acpRelay` reescritos em
`turns.go`, `turns/doc.go` e `teamapi/turns.go`.

**Fica, justificado:** os campos `codexLive`/`codexLiveVoice` em
`go/internal/voice/speech_settings.go` (+ fixtures em
`speech_service_test.go`) — são compatibilidade de schema com o
arquivo de settings do Bun (`ipc-voice.ts`); `SpeechService.Speak`
nunca os lê, então são inertes, e removê-los faria o host Go
descartar/alterar campos de um settings escrito pelo Bun (P0:
mesmos stores, read+write). Se o dono quiser o schema limpo, é
remoção separada.

**Histórico preservado (não apagado):** as entradas do Progresso que
citam o relay/`acpRelay` (turn driver) e a descrição do item 2 no
adendo wave2, que já carrega a nota de supersede do `84d22ff`.
`docs/acp-rust.md` cita `cola-io/codex-acp`, um facade ACP de
terceiros sem relação com o relay — fora do escopo desta remoção.

**Não verificado por build nesta lane (write-only); o coordenador roda
`gofmt` + `go vet` + `go test` após o merge.**
### 2026-12-08 — P3: checks herméticos Skills/Push/Vault reescritos contra as APIs reais (checks-a) — lane `deivinho/go-p3-checks-a-rewrite`

O checks-a original foi mergeado e depois REMOVIDO porque mirava
interfaces assumidas. Esta lane o reescreve contra as APIs reais
mergeadas, no mesmo layout do checks-b (`TestCheck*` + `t.Run`, um
por asserção nomeada; hermético: `t.TempDir()`, `httptest`, fakes,
sem rede, sem chaves, sem aparelho/conta):

- `go/tests/checks/skills/` (pacote `skillscheck`): library
  (list/get/delete, slug-taken, inventário de bundle, frontmatter
  parse/validate/slugify/markdown round-trip), marketplace (install
  workspace/home/local, conflito + replace, enable/disable como
  lock flag com exclusão de chat-tags, uninstall, filtro de
  problemas), managed sync (duas pastas, markers, idempotência,
  colisão preservada), learner (create/revise com conflitos de
  revisão), preference + suggestions stores, evento skills-changed,
  GitHub via fake HTTP (tree/blob, 404, links malformados, commit
  best-effort), capabilities + rotas.
- `go/tests/checks/push/` (pacote `pushcheck`): seal (round-trip
  com nonce fixo, tamper/servidor errado/kind desconhecido, validação
  de chaves, `SealFitted` sob o limite do relay; o envelope p/
  payloads artesanais é reimplementado no check a partir do algoritmo
  documentado, então divergência aparece), badge #24 (round-trip,
  zero omitido no JSON, negativo clampado, payload antigo sem o
  campo), Service com sender fake + relógio fake (notify p/ away,
  held/flush/reconnect, timer de flush, ResolveRequest, retry/gone,
  mute, voice-call quiet, TTL/limite de held, evicção por token
  duplicado, thread-replies persistido, iOS sem token, sem host
  credential, antes do Start), FileStore (round-trip com away
  forçado no reload, teto 500, JSON corrompido engolido, versão
  errada, entradas inválidas descartadas) e CentralRelay via
  `httptest` (rotas android/iOS, body com machineToken, 410 = gone,
  5xx/transporte, sem BaseURL/token).
- `go/tests/checks/vault/` (pacote `vaultcheck`): CRUD obk1
  (login/card/contact/apiKey, summaries sem segredos, reveal,
  update mantém/limpa segredo, kind-mismatch, validações de
  limites, brand/last4, persistência no reload), TOTP RFC 6238 via
  `Codes` (vetor do Apêndice B: t=59 → 94287082, período 30,
  1000 ms restantes; avanço de período; chave ruim pulada),
  store ilegível (JSON corrompido e versão errada → unreadable,
  Reset recupera) e os 3 managers externos como disconnected
  honesto, na ordem do contrato.
- `go/tests/checks/README.md` atualizado com os 3 pacotes novos e
  com o que fica p/ o wiring (rotas, login, control socket; o nome
  `vault.json` é assumido, não confirmado contra o Bun).

**Não verificado por build nesta lane (write-only); o coordenador
roda `gofmt` + `go vet` + `go test` após o merge.**

**O que fica sem cobrir:** rotas HTTP no daemon (não existem ainda);
prova viva do seal contra bytes do Bun (o envelope é reimplementado
no check a partir do algoritmo documentado, mas não há fixture real
do Bun p/ comparar); GitHub com token (o host só usa a API pública
sem autenticação); `modified` de skills (o host não verifica hash de
bundle — limitação documentada do pacote, não do check).
### 2026-12-08 — P2: Bridge Signal — production glue remote <-> Router (Deivinho)

**Implementado** (lane `deivinho/go-p2-remote`, sem merge ainda — o
coordenador verifica e mergeia): pacote novo `go/internal/remote/`
que liga o `webrtc.Bridge` ao Team API Router — auth do peer, RPC,
eventos, arquivos e ciclo de vida do Signal — mais o wiring no
daemon. Base `go@0f5666b`; o account client (CentralAuth) já foi
mergeado em `go@20533d2` e NÃO está nesta base — o coordenador
reconcilia a interface no merge (esta lane codou contra a interface
do brief).

- `go/internal/remote/remote.go`: `Glue` (`webrtc.Handler`) com um
  host do bridge (peer id `"host"`) e um socket Signal. Ciclo de
  vida (loop Rust `remote.rs`): signed in → ticket → `Connect`;
  socket fechado reconecta com ticket FRESCO via `Stop`+`Connect`
  (o `Connect` fecha o host antigo e cancela seu reconnect timer —
  o reconnect interno do bridge reusa o mesmo token, então o glue o
  pre-empta; `MoveSignal` não é usado). Health probe
  `GET {origin}/health/ready` 10 s, 3 tentativas; 3 falhas → um
  re-ticket com `failedSignalURL` e conecta mesmo assim (o ready
  deadline do bridge é o backstop). `EventSignalGoAway` → re-ticket
  imediato com `failedSignalURL`. Erro terminal (o bridge decide:
  códigos `session_revoked`/`authentication_required`/`host_busy` e
  close 4000) → fase `error` + retry após 10 s (desvio do fork, que
  para; igual ao loop Rust). `EventError` com código de peer
  (`protocol_error` de frame malformado) nunca mata o socket.
  `Status()` no shape `HeadlessRemoteStatus` do fork. RPC roda uma
  goroutine por frame: um turno bloqueia seu RPC até 240 s no
  Router e o interrupt no mesmo canal precisa passar.
- `go/internal/remote/account.go`: interface `Account` consumida
  pelo glue (`State`, `HostID`, `HostName`, `OwnerID`,
  `DevicePublicKey`, `Register`, `IssueTicket(failedSignalURL)`,
  `VerifyClientTicket`, `HostPrivateKey`, `HostPublicKeyPEM`). O
  pacote nunca importa o cliente real; o daemon injeta.
- `go/internal/remote/auth.go`: handshake Team v2 Ed25519
  (transcript `["openbot-team-v2-auth", hostId, sessionId, ticket,
  clientPublicKey, clientNonce, hostNonce, clientFp, hostFp]`,
  hostNonce `""` no auth-init). Claims do ticket conferidos quando
  presentes (hostId, sessionId, role owner|host, clientPublicKey).
  Falha de auth fecha SÓ o peer (`DisconnectPeer`), nunca o socket.
  `auth-complete` verifica nonces, responde `auth-confirmed` e envia
  `event-reset{nextSequence: 1}` (o reset carrega sequence 1).
- `go/internal/remote/rpc.go`: `http.request` → `Router.Dispatch`
  (a query é removida antes de rotear — o app posta
  `POST /v1/attachments?name=...`, paridade com o Rust
  `raw_path.split('?')`); peers não-autenticados recebem erro
  `unauthenticated`. REFs: `GET /v1/compatibility` (via
  `Router.Compatibility()`), `POST /v1/conversation-page` (wrap de
  `agent-tasks/read` + `pageInfo`), `POST /v1/attachments`
  (`TakeStaged` → `SaveAttachment`, 201 com o summary completo
  `{id, name, size, kind, mimeType, previewKind, previewUrl}`,
  409 quando o staged está incompleto para o phone retentar) +
  `GET /v1/attachments/{id}` (200 + `result.file` + stream em
  chunks de 64 KiB no canal de arquivos + `file-complete`),
  `POST /v1/sidebar-folders` (`{folders: []}`, gap documentado).
  `messages` e `interrupt` JÁ são rotas do Router (turn driver) —
  nenhum handler recriado. Arquivos: frames de texto/binário vão
  para `files.Store.Control`/`Chunk`, com as respostas de volta no
  canal; **com gate de auth** (desvio do harness, que processava
  sem auth — o phone só faz upload pós-auth).
- `go/internal/remote/events.go`: `EmitTurnEvent` (pula `Quiet`),
  `EmitMap` (genérico, ex. failure frame da fila). Só pós-auth, com
  `sequence` por peer (1 após o reset); envio para peer morto falha
  em silêncio (o estado foi purgado no disconnect).
- `go/internal/webrtc/auth.go` + `frames.go`: helpers de auth
  (SPKI PEM, transcript, sign/verify Ed25519, fingerprint SDP) e os
  codecs de frames RPC/evento/chunk movidos do harness `e2e` para
  produção (exportados); o harness usa os movidos, sem duplicação.
- `go/internal/daemon/daemon.go`: `Config.Account`
  (`remote.Account`, nil = só control socket, com log do motivo);
  o glue é construído após o files store e o `Start()` não trava o
  boot; o `Emit` do driver e o `OnTurnFailure` da fila roteiam para
  o glue quando ele existe e continuam logando sem ele; `Close()`
  para o bridge primeiro; `RemoteStatus()` expõe o status
  (`unconfigured` quando desabilitado). O wiring do cliente real no
  `main.go` é da lane do account/coordenador, não desta lane.
- Harness (`go/internal/e2e/`): correção do bug da query no
  `handleRequest` (o REF de upload nunca casava
  `/v1/attachments?name=...` e dava 404); `FakeSignal.DropHost()`
  (fecha o socket do host no servidor) e reset de `peerReadySent`
  no hello do host (o gateway real re-anuncia as sessões vivas).
- Testes: `go/internal/remote/remote_test.go` (herméticos, fake
  bridge + fake account: handshake com verificação da assinatura do
  host, falha de auth fecha só o peer, RPC sem auth, compatibility
  + sidebar-folders, upload 409→201 + download via `files.Store`
  real, eventos só pós-auth, quiet descartado, ciclo do Signal com
  delays curtos, signed-out sem connect) e
  `go/internal/e2e/remote_test.go` (`TestRemoteProductionE2E`:
  mesmo fluxo do `TestRemoteE2E` contra o glue de produção — bridge
  real, turn driver real com o stub ACP, `files.Store` real — pair
  → auth → rpc → chat com streaming → anexo → interrupt, mais
  queda do socket, reconnect com ticket fresco e re-pair). **Não
  verificado por build nesta lane (write-only); o coordenador roda
  `go vet` + `go test` após o merge.**

**Live voice fora do escopo:** removido pelo dono em 2026-12-08
21:39 -03 (commit `84d22ff` — ChatGPT Go dá 404 no endpoint
realtime do Codex; Codex desinstalado; a exceção "só opencode" foi
revogada). Este pacote não referencia o relay Codex
(`internal/voice`) e não emite eventos de live-voice; o `Emit` de
live-voice do daemon continua logando e não foi tocado.

**O que falta:** merge + `go vet`/`go test` (coordenador);
reconciliação com o account client real (`20533d2`); wiring do
cliente real no `main.go`; prova viva no aparelho; `/v1/status`
com a fase remota (follow-up, não esta lane); reescrita do
`checks-a` (Skills/Push/Vault vs APIs reais) — fora desta lane.

**PERGUNTA ao orquestrador:**
1. Reconnect com `Stop`+`Connect` (ticket fresco, paridade Rust)
   ou `MoveSignal` (o bridge já tem, mas o timer de reconnect
   interno corre contra ele)? Esta lane escolheu `Stop`+`Connect`
   e não usa `MoveSignal`.
2. `POST /v1/sidebar-folders` com o store real de layout do extras
   ou a lista vazia documentada? O daemon não expõe o store hoje.
3. Erro terminal do Signal: o glue confia no `Terminal` do bridge
   (`session_revoked`/`authentication_required`/`host_busy`, close
   4000) e retenta após 10 s em vez de parar como o fork. Confirma?
4. Não existe `localApiPort` no Go — o RPC vai direto ao Router.
   Confirma?
5. As rotas de registro de push continuam sem servir: o glue agora
   tem o contexto do peer, mas o mapeamento sessionID/viewer precisa
   da lane do push para definir.
6. `EventAccountServersChanged` hoje só loga — deve forçar um
   re-ticket?

### 2026-12-08 — P2: rotas routines-once (`routines-once-v1`) + disparo de one-shots no scheduler — lane `deivinho/go-p2-routines-once`

Contrato (`packages/contracts/src/team-protocol/routines-once-v1.ts`):
exatamente 3 rotas — `list` `{owner}` → `{routines}`,
`create` `{owner, name, instruction, active, timezone, schedule: once}`
→ `{routine}`, `update` `{owner, id}` + opcionais → `{routine}`.
Não há `delete`, `read` nem `test`: um one-shot roda pelo scheduler
e é cancelado com `update` + `active: false`. Em `teamapi`
(`routines_once.go`): `Router.WithRoutinesOnce(store)` anexa as 3
rotas e anuncia `routines-once-v1`; handlers com decode exato por
contrato (`decodeTurnBody`), owner `{kind, id}` resolvido pelo store
(agente desconhecido e `channel` = 404), erros `*routines.Error`
retraduzidos p/ `*teamapi.Error`. O daemon chama `WithRoutinesOnce`
na construção do store; `Validate()` verde e o smoke do daemon lista
a capability. Testes herméticos (`routines_once_test.go`): store real
sobre SQLite em `t.TempDir()`, create/list/update, wire sem `agentId`
(o cliente adiciona o owner), e a tabela de validação (404 agente/
channel/desconhecido, 400 instante passado, data impossível, schedule
ausente, `active` não-booleano, política inválida, chave extra, e
`timezone` no update — rejeitado por não constar no contrato, embora
o Rust o leia com leniência e o store o honraria).

**Disparo de one-shots (achado da lane):** o scheduler do Go — como
o tick do Rust — só lia as tabelas recorrentes, e o `fireDue`
aposenta sem executar quando `NextOccurrence` falha; um one-shot
criado pela rota nunca dispararia. No Bun o `due` não filtra kind,
então one-shots disparam: `createRun` + `completeTrigger` e depois a
execução. Go segue o Bun: `Store.DueOnce` (ativos, `owner_kind =
'agent' e `next_run_at` vencido, mais antigos primeiro) +
`Store.RetireOnce` (desativa a linha, `completeTrigger`) +
`Scheduler.fireDueOnce` (aposenta primeiro, depois executa como
`scheduled` quiet, com o mesmo drop `skip` quando há run em curso).
`Tick` reparte o teto de 8: recorrentes primeiro, one-shots com o
restante. `DueOnce` devolve as rotinas com o owner em `AgentID`/
`BotID` (shape de disparo, não de wire — o executor exige um agente;
as respostas usam `OnceFromRow` direto, sem owner). Testes
(`scheduler_once_test.go`): disparo + aposentadoria + sem re-disparo,
skip com run em curso, teto compartilhado (8 recorrentes + 1 once =
once espera o próximo tick), falha de execução sem re-disparo.

**Desvios documentados:** create responde 200 (Rust/Go), não 201
(Bun); `timezone` rejeitado no update (contrato; Rust lê com
leniência); o store conta limites de nome/instrução em runes, não em
unidades UTF-16 (só diverge p/ caracteres astrais). **Não emite
`routines-changed`:** o Rust notifica o agente em create/update, mas
o host Go ainda não tem um sink de eventos de rotinas (o bridge é o
dono do event stream) — gap p/ a lane do bridge. **Não verificado por
build nesta lane (write-only); o coordenador roda `gofmt` + `go vet`
+ `go test` após o merge.**

PERGUNTA ao orquestrador: (1) existe rotina sem instrução? O
executor (`turns.Driver.Execute`) recusa instrução vazia, então um
one-shot sem instrução falha o run como `failed` — o create exige
instrução não-vazia (contrato), mas uma linha escrita pelo Bun sem
instrução chegaria ao scheduler e falharia sempre; aposentar ou
manter? (2) one-shot aparece na listagem de recurring? Não — a
listagem recorrente exclui `kind:"once"` (device-bugs #4) e o once só
vive em `routines-once/*`. (3) `routines-changed` deve ser emitido
pelo daemon (log, como os eventos de turno) até o bridge existir, ou
só quando o event stream existir?

### 2026-12-08 — Arquivos no turno (`/messages` com `attachmentDraftIds`) — lane `deivinho/go-p2-turn-files`

O 400 `unsupported` saiu: `POST /v1/agents/{id}/messages` agora
consome drafts do `files.Store` e o agente recebe os arquivos no
turno. Referência Bun lida antes de codar: `deliveryPromptInput`
(`delivery-content.ts`) + `promptBlocksEffect` (`acp-client.ts`) —
o texto leva `\n\nAttached local files:\n` + `- {name}: {path}` por
anexo; `localImage` vira bloco image base64 (ou referência de texto
quando não cabe no budget); `mention` vira `Attached local file:
<path>`; áudio inline só quando o modelo aceita áudio.

Implementado: `files.Store.Resolve` (re-verifica o sha256 gravado
contra o arquivo em disco); `acp.ContentBlock` + `PromptBlocks`
(`Prompt` delega para um bloco de texto só); `turns.Driver`
ganha `SendMessageWithFiles` (resolve ANTES do turno, então um
draft desconhecido nunca cria turno nem mensagem; dedupe em ordem;
texto vazio permitido com anexos — paridade de contrato) e
`RunOptions.Attachments` (a persistência usa
`InsertMessageWithAttachments`, que só inclui a chave `attachments`
no JSON quando há anexos — mensagem sem anexo fica byte-idêntica);
o daemon liga o `files.Store` ao driver (`Files` em
`turns.Options`). Limite: 10 drafts por mensagem
(`list(identifier, 10)` do contrato, `teamapi.MaxAttachmentDrafts`).

Erros honestos: draft desconhecido ou arquivo sumido → 404
`attachment_not_found`; sha divergente → 400 `hash_mismatch`; sem
file store → 400 `unsupported`; mais de 10 drafts ou id malformado
→ 400 `invalid_request`.

**Não feito (o Bun não aceita):** task start/send não levam anexo
(`route-agent-tasks.ts` não tem `attachmentDraftIds`) — só o
`/messages` consome drafts (e o `queue/update`, fora desta lane).
Áudio não vai inline: o Go não conhece a capability de áudio do
modelo, então vai só a referência de texto.

**Decisão documentada:** o draft NÃO é apagado ao consumir. O
store Go usa um só registro para draft e attachment (o Bun apaga o
draft mas mantém o arquivo sob o novo dono); apagar quebraria o
`GET /v1/attachments/{id}` da mensagem, que serve do mesmo registro.

Testes herméticos: `files` Resolve (round-trip, desconhecido,
hash, arquivo sumido, 2 MiB em 8 chunks); `acp` PromptBlocks
(capture exato do `session/prompt` com texto + image); `turns`
(texto + imagem, texto vazio, desconhecido, hash, sem store,
fallback do budget de mídia, 2 MiB chunked, dedupe); `teamapi`
(rota com drafts, texto vazio, limite 10, id malformado, 404).

**PERGUNTA ao orquestrador:**
1. Áudio inline: o host deve sondar a capability de áudio do modelo
   via ACP (o Bun sabe via flavor do provider) ou a referência de
   texto basta?
2. Draft consumido: apagar após o turno (paridade Bun) ou manter
   como attachment da mensagem (decisão atual)?
3. `queue/update` com `keepAttachmentIds` + `attachmentDraftIds` é
   a próxima lane ou fica fora de escopo?

**Não verificado por build nesta lane (write-only); o coordenador roda
`gofmt` + `go vet` + `go test` após o merge.**

### 2026-12-08 — P2/P3: admin dispatcher — skills, vault, extras routes + daemon wiring — lane `deivinho/go-p2-admin`

**Implementado** (branch `deivinho/go-p2-admin`, base `go@37d859c`):

- `go/internal/teamapi/admin.go` (`7999337`): `Router.AddAdminRoutes(deps
  AdminDeps)` — deps como interfaces pequenas sobre os pacotes reais.
  **Skills** (10 rotas): library list/delete, admin
  list/install/uninstall/set-enabled, learning get/update, suggestion
  save, GitHub read. **Vault** (22 rotas servidas + import declarada): v1–v4
  list/save/delete/reveal/reset + codes em v3/v4, com o wire shaping
  por versão do `route-vault.ts` (v1 esconde apiKey, tira hasTwoStep e
  agents; v2 soma apiKey e o reveal `key`; v3 soma twoStepKey e codes;
  v4 mantém agents) e o decoder estrito de `vault-inputs.ts` (chaves
  obrigatórias por kind, segredos nulos = mantém, Luhn no cartão,
  website http(s), twoStepKey só v3+, agents só v4). **Extras** (20
  rotas): a tabela do `extras.Service` traduzida 1:1, com o member
  repassado nas rotas de pins. `Request.Member` + `Router.DispatchMember`
  (o `Dispatch` delega com `""`). 19 entradas novas no manifesto,
  todas `Announced=false` até o attach.
- `go/internal/daemon/admin.go` (`5900cec`): `Daemon.AttachAdmin()` —
  constrói os skills deps do userData (library root
  `<userData>/local-skills`, home skills de `$HOME`, GitHub source,
  stores de learning/suggestion), carrega o extras service com
  `AgentExists` vivo sobre o SQL store, `KnownAgentIDs` snapshot no
  attach e `AgentSource` lendo id+nome do store, pega o vault já
  construído pelo daemon e chama `AddAdminRoutes`. **O `New` NÃO chama
  `AttachAdmin` ainda** (`daemon.go` é de outra lane em paralelo): a
  única chamada que falta, para o coordenador pôr no merge, depois do
  bloco vault/files em `New` e antes do `return d, nil`:
  `if err := d.AttachAdmin(); err != nil { d.logf("daemon: admin unavailable: %v", err) }`.
- Testes herméticos (`d921280`): `go/internal/teamapi/admin_test.go`
  (split de capabilities, 404 antes do attach, skills, library,
  learning/sugestões, GitHub com cliente falso, vault v1–v4 + TOTP,
  pins por member) e `go/internal/daemon/admin_test.go` (`AttachAdmin`
  de ponta a ponta: `Validate` verde, capabilities, uma rota por
  superfície servida, import com 400 honesto).

**Capabilities anunciadas (14):** `skill-library-v1`, `skills-admin-v1`,
`skill-learning-v1`, `skill-problems-v1`, `skills-events-v1`,
`github-skills-v1`, `vault-v1..v4`, `dashboard-v1`, `sidebar-pins-v1`,
`sidebar-folders-v1`, `library-folders-v1`. **Servidas mas não
anunciadas:** template preview (de `agent-publish-v1`, sem produtor
para publish/unpublish) e as rotas de install/import/Hermes (400
honesto). **Declarada sem handler:** `POST /v1/admin/vault/import`
(`vault-import-v1`, sem importador CSV no vault Go — 400 honesto, não
404).

**Decisões da lane (para o coordenador):** skills Library/Marketplace
são montados por request a partir do roster (fresco, sem restart);
workspaces `<WorkDir>/Agents/<id>` (blueprint Rust); `OnSkillsChanged`
só loga o evento `skills-changed` até a bridge ter o event stream;
`requireAdmin`/hidden-agent NÃO são impostos (a bridge ainda não
passa o papel do peer); uninstall ignora `removeModified` (o Go
nunca recusa por modified); ids de marketplace/GitHub no install
respondem 400 honesto (sem catálogo neste host); `KnownAgentIDs` é
snapshot no attach (agentes criados depois do boot ficam de fora
até o restart — `AgentExists` é o check vivo).

**Divergência encontrada (não resolvida):** a lista da library tem
três semânticas diferentes nas três fontes — o Bun `listLibrary`
retorna só os bundles locais do root, o blueprint Rust lista os
instalados (lock) de todos os agentes + home skills, e o
`Library.List()` do Go lista folder skills + home skills (nunca
varre o root). A rota serve o produtor Go como está; o delete aceita
também um bundle local que ainda exista em disco (via `Get`), mesmo
que a lista nunca o mostre.

**PERGUNTA ao orquestrador:** como a bridge passa o papel do peer
(`requireAdmin`) para o `Dispatch` — `Request` ganha um campo de
papel, ou o `DispatchMember` passa a receber o papel junto com o
member? E qual semântica vale para a library list: a do Go (folder
+ home), a do Bun (só bundles locais) ou a do Rust (instalados +
home)?

**Não verificado por build nesta lane (write-only); o coordenador roda
`gofmt` + `go vet` + `go test` após o merge.** `gofmt -l` limpo;
conferência manual de identificadores (todos os símbolos de
`vault`/`skills`/`extras`/`teamapi` usados existem; faltava o import
de `strconv`, corrigido).

### 2026-12-08 — P2: TestRemoteE2E vermelho no CI — causa raiz + correção do phone simulator — lane `deivinho/go-p2-e2e-ci`

**Evidência (CI, runs 48202680914, 48201977837, 48197574837, 48203849591):**
`TestRemoteE2E` falha em todas com `phone offer: e2e: phone: answer
timeout` (`e2e_test.go:184`), 60,02s, sem nenhum erro ou panic antes —
o log só mostra o host subindo e o teste esperando. O teste **nunca
passou no CI**: o harness pousou no merge `695aaae` (entre a run verde
`48187752718` e a primeira vermelha `48188328889`) e já falhou na
primeira run. Localmente ele é pulado (UDP bloqueado no sandbox), então
a investigação foi por leitura de código + logs do CI.

**Causa raiz — bug do phone simulator, não do bridge (dois erros no
mesmo lugar, `go/internal/e2e/phone.go`):**

1. `Offer()` enviava o offer **aninhado** (`{"offer": {"type": "offer",
   "sdp": ...}}`), mas o protocolo Signal é **flat** — `sdp` no
   top-level. Fonte: `decode.ts` em
   `packages/contracts/src/signal-protocol/` (offer/answer decodificam
   `{type, version, connectionId, channel, sdp}`) e o app real
   (`packages/team-client/src/remote-peer.ts` envia o offer flat e lê
   o answer flat em `message.sdp`; o Bun bridge usa `message.sdp` em
   `headless-webrtc-bridge.ts:614`). O decoder estrito do bridge Go
   (`internal/webrtc/signal.go`, `decodeServerMessage`) exige `sdp`
   top-level, então o offer aninhado voltava `errInvalidSignal` → o
   read loop chamava `failSignal(protocol_error)` → socket fechado →
   reconnect loop → o offer nunca era respondido → 60s de timeout.
   Determinístico, explica as 4 runs sem precisar de race.
2. `signalReadLoop` esperava o answer **aninhado**
   (`msg.Answer.SDP`), mas o bridge envia o answer **flat**
   (`answerMessage` em `signal.go`, correto per protocolo) — mesmo com
   o offer decodificado, o phone ignoraria o answer.
3. O shape aninhado estava no phone desde o primeiro commit do
   harness (`89ec6d3`), não é regressão da lane do bridge
   (`deivinho/go-p2-remote`, merge `842b497`): a mudança dos helpers
   e o fix do `peerReadySent` não quebraram o fluxo — o fluxo nunca
   funcionou. O lado do bridge já era coberto: `signal_test.go`
   `TestDecodeOfferAnswerCandidate` decodifica o offer flat, e o phone
   de teste do pacote webrtc (`bridge_test.go`, `sendOffer`) já enviava
   flat — só o phone do e2e divergia.

**Correção (branch `deivinho/go-p2-e2e-ci`, base `go@3b2497c`):**

- `go/internal/e2e/phone.go`: `Offer()` envia o offer flat (`sdp`
  top-level, sem a chave `offer`); `signalReadLoop` lê o answer flat
  (`sdp` top-level, sem a chave `answer`).
- `go/internal/e2e/phone_signal_test.go` (novo):
  `TestPhoneOfferAnswerFlatShape` — regressão sem depender de UDP
  real: fake Signal + phone real + host peer roteirizado (pion
  answerer) que afirma o shape flat do offer, responde flat e falha
  se o offer vier aninhado; `Offer()` tem fail-fast de 15s (em vez
  dos 60s internos) para a regressão não queimar o deadline no CI.
  O `TestRemoteE2E` vivo continua sendo o gate do fluxo completo
  (pareamento → chat) no CI.
- `go/internal/voice/voice_test.go`: `TestScribeSessionHappyPath`
  era **flaky de teste, não bug de produção**. O push do committed
  `"olá mundo"` só enfileira no fake socket; o read loop processa
  assincronamente. Se o `Finish()` roda antes do read loop drenar o
  commit, esse commit — já com phase=finishing — encerra o finish com
  `"olá mundo"` antes de `"fim"` chegar (falhou 1x na run
  48197574837, 0,00s, com exatamente esse texto; nas demais o
  scheduler deixava o read loop passar primeiro). Correção só no
  teste: `waitForText` espera o `onText("olá mundo")` antes do
  `Finish()`. A sessão em produção está correta: um committed que
  chega durante o finishing deve mesmo encerrar o finish — o fluxo
  real não tem essa race porque o servidor só envia o commit final
  depois do chunk de commit.

**Não verificado por build nesta lane (write-only); o coordenador roda
`gofmt` + `go vet` + `go test` após o merge.** `gofmt -l` limpo nos
três arquivos; conferência manual de identificadores (símbolos do
fake Signal, `PhoneConfig`, pion `NewPeerConnection` /
`SetRemoteDescription` / `CreateAnswer` — verificar no build do
coordenador). **Fica aberto:** confirmar o verde do `TestRemoteE2E`
na próxima run do CI após o merge — os passos depois do offer/answer
(ICE, abertura dos canais, auth, RPC) ainda não foram provados vivos;
se algo mais quebrar lá, é outro bug, não este.

**PERGUNTA ao orquestrador:** o log do CI não mostrava nada antes do
timeout — o `failSignal(protocol_error)` do bridge não deixa rastro
útil do payload rejeitado. Vale logar (redigido) o shape da mensagem
Signal rejeitada pelo decoder, para a próxima falha de protocolo
apontar o culpado no log em vez de exigir essa investigação?

### 2026-12-08 — P2: rotas de registro de push + relay com machine token (lane `deivinho/go-p2-push-reg`)

- **Fluxo real (fork, pin `e65d5921e7`):** `push-notifications-v1.ts` (iOS) e
  `push-notifications-android-v1.ts`. Register recebe o corpo completo
  (serverId, token, environment só iOS, secret 43 base64url, locale,
  away, level, mutedUntil, preview, sound, liveActivityStartedAt só
  iOS) e responde `{}`; remove recebe corpo vazio e é idempotente. O
  sessionId/member/protocol/capabilities vêm do **contexto do peer
  autenticado**, nunca do body; o peer precisa declarar a capability da
  rota senão 400 `pushNotificationsUnsupported`; corpo inválido → 400.
  Paths exatos: `/v1/push-notifications/registration` +
  `/registration/remove` (iOS) e
  `/v1/push-notifications/android-registration` +
  `/android-registration/remove` (Android).
- **Router (`teamapi`):** `PeerContext{SessionID, MemberID, Protocol,
  Capabilities}` + `Request.Peer` + `DispatchPeer` (DispatchMember
  delega). `WithPushRegistration(svc)` anexa os 4 handlers e anuncia
  `push-notifications-v1` + `push-notifications-android-v1` (a entrada
  iOS não existia no manifesto). Handler: peer vazio → 401
  `unauthenticated`; capability não declarada → 400 `unsupported`;
  corpo com chaves exatas do codec (todas required) → 400
  `invalid_request` se faltar/sobrar; `push.Service.Register` valida
  valores (token, secret, environment, level, sound) e persiste sob o
  session do peer.
- **Glue (`remote`):** `peer.go` novo — `Glue.peerContext` monta o
  contexto de `peerState` (sessionID, membershipID) + capabilities do
  payload (`RPCPayload.Capabilities`); protocol = 10 (máximo do host —
  o frame v2 não carrega o protocolo negociado por request). `rpc.go`
  passa o contexto a `dispatch`/`refConversationPage`, que usam
  `DispatchPeer`. `remote.Account` ganhou `MachineToken(ctx)` (o
  `account.Client` já implementava; fakes de `remote_test.go` e
  `e2e/remote_test.go` atualizados).
- **Relay (`daemon/push.go` novo):** `newPushWithAccount(userData,
  logf, acc)` — o `CentralRelay.MachineToken` chama
  `acc.MachineToken(ctx)` e o `HostID` do relay é `acc.HostID()` (o
  `newPush` antigo mandava `""`, o que quebraria o path
  `/v2/remote/hosts/{hostId}/...`); sem conta, mantém o erro honesto
  atual. **Falta no merge (coordenador):** em `daemon.go:173` trocar
  `newPush(userData, d.logf)` por
  `newPushWithAccount(userData, d.logf, cfg.Account)` + `d.router.WithPushRegistration(d.push)`
  e apagar `newPush` (o comentário do bloco push em `daemon.go` diz que
  as rotas "stay unserved" — atualizar). `daemon_test.go` já espera o
  estado mergeado (push anunciado, registro sem peer → 401).
- **Testes:** `teamapi/push_registration_test.go` (Android/iOS válido,
  inválidos, sem peer → 401, gate de capability, anúncio) e
  `daemon/push_test.go` (relay com token fake via `httptest` — o POST
  chega com `machineToken`; sem conta — nenhum POST + warning
  "credential is unavailable").
- **Fora do escopo:** `push-notification-threads-v1`
  (setThreadReplies) e `push-notification-voice-call-v1` (setVoiceCall)
  — mesmo mecanismo de peer context, lane seguinte. Wiring
  glue→push `Disconnected`/`Reconnected` (flush de held quando o peer
  cai) — exige campo no struct `Glue` (`remote.go`, proibido nesta
  lane); deixar o formato exato para o coordenador.
- **Não verificado por build nesta lane (write-only); o coordenador roda
  `gofmt` + `go vet` + `go test` após o merge.** `gofmt -l` limpo nos
  pacotes tocados.

**PERGUNTAS ao orquestrador:** (1) O `protocol` do viewer deve ser o
máximo do host (10, como implementado) ou negociado/armazenado por peer
a partir do compatibility exchange? O frame v2 não o carrega por
request; o push só o usa para hidden-agents (hook nil) e para o
registro armazenado. (2) O `member` vem do ticket verificado
(membershipID, como implementado) ou do body? (3) O relay usa o machine
token do host (um só, da sessão — como implementado) ou por sessão?
(4) `push-notification-threads-v1` e `push-notification-voice-call-v1`
entram na próxima lane ou junto com o flush de held?

### 2026-12-08 — P2: rotas push threads + voice-call (`push-notification-threads-v1`, `push-notification-voice-call-v1`) — lane `deivinho/go-p2-push-threads`

- **Fluxo real (fork, pin `e65d5921e7`):**
  `push-notification-threads-v1.ts` — `POST /v1/push-notifications/threads`,
  `fields({replies: boolean})` -> `empty`; `push-notification-voice-call-v1.ts` —
  `POST /v1/push-notifications/voice-call`,
  `fields({agentIds: list(identifier, 100), threadIds: list(identifier, 100)})` ->
  `empty`, `PUSH_NOTIFICATION_VOICE_CALL_QUIET_MS` = 3 × 60_000 ms. O Bun
  (`src/main/team-api/route-push-notifications.ts`) responde 400
  `pushNotificationsUnsupported` sem o serviço ou sem a capability
  declarada pelo peer, e 200 `{}` no sucesso. O handler é tolerante
  (`choice.replies === true`; ids filtrados por `isString`, ausentes -> `[]`),
  mas o codec `fields`/`list` valida antes — o Go segue o codec (estrito).
  `setThreadReplies` persiste a escolha no registro (no-op sem registro,
  no-op se o valor não muda); `setVoiceCall` guarda o par agente/thread
  com `until = now + QUIET_MS` e apaga a chamada quando qualquer lista vem
  vazia. O gate de entrega do Bun (`push-notifications.ts:342`) suprime
  notices de thread não-rotina quando `threadReplies === false` (salvo
  capability de regras + member rules).
- **Router (`teamapi/push_threads.go` novo):** `WithPushThreads(svc)` anexa
  os 2 handlers e anuncia `push-notification-threads-v1` +
  `push-notification-voice-call-v1` (entradas novas no manifesto,
  `Announced: false` até o attach; rotas novas na tabela de `tasks.go`).
  Handler: peer vazio → 401 `unauthenticated`; capability não declarada →
  400 `unsupported`; corpo com chaves exatas do codec (todas required) → 400
  `invalid_request` se faltar/sobrar ou se o tipo for inválido; sucesso →
  200 `{}`. Decoders locais: `decodeBoolField` (boolean required — `null`
  é rejeitado explicitamente porque `json.Unmarshal(null, &bool)` teria
  sucesso silencioso com `false`) e `decodeVoiceCallIDs`
  (`list(identifier, 100)`, `null` rejeitado, modelado em
  `decodeDeliveryIDs`).
- **Efeito no serviço:** voice-call quiet já vive em
  `push.reachesLocked` (suprime o notice quando agente E thread batem e
  `until` não expirou; expiração apaga a entrada) — provado no teste por
  `Notify` + sender contador (quieto → 0 envios, outra thread → 1,
  após limpar com listas vazias → envia de novo). `ThreadReplies`
  persiste no store e sobrevive a re-registro, **mas o gate de entrega
  não existe no Go ainda**: `Notice` não carrega flag de rotina e o
  daemon não constrói notices de thread (o push recebe notices
  pré-construídas) — o flag fica armazenado até o produtor existir.
- **Testes:** `teamapi/push_threads_test.go` (set válido + persistência do
  flag, threads sem registro → 200, voice-call quiet via `Notify` +
  clear, inválidos — campo faltando, tipo errado, `null`, chave
  desconhecida, 101 ids, id inválido — sem peer → 401, gate de
  capability nos dois sentidos, anúncio + `Validate`).
- **Falta no merge (coordenador):** em `daemon.go`, no bloco push, chamar
  `d.router.WithPushThreads(svc)` ao lado de `WithPushRegistration(svc)`
  (esta lane não tocou `daemon.go` nem `remote.go`). Opcional: estender
  `daemon_test.go` (`TestNewWiresProducers`) com as 2 capabilities novas;
  o smoke deve ir de 29 para **31 capabilities anunciadas**.
- **Não verificado por build nesta lane (write-only); o coordenador roda
  `gofmt` + `go vet` + `go test` após o merge.** `gofmt -l` limpo nos
  pacotes tocados.

**PERGUNTA ao orquestrador:** o gate de entrega de `threadReplies === false`
(Bun `push-notifications.ts:342`) precisa de flag de rotina no `Notice` +
produtor no daemon (que hoje não constrói notices de thread). Entra numa
lane de follow-up agora ou fica para quando o daemon passar a construir
notices de thread?
### 2026-12-08 ~23:00 -03 — e2e auth-ready: phone descartava todo frame de texto (lane `deivinho/go-p2-e2e-auth`)
- **Causa raiz (prova):** o `Phone.OnMessage` passava `msg.Data` ([]byte) direto ao `PayloadDecoder.Push`, que roteia []byte ao parser binário OBW2 — um frame de texto JSON (`{"type":"auth-ready",...}`) falha no magic e é descartado em silêncio. O bridge (`peer.go:onChannelMessage`) e o test peer do pacote webrtc (`bridge_test.go:286`) fazem a conversão `IsString → string`, mas o phone do e2e não fazia. `auth-ready` é o primeiro frame host→phone no fluxo, então `Auth()` esperava os 60s inteiros (CI run `48207159053`: `e2e_test.go:191` e `remote_test.go:236`, `phone: rpc frame timeout`). O mesmo bug descartaria também respostas RPC, eventos e acks de arquivo — todo o pós-pareamento nos dois testes vivos.
- **Não é bug do glue:** o `handleAuthInit` emite `auth-ready` (e o harness loga falhas de verificação — nenhuma apareceu no log do CI); a lógica de auth já era coberta hermeticamente (`remote/authPeer`, `TestFakeSignalRelay`, `TestAuthTranscript`).
- **Fix:** `phone.go:onChannelMessage` (extraído do closure) converte `IsString → string(msg.Data)` antes do decode, espelhando o bridge.
- **Testes (sem UDP):** `e2e/phone_frames_test.go` — `TestPhoneReceivesTextFrame` (auth-ready como text frame chega ao `waitRPCFrame`; inclui a prova no nível do decoder de que []byte JSON não é frame OBW2 válido) e `TestPhoneReceivesBinaryFrame` (reassemble de payload OBW2 chunkado).
- **Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` + `go vet` + `go test` no merge.** `gofmt -l` limpo.
- **A confirmar:** verde dos dois testes vivos na próxima run do CI após o merge — os passos depois do auth (RPC, chat, anexo, interrupt) ainda não foram provados vivos; se algo mais quebrar lá, é outro bug, não este.

**PERGUNTA ao orquestrador:** `auth-ready` é frame do host (emitido por `handleAuthInit` em resposta ao `auth-init` do phone, no canal RPC) — confirmado; o glue já o emitia, o phone é que o descartava. Nenhuma emissão nova foi necessária. Fica a pergunta da lane anterior, ainda aberta: vale logar (redigido) o shape de mensagens Signal rejeitadas pelo decoder do bridge, para a próxima falha de protocolo apontar o culpado no log?

### 2026-12-08 — Diff de contratos pin → Bun 0.1 — lane `deivinho/go-p2-contracts-diff` (somente leitura)

Pins: migração `e65d5921e7` → Bun 0.1 `5221b9a222` (merge "gated live voice via codex delegation (#23)", primeiro pai = pin da migração). `git diff ... -- packages/contracts/` = **vazio**: 431 arquivos em `team-protocol/` idênticos nos dois pins — nenhum codec v1 adicionado, removido ou alterado. A única mudança do intervalo (2 commits, 2 arquivos) é o wiring de live voice com flag no host Bun (`main.ts` + `voice-check.ts`): `OPENBOT_HEADLESS_LIVE_VOICE=1` liga o relay Codex e anuncia `live-voice-v1`; off (default) a capability fica sem anúncio e a rota responde 400. O codec de live voice já existia no pin da migração — o diff não cria superfície de contrato. Relatório: `~/workspace/missions/openbot-go-100/contracts-diff-5221b9a222.md`.

Resposta do orquestrador à PERGUNTA da lane (404 ou 400 honesto?): **400 honesto** — as 4 rotas de live voice foram re-declaradas com handler nil e capabilities sem anúncio (padrão do host, ex.: vault import), igualando o Bun flag-off; o Go continua sem relay Codex por decisão do dono (`84d22ff`).

### 2026-12-08 — E2E conversation-page: rota real GET em vez do POST inventado — lane `deivinho/go-p2-e2e-page`

Causa raiz (CI run 48210108370): o teste pedia `POST /v1/conversation-page` com `{agentId, threadId}` — rota que não existe em nenhuma fonte. O REF do glue (lane do bridge, `842b497`) repassava o body verbatim para `POST /v1/agent-tasks/read`, cujo codec é `exact(["agentId", "taskId"])` (`agent-tasks-v1.ts:101`) — `threadId` extra + `taskId` ausente = 400 `invalid_request`. A rota real é `GET /v1/agents/{id}/conversation-page` (contrato v1 `GET conversation-page`, blueprint Rust `rpc.rs:973`, app_sim pede `?limit=10`).

- `teamapi`: rota nova `GET /v1/agents/{id}/conversation-page` (`agent-thread-pages-v1`, já anunciada) com handler `conversationPage` em `pages.go`, espelhando o Rust `load_conversation_page`: thread via `RequireAgent` (404 `agent_not_found`, thread vazia = página vazia), `?before=&around=&limit=` (default 50, 1..=100, ambos = 400), janela Latest/Before/Around, `references` (reply targets fora da página), `pageInfo {hasOlder, olderCursor}` por probe, `readState` da página (`empty_read_state`, through = última mensagem). Resposta com as 8 chaves do contrato v1.
- `teamapi`: `Router.DispatchQuery` novo (query vai para `Request.Query`); `DispatchPeer` delega com query nil. Glue (`remote/rpc.go`) e harness (`e2e/host.go`) passam a query do RPC ao Router; REF `POST /v1/conversation-page` apagado dos dois (o shape `pageInfo {hasMoreOlder, hasMoreNewer}` dele também era inventado).
- `e2e`: os dois testes vivos passam a pedir `GET /v1/agents/agent-sim/conversation-page?limit=10` (4 call sites).
- Testes (sem UDP): `teamapi/conversation_page_test.go` — latest, limit, before, around, erros (limit inválido, ambos os anchors, cursor desconhecido, agente desconhecido 404), thread vazia, references.
- Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` + `go vet` + `go test` no merge.
- A confirmar: verde dos dois testes vivos na próxima run do CI — os passos depois da página (chat, anexo, interrupt) ainda não foram provados vivos; se algo mais quebrar lá, é outro bug, não este.

### 2026-12-08 — `ram-idle-sample.sh` rodado de verdade (coordenador)

Baseline do script estava defasada (Bun settled ~150 MB, boot ~450 MB): corrigida para os valores medidos pós-wave2 (settled 418–470 MB, boot ~500 MB, budget 500 MB). O script também não isolava o userData (só o control dir era tmp) — agora `OPENBOT_HEADLESS_USER_DATA`/`WORKDIR` apontam para o tmp do sample. Medição (host-only, sem turno, 6 amostras de 5 s após 10 s de settle): **RSS settled min 16,0 / mean 17,0 / max 17,6 MiB, peak 17,6 MiB, 5 threads, settled yes**; cross-check `/v1/metrics` rss_mb=17 threads=5. **PASS: 17,6 MiB <= 80 MB (Bun settled ~450 MB — 25× menos).**

### 2026-12-08 — P3: produtor de notices de thread no daemon + gate `threadReplies === false` — lane `deivinho/go-p2-push-notices`

O flag `threadReplies` persistia por registro mas nada o lia: o daemon não construía notices de thread. Pesquisa no Bun (fork pin `e65d5921e7`, `src/main/push-notifications.ts`, `packages/team-client/src/agent-notifications.ts`, `packages/team-client/src/notification-rules.ts`, `packages/contracts/src/ipc-agent-events.ts`):

- Gate (target filter, antes de `#reaches`): notice `thread-turn-completed` com `routine === false` é **descartada** (nunca segura, nunca enviada) quando o registro não anunciou `push-notification-threads-v1` OU tem `threadReplies === false` E NÃO (tem a capability de rules E o membro tem regras). Rotina bypassa o gate.
- Disparo: o push escuta o stream `event` do AgentService; `agent-tasks.ts` emite `thread-turn-completed` (taskId, routine = task.routineId !== null, turn = evento) quando `announced = !quiet && !continues`; quiet de rotina nunca anuncia. O `turn-completed` do Bun não tem texto — o preview vem de `latestTurnAnswer` (limite 2000 chars, fallback i18n `notification.finished` / `notification.failed`, PT-BR: "Terminou o trabalho." / "Parou com um erro.").
- Só `turn-completed` com status completed/failed notifica; interrupted não. `notifications === false` do agente suprime. Preview só em notice de thread como body; sem `PreviewText` separado.

Implementado (Go):

- `push.Notice` ganha `Thread bool` e `Routine bool`; const `ThreadsCapability = "push-notification-threads-v1"`.
- Gate no topo de `reachesLocked` (antes do voice-call quiet e do hold): `Thread && !Routine` + sem capability OU `threadReplies === false` → `false` (drop, nunca held). Desvio documentado: a exceção de rules do Bun não se aplica — não há rules engine no host Go.
- `turns`: `RunOptions.Routine`, `turnRecord.routine`, `Event.Routine` no `turn-completed` de `finishTurn`; o executor de rotinas passa `RunOptions{Quiet: run.Quiet, Routine: true}` (vale p/ run agendado E teste manual). `Routine` NÃO vai ao `Event.Map()` (sem campo no contrato).
- Produtor novo `go/internal/daemon/notices.go` (`NoticeProducer`, interface `noticeStore` = `Agent` + `ListMessages` + `CanonicalTaskID` + `ReadState`): `OnTurnEvent` só aceita `turn-completed`, pula `Quiet`, completed → `KindReply` (preview da última mensagem assistant, whitespace colapsado, truncado em 2000 runes + "…", fallback "Terminou o trabalho."), failed → `KindFailed` ("Parou com um erro."), interrupted/outros → nada; agente desconhecido/erro de store/`notifications === false` → nada (log via logf); `UnreadCount` = unread da thread via `CanonicalTaskID` + `ReadState`, best-effort (0 em erro). `Notice{Thread: true, Routine: ev.Routine}` → `push.Notify`. Nil push/store = no-op.
- Testes herméticos: `go/internal/push/gate_test.go` (sem capability → thread suprimida, não-thread passa; replies false → não-rotina suprimida, rotina e não-thread passam; true/nil passam; suprimida com phone conectado+not-away NÃO é held nem flusha no disconnect) e `go/internal/daemon/notices_test.go` (turno normal → 1 send com kind/title/body/Thread/UnreadCount; quiet → 0; failed → 1; interrupted → 0; rotina manual com replies false → 1 send e não-rotina → 0; notifications false → 0; agente desconhecido → 0 sem crash; sem texto → fallback e 1 send; push nil → no-op; turn-started/chunk/error → 0; `plainPreview` colapsa/trunca em 2000 runes). `go/internal/turns/turns_test.go`: `TestStartTurnRoutineEvent` (`RunOptions{Routine: true}` → `Routine=true`, `Quiet=false`, sem campo `routine` no wire map).
- **Falta o coordenador (não mexi em `daemon.go`)**: campo `notices *NoticeProducer` no `Daemon`, construir após o bloco push (`d.notices = NewNoticeProducer(d.push, d.sqlStore, d.logf)`) e chamar no topo do `Emit` do driver, antes do glue (`d.notices.OnTurnEvent(d.ctx, ev)`), p/ notices saírem com ou sem bridge. `*teamapi.SQLStore` implementa `noticeStore` (métodos já existem).

PERGUNTA ao orquestrador: (1) quais eventos geram notice no Bun? — respondido pela pesquisa: turn-completed/prompt/approval/browser/error; o produtor Go cobre só turn-completed — prompt/approval não têm evento no driver Go (follow-up). (2) o gate descarta ou segura a suprimida? — descarta (filtro antes de `#reaches`). (3) a notice de rotina tem texto diferente? — não: mesmas regras de corpo; rotina só bypassa o gate. (4) badge = unread da thread ou total do membro? — preenchido com o da thread (best-effort); pergunta da lane de badge segue aberta. (5) turnos de teammate (`origin === "agent"`, `answersUser !== true`) não devem notificar no Bun, mas `turns.Event` não tem Origin — filtrar precisa de um campo Origin no driver (follow-up).
### 2026-12-08 — E2E: reconnect sem ticket fresco era race do teste, não do glue — lane `deivinho/go-p2-e2e-ticket`

CI run `48211998447` (`1b71155`): `TestRemoteProductionE2E` passava em tudo (pair+auth, compatibility, agents, conversation-page, chat-reply, attachment, interrupt) e falhava só no último passo — `remote_test.go:336: reconnect took no fresh ticket (tickets 1, was 1)`, teste inteiro em 3,97 s.

Causa raiz — sincronização do teste, não do reconnect: `waitRemoteOnline` retorna na hora quando a fase já é `Online`, e a primeira poll roda ~0 ms depois do `DropHost`, antes do close sequer propagar — então o assert do ticket rodava antes do ciclo de reconnect (5 s, paridade Rust) começar. O reconnect de produção estava correto, provado por dois lados: o glue re-ticketa no `Closed` (`TestSignalLifecycle`, hermético, fake bridge) e o bridge entrega o close + reconecta sozinho (`TestBridgeGhostDropAfterReconnect`).

Fix no teste (`go/internal/e2e/remote_test.go`): o passo do reconnect agora espera a queda ser observada primeiro (`waitRemoteNotOnline`, novo — fase sai de `Online`, deadline 10 s) e só depois espera o `Online` de volta; os helpers passam a receber a interface `remotePhase` (Glue de produção ou stub). O glue do teste usa delays curtos (`ReconnectDelay` 200 ms, `TerminalRetryDelay` 500 ms, como o teste hermético), em vez dos defaults 5 s/10 s. Teste de regressão sem UDP (`go/internal/e2e/remote_wait_test.go`, `TestWaitRemoteNotOnlineWaitsForDrop`): stub de fase `Online -> Idle -> Online` prova que o poll de `Online` sozinho retorna na hora (a armadilha) e que `waitRemoteNotOnline` espera a queda. Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` + `go vet` + `go test` no merge. A confirmar: verde do `TestRemoteProductionE2E` na próxima run do CI.

PERGUNTA ao orquestrador: o Bun/Rust re-ticketa a cada reconnect (o teste assume isso, e o Rust confirma) — mantido. Nenhuma outra pergunta.

### 2026-12-08 — Campo `Origin` nos eventos de turno + filtro de teammate-turn no produtor de notices — lane `deivinho/go-p2-turn-origin`

Provas (pin `e65d5921e7`): contrato `AgentTurnOrigin = "user" | "routine" | "agent" | "unknown"` (`packages/contracts/src/ipc-agent-events.ts:47`); `turn-completed` tem `origin?` + `answersUser?: true`, `turn-started` tem `origin?`. Emissão no Bun (`src/backend/agent/turn-lifecycle.ts`, 3 sites): `origin: deliveries[0]?.delivery.sender.kind ?? "unknown"` — o sender kind da delivery que iniciou o turno; `answersUser` só quando `!quiet && !continuation && !taskTurn && !channelTurn && !routineSession` e `#answersUser` (completed + primeiro delivery de um agente + nenhum teammate aguardado + a cadeia de replies leva a um pedido do usuário). Filtro (`packages/team-client/src/agent-notifications.ts:148`, aplicado em `src/main/push-notifications.ts:330`): `teammateTurnCompleted` = completed + origin "agent" + `answersUser !== true`. O turno que responde o usuário é re-emitido no wire como `user-answer-turn-completed` (`user-answer-turn-v1.ts`). Rotinas notificam sim (origin "routine"; o wrapper `thread-turn-completed` com `routine: true` bypassa o gate de thread). Rust: sem equivalente — o `turn-completed` do Rust não carrega origin; só `quiet-turn-completed` tem `origin: "routine"`.

Implementação: `turns.Event` ganha `Origin string` + `AnswersUser bool`; constantes `OriginUser/Routine/Agent/Unknown`; `RunOptions` ganha `Origin` (vazio = "user", todo caminho atual é iniciado pelo usuário) e `AnswersUser` (só com sentido em origin "agent"; nenhum caminho Go o preenche hoje — não existe maquinaria de teammate no host); `beginTurn` normaliza; `Execute` (rotinas) passa `Origin: OriginRoutine`; `Map()` inclui `origin` em turn-started/turn-completed e `answersUser: true` só em turn-completed (chunks e o frame `error` são shapes de harness sem campo no contrato, não carregam nenhum dos dois — mesmo precedente do `Routine`, que não vai ao wire). Produtor (`daemon/notices.go`): `buildNotice` pula turnos completed com origin "agent" sem answersUser; turno failed de teammate ainda notifica (o predicado do Bun exige status completed).

Testes: `TestStartTurnOriginEvent` (default "user" nos dois eventos e no wire; "agent" sem answersUser; "agent"+answersUser só em turn-completed; rotina "routine" via `Execute`) e `TestNoticeProducerTeammateTurnSkipped` (teammate quieto, answering notifica, failed de teammate notifica). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) rotina conta como teammate? — não: origin "routine" não é "agent", e o Bun notifica rotinas (bypass do gate). (2) `answersUser` vs `origin` — qual o campo certo? — os dois: `origin` diz quem iniciou o turno, `answersUser` diz se o turno de teammate responde o usuário; o filtro precisa dos dois, como no Bun.

### 2026-12-08 — P2: `skills-changed` e `routines-changed` no stream de eventos do bridge — lane `deivinho/go-p2-changed-events`

Provas (pin `e65d5921e7`): `skills-changed` é `{type, agentId}` (`skills-events-v1.ts`); o Bun emite após cada mudança nas skills instaladas de um agente (install, update, uninstall, on/off, skill criada pelo agente) — emissor: refresh callback do `SkillMarketplaceService` → `agentService.notifySkillsChanged` (`packages/server-headless/src/main.ts:689`; desktop `src/main/application-services.ts:3089`); capability `skills-events-v1` (`team-api-server.ts:4223`). `routines-changed` é evento base v1 sem capability: os emissores e consumidores vivos usam `agentId` (`agent-service.ts:3318` `notifyRoutineResultsChanged`; `routine-scheduler.ts:984` `stateChanged`; `team-client/src/client-sync.ts:166` signalKey `${type}:${event.agentId}`; mobile `team-events.ts` invalida por `event.agentId`), enquanto o codec congelado v1 (`v1.ts:77,287`) diz `{type, botId}` e valida `isString(value.botId)`. O evento leva só o sinal, nunca o diff — o app invalida queries e relê via `installed-skills` / `skills-admin-v1` / rotas de rotina. O fire de rotina EMITE no Bun: `processDue` coleta `changedAgents` (trigger avançado, run criado, ocorrência pulada) e chama `stateChanged(agentId)` no `Effect.ensuring`; também emitem create/update/saveRecord/delete/pause-by-run/resume-after-pause/cancel/stop/test (`runWithPayload` → `stateChanged` após enfileirar o run) e `notifyRoutineResultsChanged` (resultados mudaram). Rust: sem equivalente (nenhum dos dois eventos é emitido).

Implementação: `skills.ChangedEvent` (`internal/skills/events.go`, `NewChangedEvent`/`ParseChangedEvent`/`Map()` → `{"type","agentId"}`); `routines.ChangedEvent` (`internal/routines/events.go`, mesmo shape mas `Map()` → `{"type","agentId","botId"}` com o mesmo valor nos dois — seguindo o precedente dos turn events Go, que emitem os dois). Produtores no padrão existente do daemon (hook `func(agentID string)`; sem glue → log; com glue → `EmitMap`): (1) skills — `Marketplace.OnChanged` já dispara após install/uninstall/setEnabled e chega via `AdminDeps.OnSkillsChanged`; (2) routines-once create/update — `Router.WithRoutinesOnce(s, onChanged)` (nova assinatura; hook após o sucesso do store, nunca em falha); (3) scheduler — campo `Scheduler.OnChanged`, dedupado por agente por tick (como o Bun) e emitido após liberar `sch.mu` (o `Bridge.Send` pode bloquear em `waitForDrain` por backpressure); `fireDue`/`fireDueOnce` passam a retornar `bool` (só chamados por `Tick`); `RunNow` emite após existir run row (`runID != ""`). Emissores no daemon (`internal/daemon/events.go`, novo): `emitSkillsChanged`/`emitRoutinesChanged` — validam o id, `EmitMap` com glue, senão o log atual (preserva a linha `daemon: skills changed agent=%s`). Sem mudança de manifesto: `skills-events-v1` já é anunciada com o attach do admin; `routines-changed` é evento base e não precisa de capability.

Testes: `TestChangedEvent` (skills e routines: wire map, id vazio/longo demais, legado só-`botId` aceito no parse de routines); `TestRoutinesOnceEmitsChanged` (create/update chamam o hook 1× com o agent id; create falhado não chama; hook nil não dá panic); `TestSchedulerTickEmitsRoutinesChanged` (1 recorrente + 2 one-shots de agent-1 + 1 one-shot de agent-2 → 2 chamadas, uma por agente; tick seguinte sem due → nada) e `TestSchedulerRunNowEmitsRoutinesChanged`; `TestEmitChangedEventsWithoutBridge` (glue nil: log contém o agent id, sem panic; id inválido: log de aviso); `TestChangedEventsReachAuthenticatedPeers` (package `remote`, com `testGlue` + fake bridge: os dois mapas chegam no canal events com sequência 1 e 2). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

Chamadas que faltam (coordenador, no merge — `daemon.go` e `remote.go` não foram editados nesta lane): (1) `daemon/admin.go` ~linha 72: trocar o corpo da closure `OnSkillsChanged` por `d.emitSkillsChanged(agentID)`; (2) `daemon.go:188`: `d.router.WithRoutinesOnce(d.routines)` → `d.router.WithRoutinesOnce(d.routines, d.emitRoutinesChanged)` (method value lê `d.remoteGlue` na hora da chamada, então o attach antes da criação do glue em `daemon.go:278` é seguro); (3) `daemon.go:261-262`: após `d.scheduler = routines.NewScheduler(d.routines, d.turns)`, adicionar `d.scheduler.OnChanged = d.emitRoutinesChanged`.

PERGUNTA ao orquestrador: (1) `routines-changed` com os dois campos (`agentId` + `botId`) — o dual-key é o desenho certo, ou o codec v1 congelado (`botId` só) deve mandar e o `agentId` dos consumidores vivos é que está errado? (2) O hook de routines-once cobre create/update, mas delete/pause/resume/cancel de rotina recorrente não existem como rota no Go ainda — quando existirem, o hook vai no mesmo lugar? (3) `RunNow` de one-shot não existe (`LoadRoutine` só lê recorrentes) — o `test` de one-shot do app deve 404, ou `LoadRoutine` deve passar a ler `projection_routine_once` também?

### 2026-12-08 — P2: REF `sidebar-folders` lê o layout real do extras — lane `deivinho/go-p2-sidebar-folders`

Provas (pin `e65d5921e7`): o app decodifica o `POST /v1/sidebar-folders` com `decodeSidebarLayout` (`isSidebarLayoutSnapshot` estrito — `apps/mobile/.../workspace-records.ts:156`); o Bun devolve `sidebarLayout.getSnapshot()` (`route-sidebar-folders.ts`); o Rust devolve o snapshot do UI state (`rpc.rs:1626`); o `app_sim` lê `body["order"]`. O `{folders: []}` que o REF devolvia não é um layout válido — o app jogaria "invalid section layout". A resposta certa é o snapshot `{revision, sections, order, agentAssignments, agentOrder}`; vazio = `EmptySidebarLayout` (revision 0, `[people, unassigned]`, sem assignments), nunca 404.

Implementado (Go): `remote/sidebar.go` novo — `Glue.SetExtras(svc)` (o daemon constrói o extras em `AttachAdmin`, DEPOIS do `NewGlue`, então o serviço não pode vir via `Config` como o Push; setter nil-safe, sob `g.mu`) e `refSidebarFolders()` (extras nil ou `Layout` nil → snapshot vazio; senão `svc.Layout.Layout()`). O layout vive em arquivo: `<userData>/openbot-sidebar-layout-v1.json`, envelope v2 (v1 legado sem `agentOrder` é atualizado), lido por `extras.LoadService`/`LoadLayout`. O harness (`e2e/host.go`) passa a devolver o snapshot vazio em vez de `{folders: []}`. A rota `GET /v1/sidebar-folders` já era servida pelo extras no Router; só o `POST` (o que o app usa) era REF.

Testes herméticos: `remote/sidebar_test.go` — sem extras → snapshot vazio; layout real (create "Work" via `Mutate`, revision 1, seção + ordem com o id novo) → pastas reais; `&extras.Service{}` sem Layout → snapshot vazio, sem panic; `SetExtras` em glue nil → no-op. `TestRPCCompatibilityAndSidebarFolders` atualizado para o snapshot vazio. O `Mutate` também prova que o layout persiste: um segundo `LoadService` no mesmo dir relê a seção.

Chamadas que faltam (coordenador, no merge — `daemon.go` e `remote.go` não foram editados nesta lane): em `daemon/admin.go`, ao fim de `AttachAdmin`, após construir `svc`: `if d.remoteGlue != nil { d.remoteGlue.SetExtras(svc) }`. A janela entre `Start()` do glue e o `AttachAdmin` é benigna: um peer precisaria conectar+autenticar antes do fim do `New()` síncrono, e sem extras o REF cai no snapshot vazio (o comportamento atual).

PERGUNTA ao orquestrador: o item (b) da brief pedia `{folders: []}` para layout vazio — mas esse shape falha o `decodeSidebarLayout` do app e contradiz Bun/Rust/app_sim, então a lane devolve o snapshot vazio no lugar. Manter o snapshot vazio (implementado) ou voltar o `{folders: []}`? Também: `LayoutStore` não tem mutex — `Mutate` (rota admin) e `Layout()` (rota GET + este REF) já corriam concorrentes antes desta lane; vale um mutex no store num follow-up?

### 2026-12-08 — P2: `queue/update` com `keepAttachmentIds` + `attachmentDraftIds` — lane `deivinho/go-p2-queue-attachments`

Provas (pin `e65d5921e7`): a rota não existia no host Go — nem rota, nem entrada de manifesto, nem método no `TurnDriver` (o `queue.Runtime.Update` + `UpdateSpec` + `applyUpdate` já existiam, sem chamador, construídos para o edit-save). Codec exato em `v1.ts` (`"POST queue-update": ["deliveryId", "text", "keepAttachmentIds", "attachmentDraftIds"]`, as quatro chaves obrigatórias; `isV1IdentifierList(..., 10)` em cada lista); o cliente do app sempre manda as quatro (`UpdateQueuedMessageInput`, `ipc-queue.ts:210`, `team-api-requests.ts:259`); a rota Bun (`route-agent-queue.ts:114`) lê com `stringArray` (ausente = `[]`) e responde 204 vazio; o backend (`mailbox-store.ts:3414`) exige delivery `queued`, `keep` ⊆ anexos da mensagem (senão `attachmentNotInMessage`), drafts existentes e sem dono de outro edit, `keep+drafts ≤ MAX_ATTACHMENTS` (10), texto vazio só com anexos (senão `messageEmpty`), duplica → erro; no save ele COMITA os drafts (`commitMessageTransfer`, novos ids) e apaga os drafts do state — tudo com rollback em memória se o persist falhar. O Rust (`rpc.rs:2702`, `queue.rs:452`) serve `POST /v1/agents/{id}/queue/update` → 200 `{}` + frames `queue-changed`, resolve os drafts em summaries antes (`resolve_draft_summaries`, 400 quando desconhecido) e guarda summaries + draft ids na entry; o worker (`send_chat`, `rpc_shared.rs:196`) relê `body.attachmentDraftIds` na hora do turno. Sem capability própria no Bun: a rota é ação "chat" (`route-agents.ts:431`); no Go ela entra no def já anunciado `agent-thread-queue-v1`.

Implementado: `POST /v1/agents/{id}/queue/update` (rota em `teamapi/tasks.go`, ref no def `agent-thread-queue-v1`, handler `queueUpdate` em `teamapi/turns.go`, caso no `WithTurnDriver`); `Driver.QueueUpdate` (`turns/turns.go`, novo método na interface `TurnDriver`): agente 404, sem runtime 400 `unsupported`, `keep+drafts ≤ 10`, sem duplicata, delivery desconhecida/não-queued 404 `delivery_not_found`, entry em edição 409 `conflict` (defensivo — nenhuma rota Go abre sessão de edit hoje), keep desconhecido 400 `invalid_request`, texto vazio sem anexos 400; resolve os drafts ANTES de aplicar (404 `attachment_not_found`, 400 `hash_mismatch`, 400 `unsupported` sem file store — via `resolveDrafts`, o mesmo de `/messages`), então `rt.Update` com `UpdateSpec{Text, KeepAttachmentIDs, NewSummaries, NewDraftIDs}` (o `applyUpdate` já existente filtra summaries e draft ids pelo keep e reescreve o replay body). Os drafts NÃO são consumidos no update (decisão da lane turn-files: o store Go usa um só registro para draft e attachment; apagar quebraria o `GET /v1/attachments/{id}`). `Driver.RunTurn` passa a resolver `entry.AttachmentDraftIDs` e rodar o turno com `RunOptions.Attachments` (paridade do `send_chat` do Rust): sem isso os drafts guardados pelo update seriam silenciosamente descartados na hora do turno; um draft que sumiu desde o update falha a entry antes de qualquer turno começar (o worker reporta a falha). Resposta 200 `{}` (como o reorder do Go e o Rust; o Bun responde 204 vazio). Nenhuma chamada falta no merge: a rota e o driver vivem em `teamapi`/`turns`, e o daemon já liga o driver via `WithTurnDriver`; `daemon.go` não foi editado.

Atomicidade: validação + resolução acontecem antes de qualquer mutação, então um update rejeitado nunca corrompe a entry; a aplicação é um lock hold do runtime + mirror. Divergência conhecida (mesma de todas as mutações da fila no Go): se o mirror SQLite falhar, o runtime só loga (`mirrorFailed`) e a memória segue atualizada — o rollback em memória do Bun não foi replicado.

Testes herméticos: `TestQueueUpdateRoute` (200 `{}` + args no driver, codec exato — chave faltante/extra/tipo errado → 400, 11 drafts → 400, agent id inválido → 400, texto vazio passa na rota, erro do driver vira 404); rota na lista de honest-400 antes do wiring. `TestQueueUpdate` (keep de summary + draft id, append do novo draft, replay body com os dois ids; duplicata de keep/drafts, keep desconhecido, draft desconhecido, hash mismatch por arquivo adulterado, texto vazio sem anexos, cap combinado 6+5, drop com keep vazio, entry em edição 409, delivery desconhecida 404, sem runtime 400, sem file store: drafts 400 e keep-only ok — todos com a entry intacta após cada rejeição). `TestRunTurnWithAttachments` (entry com draft → turno roda com o arquivo: mensagem do usuário persistida com 1 anexo e a resposta do stub contém `Attached local files:` + o nome do arquivo). Sem linha nova no e2e: o harness Go não tem tabela `RouteCheck` (ela vive no `app_sim.rs` do Rust); a cobertura é rota + driver herméticos. Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) `keepAttachmentIds` vazio apaga todos os anexos ou mantém? — Apaga (paridade Bun: o keep é a lista completa do que fica; `[]` = nada fica), implementado assim. (2) Draft é consumido no update ou só no envio? — Nem um nem outro no Go: o draft fica como draft id na entry até o turno resolver (decisão da lane turn-files, mantida); o Bun comita no update e apaga o draft. (3) `queue-changed`: o Rust emite o evento após o update e o Bun sincroniza a fila (`emitQueue`); o host Go nunca emite `queue-changed` (o hook do worker só loga no daemon) — vale ligar a emissão nessa rota, ou fica para uma lane de eventos da fila? (4) `PromoteQueued` (from-queued-message → task) descarta os anexos da entry — paridade Bun (task start/send não levam anexo), mas vale persistir os anexos na task criada?

### 2026-12-09 — P2: `queue/edit` com sessão (begin/cancel/retain-attachments/save) — lane `deivinho/go-p2-queue-edit`

Provas (pin `e65d5921e7`): a rota não existia no host Go — nem rota, nem manifesto, nem método no `TurnDriver` (o `queue.Runtime.EditBegin`/`EditSave` já existiam, sem chamador; o `EditRetain` antigo substituía os anexos da entry, divergindo do Bun). Contrato `queue-edit-v1.ts`: capability própria `queue-edit-v1`, rota única `POST /v1/agents/{id}/queue/edit`, body discriminado por `action` — `begin`/`cancel` = `{action, deliveryId, editId}`; `retain-attachments` soma `attachmentDraftIds[]` (≤ 10, identifiers); `save` soma `text` (string 100_000 UTF-16, pode ser vazio) + `keepAttachmentIds[]` + `attachmentDraftIds[]` (keep+drafts ≤ 10). O decoder NÃO é exact-keys (valida os campos necessários, ignora o resto). O Bun (`route-agent-queue.ts:65`) exige protocolo ≥ 3 E peer com `queue-edit-v1`, senão 400 `queueEditUnsupported`; `QueueEditRejectedError` ("Queue edit rejected: …") vira 409 e o app (`isQueueEditRejected`) encerra a sessão de edit; toda ação responde 200 com o **snapshot** da fila. O backend (`queue-controls.ts` `edit`, `mailbox-store.ts`): hold de 10 min (`QUEUE_EDIT_HOLD_MS`, mapa em memória; `#isHeldByEdit` trava o worker; `wakeAfterEditHold` acorda em hold+1s); begin exige delivery `queued` (senão 409 `queuedMessageUnavailable`), editId de outra sessão 409 `editedOnOtherDevice`, re-begin com o mesmo editId é idempotente e refresca o hold; retain exige delivery queued + editId igual (senão 409 `editUnavailable`), drafts ≤ 10, sem duplicata, existentes (`draftGone`), sem dono de outro edit (`attachmentInOtherEdit`) — e só marca `draft.ownerEditId`, **não toca nos anexos da entry**; save exige `delivery.editId === editId` (senão `editedOnOtherDevice`), keep ⊆ anexos da mensagem (`attachmentNotInMessage`), drafts existentes e sem dono de outro edit, keep+drafts ≤ 10, texto vazio só com anexos (`messageEmpty`), comita os drafts (novos ids), limpa o editId, registra o desfecho `{action:"save", saveHash: sha256([text, keep, drafts])}` e libera os drafts retidos; cancel registra `{action:"cancel"}`, limpa o editId, libera os drafts retidos (`preserveOnRestart=true`) e apaga o hold. Replay de edit finalizado (`finishedQueueEditAction`): begin/retain depois do fim → 409 `editFinished`; save depois de cancel → 409 `editCancelled`, depois de save com outro hash → 409 `editSavedDifferent`, mesmo hash → snapshot (sucesso idempotente); cancel depois de cancel → snapshot. O app guarda um editId por sessão no localStorage (`StoredQueueEdit`, restaurado no reload) e retenta o save perdido a partir do `pendingSave` — é por isso que o replay existe. O Rust (`rpc.rs:2723`, `queue.rs`) serve a rota sem gate de capability, sem TTL e sem replay; `edit_retain` **substitui** os anexos/draft ids da entry (diverge do Bun) e `applied=false` vira 404.

Implementado: `POST /v1/agents/{id}/queue/edit` (rota em `teamapi/tasks.go`, def `queue-edit-v1` em `teamapi/teamapi.go`, handler `queueEdit` + gate `queueEditPeerGate` + decoder `decodeQueueEdit` em `teamapi/turns.go`, caso no `WithTurnDriver` que anuncia `queue-edit-v1`); `Driver.QueueEdit` (`turns/turns.go`, novo método na interface `TurnDriver`): agente 404, sem runtime 400 `unsupported`, replay de edit finalizado antes de tudo, begin (entry 404 / outro edit 409, `rt.EditBegin`, snapshot), cancel (sessão ausente 409, `rt.EditCancel`, registra "cancel", acorda o drain, snapshot), retain (sessão ausente 409, resolve os drafts antes de reivindicar, draft de outro edit 400, `rt.EditRetain`, snapshot), save (sessão ausente 409, keep ⊆ anexos/draft ids da entry, keep+drafts ≤ 10, sem duplicata, texto vazio só com anexos, resolve os drafts + checa dono antes de aplicar, `rt.EditSave`, registra "save" + `queue.SaveHash`, acorda o drain, snapshot). 409s via `errEditRejected` com o prefixo "Queue edit rejected: ". Runtime (`queue/runtime.go`, `entry.go`, `worker.go`): `QueueEditHold = 10 min`, `Entry.EditStartedAt` (só memória, nunca espelhado — entry recarregada não tem sessão), `heldByEdit` trava `runnableHead`/`MarkRunning` (hold expirado não trava mais a linha, mas o id da sessão fica para o save tardio validar), `EditBegin` agenda `time.AfterFunc(hold+1s)` → `wakeAfterEditHold` com os hooks retidos por `EnsureWorker` (`hooksByAgent`; o timer não segura o processo, como o `unref` do Bun), `EditRetain` remodelado para só reivindicar drafts (`retainedDrafts`, `RetainedBy`, liberação em save/cancel), replay de edit finalizado em memória (`finishedEdits`, `FinishedEdit`/`RecordFinishedEdit`, `SaveHash` = sha256 hex do JSON `[text, keep, drafts]`), podado quando a delivery sai da linha. Divergências conhecidas: o replay é só memória (perdido no restart; o Rust não tem replay); o `queue/update` direto NÃO checa dono de draft (um draft retido por um edit aberto pode ser tomado por update — o Bun recusa com `attachmentInOtherEdit`); `queue-changed` não é emitido após as ações de edit (o Go nunca emite; o Rust sim — mesma pergunta aberta da lane queue/update). Nenhuma chamada falta no merge: a rota e o driver vivem em `teamapi`/`turns`, e o daemon já liga o driver via `WithTurnDriver`; `daemon.go` não foi editado.

Testes herméticos: `TestEditHoldBlocksHeadAndExpires` (hold trava head/`MarkRunning`; hold com 11 min não trava), `TestEditBeginRefreshesHold` (re-begin refresca o hold), `TestWakeAfterEditHold` (cancel + wake roda a entry com os hooks retidos; sem hooks é no-op), `TestEditRetainClaimsDrafts` (retain reivindica sem tocar na entry, id errado não reivindica, save e cancel liberam), `TestFinishedEditRecordAndPrune`, `TestSaveHash` (determinístico, sensível a texto/keep, nil == vazio). `TestQueueEdit` (begin → trava, re-begin idempotente, outro editId 409, update durante edit 409, retain desconhecido 404 / id errado 409 / ok sem tocar na entry, save com draft adulterado 400 e entry intacta, save persiste texto + 2 anexos e destrava, replay do mesmo save ok / outro texto 409 / begin depois do fim 409 / cancel depois de save 409, cancel descarta sem salvar + replay ok + save depois de cancel 409, delivery desconhecida 404, sem runtime 400). `TestQueueEditRoute` (200 + snapshot e args no driver por ação; gate 401 sem peer / 400 protocolo < 3 / 400 sem capability; codec — ação desconhecida, editId ausente, id inválido, retain sem lista, save sem texto, lista não-array, 11 drafts → 400; agent id inválido → 400; erro do driver vira 409); rota na lista de honest-400 antes do wiring; `queue-edit-v1` nas asserções de anúncio (`TestWithTurnDriverAnnouncesCapabilities`, `daemon_test.go`). Sem linha nova no e2e: o harness Go não tem tabela `RouteCheck` (ela vive no `app_sim.rs` do Rust); a cobertura é rota + driver herméticos. Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O hold de 10 min e o wake ao fim dele estão confirmados? — Implementado com `QUEUE_EDIT_HOLD_MS = 10 min` do Bun; o wake acorda o drain com os hooks retidos. (2) O replay de edit finalizado é só memória (perdido no restart) — aceitável, ou o desfecho deveria persistir no mirror? (3) O `queue/update` direto deveria checar dono de draft como o Bun (`attachmentInOtherEdit`), ou deixo para uma lane de follow-up? (4) `queue-changed` após as ações de edit — mesma pergunta da lane queue/update, ainda aberta: ligar a emissão ou fica para uma lane de eventos da fila?

### 2026-12-09 — P2: `queue-changed` no stream de eventos do bridge após mutações da fila — lane `deivinho/go-p2-queue-changed`

Provas (pin `e65d5921e7`): o contrato é `queue-changed` com o **snapshot completo**, não só o sinal — `ipc-agent-events.ts:137` (`{ type: "queue-changed"; snapshot: QueueSnapshot }`, validado por `isQueueSnapshot`), codec v1 em `v1.ts:93,180` (`"queue-changed": ["type", "snapshot"]`); `QueueSnapshot` é `{agentId, deliveries[], hold?, welcome?}` e `QueueDelivery` é `{id, messageId, recipientAgentId, sender ({user|agent|routine}), text, attachments, replyToMessageId, status, position, turnId, error, createdAt, editing?, expectsReply?, steerFallback?}` (`ipc-queue.ts:34-53,150-155`). O Bun emite via `mailbox-sync.emitQueue(agentId)` (`src/backend/agent/mailbox-sync.ts:253`): monta `queueSnapshot(agentId)` (com hold), reconcilia rotinas, emite `{type: "queue-changed", snapshot}` e ainda sincroniza as conversas afetadas; os call sites em `agent-service.ts` cobrem enqueue (`queued` hook, :864), update, edit, reorder, promote (`message-moved-to-task`, :7352), cancel, steer/deliver, hold changes (`queueHoldChanged`, :1897) e provider queues — **uma emissão por mutação, sem coalescing**. O Rust (`rpc.rs:4207-4272`, `worker.rs:218,352`) faz o mesmo: snapshot com hold aplicado em todas as superfícies, `botId` no topo do frame + snapshot, `queue-changed` após cada passo do worker e após as rotas de fila. Sem capability própria: o evento é base v1, como `routines-changed`. (O `queue-invalidated` `{agentId}` existe no contrato mas é o lado app — `team-client/client-sync.ts:424` observa a coleção de sync e emite localmente; o host emite `queue-changed`.)

Implementado: `queue.ChangedEvent` (`queue/events.go`, novo — `NewChangedEvent(snap)` valida o agent id do snapshot, não-vazio e ≤ 128 unidades UTF-16, `ParseChangedEvent`, `Map()` com `{"type","snapshot"}`; o snapshot já tinha o shape exato do wire — `agentId`/`botId` dual key, deliveries em ordem, hold opcional — então nenhum shaping novo foi preciso). `Driver.emitQueueChanged` (`turns/queue_events.go`, novo): lê runtime + factory de hooks sob `queueMu`, chama `hooks(agentID).OnQueueChanged` com `rt.SnapshotWithHold` — o mesmo hook que o worker já chama após cada entry finalizada. Chamadas no driver (`turns/turns.go`): `enqueueSend` (após `Enqueue`), `QueueReorder`, `QueueUpdate` (após `rt.Update` com sucesso), `QueueEdit` begin/save/cancel (após a mutação, antes de acordar o drain) e `PromoteQueued` (após `StartTask` com sucesso; falha com restore ou entry já running não muda a fila — sem emissão). `Daemon.emitQueueChanged` (`daemon/events.go`): monta o evento, `EmitMap` com glue ou a mesma linha de log do closure antigo sem glue (`daemon: queue changed agent=%s deliveries=%d`). Dedupe: **uma emissão por operação pública**, não por passo interno (o save faz validar+resolver+aplicar+registrar+acordar e emite uma vez; o worker emite uma vez por entry finalizada) — o Bun também não coalesce, e o snapshot carrega o estado completo, então uma segunda emissão da mesma operação só repetiria o payload. Sem emissão quando o snapshot não muda: edit retain (só reivindica drafts) e replays idempotentes de edit finalizado. Não há rota nova nem capability nova.

Chamadas que faltam (coordenador, no merge — `daemon.go` e `remote.go` NÃO foram editados nesta lane): em `daemon.go`, no `AttachQueue`, trocar o corpo do closure `OnQueueChanged` (hoje só `d.logf(...)`) por `d.emitQueueChanged(agentID, snap)`. Só essa linha: o driver já alimenta o mesmo hook em todas as mutações e o worker já o alimenta no drain. Nenhuma mudança no `remote` — `EmitMap` já existe e a sequência por peer já foi provada pela lane de changed-events.

Testes herméticos: `queue/events_test.go` (`TestNewChangedEvent`: Map + round-trip JSON do frame como o bridge serializa, Parse, id vazio/tipo errado/JSON inválido rejeitados, 65 runes astrais = 130 unidades UTF-16 rejeitadas, 128 ascii ok). `turns/queue_events_test.go` (`TestDriverEmitsQueueChangedOnMutations`: enqueue direto no runtime não emite — controle negativo que prova a emissão vive no driver; reorder 1 evento com a nova ordem; update 1 evento com o texto novo e update rejeitado 0; edit begin 1 evento com editing, retain 0, save 1 evento com texto novo e editing limpo, replay do save 0, begin+cancel 1 cada; promote 1 evento sem a delivery, promote desconhecido 0; `TestEnqueueSendEmitsQueueChanged`: send com turno em voo enfileira e emite 1 evento com a delivery queued em posição 1). `daemon/events_test.go` (`TestEmitChangedEventsWithoutBridge` estendido: sem glue → log `queue changed agent=a1 deliveries=1`; snapshot com agent vazio → `invalid agent id`). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O evento leva o snapshot completo ou só o sinal? — **Snapshot completo** (contrato e Bun/Rust concordam; `skills/routines-changed` são sinal, `queue-changed` é snapshot), implementado assim. (2) O drain emite por entry ou por lote? — **Por entry finalizada** (o worker já emitia assim; cada passo é uma mudança real de estado), mantido. (3) A expiração do hold de edit (10 min) não emite: o `wakeAfterEditHold` só acorda o drain e o flag `editing` do snapshot não muda na expiração (o `heldByEdit` é temporal, o `deliveryValue` lê `e.Editing`) — vale limpar o flag na expiração e emitir, ou o estado atual (sessão some só no save/cancel) está certo?
### 2026-12-09 — P3: anunciar `connectors-v1` + `whatsapp-connector-v1` + ler token GitHub escrito pelo Bun — lane `deivinho/go-p2-connector-caps`

Provas (pin `e65d5921e7`): o Bun anuncia as duas capabilities sempre que o objeto de conectores existe — `src/main/team-api-server.ts:3643-3645` (`connectors-v1`, `whatsapp-connector-v1` e as demais `whatsapp-*-v1` retornam `this.#options.connectors !== undefined`); o headless passa o objeto sempre (`packages/server-headless/src/main.ts:1056-1060`: "Present, the routes announce connectors-v1 / channel-chats-v1 instead of answering connectorsUnsupported"). Sem token, sem relay e sem número linkado as rotas respondem os shapes honestos (GitHub `disconnected`/`available`, overview vazia, link `idle`) — o serviço é o produtor; credenciais só mudam as respostas, nunca o anúncio. As rotas do Go já batiam os contratos (`connectors-v1.ts`: 12 rotas; `whatsapp-connector-v1.ts`: 13 rotas; `connectors-check.ts` prova ainda que a rota recusa 400 quando o cliente não anuncia a capability). Token do Bun: arquivo `<userData>/openbot-github-connector-v1.json` (`main.ts:558`), envelope `{version: 1, record: base64(obk1)}` (`github-connector-store.ts`); a cifra é a mesma `secretCipher` obk1 sobre o mesmo `<userData>/secret-storage.key` (`secret-storage-cipher.ts`: `obk1` + IV(12) + tag(16) + ciphertext, AES-256-GCM) — byte-idêntica ao `store.Cipher` do Go (`Seal` = base64 do envelope, `Open` = decode + decrypt). Expiries do record são epoch **milissegundos** (`#needsRefresh` compara com `Date.now()`); `userId`/`mcpProxy` não têm contraparte no Go e são descartados. Relay: NÃO existe URL base de relay no Bun — as páginas de connect do messaging saem pelo CentralAuth (`/v2/slack/authorize`, `/v2/discord/authorize` + `issueSlackRoute`/`issueDiscordRoute`/`issueTelegramRoute` via `SignalIngress`, exigindo conta assinada e host credential; `main.ts:792-860`). O `Registry.RelayBaseURL` do Go é um placeholder sem contraparte no Bun e fica vazio em produção. `channel-chats-v1` (citado no comentário do `main.ts` do Bun) NÃO tem arquivo de contrato no pin e não tem rotas no Go — fora do escopo desta lane.

Implementado: `Router.WithConnectors(routes)` (`teamapi/connectors.go`, novo — espelha `WithPushRegistration`/`WithTurnDriver`: anexa as rotas e vira os dois defs para `Announced: true` sob o mutex; attach vazio é no-op). O flip é dinâmico e não estático no manifesto: o `Validate()` falha se uma capability anunciada não tiver handler, e as rotas só existem depois do `newConnectors` do daemon — um `Announced: true` estático quebraria `TestValidatePassesOnRealRouter` (router nu). `FileTokenStore` passa a ler o arquivo do Bun (`openbot-github-connector-v1.json`, `cipher.Open(record)` → record → `TokenSet`, ms → `time.UnixMilli`); o arquivo nativo do Go vence quando os dois existem (é o que o host em execução escreveu por último); `DeleteGitHubToken` apaga os dois (um token do Bun deixado para trás ressuscitaria o disconnect no próximo boot). `TokenSet` ganha `Login`/`AvatarURL` (`omitempty`, compatível com arquivos antigos); `GitHubService.Load` restaura a identidade do token; `StartPolling` persiste a identidade junto ao token após o `FetchUser` (mesma forma do record do Bun). Docs atualizados: `connectors/doc.go` (regra do anúncio), `messaging.go` (a nota sobre o relay) e o comentário do manifesto em `teamapi.go`.

Chamadas que faltam (coordenador, no merge — `daemon.go` NÃO foi editado nesta lane): em `daemon.go`, no bloco de conectores (~linha 158-164), trocar `d.router.AddRoutes(connectors.Routes(svc))` por `d.router.WithConnectors(connectors.Routes(svc))` e atualizar o comentário acima ("capabilities stay unannounced" → anunciadas quando o serviço é ligado); e após `d.connectors = svc` carregar o token guardado, não-fatal como o Bun (load com catch → warn): `if err := svc.GitHub.Load(context.Background()); err != nil { d.logf("daemon: github token did not load: %v", err) }` — `context.Background()` porque `d.ctx` só é criado na linha ~201, depois do bloco; sem o `Load` o token em disco nunca é restaurado (hoje ninguém chama `GitHubService.Load`). ATENÇÃO: `daemon_test.go` (`TestNewWiresProducers`) já foi atualizado para exigir as duas capabilities anunciadas — ele só passa com a chamada `WithConnectors` aplicada.

Testes herméticos: `TestFileTokenStoreReadsBunFile` (record do Bun com token vivo, expiração em ms, refresh token, login/avatar; arquivo nativo vence; delete apaga os dois arquivos); `TestFileTokenStoreRejectsBadBunFile` (versão 2 rejeitada; record selado com outra chave rejeitado); `TestGitHubServiceLoadRestoresBunIdentity` (Load de um arquivo do Bun → status `connected` com login/avatar, sem tocar na rede); `TestWithConnectorsAnnounces` (`teamapi/connectors_test.go`: antes do attach as capabilities não aparecem e a rota dá 404; depois do attach `Validate` passa, as duas aparecem em `Capabilities()` e a rota responde 200; attach vazio é no-op). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) A relay URL pode ser confirmada sem o aparelho? — Não há o que confirmar: não existe URL base de relay no Bun; o connect do messaging precisa das chamadas CentralAuth authorize + emissão de rota (`/v2/slack/authorize`, `/v2/discord/authorize`, `issueSlackRoute`/`issueDiscordRoute`/`issueTelegramRoute`) no account client — vale uma lane para isso, ou fica para o teste no aparelho? (2) O token do GitHub do Bun é legível pelo Go? — Sim, provado e implementado (mesma cifra obk1, mesmo key file; só o nome do arquivo e o envelope `{version, record}` diferem). (3) WhatsApp linking sem runtime Baileys: o `link/start` continua 400 `unsupported` com a capability anunciada — aceitável como "honesto sem runtime" (o Bun anuncia a capability sem número linkado e responde os shapes vazios), ou o `whatsapp-connector-v1` deveria esperar o runtime? (4) `channel-chats-v1` não tem contrato no pin nem rotas no Go — criar as rotas de canais é outra lane, ou fica fora até o contrato aparecer?
### 2026-12-09 — P2: `requireAdmin` + agentes ocultos — lane `deivinho/go-p2-require-admin`

Provas (pin `e65d5921e7`): `TeamRole = "owner" | "admin" | "member"` e `canAdministerServer(role)` = owner ou admin (`packages/contracts/src/ipc-team-host.ts:22`); `requireAdmin(member)` → 403 `error.team.adminRequired` e `requireOwner` → 403 `error.team.ownerRequired` (`src/main/team-api/request-helpers.ts:259`); o papel do peer vem do membro autenticado (`host-service.ts:1334`, `authenticated.member.role`) — o ticket do cliente carrega o papel do membro (`central-auth-manager.ts:1323`, owner/admin/member). Agentes ocultos (`team-api-server.ts`): o set por viewer é provider-hidden + unrepresentável + bloqueado por acesso (não-admin com nível `none`); o `#handle` global responde 404 `error.team.agentNotFound` para agentId oculto no path/query, `requireVisibleBodyAgent` faz o mesmo para agentId no body, e as listagens filtram os ocultos. A lista user-hidden é o serviço `AgentService.listHiddenAgents/setAgentHidden` (`agent-hidden-v1.ts`: capability `agent-hidden-v1`, `POST /v1/hidden-agents` read → `{agents: [{agentId, hiddenAt}]}`, `POST /v1/hidden-agents/set` body exato `{agentId, hidden}` → snapshot, cap 1000; set exige admin, 403 `error.team.membersCannotHideAgents`). O Rust não tem equivalente a nenhum dos dois (o `role` no `remote.rs` só acha o owner na identidade do time; nenhum `require_admin` no `rpc.rs`).

Bug encontrado no caminho: o `handleAuthInit` do Go (`remote/auth.go`) admitia só papel owner/host no ticket (`v != "owner" && v != "host"` → fail), então peers admin/member nunca autenticavam — mesmo com o ticket válido, pois `VerifyClientTicket` já valida owner/admin/member e o decoder Signal admite os três. O papel do ticket é o papel do membro, não do host (o "host" do check era inalcançável). Corrigido: admite owner/admin/member e exige acordo com o papel que o Signal atestou para o peer (o `peerState.role`, vindo do `peer-ready`); o mesmo espelho no harness (`e2e/host.go`).

Implementado: `PeerContext.Role` (`teamapi`); `CanAdministerServer` + `PeerContext.IsRemote/IsAdmin` + 403 `admin_required` (`teamapi/roles.go` — o wire Go usa código de máquina, o Bun usa a string i18n `error.team.adminRequired`); `Route.Admin` + gate no `DispatchQuery` (peer remoto sem papel admin → 403 antes do handler; socket local sem peer nunca é gated; `DispatchMember` sem papel também é 403); marcadas Admin: todas as rotas de `AddAdminRoutes` (skills/vault/extras, incluindo o import sem handler), as 3 de session-settings e as 2 de live-voice-admin da tabela base, e `POST /v1/hidden-agents/set`. Pacote novo `internal/hidden`: store em arquivo `<userData>/openbot-hidden-agents-v1.json` (`{"version":1,"agents":[{agentId,hiddenAt}]}`, escrita atômica, mutex); `Router.WithHiddenAgents` anexa as 2 rotas e anuncia `agent-hidden-v1`; o `DispatchQuery` responde 404 `agent_not_found` para id oculto no path `{id}`, na query `agentId`/`botId` e no body `agentId` (só para padrões agent-scoped — `bodyAgentIDChecked`), e `GET /v1/agents` filtra os ocultos (snapshot via `Request.HiddenAgents`). Wiring no `daemon/admin.go` (fim de `AttachAdmin`): `d.router.WithHiddenAgents(hidden.Load(d.userData))` — o Router detém a referência, sem campo novo no `Daemon`; `daemon.go` e `remote.go` não foram editados. O evento `hidden-agents-changed` do contrato não é emitido (fora do escopo — mesmo padrão dos changed-events, se for ligado depois).

Testes herméticos: `hidden/hidden_test.go` (set/unhide, persistência entre Loads, id inválido, arquivo corrompido → vazio + reescrita, snapshot ordenado); `teamapi/hidden_test.go` (gate: member 403 `admin_required`, admin/owner/local 200, `DispatchMember` sem papel 403; filtro: lista só com a2, read oculto 404, query 404, set de já-oculto 404; rotas: read/set, anúncio da capability, codec exato 400; sem store → 404 nas rotas e lista sem filtro); `remote/peer_role_test.go` (peer member autentica e o `peerContext` carrega `Role: "member"`; gate fim-a-fim no router do glue: set 403, read 200; mismatch ticket owner vs Signal member → sem auth-ready); `daemon_test.go` (agent-hidden-v1 anunciado, read local 200). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

Desvios conhecidos: (1) o set oculto do Go é só a lista user-hidden — sem provider-hidden, unrepresentável nem bloqueio por acesso (não existem esses produtores no Go); (2) rotas com handler nil (`agent-tasks/start` sem driver) respondem 400 honest antes do check de oculto — o 404 só vale quando há handler; (3) o layout da sidebar (extras) e os pins não filtram ocultos ainda; (4) não há `requireOwner` (nenhuma rota Go precisa dele hoje).

PERGUNTA ao orquestrador: (1) O papel vem do ticket JWT ou do peerState do Signal? — Dos dois, com acordo exigido: o Signal atesta o papel na conexão (`peer-ready`) e o ticket o confirma; divergência → auth falha. (2) O erro de não-admin é 403 ou 400? — 403 `admin_required` (Bun: 403 `error.team.adminRequired`), implementado assim. (3) `hidden-agents-changed` deve ser emitido quando a lista muda (padrão dos changed-events), ou fica para depois? (4) O filtro de ocultos deve alcançar o layout da sidebar e os pins, ou só as listagens da Team API?

### 2026-12-09 — P2: `hidden-agents-changed` no stream de eventos do bridge quando a lista de ocultos muda — lane `deivinho/go-p2-hidden-changed`

Provas (pin `e65d5921e7`): o contrato é `{type: "hidden-agents-changed", agents: [{agentId, hiddenAt}]}` — o evento **leva a lista completa, não só o sinal** (`packages/contracts/src/team-protocol/agent-hidden-v1.ts`: `AgentHiddenEvent`, decoder `agentHiddenEvent` com a mesma lista do codec, cap 1000; `ipc-agent-events.ts:111` no union de eventos, validado por `isHiddenAgentsSnapshot`). O Bun emite em `AgentService.setAgentHidden` (`src/backend/agent-service.ts:4305`): sem mudança de flag (`isHidden == input.hidden`) retorna o snapshot **sem emitir**; com mudança, persiste e emite `hidden-agents-changed` com o snapshot novo **e também** `agents-changed` (o `hiddenAt` do agente mudou). A rota (`src/main/team-api/route-agent-hidden.ts`) só chama o serviço; o servidor filtra o evento por viewer (`team-api-server.ts:2419`, `visibleSnapshot` tira provider-hidden/access-blocked por conexão) e mapeia o evento para a capability `agent-hidden-v1` (`:4207`). O app também observa a coleção de sync `hidden-agents.v1` (`team-client/client-sync.ts:369`, `snapshotWatch` → mesmo evento) — o host Go não serve coleções de sync, então o evento é a entrega. O Rust não tem equivalente.

Implementado: `hidden.ChangedEvent` + `NewChangedEvent`/`ParseChangedEvent`/`Map` (`hidden/events.go`, cap 1000, id válido + `hiddenAt` não-vazio ≤64, lista sempre não-nula para o wire renderizar `[]`); `Store.OnChanged func(snapshot []Entry)` (`hidden/hidden.go`, mesmo padrão do `Scheduler.OnChanged`): o `Set` calcula a mudança de membership antes de mutar, persiste, e chama o hook **fora do lock** só quando a membership mudou e o persist teve sucesso — re-hide de já-oculto (só refresca o timestamp) e re-unhide não emitem; `daemon.emitHiddenAgentsChanged(snapshot)` (`daemon/events.go`): monta o evento, `EmitMap` no glue, senão log `daemon: hidden agents changed agents=%d`; snapshot inválido é logado e descartado. Nenhuma mudança em `teamapi/hidden.go`: a rota de set já chama `Store.Set`, então o hook cobre o único produtor. Sem capability nova: o evento usa a `agent-hidden-v1` já anunciada.

Testes herméticos: `hidden/events_test.go` (map com 2 entradas, snapshot vazio → `{"agents":[],"type":"hidden-agents-changed"}`, inválidos, parse round-trip + ausente/null/tipo errado); `hidden/hidden_test.go` (`TestStoreOnChanged`: hide, re-hide, hide segundo, unhide, re-unhide, id inválido → 3 chamadas com os snapshots certos, e o arquivo recarregado bate com o último); `daemon/events_test.go` (sem glue → log com a contagem, vazio incluído; snapshot inválido → log `invalid snapshot`); `remote/remote_test.go` (`TestHiddenAgentsChangedReachesAuthenticatedPeers`: após o `event-reset` seq 1, o evento chega no canal events como seq 2 com o snapshot). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` + `go vet` + `go test` no merge.

Desvios conhecidos: (1) o snapshot do Go ordena por id; o Bun ordena por `hiddenAt` e depois por id (`listHiddenAgents`) — o evento Go usa o mesmo snapshot da rota de read (id), não o do Bun; (2) o Bun emite `agents-changed` junto com o `hidden-agents-changed` (o `hiddenAt` do agente mudou) — o Go não emite `agents-changed` aqui (o host Go nunca emite `agents-changed`); (3) sem filtro por viewer no evento: o Bun tira provider-hidden/access-blocked por conexão, mas o Go não tem essas fontes — o snapshot sai como está, igual à rota de read.

PERGUNTA ao orquestrador: (1) O evento leva a lista ou só o sinal? — **A lista completa** (contrato e Bun concordam; diferente de `skills/routines-changed`, que são só sinal), implementado assim. (2) O read emite? — Não: só o set com mudança real de flag (paridade Bun). (3) A ordenação do snapshot deve ser por `hiddenAt` (Bun) em vez de por id (Go), no evento e na rota de read? (4) O `agents-changed` junto — vale emitir também quando um agente é oculto/desoculto, ou fica para uma lane de eventos de agentes?

### 2026-12-09 — P2: `queue/update` direto recusa drafts de outra sessão de edit (`attachmentInOtherEdit`) — lane `deivinho/go-p2-queue-draft-owner`

Provas (pin `e65d5921e7`): o Bun recusa em dois lugares (`src/backend/mailbox-store.ts`): no retain (`retainQueueEditAttachments`, :3328) e no update (`#updateQueuedMessageEffect`, :3473) — `draft.ownerEditId && draft.ownerEditId !== editId` → `throw new Error(sourceText("error.backend.attachmentInOtherEdit"))` ("An attachment belongs to another edit.", `packages/i18n/src/messages/en/error/backend.ts:198`). O update direto passa `editId = undefined` (`route-agent-queue.ts:112`), então **qualquer** draft com dono é recusado; o save da própria sessão passa o seu `editId` e só recusa dono diferente. O erro é um `Error` comum, não `QueueEditRejectedError` — a rota só mapeia `QueueEditRejectedError` → 409 (`route-agent-queue.ts:75`); o erro comum cai no handler genérico. O `keepAttachmentIds` não passa pelo check de dono (só contra os anexos da mensagem, `attachmentNotInMessage`). O Rust não tem equivalente (o `edit_retain` dele nem checa dono). O hold expirado NÃO libera o draft no Bun: o `ownerEditId` fica até o save/cancel (o hold só destrava o worker) — o Go já fazia igual (`wakeAfterEditHold` só acorda o drain; `releaseRetainedLocked` só em save/cancel/drop).

Implementado: `checkDraftOwners(rt, ownEditID, draftIDs)` (`turns/turns.go`, novo — helper compartilhado; `ownEditID = ""` no update direto, então qualquer dono recusa; draft sem dono sempre aceito) — `400 invalid_request` com a mesma mensagem que os paths de retain/save já usavam ("attachment <id> is retained by another edit session"), mantendo o precedente do Go em vez de um code dedicado. Chamado em `Driver.QueueUpdate` antes de `resolveDrafts` (update recusado nunca muta a entry, como no save); os loops inline de retain e save passam a usar o helper (mesmo erro, mesma ordem de checagem de cada path). Nenhuma chamada falta no merge: a rota e o driver vivem em `teamapi`/`turns`, e o daemon já liga o driver via `WithTurnDriver`; `daemon.go` não foi editado.

Testes herméticos: `TestQueueUpdateRefusesDraftOfAnotherEdit` (`turns/turns_test.go`, novo — sessão de edit em d-2 retém o draft compartilhado; update direto de d-1 com ele → 400 `invalid_request` + entry intacta; draft sem dono aceito; cancel da sessão libera o draft e o update passa a aceitar, com os dois drafts na entry). O save da própria sessão com draft retido continua coberto por `TestQueueEdit` (retain + save). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O erro é 400 ou 409? — **400** (`invalid_request`): o erro do Bun é um `Error` comum, não `QueueEditRejectedError` (409); o app não encerra sessão de edit por ele — é um update direto, sem sessão para encerrar. Implementado assim. (2) O hold expirado libera o draft? — **Não**: no Bun e no Go o `ownerEditId` fica até save/cancel/drop; só o worker é destravado. (3) Vale um code dedicado no wire (`attachment_in_other_edit`) em vez do `invalid_request` genérico com a mensagem, para o app distinguir o caso? Hoje os três paths (update/retain/save) usam o mesmo `invalid_request`.

### 2026-12-09 — P2: na expiração do hold de edit, limpar o flag `editing` e emitir `queue-changed` — lane `deivinho/go-p2-edit-hold-expiry`

Provas (pin `e65d5921e7`): o Bun **não** limpa o flag nem emite na expiração — `wakeAfterEditHold` (`src/backend/agent/queue-controls.ts:93`) só agenda um drain (`setTimeout(hold+1s)` → `scheduleDrain`, timer `unref`); o flag do snapshot é `editing: Boolean(delivery.editId)` (`src/backend/mailbox-store.ts:4386` e `:941`), e o `editId` só some no save/cancel — o hold é só temporal (`#isHeldByEdit`, `:2479-2480`: `Date.now() - startedAt < QUEUE_EDIT_HOLD_MS`). O e2e `scripts/queue-edit-hold-e2e.ts` confirma: após o wake a delivery roda e só então `editing` é falso (`:313-317`, "The edit ended when the message started"; `:375-377` pós-restart, "The lost edit ended"); o save tardio é recusado **depois que a delivery saiu de `queued`** (`:321-332`, save "Too late." recusado após o complete). O save tardio enquanto a delivery ainda está `queued` com o mesmo `editId` é aceito no Bun: o save só checa `delivery.editId === editId` + status `queued` (`finishQueueEdit` / `#updateQueuedMessageEffect`), sem checar o hold — o hold só destrava o worker (`#mayStart`). O draft com dono também não é liberado pela expiração (prova da lane draft-owner: `ownerEditId` fica até save/cancel/drop). **O comportamento desta lane é um desvio deliberado do Bun** (o brief pedia limpar + emitir; o Bun só acorda o drain e deixa o flag até a delivery rodar) — ver PERGUNTA (1). O Rust não tem equivalente (sem hold de edit nem wake).

Implementado: `Runtime.wakeAfterEditHold` (`queue/runtime.go`) agora limpa o flag das entries com hold expirado via `clearExpiredEditFlagsLocked` (sob `rt.mu`, com `hydrateLocked`; só `Editing` vai embora — `EditID` e `EditStartedAt` ficam, para o save/cancel tardio validar) e, quando algo mudou, emite **um** `queue-changed` com `SnapshotWithHold` pelo `OnQueueChanged` dos hooks retidos (o mesmo hook do drain e do driver; fora do lock, como o `Scheduler.OnChanged`); sem hooks retidos o flag ainda é limpo, só não há para quem emitir; wake com hold vivo (re-begin refrescou) ou sessão já encerrada não muda nada e não emite. Para o flag limpo não reabrir a sessão, as guardas do driver passam a chavear no `EditID`, não no flag (`turns/turns.go`): `editEntry` (begin sob outro id → 409 enquanto a sessão está aberta, mesmo após a expiração), `editSessionEntry` (save/cancel/retain validam só o `EditID`) e o `QueueUpdate` direto (409 `conflict` enquanto `EditID != nil` — paridade Bun: o update direto passa `editId = undefined` e o efeito exige `delivery.editId === editId`). O draft continua com dono até save/cancel/drop — sem mudança (`releaseRetainedLocked` só nesses caminhos). Comentários atualizados: `QueueEditHold`, `Hooks.OnQueueChanged` (`queue/worker.go`) e a nota de wiring em `daemon/events.go`. Nenhuma chamada falta no merge: o runtime emite pelos hooks retidos por `EnsureWorker`, que o daemon já liga (`OnQueueChanged` → `d.emitQueueChanged`); `daemon.go` não foi editado.

Testes herméticos: `queue/edit_test.go` (`TestWakeAfterEditHoldClearsEditingAndEmits`: expira o hold, wake → 1ª emissão com a delivery queued e `editing=false`, depois a entry roda; `TestWakeAfterEditHoldWithoutExpiryEmitsNothing`: hold vivo → 0 emissões e flag mantido; `TestWakeAfterEditHoldWithoutHooksClearsFlag`: sem hooks o flag some mesmo assim e o `EditID` fica). `turns/turns_test.go` (`TestQueueEditAfterHoldExpiry`: entries no estado pós-wake — flag limpo, `EditID` setado, início 11 min atrás — late save ok com o texto novo, late cancel ok, begin sob outro id 409, re-begin com o mesmo id reabre o hold com `editing=true`, update direto 409 `conflict`). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O Bun **não** limpa o flag nem emite na expiração — só acorda o drain e o flag some quando a delivery roda. O Go agora limpa + emite no wake. Manter o desvio (o app vê "não está mais em edição" assim que o hold acaba) ou voltar à paridade Bun (flag fica até a delivery rodar, e o `queue-changed` chega só pelo drain)? (2) O save tardio após a expiração continua validando enquanto a delivery está `queued` (paridade Bun, provado no código) — confirmado? (3) As guardas de sessão (begin/save/cancel/update direto) agora chaveiam no `EditID` em vez do flag — certo, ou alguma delas deveria respeitar o flag limpo?
### 2026-12-09 — P2: agentes ocultos filtrados no layout da sidebar e nos pins — lane `deivinho/go-p2-hidden-layout-pins`

Provas (pin `e65d5921e7`): **pins** — o Bun filtra em dois lugares (`src/main/sidebar-pin-store.ts` + `src/main/team-api/route-sidebar-pins.ts`): o read responde `pins.snapshot(member.id, hiddenAgentIds)` e `visiblePins` tira pins de agente oculto (channel nunca é filtrado); no set/seed a rota filtra o input (`visible(input.items)` / `visible(input.folderItems)`) e o store faz merge (`merged`: itens novos primeiro, depois os pins de ocultos já armazenados, deduplicados por kind+id, cap 1000) — o pin armazenado de um agente oculto **nunca é apagado**: some do snapshot e volta no unhide. **Layout** — o Bun **não** filtra o snapshot no read (`src/main/team-api/route-sidebar-folders.ts`: o read responde `sidebarLayout.getSnapshot()` cru; o store nem recebe o set de ocultos): o app renderiza os chats a partir da lista de agentes (já filtrada) e usa o layout só para ordem e assignment, então o oculto nunca renderiza. O que o Bun faz no layout é recusar 404 `agentNotFound` quando a ação nomeia um agente oculto (`agentId`/`beforeAgentId` no body). O Rust não tem equivalente a nenhum dos dois (só um comentário em `rpc.rs` apontando a rota do Bun). O `hiddenAgentIds` do Bun é por viewer (provider-hidden + unrepresentável + bloqueado por acesso); no Go o set é só a lista user-hidden (`internal/hidden`), como no filtro das listagens.

Implementado: `extras.Service.HiddenAgents func(agentID string) bool` (nil = nada oculto; predicado vivo, consultado a cada leitura — hide/unhide reflete no próximo snapshot sem rewiring). Layout: `VisibleLayout(layout, hidden)` (`extras/folders.go`, pura) tira os ocultos de `AgentAssignments` e `AgentOrder` sem tocar nas seções, na ordem de seções nem na revisão, e sem mutar o armazenado; `Service.VisibleLayout()` é o snapshot que as duas leituras respondem (`GET /v1/sidebar-folders` e o REF `POST /v1/sidebar-folders` no glue). Pins: `PinsStore.GetVisible` (read filtrado, armazenado intacto) e `PinsStore.SetVisible` / `SetSidebarPinsHidden` (`extras/pins.go` + `store.go`) com a semântica de merge do Bun (pin fresco de oculto é descartado; pin armazenado de oculto é preservado e volta no unhide; `folderItems` omitido mantém os atuais, como no Bun); o set responde o snapshot visível, como no Bun. Ações de layout nomeando agente oculto (`agentId`/`beforeAgentId`) respondem 404 `agent_not_found` (`errAgentNotFound` novo em `extras/extras.go`). Wiring no `daemon/admin.go`: `svc.HiddenAgents = store.IsHidden` após o `hidden.Load` (o `Daemon` não ganhou campo; `daemon.go` e `remote.go` não foram editados — o glue já recebia o `Service` via `SetExtras`).

Desvio deliberado (ver PERGUNTA 1): o brief pedia o snapshot do layout filtrado, mas o Bun **não** filtra o snapshot do layout — só o app, via lista de agentes filtrada. O filtro do Go é defense in depth (o snapshot é autoconsistente para qualquer consumidor direto) e não muda o que o app renderiza (a ordem relativa dos visíveis é preservada e o snapshot filtrado continua passando em `DecodeSidebarLayout`).

Testes herméticos: `extras/hidden_test.go` (`TestVisibleLayoutFiltersHiddenAgents`: oculto some de assignments+order, seção fica, revisão igual, armazenado intacto, unhide restaura, snapshot filtrado decodifica; `TestPinsGetVisibleFiltersHiddenAgents`: pin de oculto some de items e folderItems, channel fica, armazenado intacto; `TestPinsSetVisiblePreservesHiddenPins`: pin fresco de oculto descartado, pin armazenado sobrevive ao set e volta no unhide, `folderItems` omitido mantém os atuais, persistência entre Loads; `TestServiceHiddenLayoutAndPins`: GET filtrado, ação com oculto 404 `agent_not_found`, ação com visível 200, set de pins filtrado no read e na resposta). `remote/sidebar_test.go` (`TestRPCSidebarFoldersHiddenAgents`: REF filtrado com o armazenado intacto). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O Bun **não** filtra o snapshot do layout (só o app, pela lista de agentes filtrada). O Go agora filtra nas duas leituras. Manter o desvio (snapshot autoconsistente) ou voltar à paridade Bun (snapshot cru, app filtra)? (2) O pin é apagado ou só escondido? — **Só escondido** (paridade Bun: merge preserva o pin armazenado de oculto; unhide restaura). Implementado assim. (3) A ordem do agente oculto é preservada no unhide? — **Sim**: o `AgentOrder` armazenado nunca é tocado, só o snapshot filtrado; no unhide o agente volta na mesma posição. Implementado assim. (4) As library folders (`library-folders-v1`, pastas por agente) também deveriam esconder as pastas de agentes ocultos, ou ficam fora desta lane?

### 2026-12-09 — P2: agentes ocultos filtrados nas library folders — lane `deivinho/go-p2-hidden-library`

Provas (pin `e65d5921e7`): **read** — o Bun filtra no read (`src/main/team-api/route-library-folders.ts`: `visibleLibraryFolders` tira as pastas cujo `folder.agentId` é oculto e os placements que apontam para elas; a resposta do change também passa por `visible`). **Ações** — `requireFolderAccess` responde 404 `error.team.agentNotFound` quando qualquer agentId que a ação nomeia é oculto; o conjunto é resolvido por `actionTargets` + `actionAgents` (`src/main/library-folders-service.ts`): create nomeia `agentId` + dono do parent + donos dos arquivos; rename/delete/move nomeiam os donos das pastas (`folderId`, `parentId`, `beforeFolderId`); place nomeia o dono da pasta alvo + os donos dos arquivos + os donos das pastas onde os arquivos estão; unfile (folderId nulo) nomeia os donos das pastas onde os arquivos estão; restore nomeia os `agentId` das pastas restauradas + donos dos parents + donos das pastas e dos arquivos do placement. O Rust não tem equivalente (sem filtro de ocultos nas library folders).

Implementado: `VisibleLibraryFolders(snapshot, hidden)` (`extras/folders.go`, pura) tira as pastas de ocultos e os placements que apontam para elas, sem tocar na revisão nem mutar o armazenado; `libraryActionAgentIDs(snapshot, action, ctx)` resolve os agentIds da ação com a mesma regra do Bun (ids de pasta/arquivo desconhecidos não contribuem — o store os recusa depois); `Service.VisibleLibraryFolders()` é o snapshot que as duas leituras respondem (`GET /v1/library-folders` e `POST /v1/library-folders/actions`); `handleLibraryActions` recusa 404 `agent_not_found` antes do `Mutate` quando a ação nomeia um oculto (mesmo padrão do layout). Sem wiring novo: o predicado `HiddenAgents` já estava ligado no `daemon/admin.go` pela lane de layout/pins; `daemon.go` e `remote.go` não foram editados.

Desvios conhecidos: (1) o filtro do Bun para não-admins também tira pastas de agentes fora do `livingAgentIds` do membro e `requireFolderAccess` exige nível `chat` por agente (`requireAgentLevel`) — o Go não tem níveis de acesso por agente nem filtro por viewer, então só a lista user-hidden é aplicada, como nas listagens e no layout/pins; (2) o Bun também filtra placements de workflow files de workflows ocultos (`withoutHiddenWorkflowFiles`) — o Go não tem produtor de workflows, então nada a filtrar ali.

Testes herméticos: `extras/hidden_test.go` (`TestVisibleLibraryFoldersFiltersHiddenAgents`: pasta de oculto (e a aninhada) some com os placements, revisão igual, armazenado intacto, unhide restaura, snapshot filtrado decodifica; `TestServiceHiddenLibraryFolders`: GET filtrado, as 8 ações nomeando oculto (create, rename, delete, move, place de arquivo de oculto, place em pasta de oculto, unfile de arquivo de oculto, restore de pasta de oculto) 404 `agent_not_found`, mesmas ações para visível 200 com a resposta já filtrada, armazenado intacto, unhide restaura). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) A pasta some ou a pasta inteira some? — **A pasta do agente oculto some** (paridade Bun: só as pastas cujo `agentId` é oculto são filtradas; as pastas de agentes visíveis ficam, mesmo que vazias). Implementado assim. (2) O agente oculto some da pasta ou a pasta inteira some? — **A pasta inteira some** (cada pasta pertence a um só agente; não há "agente dentro da pasta" para tirar). Implementado assim. (3) O filtro por viewer do Bun (living agents para não-admins + nível `chat` por agente) deve ser implementado no Go, ou a lista user-hidden basta?

### 2026-12-09 — P2: messaging connect via CentralAuth authorize + emissão de rotas — lane `deivinho/go-p2-messaging-connect`

Provas (pin `e65d5921e7`): **o authorize devolve URL, não rota pronta.** Slack/Discord: o host gera keypair P-256 + nonce de 24 bytes e POSTa `/v2/slack/authorize` (ou `/v2/discord/authorize`) com `{hostId, hostNonce, hostPublicKey}` sob o bearer da sessão (`accountSession.requestAuthorized`, `src/main/application-services.ts:1012-1075`); a resposta traz `{authorizeUrl}`. Sem host id o authorize falha antes de qualquer request com `error.messaging.relayUnavailable` ("OpenBot cannot receive Slack events on this computer. Sign in, give this computer a name, and try again." — Discord e Telegram com o mesmo texto, trocando o nome). **Telegram não usa authorize**: o host POSTa `/v2/remote/hosts/{id}/telegram-link` com `{machineToken}` e recebe `{botUsername, code}` (`central-auth-manager.ts` `createTelegramLink`, validando username `^[A-Za-z0-9_]{5,32}$` e code `^[A-Za-z0-9_-]{32,64}$`); a URL é `https://t.me/<bot>?start=<code>` (`startgroup` para group, `telegram-connect.ts` `telegramLinkUrl`), nonce nulo, sem passo de complete (a rota de complete do Bun manda Telegram para o complete do Discord, que não acha o nonce). **A emissão de rotas é outro fluxo**: `issueSlackRoute`/`issueDiscordRoute`/`issueTelegramRoute` POSTam `/v2/remote/hosts/{id}/slack-route|discord-route|telegram-route` com `{machineToken}` e devolvem `{ticket, teams|chats}` (Discord só `{ticket}`); quem chama é o SignalIngress quando conecta (`signal-ingress.ts:812`, `application-services.ts:966-969`) — os tickets deixam o relay entregar eventos da plataforma ao host, não têm nada a ver com a página de connect. **O grant é P-256 ECDH + HKDF-SHA-256 (salt = ephemeral pubkey, info = kind) + AES-256-GCM com o nonce como AAD** (`packages/contracts/src/host-grant.ts`); Slack v2 `openbot-slack-workspace-grant-v2` (`{botToken, botUserId, appId, workspaceId, workspaceName}`), Discord v1 `openbot-discord-guild-grant-v1` (`{guildId, guildName, appId}`). O pending do Bun some antes de abrir o grant (`SlackConnect.complete` dá `delete` antes do `open`), então um open falho queima o nonce. O app abre a URL sozinho (a rota Team API passa `opensPage=false`); no complete ele manda `{nonce, grant}` e o Bun cria a conexão, guarda as credenciais, re-conecta o ingress e sobe a conexão. O Rust não tem equivalente (sem authorize, sem grant, sem rotas de messaging connect).

Implementado: `account/authorize.go` — `AuthorizeSlack`/`AuthorizeDiscord` (bearer via `fetchBearer`, `{hostId, hostNonce, hostPublicKey}`, `authorizeUrl` obrigatório), `CreateTelegramLink` (machine token, validação Bun de username/code), `IssueSlackRoute`/`IssueDiscordRoute`/`IssueTelegramRoute` (machine token, `{ticket, ids}` com ids nil quando ausente); nenhum token vai para erro ou log (`doJSON` trunca a 200 chars). `connectors/grant.go` — `newGrantKeyPair` (P-256, pubkey raw 65 bytes base64url), `openSlackGrant`/`openDiscordGrant` (stdlib `crypto/ecdh` + `crypto/hkdf` + AES-GCM, erro único e opaco). `connectors/messaging.go` — `Authorizer` (interface; `*account.Client` a implementa) + `Registry.Authorizer`; `Connect(ctx, ...)` com Authorizer usa o CentralAuth (Slack/Discord: keypair+nonce, pending de 15 min; Telegram: link t.me, nonce nil; sem Authorizer cai no fallback de relay; sem nenhum, o 400 `unsupported` de antes); `Complete` abre o grant CentralAuth e cria a conexão (Slack guarda o bot token em memória; grant que não abre é 400 `invalid_request`; open falho queima o nonce, paridade Bun); `Reconnect` passa a receber ctx. Erros: conta deslogada → 400 `unsupported` com o texto `relayUnavailable` do Bun por plataforma (o Bun responde 500 ali, mas o brief pedia o 400 honesto); falha do CentralAuth com a conta logada → 500 `host_error`. `routes.go` passa ctx no connect/reconnect; `doc.go` atualizado. **Chamada que falta no merge (coordenador, `daemon.go` não editado):** em `daemon.New`, depois de `newConnectors`, `if cfg.Account != nil { svc.Messaging.Authorizer = cfg.Account }` — o `main.go` só injeta `cfg.Account` quando `signed_in`, então hosts deslogados seguem no 400 honesto.

Desvios conhecidos: (1) o Bun espera o telegram ingress ficar pronto (`#telegramReady`) antes de emitir o link; o Go não tem telegram ingress, então emite o link sem essa espera — o chat linka no servidor, mas o host não recebe updates de Telegram até o ingress existir (ver PERGUNTA 4). (2) `Complete` com nonce desconhecido: o Bun responde 200 `{accepted:false}`; o Go responde 400 `invalid_request` (divergência pré-existente da lane de connectors, mantida). (3) O token do Slack fica só em memória (o resto do Registry também é só memória); sem store selado ainda.

Testes herméticos: `account/authorize_test.go` (authorize Slack/Discord com fake CentralAuth — path, bearer trocado, body `hostId/hostNonce/hostPublicKey`; signed out → `ErrSignedOut`; HTTP 401 → erro com status e sem vazar o session token; `authorizeUrl` vazio → erro; `CreateTelegramLink` ok + inválido; `Issue*Route` com e sem ids). `connectors/grant_test.go` (seal espelho do TS + round-trip Slack/Discord, nonce errado, versão errada, ct adulterado, payload lixo, campo faltando). `connectors/connect_test.go` (fake Authorizer: connect Slack → URL + nonce + complete abre o grant e cria a conexão com token guardado + reconnect; Discord; Telegram group/direct com nonce nil; signed out → 400 com o texto do Bun; falha de authorize → 500 `host_error`; Authorizer vence o relay; rejects de grant com nonce gasto; expiração de 15 min via `Now` injetado). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O authorize devolve URL ou rota pronta? — **URL** (`authorizeUrl`); os tickets de rota (`issue*Route`) são do SignalIngress, não da página de connect. Implementado assim. (2) O Telegram usa o mesmo authorize? — **Não**: sem endpoint de authorize; é `createTelegramLink` (machine token) → t.me, nonce nulo, sem complete. Implementado assim. (3) O que o app faz com a resposta? — **Abre a URL sozinho** (a rota passa `opensPage=false`); no complete manda `{nonce, grant}`. (4) O Bun só emite o link do Telegram com o ingress pronto; o Go emite sem ingress (o chat linka, mas o host não recebe updates até o ingress existir). Manter emitindo o link agora ou deixar o Telegram em 400 honesto até o telegram ingress existir? (5) `Complete` com nonce desconhecido: Bun 200 `{accepted:false}` vs Go 400 `invalid_request` (pré-existente) — alinhar com o Bun ou manter? (6) O bot token do Slack fica só em memória; vale um store selado em disco (padrão `FileTokenStore` do GitHub) nesta próxima lane ou fica para os drivers de ingress? (7) Os tickets de rota emitidos pelo account client ainda não têm consumidor no Go — entram com os drivers de ingress (Slack/Discord/Telegram via Signal) ou há outro consumidor antes?

### 2026-12-09 — P2: RunNow de one-shot — lane `deivinho/go-p2-runnow-once`

Provas (pin `e65d5921e7`): o Bun tem UM store de rotinas, então o `test` acha a one-shot pelo id (`routine-scheduler.ts`: `test` → `runWithPayload({..., source: "test"})` → `getRecord(agentId, routineId)` sem filtro de `active`). O teste manual **não aposenta a one-shot**: só cria a run (`createRun`, source `test`) e enfileira; o `completeTrigger` (que desativa a linha, `routine-store.ts:847`) só acontece no disparo agendado (`processDue`), quando o schedule é `once`. O teste **emite `routines-changed`**: `runWithPayload` chama `stateChanged(agentId)` depois de enfileirar. O Rust concorda em não aposentar (`run_routine_now` em `rpc.rs:4719` só insere a run manual e executa), mas não tem equivalente de once: o `load_routine_row` dele só lê a tabela recorrente — o Go herda esse gap e o fecha aqui.

Implementado: `Scheduler.RunNow` (`routines/scheduler.go`) cai para `LoadOnce` com o owner `{agent, agentID}` quando o `LoadRoutine` dá 404 — só o not-found cai (qualquer outro erro de load volta como está); o id do agente é setado na rotina carregada (`AgentID`/`BotID`, como o `DueOnce` faz) porque o executor e a linha da run precisam dele e o wire de once não carrega owner. Nenhuma chamada falta no merge: o scheduler já existe no daemon (`d.scheduler`, `OnChanged` ligado) e `daemon.go` não foi editado.

Testes herméticos: `routines/scheduler_once_test.go` (`TestSchedulerRunNowOnceRoutine`: run manual não-quiet com o agent id, `routines-changed` emitido, one-shot continua ativa e o tick seguinte ainda a dispara como scheduled quiet; `TestSchedulerRunNowOnceNotFound`: id desconhecido 404, one-shot de outro agente 404, one-shot aposentada ainda pode ser testada manualmente — sem filtro de active, paridade Bun). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O run-now aposenta a one-shot ou ela ainda dispara no horário? — **Não aposenta** (paridade Bun: só o disparo agendado completa o trigger; o teste só cria a run). Implementado assim. (2) O evento é emitido? — **Sim**: `routines-changed` sai no teste manual como no disparo agendado. Implementado assim. (3) A rota `POST /v1/agents/{id}/routines/{routine_id}/test` continua sem handler (400 honesto) — as rotas REST recorrentes são da lane do dispatcher admin. Esta lane fecha o `RunNow` no scheduler; ligar a rota fica para aquela lane ou vale uma lane só para o `/test`?

### 2026-12-09 — P2: rota `POST /v1/agents/{id}/routines/{routine_id}/test` — lane `deivinho/go-p2-routine-test-route`

Provas (pin `e65d5921e7`): `route-agent-routines.ts` — `POST` + `test` → `json(201, await runCauseEffect(agents.testRoutine({ agentId, routineId })))`; o body nunca é lido (sem `readJson`), a resposta é a `RoutineRun` e o status é **201**. Não existe capability `routines-v1` nos contracts — as rotas recorrentes são baseline, como `GET /v1/agents`. O `test` do Bun (`routine-scheduler.ts`: `test` → `runWithPayload({..., source: "test"})`) só cria a run e **enfileira** (`#enqueueRunEffect`) — a resposta é a run em `queued`, não a run terminada; o `mayDrain` é sobre agente em exclusão/remoção, não sobre turno ocupado — **não há 409** no caminho. Rotina desconhecida → `RoutineInputError(routineGone)`; o dispatcher do Bun não lista `RoutineInputError` entre os erros esperados, então responde **500** com o texto `routineGone` (a mensagem passa, o status não). O Rust concorda em não ter 409 (`run_routine_now` só insere a run manual e executa).

Implementado: `teamapi/routines.go` — interface `RoutinesTestRunner` (`RunNow`), `Router.WithRoutinesTest` (attach no padrão `WithRoutinesOnce`; sem attach a rota segue no 400 honesto) e o handler `testRoutine`: valida os dois ids do path com `validIdentifier`, ignora o body, chama `RunNow` e responde 201 com a run; erro do scheduler passa por `routineError`. O check de agente oculto do dispatcher já cobre a rota (`params["id"]` → 404 antes do handler). **Chamada que falta no merge (coordenador, `daemon.go` não editado):** em `daemon.New`, depois de `d.scheduler = routines.NewScheduler(d.routines, d.turns)`, `d.router.WithRoutinesTest(d.scheduler)` — o scheduler já existe e o `OnChanged` já está ligado.

Desvios documentados: (1) o Go responde a run **terminada** (o `RunNow` já mergeado executa o turno de forma síncrona), enquanto o Bun responde a run em `queued` e executa depois via drain — o desvio é do `RunNow`, não desta rota. (2) Rotina desconhecida → **404 `not_found`** no Go, contra o 500 do Bun — o 404 é o semanticamente certo e é o padrão do resto da superfície de rotinas do Go. (3) Agente ocupado: nem o Bun (enfileira) nem o Go têm 409 — no Go o `RunNow` marca a run como `failed` e a rota responde 201 com ela.

Testes herméticos: `teamapi/routines_test.go` (`TestRoutineTestRouteRecurring`: 201 + run manual/source test/succeeded + 1 chamada não-quiet no executor; `TestRoutineTestRouteOnce`: 201 + one-shot continua ativa; `TestRoutineTestRouteNotFound`: rotina e agente desconhecidos → 404 `not_found`; `TestRoutineTestRouteExecutorError`: executor com erro → 201 com a run `failed` e o texto do erro). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) A resposta leva a run criada ou a run terminada? — **A terminada** (o `RunNow` do Go é síncrono; o Bun devolve a run em `queued` e executa depois). Manter o síncrono ou o `/test` deveria enfileirar como o Bun? (2) O test é síncrono ou só enfileira? — **Síncrono no Go** (espera o turno; ver desvio 1). (3) Rotina desconhecida: manter o 404 do Go ou alinhar com o 500 do Bun?

### 2026-12-09 — P2: `PromoteQueued` persiste os anexos na task criada — lane `deivinho/go-p2-promote-attachments`

Provas (pin `e65d5921e7`): o Bun **persiste** os anexos na task — não por copiá-los, mas por re-parentar a mensagem: `runQueuedMessageAsTask` (`agent-service.ts:7325`) cria a task só com o texto (`#tasks.create(agentId, delivery.text, "user")`) e `moveToTask` (`mailbox-store.ts:1825`) seta `taskId` na mensagem existente (`{...message, taskId}`), que já carrega `attachments: StoredAttachment[]`. O Rust não foi verificado aqui (o branch `rust` não está neste clone); o comentário do Go já documenta a paridade de fluxo com o `from_queued_message` dele (take + create).

Implementado: `turns/turns.go` — `StartTaskWithOptions(ctx, agentID, text, clientMessageID, opts RunOptions)` (o `StartTask` delega com `RunOptions{}`; o `beginTurn` já persistia os anexos de `opts.Attachments` via `InsertMessageWithAttachments`) e o `PromoteQueued` resolve os `AttachmentDraftIDs` da entry tomada com o mesmo `resolveDrafts` dos outros caminhos (draft desconhecido → 404 `attachment_not_found`, arquivo adulterado → 400 `hash_mismatch`, sem file store → 400 `unsupported`) e passa os resolvidos ao `StartTaskWithOptions`; a falha no resolve restaura a entry na fila, como a falha na criação da task. O draft não é consumido (o file store serve draft e attachment do mesmo registro). Nenhuma chamada falta no merge: a rota já chama `d.PromoteQueued` e `daemon.go` não foi editado.

Desvio conhecido: o `TakeForPromotion` descarta o estado de edit da entry antes do resolve (pré-existente: o mesmo acontece quando a criação da task falha); um promote com draft inválido restaura a entry com o `EditID` intacto, mas os registros de finished-edit e de drafts retidos daquela sessão já foram liberados — o mesmo comportamento do caminho de falha já existente.

Testes herméticos: `turns/turns_test.go` (`TestPromoteQueuedAttachments`: promote com draft → task criada, delivery fora da fila, a mensagem de usuário no thread da task carrega 1 attachment e a resposta do stub mostra a lista de arquivos; `TestPromoteQueuedBadDraft`: draft desconhecido → `ErrAttachmentNotFound` com a entry ainda na fila; draft adulterado → `ErrAttachmentHashMismatch` com a entry ainda na fila; promote sem anexos segue coberto por `TestQueueListAndPromote`). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) Os anexos vão para a task ou para a mensagem? — **Para a mensagem de usuário da task** (o Bun re-parenta a mensagem com os anexos; no Go, sem linha de mensagem persistida na fila, o equivalente é persistir a mensagem do turno da task com os anexos resolvidos). Implementado assim. (2) O draft é consumido na promoção? — **Não** (o file store serve draft e attachment do mesmo registro; o `RunTurn` tem a mesma semântica). (3) O `TakeForPromotion` descarta o estado de edit antes do resolve: um promote com draft inválido restaura a entry com o `EditID` intacto mas sem os registros de sessão — aceitar como está (mesmo que a falha na criação da task) ou o resolve deveria acontecer antes do take?

### 2026-12-09 — P2: replay de edit terminado persistido no mirror da fila — lane `deivinho/go-p2-edit-replay-persist`

Provas (pin `e65d5921e7`): **sim, no Bun o replay sobrevive ao restart** — o desfecho vive no registro da delivery no mailbox state persistido: `StoredFinishedEdit = {action, saveHash?}` em `delivery.finishedEditOutcomes[editId]` (`src/backend/mailbox-store.ts:116-119, 135`); o cancel registra `{action:"cancel"}` e persiste (`#finishCancellation`, `#persist("delivery.edit-finished")`, `:3379-3392`); o save registra `{action:"save", saveHash}` e persiste (`#persist("message.updated")`, `:3528-3541`); o load preserva o campo (`normalizeStoredState` espalha a delivery inteira, `:4582-4598`) e `finishedQueueEditAction`/`matchesFinishedQueueSave` (`:3346-3367`) leem dele. O registro vive enquanto a delivery vive — sem TTL: quando a delivery sai da fila o registro vai junto com ela. É por isso que o replay existe: o app guarda o editId no localStorage (`StoredQueueEdit`) e retenta o save perdido a partir do `pendingSave`, inclusive após um restart do host. O Rust não tem replay (confirmado na entrada da lane queue-edit) e não serve de referência aqui; o branch `rust` não está neste clone.

Implementado: nova tabela `projection_queue_finished_edits (agent_id, delivery_id, edit_id, action, save_hash)` no mesmo `openbot.db` do mirror (`queue/mirror.go`: `RecordFinishedEdit` com `INSERT OR REPLACE`, `LoadFinishedEdits` com guarda `TableExists` para não criar a tabela numa leitura, `DeleteFinishedEdits` por delivery; `EnsureSchema` cria as duas tabelas). O runtime (`queue/runtime.go`) grava o desfecho no mirror junto com o mapa em memória (`RecordFinishedEdit` agora recebe `ctx`; falha de disco é best-effort via `mirrorFailed` — a memória segue autoritativa), hidrata os desfechos junto com as deliveries (`hydrateLocked` restaura só os das deliveries ainda na linha, então uma linha órfã nunca responde um retry) e `FinishedEdit` (agora com `ctx`) hidrata antes de ler, para o retry após o restart funcionar mesmo sem nenhum acesso prévio à fila do agente. A poda continua na saída da delivery (`dropEditStateLocked`, agora com `ctx`, apaga as linhas no mirror; `Finish`/`Cancel`/`TakeForPromotion` chamam-no; o `Finish` ainda apaga as linhas do mirror incondicionalmente, porque ele não hidrata e a poda em memória pode não ter rodado num runtime fresco). O driver (`turns/turns.go`) só passa o `ctx` nas 3 chamadas; nenhuma chamada falta no merge (`daemon.go` não editado, o mirror já é ligado pelo daemon).

Testes herméticos: `queue/mirror_test.go` (`TestMirrorFinishedEditsRoundTrip`: grava save/cancel, re-grava o mesmo editId sem duplicar, apaga por delivery, re-apaga idempotente; `TestMirrorLoadFinishedEditsWithoutTableIsEmpty`: leitura sem tabela não a cria); `queue/edit_test.go` (`TestFinishedEditSurvivesRestart`: `ForgetAgent` simula o restart — o retry lê do mirror; `Finish` poda na memória e no disco); `turns/turns_test.go` (`TestQueueEditReplaySurvivesRestart`: begin/save + begin/cancel, restart com runtime fresco sobre o mesmo mirror — retry do mesmo save/cancel ok, conteúdo diferente 409, save após cancel 409, cancel após save 409; depois do `Finish` + novo restart, o retry é 404, não um replay defasado). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O replay sobrevive ao restart no Bun? — **Sim** (o desfecho vive no registro persistido da delivery; `#persist` no save e no cancel). Implementado assim. (2) Por quanto tempo o registro vive? — **Enquanto a delivery viver na fila, sem TTL** (o Bun não tem expiração; a poda é na saída da delivery). Implementado assim. (3) O `Finish` apaga as linhas do mirror incondicionalmente (backstop para runtime fresco sem hidratação) — aceitar o DELETE extra por finish ou o `Finish` deveria hidratar primeiro?

### 2026-12-09 — P2: snapshot de agentes ocultos ordenado por `hiddenAt` — lane `deivinho/go-p2-hidden-order`

Provas (pin `e65d5921e7`): o Bun ordena por `hiddenAt` ascendente com desempate por id — `AgentService.listHiddenAgents` (`src/backend/agent-service.ts`): `.sort((left, right) => left.hiddenAt.localeCompare(right.hiddenAt) || left.agentId.localeCompare(right.agentId))`. A rota de read e o evento usam o mesmo snapshot (`listHiddenAgents()` serve a rota e o `hidden-agents-changed` emitido no `setAgentHidden`), então read e evento sempre concordam. O re-hide **não** refresca o timestamp no Bun: o `setAgentHidden` retorna antes quando `isHidden === input.hidden`, e o `setHidden` do agent store (`src/backend/agent-store.ts:956`) é ele mesmo um no-op quando o flag já bate — o `hiddenAt` é setado uma vez no hide e o re-hide nunca move o agente na ordem. Correção de um registro errado da lane `63e90df`, que afirmava que o re-hide refrescava o timestamp "em paridade Bun".

Implementado: `hidden/hidden.go` — um só `sortEntries` (hiddenAt ascendente, desempate por id) usado por `Snapshot()` e `snapshotLocked()`, então rota de read, evento e arquivo em disco têm a mesma ordem; o `Set` virou no-op puro quando o flag já bate (sem refresh de timestamp, sem reescrever o arquivo, sem hook — só o snapshot atual). Comentário da interface `HiddenAgentStore.Snapshot` em `teamapi/hidden.go` atualizado. Nenhuma chamada falta no merge (`daemon.go` não editado; read e evento já usam o snapshot da store).

Testes herméticos: `hidden/hidden_test.go` (`TestStoreSnapshotSortedByHiddenAt`: arquivo com timestamps explícitos fora da ordem de id → [b2 d4 e5 c3 a1], com desempate por id nos timestamps iguais; `TestStoreRehideKeepsTimestamp`: re-hide mantém o hiddenAt original e o arquivo intacto, re-unhide de não-oculto também é no-op); `hidden/events_test.go` (`TestChangedEventKeepsSnapshotOrder`: o evento preserva a ordem hiddenAt do snapshot, igual à da rota de read). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTA ao orquestrador: (1) O desempate é por id? — **Sim** (o `localeCompare` do agentId no sort do Bun; implementado com `<` sobre strings — igual para ids ASCII e timestamps RFC3339). (2) O re-hide muda a ordem? — **Não** (o Bun não refresca o `hiddenAt` no re-hide; o Go deixava de refrescar — corrigido aqui, contra o registro da lane `63e90df`).

### 2026-12-09 — P2: bot token do Slack selado em disco — lane `deivinho/go-p2-slack-token-store`

Provas (pin `e65d5921e7`): o Bun persiste o token do Slack — `completeSlackWorkspace` (`src/backend/messaging/messaging-service.ts:714`) faz `credentials.set(record.connectionId, {botToken, botUserId, appId, workspaceId})` no `MessagingCredentialStore` (`src/main/messaging-credential-store.ts`), envelope `{version: 1, connections: {connectionId: base64(cipher.encrypt(JSON))}}` em `<userData>/openbot-messaging-credentials-v1.json` (MESSAGING_CREDENTIAL_FILE, `application-services.ts:634`); o disconnect faz `auth.revoke` best-effort e `credentials.clear`. O Discord **não** tem token persistido: o complete só guarda `{guildId, guildName, appId}` (sem segredo; o acesso passa pelo ticket de rota do CentralAuth). O Telegram também não guarda segredo (`{botId, chatId, chatTitle, botUsername?}`). A connection id do Bun é opaca (`messaging-<uuid>`, vive na tabela SQLite `projection_messaging_connections`), mas os values carregam o `workspaceId`, então o Go lê registros escritos pelo Bun. O reverso não funciona: o Bun procura pela sua connection id opaca, que o Go não conhece sem o threads store.

Implementado: `connectors/messaging_store.go` — interface `MessagingCredentialStore` + `MemoryMessagingCredentialStore` (testes) + `FileMessagingCredentialStore` no mesmo envelope do Bun (mesmo arquivo, mesma cifra obk1, mesmo key file; cap de 256 KiB; entrada ilegível é pulada com o erro retornado junto às legíveis, paridade Bun; save é read-modify-write e falha em vez de sobrescrever arquivo corrompido; delete da última entrada remove o arquivo). `connectors/messaging.go` — `Registry.CredentialStore` + `Load` (restaura workspaces Slack com token a partir dos registros; sem store é no-op); `Complete`/`Disconnect` agora recebem ctx; o `Complete` do Slack sela as credenciais antes de mover o estado em memória (falha no store → 500, sem conexão pela metade); o `Disconnect` limpa o store antes da memória (falha → aborta, como o disconnect do GitHub) e agora apaga também o token em memória (bug: o token sobrevivia ao disconnect). Chave Go-native `slack:<workspaceId>`; os values do Slack são os 4 campos do Bun + `workspaceName` (extra do Go — o Bun guarda o nome no threads store e o Go não tem onde guardá-lo para o restore do boot). `doc.go` atualizado (o store selado saiu da lista de pendências).

Testes herméticos: `connectors/messaging_store_test.go` (round-trip do file store com o token ausente do arquivo em plaintext; leitura de arquivo no formato Bun com id opaco; entrada ilegível pulada com erro; arquivo ausente/corrompido/versão errada; save sobre arquivo corrompido falha; delete da última remove o arquivo; memory store com cópia isolada; Registry: complete persiste + Load novo restaura conexão e token + disconnect apaga o arquivo; Load restaura registro escrito pelo Bun e ignora o do Discord; Load com entrada corrompida restaura a legível e retorna erro; Complete com store falho → erro sem conexão pela metade; Disconnect com store falho → aborta e a conexão fica). `connect_test.go`, `connectors_test.go` e `tests/checks/connectors/messaging_test.go` atualizados para a nova assinatura com ctx de `Complete`/`Disconnect`. Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

Chamada que falta (coordenador, no merge — `daemon.go` NÃO editado): em `newConnectors`, depois de `registry := connectors.NewRegistry()`: `registry.CredentialStore = connectors.NewFileMessagingCredentialStore(cipher, userData)` (o cipher já existe ali para o GitHub); em `daemon.New`, ao lado do `svc.GitHub.Load`: `if err := svc.Messaging.Load(context.Background()); err != nil { d.logf("daemon: messaging credentials did not load: %v", err) }` (não-fatal, como o do GitHub).

PERGUNTAS ao orquestrador: (1) O Bun persiste o token do Slack em disco? — **Sim** (`openbot-messaging-credentials-v1.json`, envelope obk1 por conexão; implementado com o mesmo formato, legível nos dois sentidos para registros do Bun). (2) O Discord tem token persistido também? — **Não** (só `{guildId, guildName, appId}`, sem segredo; nada a selar). (3) O `Disconnect` do Bun revoga o token no Slack via `auth.revoke`; o Go não tem cliente da Slack Web API — vale uma lane para o revoke (cliente mínimo só para `auth.revoke`) ou o delete local basta? (4) O Go escreve sob `slack:<workspaceId>` e o Bun sob `messaging-<uuid>`; um userData aberto pelo Bun depois do Go não acha o registro do Go (falta o threads store) — aceitar a assimetria (o Go lê o Bun, o Bun não lê o Go) ou vale persistir também o mapping connectionId↔workspace?

### 2026-12-09 — P2: `Complete` com nonce desconhecido → 200 `{accepted:false}` — lane `deivinho/go-p2-complete-unknown-nonce`

Provas (pin `e65d5921e7`): o `complete` do Bun retorna `null` quando não há pending para o nonce — `SlackConnect.complete` (`src/backend/messaging/slack/slack-connect.ts:32`): prune primeiro (expirado some), `pending = #pending.get(nonce)`, `if (!pending) return null`, senão `delete` (o open falho queima o nonce) e abre o grant; `MessagingService.completeSlackWorkspace` (`src/backend/messaging/messaging-service.ts:704`) mapeia `null` → `false` e a rota (`src/main/team-api/route-connectors.ts:57`) responde `json(200, {accepted})`. Discord é o mesmo shape (`completeDiscordGuild`, `:812`). **Nonce desconhecido, expirado (prune de 15 min), já usado e de outra plataforma** (cada plataforma tem seu próprio mapa de pendings) → todos `{accepted:false}` sem erro. **Grant inválido com nonce válido NÃO é `{accepted:false}`**: o open falho é um Effect failure (`MessagingOperationFailed`) e a rota responde erro, não 200. O app (`src/renderer/src/features/web-client/web-messaging-connector.ts:90`) ignora o booleano — só mostra o toast de erro quando o Effect falha; com o 400 do Go ele mostrava o toast para um nonce expirado/desconhecido, com o Bun ele só descarta o install em silêncio (`forget(nonce)` roda antes da chamada). Grant vazio continua 400 nos dois (`stringField(body, "grant", false, 16384)` exige não-vazio, `request-helpers.ts:348`).

Implementado: `Registry.Complete` (`connectors/messaging.go`) retorna `(false, nil)` para nonce sem pending (CentralAuth e relay), expirado, já usado e de plataforma diferente; o open falho continua 400 `invalid connect grant` e o grant vazio continua 400. A rota já devolvia `ok({"accepted": accepted})` — nenhuma mudança nela.

Testes herméticos: `connect_test.go` — `TestCompleteGrantRejects` (retry após open falho → `accepted=false` sem erro; nonce desconhecido → idem; nonce do Slack completado como Discord → idem) e `TestCompleteGrantExpiry` (16 min depois → `accepted=false` sem erro); `connectors_test.go` (bad nonce no caminho relay → idem); `tests/checks/connectors/routes_test.go` (rota com nonce desconhecido → 200 `{accepted:false}`). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` + `go vet` + `go test` no merge.

Chamadas que faltam: **nenhuma** (`daemon.go` não editado; a rota já existia).

PERGUNTAS ao orquestrador: (1) O grant inválido também é `{accepted:false}`? — **Não**: no Bun o open falho é um Effect failure e a rota responde erro; o Go mantém o 400 `invalid connect grant` (desvio pré-existente só no status — o Bun responde 500 — fora do escopo desta lane). (2) O nonce expirado é tratado como desconhecido? — **Sim** (o prune apaga antes da lookup; mesmo `{accepted:false}`). (3) Vale alinhar o status do open falho (400 Go vs 500 Bun) numa lane futura, ou o 400 fica?

### 2026-12-09 — P2: open de grant falho no `Complete` → 500 `host_error` — lane `deivinho/go-p2-grant-open-status`

Provas (pin `e65d5921e7`): o open falho de grant é um Effect failure que o dispatcher do Bun **não** lista entre os erros esperados (`team-api-server.ts`, catch do `#handle`: `HttpError`, `RemoteScreenError`, `TeamStoreError`, `McpServerError`, `AnalyticsInputError`, `AgentMemorySelectionError`, `AgentThreadLimitError`, `AgentHostLimitError`, `AgentSettingsRefused`) — `MessagingOperationFailed`/`SlackConnectFailed` não estão na lista, então o status é **500**. A mensagem do wire é `error.team.requestFailed` ("Request failed.", `packages/i18n/src/messages/en/error/team.ts:50`): a causa crua lançada pelo open (`"The Slack workspace grant is invalid."`, `packages/contracts/src/slack-workspace-grant.ts:45`; `"The Discord guild grant is invalid."`, `discord-guild-grant.ts:28`) não é um source text fixo (`isFixedSourceText` exige igualdade com um valor do catálogo, `packages/i18n/src/source-text.ts:27`), então o dispatcher substitui pela mensagem genérica; sem campo `code` (só `RemoteScreenError` ganha um). O caminho até lá: `SlackConnect.complete` (`src/backend/messaging/slack/slack-connect.ts:32`) faz prune → lookup → `delete` do pending **antes** de abrir o grant (o open falho queima o nonce) → `openSlackWorkspaceGrant` via `connectIo` (vira `SlackConnectFailed`); `completeSlackWorkspace` (`src/backend/messaging/messaging-service.ts:704`) re-envolve em `MessagingOperationFailed`; `runCauseEffect` (`src/backend/effect-boundary.ts`) relança a causa crua. Discord é o mesmo shape (`discord-connect.ts:32`, `completeDiscordGuild`, `:812`). Grant vazio continua 400 nos dois: o Bun exige grant não-vazio no parse (`stringField(body, "grant", false, 16384)`, `request-helpers.ts:348` → `HttpError` 400, que está na lista de esperados).

Implementado: `connectors/messaging.go` — `completeGrant` mapeia o open falho para `errHost("invalid connect grant")` (500 `host_error`) nos dois branches (Slack e Discord), em vez de `errInvalid` (400); o comentário do `Complete` foi atualizado (o desvio de status da lane `c3da358` está fechado). O Go rende o mesmo status do Bun através do frame `host_error` (o frame Go sempre carrega `code`, ao contrário do corpo `{error}` do Bun — divergência de forma do wire, não de status); o precedente é a falha do CentralAuth no `Connect`, que já era 500 `host_error`. Nenhuma chamada falta no merge (`daemon.go` não editado; a rota já existia).

Testes herméticos: `connect_test.go` — `TestCompleteGrantRejects` agora afirma 500 `host_error` no grant de outro nonce e no grant de Discord como Slack (o retry após o open falho segue `{accepted:false}` sem erro, nonce queimado); `tests/checks/connectors/routes_test.go` — `TestCheckRoutesMessagingCompleteGrantOpen` (novo, com `routeFakeAuthorizer`): connect via rota → complete com grant inválido dá 500 `host_error`; retry com o mesmo nonce dá 200 `{accepted:false}`; grant vazio dá 400 `invalid_request`. Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTAS ao orquestrador: (1) O code do Bun é `host_error` ou outro? — **O Bun não envia `code` nesse erro** (só `{error: "Request failed."}`); o Go usa `host_error` por ser o frame 500 já estabelecido no pacote (falha do CentralAuth, falha do credential store). Manter `host_error` ou vale um code dedicado no wire? (2) O grant vazio é mesmo 400 no Bun? — **Sim** (`HttpError` 400 do `stringField`; implementado assim). (3) O nonce é queimado no open falho? — **Sim** (o Bun apaga o pending antes de abrir o grant; o Go já fazia isso — sem mudança).

### 2026-12-09 — P2: revoke do token no Slack via `auth.revoke` no disconnect — lane `deivinho/go-p2-slack-revoke`

Provas (pin `e65d5921e7`): o disconnect do Bun revoga antes de limpar — `disconnectSlackWorkspace` (`src/backend/messaging/messaging-service.ts:735`) faz stop → lê o botToken das credenciais → `new SlackWebApi({token, origin}).call("auth.revoke")` com `.pipe(Effect.catch(...warn))` (**best-effort, nunca aborta**) → `credentials.clear` → threads `enabled:false` → `connect.unlink` (best-effort) → ingress reconnect → deleta o orchestrator órfão. O `SlackWebApi.call` (`src/backend/messaging/slack/slack-web-api.ts`): POST `{origin}/api/auth.revoke`, `Authorization: Bearer <token>`, `content-type: application/x-www-form-urlencoded; charset=utf-8`, corpo vazio, redirect é erro; envelope `{ok:true}` ou `{ok:false, error:<code>}` (não-ok vira `SlackApiError(method, code)`, ou `http_<status>` sem código); 429 retenta até 3 vezes esperando `max(1, Retry-After)` segundos; sem timeout explícito no Bun. O Discord **não** tem revoke no disconnect (`disconnectDiscordGuild`, `:840`: só unlink + stop + clear); o Telegram sai do chat via ingress (`leaveChat`, best-effort, `:1010`) — sem ingress no Go, nada a fazer. Outros endpoints da Slack Web API (`bots.info`, `chat.postMessage`, `conversations.history`, ...) só existem no driver, que o Go não tem.

Implementado: `connectors/slack_api.go` — `SlackWebAPI` mínimo, só `auth.revoke` (stdlib `net/http`; base `https://slack.com`; timeout de 10s no cliente — o Bun não tem timeout explícito, mas um revoke best-effort não pode travar o disconnect; redirect vira erro; 429 com até 3 retries e `max(1, Retry-After)`s; envelope limitado a 64 KiB; `sleep` injetável para testes; o token nunca aparece em erro ou log — só no header `Authorization`). `connectors/messaging.go` — `Registry.SlackAPI` + `Logf` (nil = sem revoke / silencioso); o `Disconnect` do Slack revoga antes de apagar o store (o token é lido da memória antes do delete, como o Bun lê das credenciais antes do clear) e só avisa no `Logf` quando o revoke falha; Discord/Telegram sem revoke; o delete do store continua abortando o disconnect quando falha, como antes. `doc.go` atualizado.

Testes herméticos: `connectors/slack_api_test.go` (`TestSlackWebAPIRevokeToken`: POST `/api/auth.revoke`, header Bearer, content-type form, corpo vazio; `TestSlackWebAPIRevokeTokenFailure`: `ok:false`/`token_revoked` → `*SlackAPIError` com a mensagem do Bun e sem vazar o token; `TestSlackWebAPIRevokeTokenHTTPError`: 500 sem JSON → `http_500`; `TestSlackWebAPIRevokeTokenRateLimit`: 429 + `Retry-After: 2` → 1 retry com sleep de 2s; `TestSlackWebAPIRevokeTokenRateLimitExhausted`: 429 sempre → erro após 4 requests e 3 sleeps; `TestSlackWebAPIRevokeTokenTimeout`: servidor lento → erro de timeout sem o token; `TestRegistryDisconnectRevokesSlackToken`: connect+complete reais com fake authorizer → disconnect revoga com o token certo e limpa conexão + store sem log; `TestRegistryDisconnectRevokeFailureIsBestEffort`: revoke `invalid_auth` → disconnect segue, 1 aviso sem o token; `TestRegistryDisconnectRevokeTimeoutIsBestEffort`: revoke lento → disconnect segue; `TestRegistryDisconnectNoRevokeForDiscord`: disconnect de Discord não toca a Slack API; `TestRegistryDisconnectNoRevokeWithoutAPI`: sem `SlackAPI` o disconnect só apaga local, como antes). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

Chamada que falta (coordenador, no merge — `daemon.go` NÃO editado): em `daemon.New`, ao lado do wiring dos conectores (depois de `newConnectors`): `svc.Messaging.SlackAPI = connectors.NewSlackWebAPI()` e `svc.Messaging.Logf = d.logf` (o `newConnectors` não recebe logf; o `d.logf` é o warn do Bun).

PERGUNTAS ao orquestrador: (1) O revoke falho aborta ou é best-effort? — **Best-effort** (o Bun só avisa com `#warn`; implementado assim — o disconnect segue e o token é apagado localmente). (2) O token é apagado da memória com o revoke falho? — **Sim** (o Bun faz `credentials.clear` depois do revoke independente do resultado; o Go apaga store + memória do mesmo jeito). (3) O timeout de 10s no cliente Go é aceitável, ou o revoke deveria herdar o timeout do request/ctx do disconnect sem teto próprio como no Bun?

### 2026-12-09 — P2: link do Telegram segurado até o telegram ingress ficar pronto — lane `deivinho/go-p2-telegram-link-gate`

Provas (pin `e65d5921e7`): o Bun **nunca** emite o link do Telegram sem o ingress pronto. `connectTelegramChat` (`src/backend/messaging/messaging-service.ts:934`) roda `Effect.all([this.#telegramReady(ingress), app.createLink()], {concurrency: "unbounded"})` — espera o ready **e** cria o link em paralelo, e só retorna a URL quando os dois dão certo; no erro, encerra o lease (`Effect.onError` → `#endTelegramLinkLease`). `#telegramReady` (`:976`) espera `ingress.telegram.available()` com timeout de **15 s** (`TELEGRAM_READY_TIMEOUT_MS = 15_000`, `:183`); se o estado chega a `online` sem a capability, ou o timeout estoura, falha com `telegramNotReady` (`:2609`), que mapeia o estado para o texto: `signed_out`/`no_host` → `error.messaging.telegramRelayUnavailable`; `online` ou failure `refused` → `error.messaging.telegramServiceUnavailable` ("OpenBot cannot connect Telegram now. Try again later."); failure `certificate` → `error.messaging.telegramRelayCertificate`; resto → `error.messaging.telegramRelayUnreachable`. `available()` é `state === "online" && capabilities.has(TELEGRAM_CAPABILITY)` (`src/main/signal-ingress.ts:520`) — a capability vem da rota do Telegram linkada. A falha é `MessagingOperationFailed`, que o dispatcher **não** lista entre os erros esperados (`team-api-server.ts:1855`), então a rota responde **500** com o texto específico (é fixed source text, então a mensagem sobrevive) e sem `code`. O lease do link dura `TELEGRAM_LINK_CODE_TTL_SECONDS = 15*60` (`packages/contracts/src/signal-protocol/telegram-route.ts:21`). O Rust não tem equivalente (sem ingress, sem link do Telegram).

Implementado: `connectors/messaging.go` — `Registry.TelegramReady func() bool` (nil = sem ingress, nunca pronto; o padrão nil-opcional do pacote, como `Authorizer`/`SlackAPI`/`Logf`; a lane do ingress liga o check vivo aqui) + `telegramReady()` + `telegramServiceUnavailableText` com o texto do Bun. O caso Telegram de `connectCentralAuth` cria o link primeiro e só o emite quando o ingress está pronto; sem ready responde **500 `host_error`** com o texto do Bun. Criar antes de checar preserva o 400 de conta deslogada (o `CreateTelegramLink` falha local com `ErrSignedOut` antes do gate) e espelha o Bun, que minta o link em paralelo com o ready-wait e o descarta quando o ready falha. Não há espera de 15 s no Go: não existe ingress que possa ficar pronto, então a espera seria latência pura sobre uma falha certa. O `Connect` sem Authorizer (fallback de relay, sem equivalente no Bun) não foi tocado. `doc.go` atualizado (o desvio da lane de messaging connect está fechado). Nenhuma chamada falta no merge: o daemon não liga `TelegramReady` (não há ingress); `daemon.go` não foi editado.

Testes herméticos: `connectors/connect_test.go` (`TestConnectCentralAuthTelegram`: com o predicado true, group/direct como antes; `TestConnectCentralAuthTelegramNotReady`: predicado nil e false → 500 `host_error` com o texto do Bun e sem página; `TestConnectCentralAuthTelegramNotReadySignedOut`: deslogado continua 400 `unsupported` com o texto `relayUnavailable`, o gate não o mascara). `tests/checks/connectors/routes_test.go` (`TestCheckRoutesMessagingConnectTelegramGate`: rota com fake authorizer → 500 + texto do Bun; com o predicado true → 200 com o t.me link e nonce nil). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

PERGUNTAS ao orquestrador: (1) O Bun espera quanto tempo pelo ingress? — **15 s** (`TELEGRAM_READY_TIMEOUT_MS`); o Go não espera porque não há ingress que possa ficar pronto — a falha é imediata. Implementado assim. (2) O link sem ingress quebra o app? — **Não quebra, mas nunca completa**: o chat linka no servidor e o código expira em 15 min, mas sem a rota do Telegram o host nunca recebe o update do `/start` e a conexão nunca aparece no app — falha silenciosa para o usuário, por isso o link é segurado com o erro honesto. (3) O status do Bun é 500 ou 400? — **500** (`MessagingOperationFailed` fora da lista de esperados do dispatcher, texto específico preservado, sem `code`); o Go usa o frame 500 `host_error` já estabelecido no pacote (a forma do wire com `code` é a divergência documentada na lane de grant-open-status). (4) Vale a lane do telegram ingress (SignalIngress + `IssueTelegramRoute` + o check vivo em `TelegramReady`) como próxima, ou há outra superfície antes?

2026-12-09 — Telegram ingress (P3 item 4, Conectores #14): o `TelegramReady` vivo que libera o link do Telegram + a emissão da rota via `IssueTelegramRoute` (lane `deivinho/go-p2-telegram-ingress`, base `fc864bb`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): o `SignalIngress` (`src/main/signal-ingress.ts`) abre UM WebSocket plain para a `signalUrl` do ticket (`IssueTicket`) com hello `{peer:"ingress", token, telegramRoute?, ingressResume:true}`; a rota é emitida ANTES de abrir o socket (`#issueOpening`: ticket bootstrap + route tickets em paralelo) e, quando falta, o socket abre sem ela e a rota é retentada em background (`#retryRoutes`: `ingress-routes` se o servidor anunciou `INGRESS_ROUTES_CAPABILITY`, senão reconnect — o hello da próxima conexão carrega a rota fresca). `available()` é `state === "online" && capabilities.has("telegram")`, e as capabilities vêm SÓ do `ready`. **Correção decisiva do servidor** (`remote/api/src/signal-service.ts:1910-1921`): o servidor concede `TELEGRAM_CAPABILITY` a qualquer peer ingress quando o Telegram está configurado no servidor — a capability NÃO depende da rota no hello; a rota só decide se os updates chegam a este socket. Por isso `Available()` pode ser true enquanto a rota ainda está sendo (re)emitida; o link de 15 min é emitido e a rota costuma pousar antes do usuário tocar em `/start`. O `ready` sem a capability quando a rota falta limpa `telegramMissing` (o servidor não tem Telegram — desistir). O update do `/start` chega como `telegram-delivery` (`botId`/`chatId` padrões, `bodyBase64` ≤ 64 KiB, `linked` só true); o Bun parseia (`parseTelegramUpdate`, `/start <code>` com o código `^[A-Za-z0-9_-]{32,64}$`, título do chat ou id) e `#linkTelegramChat` cria a conexão (`ensureConnection`, `getMe` via `ingress.telegram.call`, credenciais, start, fim do lease, mensagem "linked"). `telegram-call` espera o ready (10 s) e responde em 20 s; chamadas pendentes morrem com unavailable no fim do socket. Backoff 2 s dobrando até 5 min com jitter + 14 s de spread quando já esteve online; ping 30 s / pong 10 s; ready deadline 15 s; mensagem malformada conhecida fecha o socket com 1002.

Implementado: `go/internal/ingress/` — `doc.go`, `ingress.go` (Config, Ingress, Account interface, Delivery, Call, Acquire/Release/Stop, Available, State, Failure, LinkedChats, Reconnect, run loop, backoff, ping), `protocol.go` (hello/call/routes builders + decode estrito do servidor espelhando `decode.ts`: version==1, padrões de id, bodyBase64 ≤ 64 KiB, `linked` só true; `parseTelegramUpdate` + `telegramLink` espelhando `telegram-updates.ts`). `ingress.Account` (`State`, `HostID`, `IssueTicket`, `IssueTelegramRoute`) — `*account.Client` a implementa estruturalmente; o pacote importa `internal/account` só pelo `LinkedRoute` (precedente: `connectors` já importa). `Available()` = online + capability "telegram" do `ready`. `Call` valida o método contra os 9 `TELEGRAM_CALL_METHODS` e espera o ready (10 s) como o Bun. `OnDelivery` recebe o `Delivery` (chat, bot, body cru, linked, LinkCode, Title) em ordem de leitura, sincrono — o handler não pode bloquear. `connectors/messaging.go`: `Registry.NoteTelegramDelivery` (resumo limitado dos últimos 10: chat, bot, linked, link-code presente?, título, hora — body e código NUNCA guardados nem logados) + `TelegramDeliveries()`; `doc.go` atualizado. **Desvios deliberados, documentados:** resume ignorado (o hello omite `ingressResume`; todo reconnect re-emite ticket + rota — 2 chamadas CentralAuth extras, sem diferença de comportamento); go-away ignorado (o Bun também não tem caso para ele no ingress; o fechamento do socket dispara o reconnect); sem espera de 15 s no gate do link — o `TelegramReady` vivo já é o check, e o `Call` espera até 10 s como o Bun.

Testes herméticos: `go/internal/ingress/ingress_test.go` (Signal/CentralAuth fakes: open→ready→Available true; hello com peer "ingress", token e ticket da rota; `IssueTelegramRoute` 1x; delivery `/start` → LinkCode/Title parseados; mensagem normal → LinkCode ""; call round-trip ok + método desconhecido rejeitado local; call offline espera ~ReadyWait e falha; rota faltando → retry no socket vivo com `ingress-routes` aceito; ready sem capability → Available false; mensagem malformada → socket fecha e redial com ticket fresco; Stop → sem redial; decode estrito + `telegramLink`) e `connectors/connect_test.go` (`TestNoteTelegramDelivery`: resumo, sem vazamento do código no log, teto de 10). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** em `daemon.New`, depois de `newConnectors`, quando `cfg.Account` satisfaz `ingress.Account`: criar o ingress com o account client + `d.logf`, ligar `svc.Messaging.TelegramReady = ing.Available`, ligar `ing.OnDelivery = svc.Messaging.NoteTelegramDelivery`, chamar `ing.Acquire()` (hold pela vida do host), guardar no struct do daemon, e chamar `ing.Stop()` em `Daemon.Close()` ao lado do stop do glue. **Não feito (follow-up):** criar a conexão a partir do delivery `/start` (casar o código com o lease mintado, `ensureConnection`, credenciais, `getMe`, start) — o `NoteTelegramDelivery` só registra/entrega; drivers de ingress Slack/Discord consumindo `IssueSlackRoute`/`IssueDiscordRoute`; `leaveChat` no disconnect (agora possível via `Call`).

PERGUNTAS ao orquestrador: (1) A rota é emitida no boot ou só no connect? — **No connect, antes de abrir o socket** (`#issueOpening`); o socket só abre depois que o ticket e a rota são emitidos (ou a rota falha e o socket abre sem ela, com retry em background). Implementado assim. (2) O `/start` cria a conexão sozinho ou precisa de mais? — **Precisa de mais**: o update só chega ao ingress; a conexão nasce em `messaging-service.#linkTelegramChat` (ensureConnection + `getMe` + credenciais + start + fim do lease). Esta lane só registra/entrega o update; a criação da conexão é a próxima lane. (3) A capability aparece depois de uma `ingress-routes` tardia aceita? — **Não precisa**: a capability vem do `ready` e o servidor a concede a qualquer ingress quando o Telegram está configurado — ela não depende da rota. A rota tardia só faz os updates chegarem; `Available()` já é true desde o `ready`. (4) Vale a lane da criação da conexão do `/start` como próxima, ou os drivers Slack/Discord primeiro?

2026-12-09 — Criação da conexão do Telegram a partir do `/start` (P3 item 4, Conectores #14): casar o código com o lease, `ensureConnection`, credenciais, `getMe`, start e fim do lease (lane `deivinho/go-p2-telegram-link-start`, base `91d7612`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `#linkTelegramChat(botId, chatId, title)` (`src/backend/messaging/messaging-service.ts:1072`): ensureConnection em `projection_messaging_connections` (id `messaging-<uuid>`, enabled 0; existente é devolvido), `#stopConnection` (derruba o live + transport, no-op sem live), `ingress.telegram.call(botId, "getMe", {})` com falha engolida (`Effect.catch(() => Effect.succeed({}))`, username só se `me.username` existir), `#credentials.set(connectionId, {botId, chatId, chatTitle, botUsername?})` selado em `openbot-messaging-credentials-v1.json` (chaves confirmadas em `telegram-driver.ts:442`), `updateConnection({enabled: true, workspaceName: title, botUserId: botId, appId: botId, lastErrorCode: null, orchestratorAgentId})` (o do registro, senão o compartilhado da plataforma — `#platformOrchestrator`), `#startConnection` (adapter + transport do driver; required credential `botId`), `#endTelegramLinkLease`, e o post "telegram linked" via adapter live. O overview (`#summary`, :1308) deriva state (desabilitado → "paused"; sem live → "connecting") e `credentials` é o STATUS do store (`saved`/`missing`/`unreadable`), não um rótulo. **Correção central: o código NÃO é casado com o lease** — `#linkTelegramChat` não recebe o código; `telegramLink(update)` valida só a forma (`/start <code>`, `^[A-Za-z0-9_-]{32,64}$`). O lease (`connectTelegramChat:930-949`) é só o hold do ingress (`ingress.acquire("telegram")`) + timer de `TELEGRAM_LINK_CODE_TTL_SECONDS = 15*60` (`packages/contracts/src/signal-protocol/telegram-route.ts:21`); o código é mintado server-side pelo CentralAuth e o host confia no update porque ele chega no socket autenticado. Código desconhecido/expirado não é detectável pelo host — o Bun linka qualquer código de forma válida num delivery `linked`; sem link válido o update cai no caminho normal (transport da conexão ou ignorado). `#deliverTelegram` (:1033): com link, `#linkTelegramChat`; sem link, transport ou remoção/migração. Disconnect (`disconnectTelegramChat`): acquire, `#stopConnection`, `leaveChat` via `ingress.telegram.call(botId, "leaveChat", {chat_id: Number(chatId)})` best-effort (falha só avisa), forget history, clear credentials, `updateConnection({enabled: false})`, `app.unlink(chatId)`.

Implementado: `go/internal/connectors/telegram_link.go` — `LinkTelegramChat` (ensure em memória desabilitado → getMe best-effort via `Registry.TelegramCall` → selo das credenciais ANTES de mover o estado em memória → enabled + connected, `Credentials: "saved"`, botUserId, orchestrator do registro ou compartilhado da plataforma), `HandleTelegramDelivery` (registra + linka quando `linked` e código presente; resto só registrado), lease de slot único (`mintTelegramLinkLease` no connect, `endTelegramLinkLease` no link e na falha de readiness, TTL 15 min com expiração preguiçosa contra `Registry.Now`, accessor `TelegramLinkLease()`), `leaveTelegramChat` no `Disconnect` (best-effort, antes de apagar as credenciais). `Registry.TelegramCall` (nil = getMe/leaveChat pulados). `messaging.go`: mint do lease no branch Telegram do `connectCentralAuth`, `Disconnect` passa a ler a conexão para o leaveChat, comentários desatualizados corrigidos; `doc.go` atualizado. **Desvios deliberados, documentados:** sem threads store e sem transport live do Telegram — o registro é em memória e `#startConnection`/post "linked" não existem (o overview Go já reporta "connected" para conexões sem transport; o Bun derivaria "connecting"); o lease não tem hold para liberar (o daemon segura o ingress pela vida do host) nem timer (expiração preguiçosa); credenciais sob a chave Go `telegram:<chatId>` em vez do `messaging-<uuid>` do Bun; o link NÃO é gated pelo lease (paridade Bun — gating quebraria links mintados pelo Bun no mesmo userData); `Disconnect` apaga a conexão (semântica Go estabelecida) em vez de só desabilitar como o Bun, e não faz `app.unlink` (sem equivalente no account client).

Testes herméticos: `connectors/connect_test.go` (`TestLinkTelegramChat`: link via delivery, conexão enabled+connected, getMe 1x, registro selado com as chaves do Bun, lease encerrado, re-link atualiza o título sem duplicar; `TestLinkTelegramChatGetMeFailed`/`TestLinkTelegramChatNoCall`: falha engolida, sem botUsername; `TestLinkTelegramChatStoreFailure`: 500 sem meia-conexão; `TestHandleTelegramDeliveryIgnoresNonLink`: sem link → só registrado; `TestTelegramLinkLeaseTTL`: TTL 15 min, slot único, expiração; `TestTelegramLinkForeignCodeStillLinks`: código estranho linka e não encerra o lease alheio; `TestConnectMintsTelegramLinkLease`: connect minta, falha de readiness encerra; `TestDisconnectTelegramLeavesChat`: leaveChat com chat_id numérico, best-effort; `TestLinkTelegramChatReusesOrchestrator`: segundo chat herda o orchestrator) e `tests/checks/connectors/routes_test.go` (`TestCheckRoutesMessagingTelegramLink`: o chat linkado aparece no overview existente, sem rota nova). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** no bloco de wiring do ingress em `daemon.New`, junto com `TelegramReady`: ligar `svc.Messaging.TelegramCall = ing.Call` ANTES de `ing.Acquire()` e trocar o `OnDelivery` para despachar `svc.Messaging.HandleTelegramDelivery` numa goroutine com `context.Background()` — `HandleTelegramDelivery` NÃO pode rodar síncrono no read loop do ingress (o `Call` do getMe espera o `telegram-call-result`, que só o read loop recebe; síncrono = deadlock). **Não feito (follow-up):** transport live do Telegram (adapter + `TelegramTransport`, entrega de mensagens do chat ao agente — sem ele o chat linkado não recebe/responde nada; a conexão existe e aparece no overview, mas o `Send` segue sem driver); `app.unlink(chatId)` no disconnect (sem equivalente no account client); drivers de ingress Slack/Discord consumindo `IssueSlackRoute`/`IssueDiscordRoute`; o `state` derivado do Bun ("connecting" sem live) quando o transport existir.

PERGUNTAS ao orquestrador: (1) O lease do link casa o código? — **Não**: o Bun nunca compara o código com o lease; o lease é só o hold do ingress + timer de 15 min. Implementado assim (sem gate). (2) Código desconhecido/expirado é ignorado ou erro? — **Nem um nem outro**: o host não detecta; qualquer código de forma válida num delivery `linked` linka, e sem link válido o update segue o caminho normal (ignorado sem transport). Implementado assim. (3) `leaveChat` no disconnect cabe nesta lane ou fica para os drivers? — **Cabeu**: best-effort via `TelegramCall` no `Disconnect`. (4) Próxima lane: transport live do Telegram (fazer o chat linkado funcionar de verdade) ou drivers Slack/Discord primeiro?

2026-12-09 — Transport live do Telegram (P3 item 4, Conectores #14): o chat linkado recebe e responde mensagens de verdade (lane `deivinho/go-p2-telegram-transport`, base `04207fa`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): o driver do Telegram (`src/backend/messaging/telegram-driver.ts`, 449 linhas) é um `TelegramAdapter`: `post`/`edit`/`remove`/`react`/`addEmoji`/`postAnswer`/`upload`/`download`/`history`/`recent`/`identify`, com `sendMessage` (`chat_id`, texto HTML, `parse_mode: "HTML"`, previews desligados, `telegramPlacement`) e `postAnswer` fatiando via `telegramChunks` e editando o placeholder do primeiro chunk; reações recebida 👀 / done 👌 / failed 💔 / stopped 🫡; `#call` retenta 429 até 3x com sleep teto 60 s e aviso de rate-limit passado 5 s; `TELEGRAM_TEXT_LIMIT = 32_000` bytes. O transport (`src/backend/messaging/telegram-transport.ts`, 115 linhas) recebe o update, dedupa `update_id` (últimos 2_000), computa o evento (`telegramUpdateEvent` → message/action/removed/renamed) e despacha; o callback é respondido primeiro. `telegram-updates.ts` (303 linhas): `telegramLink`, `telegramUpdateEvent`, `telegramRemoval`/`telegramMigration`, `messageEvent`, `callbackEvent`, `threadKeyOf`, `telegramPlacement`, `withoutMention`, `inboundFiles`, `personName`. `telegram-render.ts` (144 linhas): `telegramHtml`, `telegramChunks` via `slackChunks` a 3_800 chars, `escapeHtml`. `messaging-chunks.ts` (`chunkMarkdown`: acumulação por linha, hard split em limit−8, fence-aware fecha/reabre). `telegram-orchestrator.ts` (37 linhas): o orchestrator é provisionado pelo app via rota `addTelegramOrchestrator`, NÃO auto-criado no link. `messaging-service.ts`: `#deliverTelegram` (:1039: parse → short-circuit do link → lookup do registro com match de botId → transport); `#receive` (:1333: pings, workflows, dedup, agente = agente da thread existente ?? orchestrator do registro ?? poster, sem agente posta `telegramNoAgent`, ocupado posta `busy` + reage failed, reações received/done/failed); `#action` (:2366: tokens stop/approval resolvidos contra os mapas `#approvals`/`#stops` alimentados pelo maquinário de threads); `#platformOrchestrator` (:1110). Textos i18n (en): `telegramNoAgent` ("No agent can answer here yet. In OpenBot, open Marketplace > Apps > Telegram and click Add agent."), `busy` ("Too many requests are waiting. Try again later.").

Implementado: `go/internal/connectors/telegram_transport.go` — `TelegramDriver` (implementa `Driver`: `Platform`, `Connection` snapshot do link, `Send` via `Post`, `Post` com threadKey/replyTo, `sendMessage` parseando `messageId` com fallback a `result.message_id`, `React` via `setMessageReaction`, `AnswerCallback` via `answerCallbackQuery`); `telegramChunks` (espelho fiel de `chunkMarkdown` a 3_800 unidades UTF-16 — a unidade que o JS `.length` e a regra de wire do repo contam — fence-aware, hard split); `telegramPlacement` (fórum `t<N>` → `message_thread_id`, reply numérico → `reply_parameters`); `telegramChatState` (título, botUsername, nomes, threads com teto 1_000 FIFO, update_ids vistos com teto 2_000); `deliverTelegramUpdate` (lookup do registro com match de botId, gate enabled/não-"removed", parse, dedup, evento computado sob `r.mu` — só toca estado em memória — dispatch destravado); `receiveTelegramMessage` (sem orchestrator → texto no-agent; sem TurnRunner → log + drop; quote da reply prefixada inline como `"> author: text"`; react received/done/failed best-effort; busy → texto busy; turno falho → log + react failed, posta nada; reply vazia → posta nada); `handleTelegramAction` (responde a query, loga a ação como descartada — sem registry de aprovação pendente); `handleTelegramRemoved` (state `"removed"`, Enabled segue true como no Bun, driver apagado, credenciais mantidas; migração move registro/driver/chat state/credencial selada para o novo chat id); `handleTelegramRenamed` (WorkspaceName + re-selo de `chatTitle` best-effort). `go/internal/connectors/telegram_updates.go` — `telegramUpdateEvent` (removal → my_chat_member ignorado → callback → message/rename), `telegramRemoval`/`telegramMigration`, `telegramCallbackEvent` (prefixos `a:`/`d:`/`s:`, ação nula em shape falho, nil sem id), `telegramMessageEvent` (mensagens do bot ignoradas, `/start` ignorado, texto-ou-caption, strip de menção, threadKeyOf, quote da reply, arquivos, gate de grupo), `telegramThreadKeyOf` (`dm` / `t<N>` / thread id / thread da reply / message id), `telegramWithoutMention` (offsets UTF-16 do Telegram convertidos para bytes), `telegramInboundFiles` (maior foto, document, video, audio, voice, animation, video_note), `telegramPersonName`, helpers `dynMap`/`dynStr`/`dynID`/`dynNum`/`dynArr`. `go/internal/ingress/protocol.go` — `parseTelegramUpdate` renomeado para o exportado `ParseTelegramUpdate` (o transport re-parseia o body do delivery) + call site em `ingress.go:599` atualizado. `messaging.go` — `Registry.TurnRunner func(ctx, agentID, text) (reply, status string, err error)` (o daemon liga ao turn driver) + `telegramChats map[string]*telegramChatState` (init em `NewRegistry`); guarda Telegram no `Send` (registro precisa existir, enabled, não `"removed"`); `Load` agora restaura conexões Telegram dos registros de credencial (botId+chatId) com driver + chat state (Discord segue pulado — sem transport). `telegram_link.go` — `LinkTelegramChat` passa a registrar o driver e preencher o chat state no tail (unlock explícito antes de `RegisterDriver`, que trava); `HandleTelegramDelivery` cai no transport (`deliverTelegramUpdate`) para deliveries não-link; `doc.go` atualizado (seção do transport). **Desvios deliberados, documentados:** turno roda na primeira task thread do orchestrator (sem threads por chat — não há threads store; a reply volta ao Telegram e a conversa fica visível no chat do agente); posts em texto puro, sem `parse_mode` (não há renderer markdown→HTML no Go ainda; `<`/`&` crus quebrariam o parse HTML); arquivos inbound NÃO são baixados para o turno (nomes viajam como texto quando não há texto); ações de callback são respondidas mas NÃO resolvidas (sem registry de aprovação pendente entre turn driver e conectores); mensagens de grupo só na cadeia de reply (sem menção, sem reply ao bot) AINDA ganham turno (o Bun as derruba quando a thread não existe e nenhum ping casa, mas o Go não tem threads store para checar existência de thread); sem retry de 429 (o `ingress.Call` não expõe código de erro nem retryAfter); o chunk mede UTF-16 (paridade com o Bun), não runes.

Testes herméticos: `connectors/telegram_transport_test.go` (fake TurnRunner + fake TelegramCall estendido com `sendMessage`/`answerCallbackQuery`/`setMessageReaction` em `connect_test.go`: DM → turno com o texto certo + reply postada no chat certo + reações received/done; grupo com menção → turno com menção removida; grupo sem menção → sem turno; reply ao bot → turno com quote; menção com prefixo astral → offsets UTF-16 certos; edited_message + my_chat_member → ignorados; dedup do mesmo update_id → um turno; sem orchestrator → texto no-agent; busy → texto busy + failed; callback → answerCallbackQuery, sem turno; remoção → state removed + Send falha honesto; rename → nome atualizado; migração → registro movido; Send longo → 2 chunks, primeiro id retornado; chunks fence-aware + astral conta dois; Load restaura Telegram do store; chat desconhecido/bot mismatch → ignorados; reply vazia → posta nada; turno falho → react failed, posta nada; sem TurnRunner → drop). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** em `daemon.New`, DEPOIS de `d.turns` ser construído (os conectores são ligados antes dos turns em `New`): `d.connectors.Messaging.TurnRunner = func(ctx context.Context, agentID, text string) (string, string, error) { _, status, reply, err := d.turns.SendMessage(ctx, agentID, text, 0); return reply, status, err }`. Nenhuma outra mudança no daemon: o `OnDelivery` já roda `HandleTelegramDelivery` numa goroutine. **Não feito (follow-up):** threads por chat no Telegram (precisa do threads store); renderer markdown→HTML para os posts (port de `telegramHtml`); download de arquivos inbound para o turno (ligar o file-transfer store ao transport); registry de aprovação pendente para resolver ações de callback (stop/approval); expor o código de erro do `ingress.Call` para o retry de 429; drivers de ingress Slack/Discord.

PERGUNTAS ao orquestrador: (1) Qual agente responde o chat do Telegram quando a conexão não tem orchestrator? — O Bun provisiona via rota `addTelegramOrchestrator` do app; o Go posta o texto no-agent. Confirmar que é o comportamento pretendido vs auto-provisionar um orchestrator no link. (2) Mensagens de grupo só na cadeia de reply (sem menção, sem reply ao bot) ganham turno no Go porque não há threads store para checar existência de thread — desvio documentado; confirmar ou priorizar o threads store. (3) Threads por chat vs thread única do agente: o Go compartilha a primeira task thread do orchestrator entre todos os chats dele — confirmar a prioridade do follow-up vs drivers Slack/Discord e vs renderer markdown→HTML.

2026-12-09 — Threads por chat no Telegram (P3 item 4, Conectores #14): cada chat (e tópico de fórum) ganha sua própria thread no agente, em vez de tudo cair na primeira task thread do orchestrator (lane `deivinho/go-p2-telegram-threads`, base `011128d`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `MessagingStore.linkByKey(connectionId, platformChannelId, threadKey)` (`src/backend/messaging/messaging-store.ts:293`) lê `projection_messaging_threads` (`link_id, connection_id, agent_id, platform_channel_id, thread_key, is_direct, thread_id, title, history_cursor, created_at, updated_at`); `ensureLink` (:331) devolve o existente ou cria `linkId = messaging-link-<uuid>` e `threadId = openbot-thread-<uuid>`, inserindo na mesma transação a linha em `projection_threads` (thread_id, agent_id, title, created/updated, last_event_sequence) e a linha do link — **a thread do chat é uma thread normal do agente, NÃO uma linha do registry de tasks** (nada em `projection_agent_threads`). `MessagingThreads.receive` (`messaging-threads.ts:646`) chama `ensureLink` e enfileira o turno no `link.threadId` (admissão por agente, busy quando a fila estoura). `#receive` (`messaging-service.ts:1333`) resolve o agente pela thread existente ?? orchestrator do registro ?? poster, e o título é `authorName` no DM ou `<place> · <texto[0:80]>` no grupo, fatiado em `MESSAGING_LIMITS.name = 256` (`packages/contracts/src/ipc-messaging.ts:31`); ambos os slices contam unidades UTF-16, como o `.slice` do JS.

Implementado: `go/internal/teamapi/messaging_threads.go` — `MessagingLink`/`MessagingLinkInput`, `EnsureMessagingLink` (lookup pela chave → existente; senão cria thread + link numa transação, com `CREATE TABLE IF NOT EXISTS projection_messaging_threads` no padrão do queue mirror e do routines store, e retry no `UNIQUE constraint` quando outro ensure vence a corrida) e `MessagingLinkByKey` (nil, nil sem link). **Compatibilidade (adoção):** o primeiro link de um agente adota a primeira task thread viva em vez de criar thread nova — antes desta lane todo turno do Telegram rodava nela, então ela já guarda o histórico; a thread adotada mantém o título e segue sendo a primeira task thread, e a partir do segundo link cada chave ganha thread nova. Caso-limite documentado: se a task mais nova foi criada no app e não no Telegram, o primeiro chat do Telegram adota aquela thread do app (mistura única, aceita para preservar o histórico pré-lane). `go/internal/turns/turns.go` — `SendMessageToThread` (mesmo corpo de `SendMessage` sem o `FirstTaskThread`, extraído para `sendMessageOnThread`; `StartTurnWithOptions` só exige o agente, e o insert da mensagem + `active_turn_id` funcionam numa thread sem linha de registry). `go/internal/connectors/telegram_threads.go` — seam `MessagingThreads` (`EnsureMessagingLink`), campos `Registry.MessagingThreads` + `Registry.TurnRunnerToThread`, `telegramThreadFor` (resolve o link; falha só avisa e cai no runner legado) e `telegramLinkTitle` (DM → autor; grupo → `<lugar> · <80 unidades UTF-16 do texto>`, teto 256 UTF-16, com `truncateUTF16` local que nunca parte par substituto). `telegram_transport.go` — `receiveTelegramMessage` prefere o runner por thread quando as duas seams existem (react received antes da lookup; sem runner nenhum → drop; lookup falhou e sem runner legado → drop com react failed); `doc.go` e o cabeçalho do transport atualizados. **Desvios deliberados, documentados:** sem idempotência por delivery no receive do Go (o dedup por update_id já existe no transport); sem pings/workflows de menção (o Go não tem ping store nem workflows); sem serialização de admissão por agente além do slot de turno que o driver já tem (o Bun enfileira e responde busy quando a fila estoura — o Go responde busy só com turno em voo); o título do link adotado não é atualizado na thread (só a linha do link carrega o título do chat).

Testes herméticos: `teamapi/messaging_threads_test.go` (`TestSQLStoreEnsureMessagingLinkAdoptsFirstTask`: primeiro link adota th1 do fixture, segundo ensure devolve o mesmo link; `TestSQLStoreEnsureMessagingLinkFreshThread`: segunda chave cria thread nova `openbot-thread-` com título certo e SEM linha no registry de tasks; `TestSQLStoreEnsureMessagingLinkNoLiveTask`: agente sem task → thread nova; `TestSQLStoreEnsureMessagingLinkUnknownAgent`: erro; `TestSQLStoreMessagingLinkByKeyMissing`: (nil, nil); `TestSQLStoreMessagingLinkPersistsAcrossReopen`: fechar e reabrir o store devolve o mesmo link/thread); `turns/turns_test.go` (`TestSendMessageToThread`: turno roda na thread do link — mensagem do usuário cai nela, não na th1 — com o stub ACP em modo reply); `connectors/telegram_threads_test.go` (fakes de threads store + thread runner: dois chats → duas threads e replies nos chats certos; mesmo chat → mesma thread; DM + tópico `t5` no mesmo grupo → duas threads com chaves `dm`/`t5`; sem seams → runner legado; falha no lookup → fallback legado com resposta; só thread runner + lookup falhou → drop sem envio; `TestTelegramLinkTitle`: DM → autor, grupo → lugar + snippet, corte em 80 e em UTF-16 astral). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** em `daemon.New`, junto com o wiring do `TurnRunner` (depois de `d.turns` existir): `d.connectors.Messaging.MessagingThreads = d.sqlStore` e `d.connectors.Messaging.TurnRunnerToThread = func(ctx context.Context, agentID, threadID, text string) (string, string, error) { _, status, reply, err := d.turns.SendMessageToThread(ctx, agentID, threadID, text, 0); return reply, status, err }`. Nenhuma outra mudança no daemon. **Não feito (follow-up):** renderer markdown→HTML para os posts (port de `telegramHtml`); download de arquivos inbound para o turno; registry de aprovação pendente para resolver ações de callback; expor o código de erro do `ingress.Call` para o retry de 429; drivers de ingress Slack/Discord.

PERGUNTAS ao orquestrador: (1) A thread do chat é uma task thread normal ou tem tipo próprio? — **Normal**: o Bun cria só a linha em `projection_threads`, sem linha no registry de tasks. Implementado assim. (2) O mapeamento vive no SQLite ou num JSON? — **SQLite**: tabela `projection_messaging_threads` no mesmo userData, criada com `CREATE TABLE IF NOT EXISTS`. Implementado assim. (3) A adoção da primeira task thread no primeiro link é aceitável, ou o primeiro chat deveria sempre criar thread nova e deixar o histórico antigo órfão no app? (4) Próxima lane: renderer markdown→HTML, download de arquivos inbound, ou drivers Slack/Discord?

2026-12-09 — Renderer markdown→HTML do Telegram (P3 item 4, Conectores #14): as respostas do turno deixam de ir em texto puro e passam a ir com parse_mode HTML (lane `deivinho/go-p2-telegram-html`, base `6f39c35`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `telegram-render.ts` (144 linhas): `telegramHtml` (loop por linha fence-aware: fence ``` vira `<pre>` ou `<pre><code class="language-X">`, quote `> ` vira `<blockquote>`, heading `#{1,6}` vira `<b>`, bullet vira `• ` com indent; inline: code span vira `<code>`, link `[label](http(s)://...)` vira `<a href>`, menção `@<5-20 dígitos>` vira `<a href="tg://user?id=N">` com o nome do state, sem lookup vira menção inerte com word joiner U+2060; estilos `**`/`__` → `<b>`, `*`/`_` → `<i>` com guards de lookbehind/lookahead, `~~` → `<s>`; `nestedStyleTags` conserta aninhamento impróprio e tira tags vazias; placeholders `\uE002N\uE002` escondem os `<a>` enquanto o texto é escapado e estilizado), `telegramChunks` via `slackChunks` a 3_800, `telegramPlainText` = `inertMentions`. `telegram-driver.ts`: `postAnswer` fatia o **markdown** em `telegramChunks` e por chunk roda `#answerPart` — renderiza o HTML, se os bytes do HTML passam de `TELEGRAM_TEXT_LIMIT = 32_000` manda o texto puro (`telegramPlainText`, sem parse_mode), senão manda com `parse_mode: "HTML"` e, se o Telegram recusar como `unparsable` (erro 400 com "parse entities"), retenta o mesmo chunk uma vez em texto puro; `#content` (posts de status) usa o mesmo render com parse_mode HTML. `messaging-chunks.ts` (`chunkMarkdown`, já espelhado pelo Go) confirma: o chunk é sobre o markdown, não sobre o HTML.

Implementado: `go/internal/connectors/telegram_render.go` — `telegramHTML` (port estrutural do `telegramHtml`: loop de linhas, `telegramBlockHTML`, `telegramInlineHTML` com code spans, links, menções e estilos, `telegramNestedStyleTags`, `telegramInertMentions`, `telegramPlainText`, `telegramUnparsable`, `telegramTextLimit = 32000`); os dois regexes do Bun que o RE2 não expressa viraram scans manuais com os mesmos guards documentados (`telegramItalicStar`/`telegramItalicUnderscore` com `telegramItalicRunes`, `telegramReplaceMentions` com o guard `(?<![\w@])`, strip de tags vazias por `ReplaceAll` literal em vez de backreference). `telegram_transport.go` — `TelegramDriver` ganha o snapshot de nomes (`names`, copiado no construtor) e o `mentionName` (nome lembrado ou o próprio id, como o Bun); `Post` agora renderiza cada chunk via `postTelegramChunk` e manda com `parse_mode: "HTML"` (`sendTelegramText`), com o fallback do `#answerPart` (HTML > 32_000 bytes → puro; erro "parse entities" → retenta puro uma vez; outro erro → devolvido); `Registry.telegramMentionNames` copia os nomes do chat sob `r.mu` para o driver (o dispatch roda sem o lock); `NewTelegramDriver` ganha o parâmetro `names` (nil no link e no restore, que não conhecem nomes). Comentários atualizados (o cabeçalho do transport e o `telegramEscapeHTML`, que agora é usado pelo renderer). **Desvios deliberados, documentados:** o chunk continua sobre o markdown (paridade com o Bun — o cap de 32_000 bytes por chunk é quase inalcançável com chunks de 3_800 unidades, mas o fallback existe como no Bun); `telegramUnparsable` casa só o texto "parse entities" da descrição do erro — o erro do `ingress.Call` carrega a descrição do Telegram mas descarta o código, então um erro não-parse cuja descrição mencionasse "parse entities" retentaria em texto puro uma vez e falharia de novo com o mesmo erro (inofensivo); o marcador interno `\uE001@...` do `#statusHtml` do Bun não é tratado (os textos de status do Go nunca o contêm); sem retry de 429 (o `ingress.Call` não expõe código de erro nem retryAfter — follow-up antigo).

Testes herméticos: `connectors/telegram_render_test.go` (tabela de `telegramHTML`: bold/italic/strike/code/link/heading/bullet/quote/escape/fence com e sem linguagem/fence sem fechar/quote com markup/menção com e sem lookup/guard de menção/inert plain/tabela e hr e imagem degradados/aninhamento `**bold *italic* bold**`, `***x***` com fix de aninhamento + strip de tag vazia; `TestTelegramHTMLFences`, `TestTelegramHTMLQuotes`, `TestTelegramHTMLMentions`, `TestTelegramUnparsable`; `TestTelegramPostRendersHTML`: reply com markup chega com `parse_mode: "HTML"` e o texto renderizado; `TestTelegramPostPlainFallbackOnUnparsable`: erro parse-entities → 2º envio puro sem parse_mode; `TestTelegramPostOtherErrorNoRetry`: chat-not-found → 1 envio, sem retry; `TestTelegramPostChunkHTMLTooLong`: markdown de 7_000 `&` (HTML 35_000 bytes) → 1 envio puro); `connect_test.go`: fake ganha `sendMessageErrs []error` (falha os próximos sendMessage em ordem). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — o renderer vive dentro do `Post` do driver, que o daemon já liga; não há seam nova. **Não feito (follow-up):** download de arquivos inbound para o turno; registry de aprovação pendente para resolver ações de callback; expor o código de erro do `ingress.Call` para o retry de 429; drivers de ingress Slack/Discord.

PERGUNTAS ao orquestrador: (1) O fallback de texto puro no erro "parse entities" sem o código 400 é aceitável, ou vale priorizar expor o código de erro do `ingress.Call` (o que também destrava o retry de 429)? (2) Próxima lane: download de arquivos inbound, registry de aprovação pendente, ou drivers Slack/Discord?

2026-12-09 — Código de erro do `ingress.Call` + retry de 429 no Telegram (P3 item 4, Conectores #14): o erro do `telegram-call` deixa de ser texto puro e passa a carregar código + retryAfter; o driver retenta 429 como o Bun (lane `deivinho/go-p2-ingress-call-errors`, base `935883e`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `TelegramCallError` (`src/backend/messaging/messaging-types.ts:255`: `errorCode: number`, `description` como mensagem, `retryAfter: number | null`, `code = telegram_<errorCode>`); o ingress (`src/main/signal-ingress.ts:1318-1345`, `#telegramCall`) devolve `TelegramCallError(answer.errorCode, answer.description, answer.retryAfter ?? null)` para a resposta `{ ok: false; errorCode: number; description: string; retryAfter?: number }` (linha 1435), com respostas sintetizadas 503 `relay_unavailable` (socket fora) e 504 `timeout` (linhas 1437/1441); o driver (`src/backend/messaging/telegram-driver.ts:378-393`, `#call`) retenta só `TelegramCallError` com `errorCode === 429` e `attempt < RATE_LIMIT_RETRIES = 3`, esperando `waitS = min(max(retryAfter ?? 1, 1), 60)` (`RATE_LIMIT_WAIT_LIMIT_S = 60`) e avisando o rate limit quando `waitS > 5` (`RATE_LIMIT_NOTICE_S`), via `rateLimited(retryAt)` que põe a conexão live em estado `rate_limited` até o `retryAt` (`messaging-service.ts:1142`); `unparsable` (:399-401) é `TelegramCallError` com `errorCode === 400` + `/parse entities/iu` na mensagem. O retry mora no adapter (`#call`), NÃO no gateway: o `getMe` do link (:1081) e o `leaveChat` do disconnect (:1025) chamam `ingress.telegram.call` direto, sem retry.

Implementado: `go/internal/ingress/protocol.go` — `serverMessage` ganha `RetryAfter int` (telegram-call-result) e o decode lê o `retryAfter` opcional com tolerância a float (trunca 2.5 para 2; não-numérico invalida a mensagem); `go/internal/ingress/ingress.go` — `CallError{Code, Description, RetryAfter}` com `Error()` em `ingress: telegram call failed (telegram_<code>): <description>`, devolvido no handler do `telegram-call-result` (antes era `errors.New` só com a descrição); `go/internal/connectors/telegram_render.go` — `telegramUnparsable` agora exige `*ingress.CallError` com código 400 + "parse entities" na descrição (erro puro nunca é unparsable, e um 429 que mencione parse entities não vira fallback); `go/internal/connectors/telegram_transport.go` — `TelegramDriver.callTelegram` espelha o `#call` do Bun (retenta 429 até 3x, espera `min(max(retryAfter, 1), 60)` segundos, loga a espera quando passa de 5s, qualquer outro erro volta de uma vez) e é o único caminho de chamada do driver (`sendMessage`, `setMessageReaction`, `answerCallbackQuery`); `getMe`/`leaveChat` seguem chamando `Registry.TelegramCall` direto, sem retry, como no Bun; `TelegramDriver` ganha o campo `sleep` (nil vira `telegramSleepDefault`, espera real cancelável por ctx) e `NewTelegramDriver` ganha o parâmetro `sleep`; `Registry.TelegramSleep` é a seam (nil = espera real; testes registram a espera e voltam de uma vez), passada nos 3 pontos de construção do driver (`telegramDriverFor`, link, restore). **Desvios deliberados, documentados:** timeout do `Call` e socket caído seguem erros puros ("timed out", "socket ended") em vez dos 503/504 sintetizados do Bun — nenhum consumidor do driver os retenta, então o comportamento é o mesmo, mas um consumidor futuro que precise distinguir 503/504 vai precisar deles; o aviso de rate limit é só um log com o tempo de espera (o Bun despacha o estado `rate_limited` da conexão live; o Go não tem dispatch de estado live de conexão — o overview guarda o state como string estática).

Testes herméticos: `ingress/ingress_test.go` (`TestDecodeServerMessage`: call-result 429 com retryAfter 3, 400 sem retryAfter, retryAfter fracionário 2.5 → 2, retryAfter string → inválido; `TestIngressCallErrorCarriesCodeAndRetryAfter`: o fake responde 429 com retryAfter 3 e o `Call` devolve `*CallError` com código 429, retryAfter 3 e `telegram_429` na string); `connectors/telegram_render_test.go` (`TestTelegramUnparsable`: 400 + parse entities → true, case-insensitive, 400 chat-not-found → false, 429 com "parse entities" na descrição → false, erro puro → false; `TestTelegramPostPlainFallbackOnUnparsable` e `TestTelegramPostOtherErrorNoRetry` passam a usar `*ingress.CallError` no fake em vez de erro puro); `connectors/telegram_transport_test.go` (fake sleep que registra as esperas: 429 com retryAfter 2 → 2 envios e espera [2s]; 429 sem retryAfter → espera [1s]; 429 com retryAfter 120 → espera [60s]; 4x 429 → 4 envios e 3 esperas de 1s, sem 5ª tentativa; 403 → 1 envio, sem espera; 429 e depois 400 parse-entities → 3 envios, 1 espera de 1s, o 3º puro sem parse_mode). Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — o retry vive dentro do driver, que o daemon já liga; a seam `Registry.TelegramSleep` fica nil em produção (espera real). **Não feito (follow-up):** download de arquivos inbound para o turno; registry de aprovação pendente para resolver ações de callback; drivers de ingress Slack/Discord; sintetizar 503/504 no `Call` (timeout/socket) se um consumidor precisar distinguir indisponibilidade de erro da API.

PERGUNTAS ao orquestrador: (1) O aviso de rate limit como log basta, ou vale um estado `rate_limited` no overview da conexão (o Go guarda o state como string estática, sem dispatch live como o Bun)? (2) Próxima lane: download de arquivos inbound, registry de aprovação pendente, ou drivers Slack/Discord?

2026-12-09 — Download de arquivos inbound do Telegram para o turno (P3 item 4, Conectores #14): o agente passa a receber o arquivo de verdade, não só o nome (lane `deivinho/go-p2-telegram-files`, base `7c55fa9`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): o adapter baixa o arquivo em dois passos (`src/backend/messaging/telegram-driver.ts:262`, `download(file, destination, maxBytes)`): `#call("getFile", {chat_id: Number(chatId), file_id: file.url})` → ticket `{fileToken?, fileSize?}` (params `{chat_id: number, file_id: string}` em `packages/contracts/src/signal-protocol/telegram-route.ts:88`, decode do ticket em `decode.ts:311-312`); sem fileToken → erro `no_file_token`; `fileSize > maxBytes` → erro `file_too_large`; depois `#gateway.download(ticket.fileToken, destination, maxBytes)`. O download passa pelo relay, nunca direto ao Telegram (`src/main/telegram-files.ts`, `downloadTelegramFile`): GET `{signalOrigin}/v1/telegram/files/{fileToken}` (`TELEGRAM_FILES_PATH = "/v1/telegram/files"`, origem = URL do Signal com ws→http / wss→https), timeout 60 s (`REQUEST_TIMEOUT_MS`), limite `min(maxBytes, TELEGRAM_FILE_BYTES_LIMIT = 20 MiB)` (`telegram-route.ts:15`), content-length acima do limite → 413 `file_too_large`, estouro no streaming → 413, arquivo escrito com modo 0600, destino removido em qualquer erro, redirect → erro, sem origem → `telegramUnavailable()`. O serviço (`src/backend/messaging/messaging-service.ts:1755`, `#download`) prepara staging em `join(downloadsRoot, uuid)` com subdir `staging/<index>/` modo 0o700 e destino `basename(file.name) || "file"`, cap de `INPUT_LIMITS.attachments = 10` arquivos, por arquivo `file.size > ATTACHMENT_LIMITS.fileBytes` ou total acumulado acima de `totalBytes` → pulado "too large", falha no download → pulado "the download failed; the sender can send it again"; notas anexadas ao texto do turno: `(Files of earlier messages, given with this one:...)`, `(Files of earlier messages that were not given:...)`, `(Files that did not arrive:...)`; depois `threads.receive({sourcePaths: paths})`. Limites (`packages/contracts/src/input-limits.ts:109`): `ATTACHMENT_LIMITS = {fileBytes: 100 MiB, totalBytes: 250 MiB}`; `TELEGRAM_FILE_TOKEN_TTL_SECONDS = 2 * 60`. Os arquivos do update (`telegram-updates.ts:266`, `inboundFiles`): maior foto, document, video, audio, voice, animation, video_note; cada um `{id: file_id, name, mimeType, size, url: file_id}`, dedupados por file_id.

Implementado: `go/internal/ingress/telegram_files.go` — `Ingress.DownloadTelegramFile(ctx, fileToken, dest, maxBytes)` (origem HTTP derivada da URL do Signal do último ticket emitido, guardada em `in.signalURL` no `open()`; limite `min(maxBytes, 20 MiB)`; timeout 60 s; redirect → erro; content-length acima do limite e estouro no streaming → `ErrTelegramFileTooLarge`; escrita 0600, destino removido em qualquer erro; sem conexão prévia → erro "ingress never connected"); `go/internal/connectors/telegram_files.go` — `TelegramDriver.GetFile(ctx, fileID)` (via `callTelegram`, então o retry de 429 vale; token vazio → erro, como o `no_file_token` do Bun), `Registry.telegramDownloadFiles` (caps de 100 MiB/250 MiB/10 arquivos sobre o tamanho declarado, antes do getFile; `maxBytes` do download = `min(100 MiB, 250 MiB - total)`; staging em temp + `files.SaveAttachment` → draft id com sha256; falha em qualquer passo → arquivo pulado com a razão do Bun) e `telegramMissingFilesNote` (`(Files that did not arrive: nome (razão))`, paridade com o Bun); `go/internal/connectors/messaging.go` — seams novas no Registry: `Files *files.Store` e `TelegramFileDownload func(ctx, fileToken, dest, maxBytes)` (nil = modo degradado, nomes só, como antes); `TurnRunner`/`TurnRunnerToThread` ganham `draftIDs []string`; `go/internal/connectors/telegram_transport.go` — `receiveTelegramMessage` baixa os arquivos da própria mensagem depois do react "received" e antes de resolver a thread, anexa a nota de arquivos que não chegaram ao texto e passa os drafts aos dois runners; `go/internal/turns/turns.go` — `SendMessageToThreadWithFiles` (o `SendMessageWithFiles` por thread, com o corpo compartilhado em `sendMessageOnThreadWithFiles`); comentários atualizados em `telegram_updates.go` (o `id` é o file_id do getFile) e `connectors/doc.go`. **Desvios deliberados, documentados:** só os arquivos da própria mensagem são baixados — o Bun baixa também os arquivos da mensagem citada e das mensagens anteriores da thread (follow-up); a nota de arquivos que não chegaram é anexada ao texto (paridade com o Bun — a tarefa pedia literalmente "só com o nome", mas o Bun sempre anota o motivo, e sem a nota o agente não saberia que o arquivo existiu); o cap de 10 conta downloads bem-sucedidos, como o `paths.length` do Bun; tamanho declarado 0 passa nos caps do serviço e só o relay (20 MiB) governa; staging via `os.CreateTemp` + `SaveAttachment` (o Bun usa `downloadsRoot/<uuid>/<index>/<name>` modo 0700 — o estado final é o mesmo: draft com sha256 no file store); drafts não são apagados após o turno (questão aberta pré-existente da lane turn-files). Sem as chamadas do daemon, o comportamento em produção é inalterado (seams nil → modo degradado).

Testes herméticos: `ingress/telegram_files_test.go` (`TestIngressDownloadTelegramFile`: fake Signal passa a servir `/v1/telegram/files/<token>` no mesmo servidor do ws — download ok com bytes e modo 0600, token desconhecido → erro sem arquivo, content-length acima do cap → `ErrTelegramFileTooLarge` sem arquivo, corpo chunked sem content-length → `ErrTelegramFileTooLarge` pelo cap de streaming, redirect → erro sem arquivo; `TestIngressDownloadTelegramFileNeverConnected`: erro sem conexão prévia; `TestIngressDownloadTelegramFileRelayError`: 500 do relay → erro sem arquivo); `connectors/telegram_files_test.go` (fake `getFile` no `fakeTelegramCall` + `fakeTelegramFileDownload` que escreve bytes fixos: foto sem texto → 1 draft com os bytes baixados e texto "photo.jpg", getFile com `file_id`/`chat_id` certos; documento com caption → texto + 1 draft; arquivo 200 MiB → só o nome + nota "(too large)", sem getFile nem download; falha no getFile, download falho e getFile sem token → só o nome + nota "the download failed; the sender can send it again"; cap de 10 arquivos no helper; sem seams → só o nome, sem getFile; thread runner recebe os drafts e o runner legado não é chamado); `turns/turns_test.go` (`TestSendMessageToThreadWithFiles`: drafts na thread do link — prompt com os marcadores de anexo, mensagem do usuário persistida na thread do link com 2 anexos). Fakes atualizados: `fakeTurnRunner`/`fakeThreadRunner` registram `draftIDs`. Não verificado por build nesta lane (write-only); o coordenador roda `gofmt` (limpo) + `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** em `daemon.New`, no bloco do ingress (depois de `svc.Messaging.TelegramCall = ing.Call`): `svc.Messaging.TelegramFileDownload = ing.DownloadTelegramFile`; no bloco do turn wiring (depois de `d.files` existir): `d.connectors.Messaging.Files = d.files`; e trocar as duas closures: `d.connectors.Messaging.TurnRunner = func(ctx context.Context, agentID, text string, draftIDs []string) (string, string, error) { _, status, reply, err := d.turns.SendMessageWithFiles(ctx, agentID, text, draftIDs, 0); return reply, status, err }` e `d.connectors.Messaging.TurnRunnerToThread = func(ctx context.Context, agentID, threadID, text string, draftIDs []string) (string, string, error) { _, status, reply, err := d.turns.SendMessageToThreadWithFiles(ctx, agentID, threadID, text, draftIDs, 0); return reply, status, err }`. Nenhuma outra mudança no daemon. **Não feito (follow-up):** download dos arquivos da mensagem citada e das mensagens anteriores da thread (o Bun baixa os três grupos); `app.unlink(chatId)` no disconnect; drivers de ingress Slack/Discord; registry de aprovação pendente para resolver ações de callback.

PERGUNTAS ao orquestrador: (1) O download passa pelo relay do Signal ou é HTTP direto ao Telegram? — **Respondido pelo Bun: passa pelo relay** (`GET {signalOrigin}/v1/telegram/files/{token}`); HTTP direto ao Telegram não existe no Bun. Implementado assim. (2) Que limite de tamanho? — **Respondido: 100 MiB por arquivo / 250 MiB total no serviço, 20 MiB no relay** (o relay é o gargalo real; um arquivo de 50 MiB declarado passa no serviço e morre no relay com `file_too_large`). Implementado assim. (3) Próxima lane: registry de aprovação pendente para callback actions, drivers Slack/Discord, ou download dos arquivos de replies/mensagens anteriores?

2026-12-09 — Registry de aprovação pendente para callback actions do Telegram (P3 item 4, Conectores #14): as ações de callback passam a resolver a aprovação que o turno espera, em vez de só serem respondidas e descartadas (lane `deivinho/go-p2-telegram-approvals`, base `25ee7fb`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/backend/messaging/messaging-service.ts:1115` (`PendingApproval {requestId, connectionId, target, messageId, allowedUserId, text, answered, accept, decline, posting}`) e `:1321` (`#approvals: Map<string, PendingApproval>` — em memória, sem TTL próprio: as entradas vivem até serem respondidas ou o request resolver; `#approvalResolved` remove as entradas por requestId; o TTL de 600 s é o do hold do ACP). Tokens: `src/main/telegram-driver.ts:21` (`token(): randomBytes(16).toString("hex")`, 32 hex) e `:37` (`TELEGRAM_CALLBACK_PREFIXES = {accept: "a:", decline: "d:", stop: "s:"}`); `#approval` (`messaging-service.ts:1370`): título + kind (`approvalCommand` "Run a command" / `approvalFileChange` "Change files" / `approvalPermissions` "Get more permissions") + detalhe redigido (comando/cwd/razão, `APPROVAL_TEXT_LIMIT = 2_500` em `packages/contracts/src/input-limits.ts:97`) em code fence, botões Approve/Deny com os tokens, `allowedUserId = origin?.authorId ?? null` (nulo = só o host pode responder). `#action` (`messaging-service.ts:1416`): stop → lookup em `#stops` por token (o token é cunhado no post de status "working" de cada início de turno, com `{linkId, authorId, connectionId}`), checa a conexão e que o ator é o autor (senão posta "onlyRequester" em privado), então `threads.stop(linkId, authorId)`; approval → lookup em `#approvals` por token, checa a conexão e que o ator é o allowedUserId (ou host-only quando nulo), marca answered, `agents.respondToApproval({requestId, decision})`, apaga todas as chaves do pendente, edita o card com o outcome (`approvedBy` "Approved by {user}." / `deniedBy` "Denied by {user}." / `requestInactive` "This request is no longer active." em caso de falha). Sem pendente → edita a mensagem com `requestInactive` (best-effort, erros engolidos). Textos em inglês em `packages/i18n/src/messages/en/status/messaging.ts` (`approvalTitle` "OpenBot asks for approval to continue.", `approve` "Approve", `deny` "Deny", `answeredOnHost` "Answered on the OpenBot host.", `onlyRequester` "Only {user} can do this. The OpenBot host can also answer.", `hostOnly` "Only the OpenBot host can answer this request."). O pendente do ACP (`session/request_permission`, TTL 600 s) já existia no Go (`internal/acp/pending.go`).

Implementado: `go/internal/acp/client.go` + `pending.go` — `Client.OnPending func(*PendingRequest)`, chamado em goroutine ao fim de `registerPending` (o read loop nunca espera um post de card); `go/internal/connectors/telegram_approvals.go` (novo) — registry em memória `telegramApprovals` (token → entrada, os dois tokens de um card apontam a mesma entrada; TTL 600 s espelhando o hold do ACP, expiração lazy no lookup + sweep no registro), `telegramTurnOrigin` (chat/thread/autor do turno, registrado no início do turno — paridade com `MessagingThreads.runningOrigin` do Bun), `HandlePendingApproval` (o handler do hook: ignora questions, ignora turnos que não começaram no Telegram ou agentes sem chat Telegram, constrói o card — título + kind em negrito + detalhe em code fence, cap 2_500 unidades UTF-16 — cunha os tokens, posta via `PostButtons` e grava o messageId), `telegramResolveApproval` (entrada tem que existir e estar fresca, pertencer à conexão e o ator ser o allowed user — "" = host-only, nenhum usuário do chat pode responder; resolve marca answered e apaga os dois tokens, então o segundo toque não acha nada); `go/internal/connectors/telegram_transport.go` — `TelegramDriver.PostButtons` (inline keyboard numa linha, botões só no primeiro chunk, reply_markup mantido no retry em texto puro), `TelegramDriver.Edit` (editMessageText com o mesmo render HTML + fallback de texto puro, botões descartados), `receiveTelegramMessage` registra a origem do turno antes de rodá-lo, `handleTelegramAction` resolve: stop → respondido e descartado (sem produtor — ver abaixo), approval → `resolveTelegramCallback` (sem pendente ou conexão errada → edita o card com o texto inativo; usuário errado → respondido e descartado, card intacto; resolvido → chama `ApprovalResponder` e edita o card com "Approved/Denied by @<id>" — a menção vira link tg://user no render — ou com o texto inativo se a resposta ao ACP falhar); `go/internal/connectors/messaging.go` — seams novas no Registry: `ApprovalResponder func(ctx, requestID, decision) error` (nil = todo toque vira card inativo) e os mapas `telegramApprovals`/`telegramTurnOrigins` (iniciados em `NewRegistry`); `connectors/doc.go` documenta o fluxo. **Desvios deliberados, documentados:** tap por usuário errado não posta a nota privada do Bun ("onlyRequester"/"hostOnly") — o host ainda não tem caminho de mensagem privada (só log); se a aprovação for respondida no app (UI), o card do Telegram fica parado até alguém tocar nele (não há ainda o equivalente do `#approvalResolved` para editar o card com "Answered on the OpenBot host."); o token expira em 600 s mesmo que o hold do ACP ainda viva (na prática o hold expira primeiro); o `s:` (stop) não tem produtor — o Bun cunha o token de stop no post de status "working" de cada início de turno, e este host não posta mensagem de trabalho — então todo toque de stop segue respondido e descartado. Sem as chamadas do daemon, o comportamento em produção é inalterado (hook nil → sem cards; `ApprovalResponder` nil → sem resolução).

Testes herméticos: `connectors/telegram_approvals_test.go` (card postado com botões `a:`/`d:` e texto com kind + comando; accept → responder chamado com ("1", "accept") e card editado com "Approved by @555" no messageId do card; decline → "Denied by @555"; segundo toque → responder chamado 1x e segundo edit com o texto inativo; token desconhecido → respondido + edit inativo, sem chamada ao responder; usuário errado → sem responder e sem edit, card intacto; conexão errada → edit inativo, sem responder; expirado (Now +601 s) → edit inativo; question → sem card; turno sem origem no Telegram → sem card; sem `ApprovalResponder` → edit inativo; responder com erro → edit inativo; stop → respondido, sem responder e sem edit; texto do card por kind; `TestTelegramDriverEdit`: editMessageText com parse_mode HTML e message_id certo); `acp/acp_test.go` (`TestClientOnPendingHook`: `registerPending` com hook → chamado com a entrada held; `TestClientOnPendingHookNil`: sem hook o request continua held). Fake atualizado: `fakeTelegramCall` agora atende `editMessageText`. Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** em `daemon.New`, no bloco do ACP/turn wiring (depois de `d.acp` existir e antes dos turnos rodarem): `d.acp.OnPending = d.connectors.Messaging.HandlePendingApproval` e `d.connectors.Messaging.ApprovalResponder = func(ctx context.Context, requestID json.RawMessage, decision string) error { return d.acp.RespondToApproval(requestID, decision) }` (confirmar que `d.acp` é o mesmo cliente passado ao turn driver — `RespondToApproval` responde o held da sessão desse cliente). Nenhuma outra mudança no daemon. **Não feito (follow-up):** post de status "working" com botão de stop no início do turno no Telegram (produtor do token `s:` — hoje o stop é respondido e descartado); nota privada "onlyRequester"/"hostOnly" para toque de usuário errado (precisa de caminho de mensagem privada ao ator); editar o card com "Answered on the OpenBot host." quando a aprovação for respondida no app (equivalente do `#approvalResolved` — precisa de hook no `RespondToApproval`/expiração do held); drivers de ingress Slack/Discord; download dos arquivos de replies/mensagens anteriores.

PERGUNTAS ao orquestrador: (1) O que o prefixo `s:` faz? — **Respondido pelo Bun: é o botão Stop** cunhado no post de status "working" de cada início de turno (`#stops {linkId, authorId, connectionId}`); o toque para o turno daquele link, e só o autor (ou o host) pode usá-lo. No Go ainda não há produtor (não postamos mensagem de trabalho), então o stop segue descartado. (2) A aprovação pendente vive em memória ou persiste? — **Respondido: em memória**, como o Map `#approvals` do Bun; o TTL de 600 s é o do hold do ACP. Implementado assim. (3) Próxima lane: post "working" com botão de stop, drivers Slack/Discord, ou download dos arquivos de replies/mensagens anteriores?

2026-12-09 — Post "working" com botão Stop no Telegram (P3 item 4, Conectores #14): o turno passa a postar uma mensagem de status com botão Stop, e o toque `s:` interrompe o turno em andamento (lane `deivinho/go-p2-telegram-working`, base `21a8373`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/backend/messaging/messaging-service.ts` — `#activity` "started" (:2015-2042): cunha o token (`token()` em :2652, `randomBytes(16).toString("hex")`), guarda em `#stops {linkId, authorId, connectionId}` e posta `{text: "Working on it…", buttons: [{action: "stop", label: "Stop", token}]}` (ou edita o status post existente via `#replaceStatus`); "progress" (:1990-2002) reedita o status com o texto de progresso mantendo o botão; final (:2044-2080) + `#deliverFinal` (:2090-2150): com resposta, `postAnswer(target, text, placeholder)` — o adapter tenta editar o working na resposta e, se falhar, posta novo e remove o working (`telegram-driver.ts:164-185`, só edita quando o primeiro chunk não tem menção — `hasTelegramMention`); sem resposta e sem texto, remove o working (ou diz "noAnswer" quando não há `remove`); com texto, `#say` edita o working (`#replaceStatus`); `finalPost` (:2656): cancelado/interrompido → texto "Stopped." + reação "stopped"; falha → texto de falha + reação "failed"; sem resposta → "OpenBot finished without a written answer.". `#action` stop (:2373-2391): token desconhecido ou de outra conexão → retorno silencioso, sem edit; ator diferente do autor → nota privada "onlyRequester" ("Only {user} can do this. The OpenBot host can also answer."); autor → `threads.stop(linkId, authorId)` (`messaging-threads.ts:1003`: cancela entregas enfileiradas daquele autor, interrompe o turno em execução via `hooks.interrupt`, marca `stopsBeforeStart` para entregas ainda iniciando). O post de status não é reply da mensagem de origem (`linkTarget` em :2525 = `{platformChannelId, replyThreadId}`, sem replyTo). Textos em inglês em `packages/i18n/src/messages/en/status/messaging.ts` (`working` "Working on it…", `stop` "Stop", `stopped` "Stopped.", `noAnswer` "OpenBot finished without a written answer.", `failed` "OpenBot could not finish this request. The OpenBot host has the details.").

Implementado: `go/internal/connectors/telegram_working.go` (novo) — registry em memória `telegramStops` (token → `{agentID, threadID, connectionID, authorID, messageID}`, TTL 600 s espelhando o timeout máximo do turno, expiração lazy no lookup + sweep no registro), `postTelegramWorking` (cunha o token, posta via `PostButtons` com replyTo vazio — paridade com o `linkTarget` do Bun; falha no post → sem status, o turno segue), `settleTelegramWorking` (semântica do `postAnswer`: edita o working na resposta, salvo quando o primeiro chunk menciona um usuário — aí posta novo e remove o working; falha no edit → mesmo fallback; retorna erro quando a resposta não chega por nenhum caminho), `settleTelegramWorkingStopped` (edita o working para "Stopped.", remove se o edit falhar), `removeTelegramWorking` (deleteMessage + esquece o token), `resolveTelegramStop` (token desconhecido/outra conexão/outro usuário → log e descarte silencioso, sem edit — como o Bun; resolvido → `TurnInterrupt`); `telegramCallbackToken` (o `token()` do Bun, compartilhado por approvals e stops — `telegramApprovalToken` virou wrapper); `go/internal/connectors/telegram_transport.go` — `TelegramDriver.Remove` (deleteMessage), `errTelegramTurnInterrupted` (`errors.Is(err, turns.ErrInterrupted)`), `receiveTelegramMessage` reestruturada (decide o runner, posta o working, roda o turno, assenta: busy → remove o working + posta o texto de busy; interrompido → working vira "Stopped." + reação "stopped"; outro erro → remove o working + reação "failed"; resposta vazia → remove o working e nada posta; resposta → settle + reação "done"), `handleTelegramAction` stop → `resolveTelegramStop`; `go/internal/connectors/messaging.go` — seam nova `TurnInterrupt func(ctx, agentID) bool` (nil = o toque não interrompe nada) e o mapa `telegramStops` (iniciado em `NewRegistry`); `connectors/doc.go` documenta o fluxo. **Desvios deliberados, documentados:** tap por usuário errado não posta a nota privada do Bun ("onlyRequester") — o host ainda não tem caminho de mensagem privada (só log, mesmo desvio das approvals); entregas enfileiradas mas ainda não iniciadas não são canceladas pelo stop — o Bun cancela a entrega na fila (`threads.stop`), e o Go só interrompe o turno em execução (`Interrupt` retorna false sem turno no ar); sem o `TurnInterrupt` ligado, o toque é descartado com log; updates de progresso durante o turno não existem no Go (o runner não transmite progresso ao transport — o Bun reedita o status com o texto de progresso); o Bun pula o post de working para teammate requests, quiet ends e conexões sem status post — o Go posta para todo turno do Telegram (não há esses conceitos no transport); o token de stop expira em 600 s mesmo que o turno ainda viva (na prática o timeout do turno é 240 s por padrão, 600 s no máximo).

Testes herméticos: `connectors/telegram_working_test.go` (novo, 9 testes: working postado com botão `s:` + resposta edita o working — sem segundo send nem delete — e o token é esquecido no settle, então o toque tardio é ignorado; stop do autor no meio do turno com runner bloqueante → `TurnInterrupt` chamado com agent-1, segundo toque não acha nada, resposta edita o working; stop de outro usuário → ignorado e o token segue vivo para o autor; token desconhecido → sem interrupt e sem edit; busy → working removido + texto de busy postado; resposta vazia → working removido, nada postado; falha → working removido + reações received/failed; interrompido → working editado para "Stopped." + reação stopped 🫡; resposta com menção no primeiro chunk → post novo + working removido, sem edit). Testes existentes atualizados para o novo formato (working + edit em vez de post direto): `telegram_transport_test.go` (DirectMessage, GroupMention, TurnBusy, EmptyReply, TurnFailure, os 6 testes de retry 429 — o 429 agora acerta o working post, e a resposta chega por edit — e o teste de exaustão passa a ter 5 sends: 4 tentativas do working + o post da resposta), `telegram_render_test.go` (RendersHTML, PlainFallbackOnUnparsable — agora com erro no edit também — e OtherErrorNoRetry), `telegram_files_test.go` (foto) e `telegram_threads_test.go` (dois chats). Fake atualizado: `fakeTelegramCall` agora atende `deleteMessage` e aceita `editErrs`. Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** em `daemon.New`, no bloco do turn wiring (onde `TurnRunner`/`TurnRunnerToThread` são ligados): `d.connectors.Messaging.TurnInterrupt = func(ctx context.Context, agentID string) bool { return d.turns.Interrupt(agentID) }`. Nenhuma outra mudança no daemon. **Não feito (follow-up):** cancelar entregas enfileiradas no stop (o Bun cancela a entrega na fila do link; o Go só interrompe o turno em execução — precisa de uma seam de cancelamento na fila do turn driver); nota privada "onlyRequester" para toque de usuário errado (precisa de caminho de mensagem privada ao ator); updates de progresso no status post durante o turno (o runner não transmite progresso ao transport); pular o working post para quiet ends/teammate requests (não há esses conceitos no transport do Go); drivers de ingress Slack/Discord; download dos arquivos de replies/mensagens anteriores.

PERGUNTAS ao orquestrador: (1) O stop deve cancelar também a entrega enfileirada (ainda não iniciada) do autor, como o Bun faz — ou só o turno em execução basta (o Go hoje só interrompe o turno no ar)? (2) Próxima lane: drivers Slack/Discord, download dos arquivos de replies/mensagens anteriores, ou nota privada "onlyRequester"?

2026-12-09 — Drivers de ingress Slack/Discord (P3 item 4, Conectores #14): o `IssueSlackRoute`/`IssueDiscordRoute` do account client ganha consumidor — um socket Signal só passa a servir as três plataformas, como o Bun (lane `deivinho/go-p2-slack-discord-ingress`, base `ab39073`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/main/signal-ingress.ts` — `#issueOpening` (:770-857): o hello carrega `slackRoute` + `discordRoute` + `telegramRoute` (+ webhook/github); slack e discord são rotas **obrigatórias** (`requiredRoute`, :129-133 — uma falha derruba a abertura inteira e o ingress espera e retenta), só o telegram é opcional (falha → `telegramMissing` + retry em background via `ingress-routes`); não existe capability de servidor para Slack/Discord (só `TELEGRAM_CAPABILITY` em `telegram-route.ts:7` e `INGRESS_ROUTES_CAPABILITY` em `messages.ts:31`) — o ticket da rota no hello é o que habilita as deliveries. `#dispatch` (:944-1116): `slack-delivery {requestId, teamId, kind: events|interactivity, retryNum, retryReason, bodyBase64}` → `handler(teamId, {platform: "slack", kind, retryNum, body, queued})` retorna `IngressAnswer {status: 200|400|401|404|503, contentType?, body?}` e o ingress responde `slack-delivery-result {requestId, status, contentType?, body?}` (corpo só quando há contentType e cabe em `SLACK_DELIVERY_RESPONSE_BYTES_LIMIT = 4 KiB`, `messages.ts:41`; sem handler → 503; com `queued` não responde); `discord-session {token, guilds}` → sessão `{token, url}` com `url = discordApiUrl(signalUrl)` (mesma origem, `DISCORD_API_PATH = "/v1/discord/api"`, `discord-route.ts:7`) e guilds notificadas aos listeners; `discord-delivery {guildId, delivery}` → `handler(guildId, {platform: "discord", delivery, queued})`, sem resposta de volta; `discord()` (:555-613): espera a sessão até `DISCORD_SESSION_WAIT_MS = 15_000`, então POST JSON (ou multipart com arquivo) na URL da sessão com `Authorization: Bearer <token>`, timeout `DISCORD_CALL_TIMEOUT_MS = 60_000`, redirect proibido, `unknown_guild` remove a guild da lista. Decode em `packages/contracts/src/signal-protocol/decode.ts:113-165` (`slack-delivery`: `deliveryBody(bodyBase64, SLACK_DELIVERY_BODY_BYTES_LIMIT = 512 KiB)`; `discord-session`: `guildList` com cap `DISCORD_ROUTE_GUILDS_LIMIT = 32`; `discord-delivery`: `decodeDiscordDelivery` em `discord-api.ts:319` — kinds `message`/`interaction`/`removed`). `src/backend/messaging/messaging-service.ts:860` (`deliver`): sem connection → 404, desabilitada → 200, sem transport com `deliver` → 503; `slack/slack-events-transport.ts` (`SlackEventsTransport`: `acquire("slack")` no start, `onLinkedRoutes("slack")`, interactivity parseada de `payload` url-encoded, `event_callback` com `api_app_id` checado) e `discord/discord-transport.ts` (`DiscordTransport.deliver`: `message` → turno, `interaction` → ação de botão, `removed` → desconecta).

Implementado: `go/internal/ingress/protocol.go` — `SlackDelivery`/`SlackAnswer`/`DiscordDelivery`, `helloRoutes {Telegram, Slack, Discord}` no hello, `slackDeliveryResultMessage` (corpo só com contentType e ≤ 4 KiB), `discordAPIURL` (mesma origem + `/v1/discord/api`), decode de `slack-delivery` (kind events|interactivity, retryNum null|int ≥ 0, corpo base64 ≤ 512 KiB), `discord-session` (token + guilds ≤ 32) e `discord-delivery` (kind message|interaction|removed, delivery crua preservada); `go/internal/ingress/ingress.go` — `Account` ganha `IssueSlackRoute`/`IssueDiscordRoute`; `open()` emite as rotas slack+discord antes do socket (**obrigatórias**: falha derruba a abertura e o run loop retenta com backoff, como o Bun; telegram segue opcional); `SlackAvailable()` (online + rota slack no hello — sem capability, por design) e `DiscordAvailable()` (online + rota discord + sessão viva); `LinkedTeams()`/`DiscordGuilds()`; `OnSlackDelivery func(SlackDelivery) SlackAnswer` (resposta enviada como `slack-delivery-result` logo após o handler — nil → 503, status fora de 200/400/401/404/503 vira 503); `OnDiscordDelivery func(DiscordDelivery)` (sem resposta); `DiscordCall(ctx, request)` (espera a sessão até 15 s, POST JSON na URL da sessão com Bearer, timeout 60 s, erro `http_<status>` fora de 2xx, resposta tem que ser JSON válido); sessão/guilds limpas quando o socket cai (Bun limpa `#discordSession`/`#discordGuilds` no close); `go/internal/connectors/slack_discord_deliveries.go` (novo) — seams `SlackReady`/`DiscordReady`/`DiscordCall` no Registry, `HandleSlackDelivery` (404 time desconhecido, 200 conexão desabilitada, 503 sem transport — paridade com o `deliver` do Bun) e `HandleDiscordDelivery` (só registra; sem transport ainda), registros limitados aos últimos 10 sem corpos; `connectors/doc.go` documenta o fluxo e o que falta. **Desvios deliberados, documentados:** o decode de `discord-delivery` valida só o envelope + kind (o Bun valida a delivery inteira via `decodeDiscordDelivery` — a validação profunda fica para o transport, que vai parsear o corpo); `DiscordCall` é só JSON (o Bun aceita upload multipart com arquivo — fica para o transport, quando precisar enviar arquivo); o handler de Slack roda síncrono no read loop e tem que ser rápido (só lookup + registro hoje; o transport futuro precisa manter o caminho da resposta rápido ou tirar o turno do loop); sem as chamadas do daemon, o comportamento em produção é inalterado (sem handlers → slack 503, discord descartado; o telegram segue como antes).

Testes herméticos: `ingress/slack_discord_test.go` (hello com as três rotas; `SlackAvailable` true após ready, `DiscordAvailable` false sem sessão e true após `discord-session`; slack-delivery → handler chamado + `slack-delivery-result` 200 com corpo no fake, team no `LinkedTeams`; sem handler → 503 sem corpo; corpo de resposta > 4 KiB descartado, status mantido; `discord-session` → `DiscordCall` POST no fake com `Bearer` + JSON certo; `DiscordCall` sem sessão + ctx cancelado → erro; discord-delivery roteada com kind; decode das três mensagens — kind desconhecido, retryNum negativo/string, base64 inválido, guilds > 32, delivery sem kind; falha na rota slack ou discord → socket nunca abre, 0 conexões); `ingress/ingress_test.go` (fakeAccount com `IssueSlackRoute`/`IssueDiscordRoute` + contadores e injeção de erro; fakeSignal grava `slack-delivery-result` e serve POST `/v1/discord/api`); `connectors/slack_discord_deliveries_test.go` (404/200/503 do Slack; registro limitado a 10; Discord registrado para guild desconhecida, desabilitada e conhecida). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** em `daemon.New`, no bloco do ingress (onde `TelegramReady`/`TelegramCall` são ligados): `svc.Messaging.SlackReady = ing.SlackAvailable`, `svc.Messaging.DiscordReady = ing.DiscordAvailable`, `svc.Messaging.DiscordCall = ing.DiscordCall`, `ing.OnSlackDelivery = func(d ingress.SlackDelivery) ingress.SlackAnswer { return svc.Messaging.HandleSlackDelivery(context.Background(), d) }` (síncrono no read loop — o handler hoje é só lookup + registro, rápido) e `ing.OnDiscordDelivery = func(d ingress.DiscordDelivery) { go svc.Messaging.HandleDiscordDelivery(context.Background(), d) }` (goroutine, como o Telegram — sem resposta a enviar). Nenhuma outra mudança no daemon. **Não feito (follow-up):** transport Slack (parse de events/interactivity, checagem do app id, turnos, resposta via Slack Web API com o token selado, resposta de interactivity no corpo do delivery-result ≤ 4 KiB); transport Discord (parse de `DiscordDelivery`, turnos, resposta via `DiscordCall`, interações de botão por `DISCORD_CUSTOM_ID_PREFIX`, download de anexos — o relay não tem download de arquivo Discord); upload multipart no `DiscordCall` (arquivos); validação profunda de `discord-delivery` no decode (hoje só envelope + kind).

PERGUNTAS ao orquestrador: (1) O Slack/Discord tem transporte de resposta no Go ou só o registro da delivery? — **Só o registro nesta lane**: a delivery chega ao registry e é roteada para a conexão certa (404/200/503 no Slack, registro no Discord), mas nenhum turno roda ainda — o transport de cada plataforma é a próxima lane. (2) O `DiscordCall` deve aceitar upload multipart com arquivo já, ou só quando o transport Discord precisar enviar arquivo? (3) Próxima lane: transport Slack, transport Discord, ou download dos arquivos de replies/mensagens anteriores do Telegram?

2026-12-09 — Transport Slack (P3 item 4, Conectores #14): a delivery do Slack deixa de ser só registrada e passa a rodar um turno e postar a resposta no canal (lane `deivinho/go-p2-slack-transport`, base `eaacec9`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/backend/messaging/slack/slack-events-transport.ts` (`SlackEventsTransport.deliver`, :38-145): interactivity parseada de `payload` url-encoded, checagem de `api_app_id` (:67-75, 404 quando difere do app conhecido); `event_callback` só (:100-101); `dedup event_id` (cap 2.000, :102-113); `app_uninstalled`/`tokens_revoked` → invalid_token (:114-126); `channel_created` → placeCreated (:127-136); `message` → `slackInboundMessage` (:139). `src/backend/messaging/slack/slack-events.ts` (`slackInboundMessage`, :52-157): app_mention em canal + message em DM aceitos; message em canal sem menção descartada; thread reply (`thread_ts` sem menção ao bot) é dropped salvo `openbot-thread <id>` (link); subtype ignorado salvo `file_share` (anexos viram `fileId`); bot_id/bot próprio/time diferente descartados; `plainText` (:19-50) converte `<@U>`/`<#C|name>`/`<!here>`/links/escapes (menção ao bot some, outras viram `@U123`). `slack-driver.ts` (`SlackAdapter`, :1-449): `chat.postMessage`/`chat.update`/`chat.delete`/`chat.postEphemeral`/`reactions.add|remove` via `SlackWebApi`; `postAnswer` (:193-215) corta mrkdwn em 3.900 com `replaceMessageId` (edit-or-delete-and-repost); reações received "eyes"/done "white_check_mark"/failed "x"/stopped "black_square_for_stop" (`reactions`, :28-31); `files.getUploadURLExternal` para upload. `slack-render.ts` (`slackMrkdwn` + `slackChunks` = `chunkMarkdown` a 3.900, :33-38). `slack-web-api.ts` (form POST, envelope, 429 retry ≤ 3). `messaging-service.ts` `#activity` (:2015-2080) — working post com Stop + `#deliverFinal` edita o working na resposta — e `#receive` (:2150) — Slack sem agente usa o texto genérico `status.messaging.noAgent` ("No agent can answer here yet. Add the Slack Orchestrator in OpenBot."). O transporte do Telegram (`011128d` + renderer + working + approvals) é o modelo estrutural. Outbound vai direto a `https://slack.com` (origem default do `SlackWebApi`); só a delivery de entrada vem pelo relay.

Implementado: `go/internal/connectors/slack_events.go` (novo) — `slackInboundMessage` (paridade com o Bun: app_mention, DM, file_share, thread reply com requiresLink, descarte de bot/time errado/menção em thread) + `slackPlainText` (menções, canais, subteams, links, mailto, escapes) + `slackInboundAction` (block_actions: `openbot_accept`/`openbot_decline`/`openbot_stop`, app id checado, thread_ts do message); `go/internal/connectors/slack_render.go` (novo) — `slackMrkdwn` (fence-aware, heading/bullet/quote/bold/italic/strike/links, `&`/`>` escapados, pings `<@U>` só quando o chunk menciona um usuário) + `slackChunks` (3.900 unidades UTF-16, reusa `telegramChunks`); `go/internal/connectors/slack_driver.go` (novo) — `SlackDriver` sobre o `SlackWebAPI.Call` existente: `Post`/`PostButtons` (working com Stop, `channel`+`thread_ts`), `PostAnswer` (edit do working, fallback delete+post quando o edit falha, chunks mrkdwn), `Edit`/`Remove`/`PostPrivate` (`chat.postEphemeral` para a nota onlyRequester/hostOnly), `React` (eyes/done/failed/stopped, `already_reacted` engolido), `PostFile` (upload externo, 50 MiB, sem retorno de URL — follow-up); `go/internal/connectors/slack_transport.go` (novo) — `receiveSlackMessage` (resolve conexão → working post + Stop → turno na thread do canal via `TurnRunnerToThread`/`MessagingThreads` com fallback para `TurnRunner` → settle: busy remove + texto de busy, interrompido vira "Stopped.", erro reage failed, vazio remove, resposta edita o working ou posta novo quando o primeiro chunk menciona um usuário; sem agente posta o texto noAgent; sem driver, o turno roda sem postar), `handleSlackAction` (approval/stop fora do read loop: approval resolve síncrono no ACP + edit do card em goroutine, stop em goroutine; usuário errado → nota privada via postEphemeral — o que o Telegram não tem), `slackDriverFor` (driver por conexão a partir do token selado); `go/internal/connectors/slack_api.go` — `SlackWebAPI.Call` genérico (form POST, envelope, 429 retry ≤ 3 com `Retry-After`, token nunca em erro/log) e `RevokeToken` reescrito sobre ele (mesmo wire: POST `/api/auth.revoke`, Bearer, corpo vazio, `*SlackAPIError`, teste inalterado); `go/internal/connectors/slack_discord_deliveries.go` — `HandleSlackDelivery` reescrito: parse/rota/resposta rápida (404 time, 200 desabilitada, 400 corpo ruim, 404 app errado, 200 entregue) e o turno roda em goroutine fora do read loop; interactivity responde rápido e resolve em goroutine (approval ACP síncrono + edit em goroutine, stop em goroutine); `go/internal/connectors/messaging.go` — campos novos no Registry (`slackAppIDs`, `slackTurnOrigins`, `slackStops`, `slackSeen`/`slackSeenOrder`), app id guardado em `Load` e `completeGrant`, driver registrado em `Load`/`completeGrant`, app id apagado em `Disconnect`; `go/internal/connectors/telegram_approvals.go` — o registry de aprovações é compartilhado: entrada ganha `platform` + `channelID`, `registerPendingApproval` generalizado, `HandlePendingApproval` tenta Telegram e depois Slack (`postSlackApprovalCard` com os botões `openbot_accept`/`openbot_decline`), `telegramApprovalAllowedUser` como peek; `connectors/doc.go` atualizado. **Desvios deliberados, documentados:** o download de arquivo do Slack é follow-up (nomes viajam como texto quando não há texto, como no Telegram antes do download); menções a workflows não rodam (não há produtor de workflows); o bot id (`B...`) é desconhecido no Go (o grant não carrega bot id; o Bun aprende via `bots.info`) — mensagens endereçando o bot pelo bot id não chegam ao agente, `@`-menções via `app_mention` funcionam; a checagem de app id é pulada quando o workspace não tem app id conhecido (gap documentado); o `TurnInterrupt` pode bloquear até 10 s (`InterruptWait`), então o stop roda em goroutine fora do read loop; a resposta de interactivity não usa o corpo do delivery-result (o Bun também não responde interactivity por ali — a resposta é o edit do card); `PostFile` não devolve a URL do arquivo (o `files.getUploadURLExternal` do Bun retorna `file_id`/`upload_url`, aqui só o upload é feito).

Testes herméticos: `connectors/slack_events_test.go` (app_mention com menção removida, DM, canal sem menção descartado, thread reply com requiresLink, thread reply mencionando o bot descartado, bot/time errado descartados, file_share com 1 arquivo válido, `slackPlainText` 11 casos + menção ao bot id); `connectors/slack_render_test.go` (bold/italic/strike/links/code/heading/bullet/quote/escapes, fence preservado, pings só com userMentions, chunks 3.900 com hard-split); `connectors/slack_transport_test.go` (mensagem DM → turno roda com agent-1/"hi", working com Stop + edit da resposta + reações eyes/done; sem agente → texto noAgent, sem turno; mesmo event_id 2x → 1 turno; app errado → 404; tokens_revoked → invalid_token; tap accept → responder chamado com "accept" + card editado com "Approved by"; tap stop → `TurnInterrupt` chamado; `PostAnswer` edita o working e limpa os botões; falha no edit → delete + post novo; `already_reacted` engolido). `connectors/slack_discord_deliveries_test.go` atualizado: conhecido + habilitado agora é 200 (antes 503 sem transport) e corpo ruim é 400. Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma chamada nova é esperada — o transporte é alcançado pelo `HandleSlackDelivery` já ligado (`ing.OnSlackDelivery`); `TurnRunner`/`TurnRunnerToThread`/`MessagingThreads`/`TurnInterrupt` já estão ligados pelo daemon (seams do Telegram). Confirmar no merge que `d.connectors.Messaging.TurnInterrupt` está ligado (seam do post working do Telegram). Nenhuma outra mudança no daemon. **Não feito (follow-up):** download de arquivos do Slack (`files.getUploadURLExternal`/`url_private_download` com o token do bot — o relay não tem download de arquivo Slack); `bots.info` para aprender o bot id e o app id no link (hoje o grant não carrega bot id e a checagem de app id é pulada sem app id conhecido); menções a workflows; transport Discord (deliveries só registradas); `PostFile` devolver a URL do arquivo; cancelar entregas enfileiradas no stop (o Bun cancela a entrega na fila do link; o Go só interrompe o turno em execução — mesma pendência do Telegram).

PERGUNTAS ao orquestrador: (1) O download de arquivo do Slack deve passar pelo relay do Signal (como o Telegram) ou ir direto à `files.slack.com` com o token do bot? (2) O `bots.info` deve rodar no link/complete para aprender bot id e app id, ou a checagem de app id pulada sem app id conhecido é aceitável? (3) Próxima lane: transport Discord, download de arquivos do Slack, ou download dos arquivos de replies/mensagens anteriores do Telegram?

2026-12-09 — Transport Discord (P3 item 4, Conectores #14): a delivery do Discord deixa de ser só registrada e passa a rodar um turno e postar a resposta na guild (lane `deivinho/go-p2-discord-transport`, base `1e91cfa`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/backend/messaging/discord/discord-transport.ts` (`DiscordTransport.deliver`, :1-99): sem sink → 503, plataforma errada → 400; `removed` → `sink.state("invalid_token")`; `interaction` → dedup `interaction:<id>`, `discordInboundAction`, `sink.action`; `message` → dedup `message:<id>` (cap 2.000), `sink.message(discordInboundMessage(...))`. `src/backend/messaging/discord/discord-events.ts` (`discordInboundMessage`, :1-120): `threadKey = reply?.authorIsBot ? (reply.rootId ?? reply.messageId) : message.id`; `dedupKey = channelId:id`; `isDirect: false` sempre; `requiresLink: false`; texto = `discordPlainText` (`<@!id>`→`@id`, `<@&id>`→`@role:id`, `<#id>`→`#id`, emoji customizado→`:name:`); arquivos = attachments + quote attachments; quote via `discordContextText`; `discordInboundAction` (:121-170): customId tem que começar com `DISCORD_CUSTOM_ID_PREFIX = "openbot:"`, split `<action>:<token>`, ações accept/decline/stop, parte extra → null; `discordCustomId(action, token)` = `openbot:<action>:<token>`. `src/backend/messaging/discord/discord-driver.ts` (`DiscordAdapter`, :1-700): `CHUNK_CHARACTERS = DISCORD_MESSAGE_TEXT_LIMIT - 40 = 1_960`; `clip` a 2.000 unidades UTF-16 com "…"; `post` = op `createMessage` (content, replyTo, buttons, embeds); `edit` = `editMessage`; `react` op com emoji + on; `postPrivate` = op `interactionReply` com interactionId + content (só quando há replyHandle); `postAnswer` (:190-215) corta o markdown, edita o replaceMessageId ou posta novo, falha no edit → deleteMessage + post novo; reações received 👀 / done ✅ / failed ❌ / stopped ⏹️; `#call` retenta `rate_limited` até 3 vezes, espera = retryAfterMs ?? 1.000, máx 60.000 ms, avisa quando > 5.000 ms. `packages/contracts/src/signal-protocol/discord-api.ts`: `DiscordApiRequest` (createMessage, editMessage com `buttons: DiscordButton[]`, deleteMessage, react, listMessages, member, channel, listChannels, listRoles, interactionReply, upload); corpo de erro `{error: {code, retryAfterMs?}}`, códigos `DISCORD_API_ERROR_CODES` (unauthorized/invalid_request/unknown_guild/forbidden/not_found/rate_limited/discord_failed/unavailable), `decodeDiscordApiError` (:385-393 — code tem que estar na lista, retryAfterMs só vale quando é número ≥ 0). `src/backend/messaging/messaging-service.ts` `#receive` (:2150, agnóstico a plataforma; `#authorAllowed` só checa roles permitidas, vazio = todos permitidos; o Discord não tem gate de menção — o relay filtra), `#activity` (:2015-2080, working post com botão Stop, progress reedita mantendo o botão, final via `finalPost`), `#approval` (:2082-2148, botões accept estilo primary / decline estilo danger), `#action` (:2373-2420, stop: token desconhecido/outra conexão → retorno silencioso, usuário errado → `postPrivate` com `onlyRequester` nomeando `adapter.mention(authorId)`; approval: token desconhecido/outra conexão → edit do card com `requestInactive`, usuário errado → `postPrivate` com `onlyRequester` ou `hostOnly`, resolvido → edit do card com approvedBy/deniedBy). Textos em inglês em `packages/i18n/src/messages/en/status/messaging.ts` (working "Working on it…", stopped "Stopped.", stop "Stop", approve "Approve", deny "Deny", busy "Too many requests are waiting. Try again later.", failed "OpenBot could not finish this request. The OpenBot host has the details.", noAnswer "OpenBot finished without a written answer.", discordNoAgent "No agent can answer here yet. Add the Discord Orchestrator in OpenBot.", approvedBy "Approved by {user}.", deniedBy "Denied by {user}.", requestInactive "This request is no longer active.", onlyRequester "Only {user} can do this. The OpenBot host can also answer.", hostOnly "Only the OpenBot host can answer this request."). O transporte do Slack (`1e91cfa`) é o modelo estrutural. O Discord renderiza markdown nativamente, então não há render mrkdwn/HTML como Slack/Telegram.

Implementado: `go/internal/connectors/discord_events.go` (novo) — `discordInboundMessage` (threadKey via reply-to-bot com rootId, dedupKey `channelId:id`, isDirect/requiresLink sempre false, roles, attachments) + `discordPlainText` (menções/roles/canais/emoji, na ordem do Bun) + `discordMentionIDs` (só `<@id>`/`<@!id>`, dedup, roles fora) + `discordInboundAction` (prefixo `openbot:`, exatamente `<ação>:<token>`, ações accept/decline/stop) + `discordCustomID`; `go/internal/connectors/discord_driver.go` (novo) — `DiscordDriver` sobre `DiscordCall`: `Post`/`PostButtons` (createMessage, markdown como está, replyTo null quando vazio, buttons como uma action row — lista vazia manda `[]`, nunca uma row sem botões, que o Discord rejeita), `Edit`/`EditButtons` (editMessage com `buttons: []` para limpar), `Remove`, `React` (👀/✅/❌/⏹️), `PostPrivate` (interactionReply, nada sem interaction id), `PostAnswer` (chunks a 1.960 via o chunker fence-aware do Telegram, edit do working com fallback delete+post), `clip` a 2.000 unidades com "…", retry de `rate_limited` até 3 vezes com espera `min(max(retryAfterMs, 1000), 60000)` ms e log quando > 5 s, `Platform()`/`Send()`/`Connection()` (botUserId = app id, como o `#identify` do Bun) para a interface `Driver` do registry; `go/internal/connectors/discord_transport.go` (novo) — `receiveDiscordMessage` (dedup antes do turno, reação received, thread do canal via `MessagingThreads` com fallback para `TurnRunner`, working post com Stop, settle: busy remove + texto de busy, interrompido vira "Stopped.", erro reage failed, vazio remove, resposta edita o working ou posta novo; sem agente posta o texto discordNoAgent; nomes de arquivos viajam como texto quando não há texto), `handleDiscordAction` (approval resolve síncrono no ACP + edit do card em goroutine, stop em goroutine), `resolveDiscordApproval` (registry compartilhado via `telegramResolveApproval`: token desconhecido/estrangeiro → edit do card com o texto inativo, como o Bun; usuário errado → nota privada via interactionReply; resolvido → `ApprovalResponder` ou `entry.request.Respond`, outcome "Approved by <@id>." / "Denied by <@id>." com menção Discord), `resolveDiscordStop` (token desconhecido/estrangeiro → descarte silencioso; usuário errado → nota privada; autor → `TurnInterrupt`), `discordRegisterStop`/`discordResolveStop`/`discordStopAuthor` (peek do autor para a nota — o resolve devolve entry nil no erro), `postDiscordApprovalCard` (mesmo texto do card do Telegram, postado como markdown Discord, botões primary/danger com os tokens do registry), `discordDriverFor`/`discordDriverForLocked` (app id via `discordAppIDs`); `go/internal/connectors/slack_discord_deliveries.go` — `HandleDiscordDelivery` reescrito: roteia por kind (message → parse + dedup `message:<id>` + turno em goroutine; interaction → parse + dedup `interaction:<id>` + resolve; removed → `invalid_token`; kind desconhecido/corpo ruim → log e descarte; guild desconhecida/desabilitada → descarte, registro limitado a 10 mantido); `go/internal/connectors/messaging.go` — campos novos no Registry (`discordAppIDs`, `discordTurnOrigins`, `discordStops`, `discordSeen`/`discordSeenOrder`), app id guardado em `completeGrant` e driver registrado lá (como o Slack, para o `Registry.Send`), doc do `DiscordCall` atualizado (não é mais "futuro"); `go/internal/connectors/telegram_approvals.go` — `HandlePendingApproval` tenta Telegram, Slack e depois Discord (`postDiscordApprovalCard`), comentário de `telegramPendingApproval` cobre os três; `go/internal/ingress/ingress.go` — `DiscordAPIError{Op, Code, RetryAfterMs}` (Bun `decodeDiscordApiError`: code na lista, retryAfterMs só número ≥ 0 via `UseNumber`, op lido best-effort do request) e o `DiscordCall` a devolve em não-2xx com corpo decodificável, caindo para o `http_<status>` de antes quando não decodifica; `connectors/doc.go` atualizado. **Desvios deliberados, documentados:** o texto do turno não carrega quote nem histórico (o `adapter.history` do Bun não tem produtor no Go — mesmo gap do Telegram/Slack; o reply só define o threadKey); o stop interrompe só o turno em execução (o Bun cancela também a entrega enfileirada — mesma pendência do Telegram/Slack); o working post é editado na resposta mesmo quando o primeiro chunk menciona um usuário (o Bun posta novo nesse caso; o Telegram espelha o Bun, o Slack edita como aqui); `unknown_guild` não remove a guild da lista do ingress (o Bun remove em `#setDiscordGuilds` — a lista é atualizada no reconnect; follow-up); sem `DiscordCall` ligado, o driver falha honestamente (nunca nil-deref). **Bug encontrado fora desta lane (não corrigido aqui):** `resolveSlackStop` em `slack_transport.go` dereferencia `entry.authorID` no ramo de usuário errado, mas `slackResolveStop` devolve entry nil nesse erro — um tap de Stop por outro usuário dá panic (nil deref) numa goroutine, o que derruba o host. O `telegramResolveStop` tem o mesmo formato de retorno; verificar se o resolve do Telegram tem o mesmo deref. O Discord não copia o padrão: usa `discordStopAuthor` (peek sob lock).

Testes herméticos: `connectors/discord_events_test.go` (plain text 10 casos, mention ids, custom id, parse de mensagem com menções/roles/anexo, threadKey via reply-to-bot com/sem rootId e reply a outro usuário, inválidos, mensagem só-anexo, parse de ação accept/decline/stop + 8 inválidos); `connectors/discord_driver_test.go` (Post com markdown intacto + replyTo null + buttons [], replyTo com id, PostButtons com a action row e estilos 1/4/2 + custom ids, Edit limpa os botões, Remove/React/PostPrivate + reação desconhecida + PostPrivate sem handle não chama, PostAnswer edita o working e posta o segundo chunk com replyTo, falha no edit → delete + post novo, clip a 2.000 com "…", retry de rate_limited com espera 3 s, clamp da espera em 1 s + 4 tentativas, sem retry em forbidden, sem call → erro, `Send`/`Platform`/`Connection` da interface Driver); `connectors/discord_transport_test.go` (mensagem → turno na thread com texto sem menção + título do link "Guild · hello @123" + working com Stop + edit da resposta + reações 👀/✅; dedup da mesma mensagem; sem orquestrador → texto noAgent; sem runner → descarte; anexo sem texto → fallback de nomes; busy → working removido + texto de busy + ❌; interrompido → "Stopped." + ⏹️; card de aprovação via `HandlePendingApproval` com botões primary/danger + tap accept do autor → responder chamado + card editado com "Approved by <@u1>."; tap de outro usuário → interactionReply com onlyRequester e sem resposta; token desconhecido → edit com o texto inativo; tap stop do autor → `TurnInterrupt` chamado, segundo tap não acha nada, tap de outro usuário → nota privada sem interrupt; removed → invalid_token; guild desconhecida/kind desconhecido → descarte; card sem origin → nada postado); `ingress/slack_discord_test.go` (`DiscordAPIError` com code + retryAfterMs 2500 + op; fallback para `http_500` com code estranho e corpo não-JSON; retryAfterMs string ignorado) + `ingress/ingress_test.go` (fake ganha `discordBody` para o corpo de erro). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — verificado no `daemon.go` que já estão ligadas: `svc.Messaging.DiscordReady = ing.DiscordAvailable`, `svc.Messaging.DiscordCall = ing.DiscordCall`, `ing.OnDiscordDelivery` em goroutine, `MessagingThreads`, `TurnRunnerToThread` e `TurnInterrupt`. O transporte é alcançado pelo `HandleDiscordDelivery` já ligado. **Não feito (follow-up):** download de anexos do Discord (o relay não tem download de arquivo Discord; o Bun busca a URL do CDN direto — hosts confiáveis `cdn.discordapp.com`/`media.discordapp.net`); upload multipart no `DiscordCall` (o Bun aceita; o driver só manda JSON hoje); validação profunda de `discord-delivery` no decode (hoje só envelope + kind, como o Slack); contexto de quote/histórico no texto do turno (o `adapter.history` do Bun não tem produtor no Go); `unknown_guild` removendo a guild da lista do ingress; persistir a conexão Discord no `Load` (o grant não salva registro selado, então um restart derruba a guild e o app id até o grant ser refeito — gap pré-existente da lane de connect, não desta); cancelar entregas enfileiradas no stop (mesma pendência do Telegram/Slack).

PERGUNTAS ao orquestrador: (1) O stop deve cancelar também a entrega enfileirada (ainda não iniciada) do autor, como o Bun faz — ou só o turno em execução basta (o Go hoje só interrompe o turno no ar)? (2) O upload multipart no `DiscordCall` entra agora, ou só quando o transport Discord precisar enviar um arquivo? (3) Próxima lane: download de arquivos do Slack, download dos arquivos de replies/mensagens anteriores do Telegram, ou download de anexos do Discord?

2026-12-09 — Download de arquivos do Slack (P2, Conectores #14): o agente passa a receber o arquivo de verdade — hoje só o nome viajava como texto quando a mensagem não tinha texto. Lane `deivinho/go-p2-slack-files`, base `c4f57ab`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): o download do Slack é **direto a `files.slack.com` com o token do bot, NÃO pelo relay do Signal** — `src/backend/messaging/slack/slack-web-api.ts` (`SlackWebApi.download`, :157-228): `fetch(url_private_download, {headers: {Authorization: "Bearer <bot token>"}})` com o base da origem (`files.slack.com` por padrão); o trust check (`#trusted`, :12-45): origem default só aceita https `slack.com`/`*.slack.com`; origem customizada só aceita essa mesma origem; redirects seguidos manualmente, máx 3 (`REDIRECT_LIMIT = 3`), cada hop re-checa o trust; sem Location ou 4º redirect → erro `redirect`; não-2xx → `http_<status>`; content-length ou bytes streamados acima de `maxBytes` → `too_large`; arquivo escrito 0600 e removido em qualquer erro; **sem retry de 429** (o retry vive só no caminho de chamadas de API); **sem timeout explícito** no Bun (`slackRequest` usa fetch com AbortController só para cleanup). O caminho de chamada é `slack-driver.ts` :393-394 (`download(url, dest, maxBytes)` delega para o `slack-web-api.download`). O limite vem de `messaging-service.ts` `#download` (`ATTACHMENT_LIMITS.fileBytes = 100 MiB`, `totalBytes = 250 MiB`, `INPUT_LIMITS.attachments = 10`, `packages/contracts/src/input-limits.ts` :109 e :70); o Bun checa o tamanho declarado **antes** de baixar (`file.size > maxBytes → skip "too_large"`) e o total acumulado antes de cada arquivo (`total + file.size > totalBytes → skip "too_large"`); `Bun.file(filePath)` em temp dir, guardado com `saveAttachment(fileName, mimeType, file)` → draft id, e as drafts vão para o turno. A falha no download vira skip com as razões do Bun (`too_large`, `download_failed`, `invalid`, `more_than_10_files`) e o texto do turno ganha a nota `(Files that did not arrive: <name> (<reason>))` (`packages/i18n/src/messages/en/status/messaging.ts`, `slack-files.ts` :47-88). **Diferença do Telegram:** o texto do turno do Slack no Bun **não** tem o fallback de nomes de arquivo (`slackInboundMessage.text` é só `plainText(event.text)`; `named = withMentionNames(message.text, mentioned)`); o fallback `(Attached files: ...)` do Go é comportamento pré-existente desta lane, mantido — o turno do Slack agora carrega o anexo de verdade e o nome só como texto quando não há texto.

Implementado: `go/internal/connectors/slack_api.go` — `SlackWebAPI.Download(ctx, token, url, dest, maxBytes)` com sentinela `ErrSlackFileTooLarge` e campo `downloadClient` (sem timeout total; cai para `httpClient` quando nil): confiança de URL (`slackDownloadURL` — mesma regra do Bun: default https slack.com/`*.slack.com`, custom só a origem base; erro `untrusted_file_url`, nada é buscado), redirects manuais máx 3 com re-trust por hop (`redirect`), não-2xx → `http_<status>`, cap por content-length e por bytes streamados (`ErrSlackFileTooLarge`, dest removido), arquivo 0600, `Authorization: Bearer` (token nunca em erro/log); `go/internal/connectors/slack_files.go` (novo) — `slackDownloadFiles`/`slackDownloadOneFile` espelhando o padrão do Telegram (`telegram_files.go`): cap 100 MiB/arquivo, 250 MiB total, 10 arquivos, checagem do tamanho declarado antes do download, temp file → `SaveAttachment` → draft id, razões de skip do Bun (`too_large`, `download_failed`, `invalid`, `more than 10 files`); `go/internal/connectors/telegram_files.go` — `telegramSkippedFile` → `missingFile` e `telegramMissingFilesNote` → `missingFilesNote` (o helper é compartilhado pelos dois transports); `go/internal/connectors/slack_transport.go` — `receiveSlackMessage` baixa os arquivos da mensagem **depois** da reação received e **antes** de resolver a thread, anexa a nota de arquivos ausentes ao texto e passa os draft ids para os dois runners (`TurnRunnerToThread` e `TurnRunner`); comentários obsoletos atualizados em `slack_events.go` (o Go agora baixa) e `slack_transport.go`/`connectors/doc.go`.

Testes herméticos: `connectors/slack_files_test.go` — `Download` unitário (ok com bytes + modo 0600 + header Bearer, untrusted: http, host estranho, subdomínio spoof, URL inválida — nada buscado; redirect relativo ok; loop de 4 redirects → `redirect`; redirect para host não confiável → `untrusted_file_url`; redirect sem Location → `redirect`; 404 → `http_404` com dest ausente; content-length acima do cap → `ErrSlackFileTooLarge` sem criar o arquivo; corpo chunked acima do cap → `ErrSlackFileTooLarge` com o arquivo parcial removido) + transporte (mensagem DM com arquivo sem texto → turno com o texto `(Attached files: report.pdf)` e 1 draft com os bytes baixados, download com o token do bot; arquivo com caption → texto + anexo; arquivo de 200 MiB declarado → só o nome, nota `(too large)`, nenhum download tentado; download com 500 → só o nome, nota de download falho; cap de 10 arquivos no helper; sem file store → só o nome, nenhum download; thread runner recebe os drafts e o runner legado não é chamado). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — `SlackAPI` e `Files` já estão ligados no daemon (`slackFiles` do Telegram compartilha os mesmos campos do Registry); o download é alcançado pelo `receiveSlackMessage` já ligado. **Não feito (follow-up):** download dos arquivos de replies/mensagens anteriores do Slack (o Bun baixa três grupos — mensagem própria, reply e mensagens anteriores da thread; o Go baixa só os da mensagem própria, como o Telegram hoje); download de anexos do Discord (o relay não tem download de arquivo Discord; o Bun busca a URL do CDN direto); `bots.info` para aprender o bot id e o app id no link (gap pré-existente da lane do transport Slack).

PERGUNTAS ao orquestrador: (1) O próximo download é o dos arquivos de replies/mensagens anteriores do Telegram, o dos anexos do Discord, ou o dos arquivos de replies/threads do Slack? (2) O `downloadClient` do Slack deve ter timeout próprio (o `RevokeToken` usa 10 s; o Bun não tem timeout explícito no download) — ou herdar o `httpClient` do daemon sem cap?

2026-12-09 — Download de anexos do Discord (P2, Conectores #14): o agente passa a receber o arquivo de verdade — hoje só o nome viajava como texto quando a mensagem não tinha texto. Lane `deivinho/go-p2-discord-files`, base `f58345c`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): o download do Discord é um **GET direto da URL assinada do CDN, sem Authorization e sem token** — `src/backend/messaging/discord/discord-driver.ts` (`DiscordAdapter.download`, :435-437): `downloadAttachment(file.url, destination, maxBytes)` → `withCdnBody(url, maxBytes, writeBody)` (:625-655): `fetch(current, {redirect: "manual"})` sem headers; trust check `trustedCdnUrl` (:588-595): só https com host em `CDN_HOSTS = {"cdn.discordapp.com", "media.discordapp.net"}` (:60); redirects seguidos manualmente, máx 3 (`REDIRECT_LIMIT = 3`, :59), cada hop re-checa o trust; sem Location ou 4º redirect → erro `redirect`; não-2xx → `http_<status>`; content-length acima de `maxBytes` → `too_large`; mais bytes streamados que `maxBytes` → `too_large`; arquivo escrito 0600 e removido em qualquer erro (`writeBody`, :681-703); **sem retry de 429** (o retry vive só no caminho de chamadas de API via `DiscordCall`) e **sem timeout explícito**. A URL vem do attachment (`discord-events.ts` :56-63, `inboundFile`: `url: attachment.url`, `size: attachment.size`); o limite vem de `messaging-service.ts` `#download` (`ATTACHMENT_LIMITS.fileBytes = 100 MiB`, `totalBytes = 250 MiB`, `INPUT_LIMITS.attachments = 10`, `packages/contracts/src/input-limits.ts` :109 e :70); o Bun checa o tamanho declarado **antes** de baixar e o total acumulado antes de cada arquivo; o arquivo é baixado para `downloadsRoot/<uuid>/<index>/<name>` e `saveAttachment` devolve o draft id; a falha vira skip (`too large`, `the download failed; the sender can send it again`) com a nota `(Files that did not arrive: <name> (<reason>))`. **Diferença do Telegram:** o relay NÃO tem download de arquivo Discord (só o Telegram tem `telegram/files`); **diferença do Slack:** o download do Discord não usa token — a URL do CDN já é assinada.

Implementado: `go/internal/connectors/discord_driver.go` — `DiscordDriver.Download(ctx, url, dest, maxBytes)` com sentinela `ErrDiscordFileTooLarge`, `discordDownloadRedirectLimit = 3`, `discordCDNHosts`, `discordDefaultDownloadClient` (sem timeout total; redirects manuais), campos `downloadClient`/`downloadBaseURL` (override de origem para testes, como o `baseURL` do Slack) e erros tipados `ingress.DiscordAPIError{Op: "download", Code: "untrusted_file_url"|"redirect"|"http_<status>"}`; `go/internal/connectors/discord_files.go` (novo) — `discordDownloadFiles`/`discordDownloadOneFile` espelhando o padrão do Slack (`slack_files.go`): cap 100 MiB/arquivo, 250 MiB total, 10 arquivos, checagem do tamanho declarado antes do download, temp file → `SaveAttachment` → draft id, razões de skip do Bun; sem file store o download é pulado (modo degradado, nomes só); `go/internal/connectors/messaging.go` — seams `DiscordDownloadClient`/`DiscordDownloadBaseURL` no Registry (nil/"", o daemon deixa unset, os defaults do driver valem); `go/internal/connectors/discord_transport.go` — `discordDriverForLocked` liga as seams no driver, `receiveDiscordMessage` baixa os arquivos da mensagem **depois** da reação received e **antes** de resolver a thread, anexa a nota de arquivos ausentes ao texto e passa os draft ids para os dois runners (`TurnRunnerToThread` e `TurnRunner`); comentário obsoleto atualizado em `doc.go` (o Go agora baixa).

Testes herméticos: `connectors/discord_files_test.go` — `Download` unitário (ok com bytes + modo 0600 + **sem** header Authorization; untrusted: http, host estranho, subdomínio spoof, URL inválida — nada buscado; redirect relativo ok; loop de 4 redirects → `redirect`; redirect para host não confiável → `untrusted_file_url`; redirect sem Location → `redirect`; 404 → `http_404` com dest ausente; content-length acima do cap → `ErrDiscordFileTooLarge` sem criar o arquivo; corpo chunked acima do cap → `ErrDiscordFileTooLarge` com o arquivo parcial removido) + transporte (mensagem com anexo sem texto → turno com o texto `(Attached files: report.pdf)` e 1 draft com os bytes baixados, download sem auth; anexo com caption → texto + anexo; anexo de 200 MiB declarado → só o nome, nota `(too large)`, nenhum download tentado; download com 500 → só o nome, nota de download falho; cap de 10 arquivos no helper; sem file store → só o nome, nenhum download; thread runner recebe os drafts). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — `Files` já está ligado no daemon e o download é alcançado pelo `receiveDiscordMessage` já ligado; as seams `DiscordDownloadClient`/`DiscordDownloadBaseURL` ficam nil/"" em produção (defaults do driver). **Não feito (follow-up):** download dos arquivos de replies/mensagens anteriores do Discord (o Bun baixa três grupos — mensagem própria, reply e mensagens anteriores da thread; o Go baixa só os da mensagem própria, como Telegram/Slack hoje); upload multipart no `DiscordCall` (só JSON hoje); validação profunda de `discord-delivery` no decode; contexto quote/histórico no texto do turno; `bots.info` para aprender bot id e app id no link (gap pré-existente).

PERGUNTAS ao orquestrador: (1) O download da URL do CDN precisa de alguma autenticação? — Respondido pelo Bun: **não** — a URL do attachment já é assinada e o fetch vai sem headers. (2) Que limite de tamanho? — Respondido: 100 MiB/arquivo e 250 MiB total (service), sem cap de relay. (3) Próxima lane: download dos arquivos de replies/mensagens anteriores do Telegram, do Slack, ou do Discord?

2026-12-09 — Download dos arquivos de replies/mensagens anteriores do Telegram (P3 item 4, Conectores #14): o Go baixava só os arquivos da própria mensagem; o Bun baixa três grupos no `#download` (lane `deivinho/go-p2-telegram-reply-files`, base `e039408`; write-only, sem build/test nesta lane — o coordenador verifica no merge).

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/backend/messaging/messaging-service.ts` — `#receive` (:1501-1513): `earlier = adapter.history(...)` só quando `!isDirect` (só em grupo, nunca em DM); `earlierFiles = [...quoted, ...(hasOwnFiles ? [] : earlier).filter(!delivered).toReversed().flatMap(...)]` (arquivos próprios suprimem os anteriores; os anteriores vêm do mais novo para o mais antigo); download em `[...message.files, ...earlierFiles]` com um único loop de caps; notas `(Files of earlier messages, given with this one:...)`, `(Files of earlier messages that were not given:...)` e `(Files that did not arrive:...)`, nesta ordem. `quoted` é `replyTo.messageId ? [adapter.download(...)] : []` — **mas nenhum parser preenche `replyTo.messageId`/`files`**: `telegram-updates.ts:129-137` só põe `authorName`/`text`/`mentionedUserIds`/`sentAt`, e o parser do Discord (`discord-transport.ts`) funde os anexos da quote direto em `message.files`. Ou seja: **no Bun, os arquivos da reply do Telegram chegam SÓ pelo histórico** — `telegram-chats.ts` `rememberMessage` (chamado antes do null gate, cap `RECENT_MESSAGES = 200`, ordenado por id numérico, dedup por id) e `history(threadKey, afterId, beforeId)`: thread própria (standalone, threadKey == próprio id) → janela de 15 min (`PRECEDING_WINDOW_MS`), últimos 10 (`PRECEDING_MESSAGES`); senão → mensagens da thread com `id < beforeId` e `id > afterId` (afterId = link `historyCursor`, avançado no `promptContext` quando o turno começa). O `delivered(id)` é `threads.received()` (mensagem ainda na fila de entrega), não "já virada". `src/backend/messaging/telegram/telegram-chats.ts:68-75` (`InboundQuote` tem `messageId`/`files` opcionais, nunca preenchidos no Telegram) e `messaging-service.ts:1210` (`rememberMessage` chamado antes do gate, só quando não é reply ao bot). Caps do `#download`: 100 MiB/arquivo, 250 MiB total, 10 arquivos, tamanho declarado.

Implementado: `go/internal/connectors/telegram_transport.go` — `telegramChatState.recent []telegramRememberedMessage` + `rememberMessage` (dedup, ordenação por id numérico, cap 200), `history()` (dois ramos do Bun: janela 15 min/últimos 10 vs thread, com `afterID` como lower bound), `markGiven` (equivalente em memória do `historyCursor` — o Go nunca escreve `HistoryCursor` — marca as entradas que `history()` devolveu + a mensagem atual quando o turno inicia, exceto quando busy); `receiveTelegramMessage` monta os três grupos (próprios + anteriores via histórico, citação via histórico), um único `telegramDownloadBudget` compartilhado (10 arquivos / 100 MiB / 250 MiB nos grupos juntos) e as três notas do Bun na ordem dada/notGiven/missing. `go/internal/connectors/telegram_updates.go` — `telegramMessageEvent` lembra a reply (com seus arquivos, quando não é reply ao bot) e a mensagem atual antes do gate, como o Bun. `go/internal/connectors/telegram_files.go` — `telegramDownloadFiles` ganha `budget *telegramDownloadBudget` e `missingFile.index` (posição na lista, para separar os grupos); teste existente atualizado. Testes herméticos em `go/internal/connectors/telegram_reply_files_test.go`: `history()` (janela 15 min/últimos 10, ramo thread, `afterID`, dedup, `markGiven`); foto anterior em grupo → 1 draft + nota given; reply à foto → 1 draft + quote + nota given (pelo histórico, não pela quote); reply com arquivo próprio → só o próprio (hasOwnFiles suprime anteriores); foto já virada → não repetida; DM → sem arquivos anteriores; 10 docs anteriores na janela → 10 drafts; orçamento compartilhado (6 próprios + 6 anteriores = 10 drafts + 2 "more than 10 files"; 2×100 MiB próprios + 100 MiB anterior = "too large"). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — o transporte já está ligado no daemon; `Files`, `TelegramCall` e `TelegramFileDownload` já chegam ao registry.

**Desvios deliberados (documentados no código):** (1) `given` em memória em vez de `HistoryCursor` (o Go nunca escreve o cursor — gap pré-existente); (2) um arquivo que `history()` nunca devolveu fica sem `given` e pode tentar de novo no próximo turno — o Bun nunca retenta (o cursor já passou por ele); (3) `markGiven` acontece depois que `run()` retorna, exceto busy — o Bun avança o cursor no início do turno (`promptContext`); a janela de corrida entre dois receives simultâneos existe nos dois.

**Não feito (follow-up):** download dos arquivos de replies/mensagens anteriores do Slack e do Discord (mesma lacuna — o Bun baixa três grupos lá também); contexto quote/histórico no texto do turno; `bots.info` para aprender bot id e app id no link (gap pré-existente).

PERGUNTAS ao orquestrador: (1) **A premissa da lane estava errada no Bun — confirmado ou desvio?** A tarefa pedia "extrair os file_ids da mensagem citada (reply_to_message)" e "mensagem com reply com arquivo → os dois arquivos no turno". No Bun isso NÃO acontece: a quote nunca carrega file_ids no Telegram (parser não preenche), os arquivos da reply só chegam pelo histórico em grupo, e quando a mensagem tem arquivo próprio os anteriores são suprimidos. Esta lane implementou o comportamento fiel ao Bun (reply via histórico, só em grupo, só sem arquivos próprios). Se o orquestrador quiser os dois arquivos juntos (próprios + citados, inclusive em DM), é um **desvio do Bun** — preencher `replyTo.messageId`/`files` no parser do Go e baixar a quote junto — e deve ser decidido explicitamente. (2) O `HistoryCursor` do link deve passar a ser escrito (para o `afterId` do `history()` valer de verdade) ou o `given` em memória basta? (3) Próxima lane: replies/anteriores do Slack, do Discord, ou outra?

2026-12-09 — Download dos arquivos de replies/threads do Slack (P3 item 4, Conectores #14): **premissa da lane errada no Bun — não há o que construir para paridade.** O Go já baixa só os arquivos da própria mensagem (`f58345c`), e é exatamente isso que o Bun faz no Slack. Lane `deivinho/go-p2-slack-reply-files`, base `4bb01eb`; write-only, sem build/test nesta lane — o coordenador verifica no merge.
Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/backend/messaging/messaging-service.ts` `#receive` (:1398-1410): o `earlier` (histórico) só é buscado quando `(adapter.platform === "discord" || adapter.platform === "telegram") && !message.isDirect` — **Slack recebe `[]`**, nunca `adapter.history(...)`; e o `quoted` só existe quando `message.replyTo` carrega `messageId` + `files` (:1501-1513: `quoted = quote?.messageId && !gave(quote.messageId) ? (quote.files ?? []) : []`). **O parser do Slack nunca preenche `replyTo`**: `src/backend/messaging/slack/slack-events.ts` (`slackInboundMessage`, :12-75) monta o `InboundMessage` sem `replyTo` em nenhum ramo (app_mention, DM, thread reply) — e `slack-events-transport.ts:91` entrega exatamente o que o parser devolve, sem enriquecer; `grep replyTo src/backend/messaging/slack/*.ts` volta vazio. O `SlackAdapter.platform = "slack"` (`slack-driver.ts:81`), então o gate do `#receive` exclui o Slack do histórico. `#download` tem um único call site (`:1513`, dentro do `#receive`) e recebe `[...message.files, ...earlierFiles.map(...)]` — para o Slack, `earlierFiles` é sempre `[]`. O `history` do adapter Slack EXISTE (`slack-driver.ts:285-319`, `conversations.replies` com `latest`/`oldest`/`limit: 100`), mas só alimenta o `#promptContext` (:1683) — contexto de texto da thread para o prompt do turno, com `attachedFilesText` (só nomes, :55) e `skippedFiles: []`, nunca download. Ou seja: **no Bun, o Slack baixa só os arquivos da própria mensagem**; os três grupos valem para Telegram (quote morta, histórico) e Discord (quote preenchida com anexos + histórico), não para o Slack. Contraste: `discord-events.ts:13,29` preenche `replyTo` com a quote e funde `quote.attachments` em `message.files`.
Implementado: nada de comportamento novo — o Go já estava em paridade. Só correções de comentários que diziam o contrário: `go/internal/connectors/slack_files.go` (o cabeçalho do `slackDownloadFiles` dizia "simplified: only the message's own files", como se fosse limitação — agora registra que own-files-only É o comportamento do Bun, com as provas); `go/internal/connectors/slack_transport.go` (comentário obsoleto "Downloading Slack files needs the adapter download (follow-up)" no fallback de nomes — o download já existe desde `f58345c`; e o doc do topo agora registra que não há download de três grupos para espelhar no Slack, ao contrário de Telegram e Discord).
Testes: nenhum teste novo — o comportamento já estava coberto (`slack_files_test.go`: `TestSlackFilesDownloadsToDraft`, `TestSlackFilesDocumentWithCaption`, `TestSlackFilesTooLargeStaysNameOnly`, `TestSlackFilesDownloadFailureStaysNameOnly`, `TestSlackFilesCapAtTen`, `TestSlackFilesThreadRunnerGetsDrafts`). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — não há nada para ligar.

**Não feito (follow-up):** download dos arquivos de replies/mensagens anteriores do **Discord** (a lacuna real que resta — o Bun baixa três grupos lá: quote preenchida + histórico via `adapter.history`); contexto quote/histórico no texto do turno; `bots.info` para aprender bot id e app id no link (gap pré-existente).

PERGUNTAS ao orquestrador: (1) **Confirmado: a premissa estava errada e o Go já está em paridade no Slack — sem código novo nesta lane, só a documentação do achado?** (2) Ou o orquestrador quer mesmo assim o **desvio do Bun** — baixar os arquivos da thread do Slack via `conversations.replies` (o adapter já tem o método `history`, bastaria chamá-lo no `receiveSlackMessage` e baixar os arquivos como o Telegram faz)? Isso daria ao agente os arquivos das mensagens anteriores da thread, que o Bun deliberadamente não dá no Slack — é feature, não paridade, e deve ser decidido explicitamente. (3) Próxima lane: replies/anteriores do Discord (paridade real), ou outra?
2026-12-09 — Download dos arquivos de replies/mensagens anteriores do Discord (P3 item 4, Conectores #14): o Go baixava só os arquivos da própria mensagem; o Bun baixa três grupos no `#download`. Lane `deivinho/go-p2-discord-reply-files`, base `39026a0`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `src/backend/messaging/messaging-service.ts` `#receive` (:1499-1518): `quoted = quote?.messageId && !gave(quote.messageId) ? (quote.files ?? []) : []`; `hasOwnFiles = message.files.length > 0 || quoted.length > 0`; `earlierFiles = [...quoted, ...(hasOwnFiles ? [] : earlier).filter(!delivered).toReversed().flatMap(...)]`; `#download(adapter, [...message.files, ...earlierFiles.map(f => f.file)], staging)`; notas given / not given / did not arrive, nesta ordem; `earlier` só quando `(adapter.platform === "discord" || adapter.platform === "telegram") && !message.isDirect`, via `adapter.history(channelId, threadKey, historyCursor, platformMessageId)` com timeout de 5 s (`RECEIVE_CONTEXT_DEADLINE_MS`) e falha → `[]`. **Achado decisivo — o grupo quoted é morto no Discord também:** `discord-events.ts` (`discordInboundMessage`) monta `replyTo` só com `authorName`/`text`/`mentionedUserIds`/`sentAt` — sem `messageId`/`files` (o tipo `InboundQuote` tem os campos opcionais, nunca preenchidos) — então `quoted` é sempre `[]` no Discord, como no Telegram; **mas** o parser funde os anexos da quote em `message.files` (`[...message.attachments, ...(quote?.attachments ?? [])]`), então os arquivos da reply chegam como arquivos próprios. O grupo earlier é real e vem do **histórico vivo**: `discord-driver.ts` `history` (:284-303) — standalone (`threadKey === beforeId`) → `#preceding` (janela de 15 min, últimos 10, `PRECEDING_WINDOW_MS`/`PRECEDING_MESSAGES`); senão → `#chain` (caminha a cadeia de replies a partir da raiz, incluindo replies aos posts do bot); ambos paginam `listMessages` (`after`, `limit: DISCORD_LIST_MESSAGES_LIMIT = 100`, `HISTORY_PAGES = 3`) e filtram em `#entries` (`!authorIsBot && hasContent && id > after`); `snowflakeAt(ms) = (ms - 1_420_070_400_000) << 22`, `snowflakeTime(id) = (id >> 22) + 1_420_070_400_000`; `delivered(id)` é `threads.received(messaging:<conn>:<channel>:<id>)`. O `listMessages` é o op `{op: "listMessages", guildId, channelId, after, limit}` do `DiscordApiRequest`, decodificado por `decodeDiscordHistory` (`packages/contracts/src/signal-protocol/discord-api.ts`: `messages` ≤ 100, campos estritos, snowflakes como string).

Implementado: `go/internal/connectors/discord_events.go` — o parser funde `replyTo.quote.attachments` em `msg.files` (ordem do Bun: próprios, depois os da quote); comentários obsoletos corrigidos (o grupo quoted é morto; o download já existe). `go/internal/connectors/discord_history.go` (novo) — `discordSnowflakeNum/At/Time`, `decodeDiscordHistory` (estrito, espelhando o contrato: ≤ 100 mensagens, snowflakes só como string, anexos ≤ 10, embeds ≤ 10), `DiscordDriver.ListMessages` (op `listMessages` via `d.call`, com o retry de rate_limited do driver) e `DiscordDriver.History` (dois ramos do Bun: preceding 15 min/últimos 10 e chain com botPosts, `HISTORY_PAGES = 3`, filtro `#entries` com `hasContent`). `go/internal/connectors/discord_files.go` — `discordDownloadFiles` ganha `budget *discordDownloadBudget` (caps compartilhados nos grupos, como o Telegram). `go/internal/connectors/discord_transport.go` — `receiveDiscordMessage` monta os três grupos (próprios com a quote fundida; anteriores via `driver.History` com timeout de 5 s, só sem arquivos próprios e só em grupo, mais novos primeiro, com as três notas do Bun em ordem) e marca os ids como dados quando o turno inicia (exceto busy); `discordGiven`/`discordMarkGiven`/`discordIsGiven` (conjunto em memória por guild+canal+mensagem, cap 2.000, equivalente do `historyCursor` — o Go nunca escreve o cursor). `go/internal/connectors/messaging.go` — campos `discordGiven`/`discordGivenOrder` no Registry. `go/internal/connectors/doc.go` — gap atualizado (o que falta agora é só o texto de contexto quote/histórico no prompt).

Testes herméticos em `go/internal/connectors/discord_reply_files_test.go`: snowflake round-trip + rejeição de número; decode (válido, > 100, id não-snowflake, campo ausente); `History` preceding (janela 15 min, últimos 10, bot e vazio filtrados, lower bound `after`, id não-snowflake → erro); `History` chain (raiz, reply à raiz, reply ao post do bot, fora da cadeia excluídos, `after` = raiz−1, `limit` 100); transporte (reply com anexo → 2 drafts, sem `listMessages`; anterior em grupo → 1 draft + nota given; segundo turno não re-dá o arquivo; 2 mensagens × 6 arquivos → 10 drafts + nota not-given; falha no `listMessages` → turno segue sem drafts). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — o transporte já está ligado no daemon; `Files` e `DiscordCall` já chegam ao registry, e o histórico usa o `DiscordCall` existente.

**Desvios deliberados (documentados no código):** (1) `given` em memória em vez de `HistoryCursor` (o Go nunca escreve o cursor — gap pré-existente, mesmo desvio da lane do Telegram); (2) um arquivo que `History()` nunca devolveu fica sem `given` e pode tentar de novo no próximo turno — o Bun nunca retenta (o cursor já passou por ele); (3) `markGiven` acontece depois que `run()` retorna, exceto busy — o Bun avança o cursor no início do turno (`promptContext`); a janela de corrida entre dois receives simultâneos existe nos dois; (4) o fetch do histórico acontece depois da reação received (o Bun busca em paralelo com os nomes, antes dos workflows) — o turno e o working post não esperam por ele além do timeout de 5 s.

**Não feito (follow-up):** contexto quote/histórico no texto do turno (o Bun põe a quote no `origin.replyTo` e o histórico no prompt context; o Go não põe nenhum dos dois no texto); upload multipart no `DiscordCall` (só JSON hoje); validação profunda de `discord-delivery` no decode; `bots.info` para aprender bot id e app id no link (gap pré-existente).

PERGUNTAS ao orquestrador: (1) O `HistoryCursor` do link deve passar a ser escrito (para o `afterId` do `History()` valer de verdade e o `given` deixar de ser só memória) ou o `given` em memória basta, como no Telegram? (2) O texto de contexto quote/histórico no prompt do turno entra agora (o adapter já tem `History`, bastaria formatar como o `#promptContext` do Bun) ou fica para depois? (3) Próxima lane: contexto quote/histórico no texto do turno, upload multipart no `DiscordCall`, ou outra?

2026-12-09 — Contexto quote/histórico no texto do turno (P2, Conectores #14): o Go entregava ao agente só o texto da mensagem + as notas de arquivos; o Bun entrega a quote no `origin.replyTo` e o histórico formatado no prompt context. Agora o texto do turno carrega as duas seções do Bun (`messagingPromptText`), nas três plataformas. Lane `deivinho/go-p2-turn-context`, base `94da81f`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `messaging-prompt.ts` `messagingPromptText(input: MessagingPromptInput)` — bloco `--- earlier messages (context, oldest first, with their message id) ---` com linhas `[sentAt] (id X) Author: text`; bloco `--- the message this one replies to (context) ---` com `[sentAt] Author: text.slice(0, REPLY_CHARACTERS)`; depois `--- message ---` + texto; depois `Files that were not given to you:...` quando há skippedFiles. Caps: `CONTEXT_MESSAGES = 30`, `CONTEXT_CHARACTERS = 12_000`, `REPLY_CHARACTERS = 4_000`; `boundedContext` caminha do mais novo ao mais antigo, para quando o orçamento estoura (conta texto + authorName + id em unidades UTF-16 de JS) e devolve em ordem cronológica. `#promptContext` (`messaging-service.ts:1671`) devolve `{workspaceName, place, messages, cursor, skippedFiles: []}` e chama `live.adapter.history(channelId, threadKey, historyCursor, platformMessageId)` com timeout de 5 s (`CONTEXT_TIMEOUT_MS = 5_000`, `messaging-threads.ts:244,805`) — sem gate por plataforma: roda no Slack também. `MessagingThreads.prepare` (`messaging-threads.ts:736`) monta o prompt com `context: prompt.messages`, `replyTo: origin.replyTo ?? null`, `skippedFiles: prompt.skippedFiles`, mais o cabeçalho completo (plataforma, lugar, autor, guidance, memórias salvas) — **fora de escopo desta lane** (esses produtores não existem no Go; só as duas seções de contexto foram construídas). Adapter `history(channelId, threadKey, afterId, beforeId) → ContextEntry[]` (`messaging-types.ts:181`; `ContextEntry = {id, authorName, text, sentAt, files?, direction?}`) existe nas três plataformas: Slack `conversations.replies` (ts=threadKey, latest=beforeId, oldest=afterId, inclusive false, limit `HISTORY_LIMIT = 100`; filtra posts do próprio bot e `bot_id`, mantém `ts < beforeId`; `#entries` resolve nomes via `users.info` com cache, texto = `plainText` + `attachedFilesText`, sentAt = ISO do ts); Telegram histórico em memória do state; Discord `#preceding`/`#chain` + `#entries` (`discordContextText` para o texto da entrada, authorName + ` (bot)` para autores bot, nomes de menções resolvidos). `InboundMessage.replyTo` é `InboundQuote {authorName, text, mentionedUserIds, sentAt, messageId?, files?}`. Discord `discord-events.ts` preenche a quote a partir do quote (`discordContextText` de texto puro + anexos + embeds + marcador de forward). O parser do Telegram preenche autor/texto/sentAt (sem messageId/files — o caminho da quote é morto). **O parser do Slack nunca preenche replyTo** (sem `replyTo` em `slack-events.ts`) — no Slack o Bun também não tem bloco de reply, só o contexto do histórico.

Implementado: `go/internal/connectors/turn_context.go` (novo) — `turnContextMessage{id, authorName, text, sentAt}` (sentAt ISO 8601 com milissegundos, forma do `toISOString` do Bun); `turnContextText` (as duas seções do Bun + marcador `--- message ---`; sem nenhuma seção o texto volta inalterado); `turnContextBound` (30 msgs, 12.000 unidades UTF-16); `utf16Length`/`turnContextTruncate` (contagem/corte em unidades UTF-16, paridade com o `slice` do JS — o corte no meio de um caractere astral descarta o high surrogate solitário em vez de emitir U+FFFD, que uma string Go não pode segurar); `turnContextTime`/`turnContextTimeFloat`. `go/internal/connectors/telegram_updates.go` — `telegramReplyRef` ganha `sentAt int64` (da `date` da reply); `telegramRememberedMessage` ganha `text string` (texto como o turno vê: sem menção, ou os nomes dos arquivos quando não há texto). `go/internal/connectors/telegram_transport.go` — `receiveTelegramMessage` não prefixa mais `"> autor: texto"` (removido); constrói `contextMessages` a partir do `state.history()` já buscado (todas as entradas, não só as não dadas — o contexto do prompt independe do `given`) e aplica `turnContextText` depois das notas de arquivos, antes da lookup da thread. `go/internal/connectors/discord_events.go` — `discordInboundMessage` ganha `replyTo *discordReplyRef{authorName, text, sentAt string}`, parseado de `message["replyTo"]["quote"]` com o novo `discordContextText` (espelho do Bun: marcador de forward, texto, `(Attached files:...)`, `(Embed)\n...`); `go/internal/connectors/discord_history.go` — `discordHistoryEntry` ganha `text, sentAt string`, preenchidos em `discordHistoryEntries` via `discordContextText`. `go/internal/connectors/discord_transport.go` — `receiveDiscordMessage` reestruturado: o histórico agora é buscado sempre que `!msg.isDirect` (para o contexto; o `#promptContext` do Bun busca em todo turno), reutilizado para o grupo earlier-files só quando não há arquivos próprios, e o contexto é aplicado depois das notas. `go/internal/connectors/slack_history.go` (novo) — `SlackDriver.History(ctx, channelID, threadKey, afterID, beforeID)` via `conversations.replies` (channel, ts=threadKey, latest=beforeId, oldest=afterId quando há, inclusive false, limit `slackHistoryLimit = 100`); filtra posts do próprio bot (`user == botUserID`) e mensagens `bot_id`, mantém `ts < beforeId` (e `> afterId` quando há), texto = `slackPlainText` + nomes dos arquivos, sentAt = ISO do ts, ordenado crescente; `slackReceiveHistoryTimeout = 5s` (o `CONTEXT_TIMEOUT_MS` do Bun). `go/internal/connectors/slack_transport.go` — `receiveSlackMessage` busca o histórico com o timeout de 5 s depois do download + notas, aplica `turnContextText(contextMessages, nil, text)` (sem replyTo no Slack — paridade com o Bun), falha no lookup só loga e o turno segue sem contexto; sem Web API ligada não há histórico (nada é chamado).

Testes herméticos: `turn_context_test.go` (formatador: vazio, só reply, só contexto, ambos, falta de ids, limite 30/12.000, corte da reply em 4.000, contagem astral em UTF-16, formato do tempo); `telegram_turn_context_test.go` (reply → bloco do Bun no texto do turno; histórico → bloco de contexto; DM sem contexto → texto inalterado); `discord_turn_context_test.go` (parse da quote → campos replyTo; entradas de histórico carregam texto/sentAt; receive com histórico + reply → os dois blocos; sem contexto → texto inalterado); `slack_history_test.go` (`SlackDriver.History` com API falsa: bot próprio/`bot_id`/depois do before filtrados, ordem crescente, params ts/latest/channel; falha → erro; receive com histórico → bloco de contexto; falha no lookup → texto puro). Atualizados: `telegram_transport_test.go` (`TestTelegramTransportGroupReplyToBot` agora espera o bloco do Bun, não o prefixo `"> TestBot: ..."`); `discord_reply_files_test.go` (`TestDiscordReplyFilesMergedIntoOwn` agora espera 1 chamada a `listMessages` — o histórico é lido para o contexto mesmo com arquivos próprios suprimindo os earlier FILES). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — os três transports já estão ligados no daemon; não há `daemon.go` a mudar.

**Desvios deliberados (documentados no código):** (1) o contexto vai no texto do turno (forma do `messagingPromptText` do Bun), não num campo separado — o Go não tem campo de origem no turno; (2) o cabeçalho completo do prompt do Bun (plataforma, lugar, autor, guidance, memórias salvas) não é construído — esses produtores não existem no Go; (3) no Slack o nome do autor é o id do usuário — o Bun resolve nomes de exibição via `users.info`; o Go não resolve (o turno já usa o id como nome do autor no Slack); (4) a mensagem respondida aparece nos dois blocos quando é a raiz da thread (no bloco de contexto via ramo thread do histórico, e no bloco replyTo) — é o comportamento do Bun também; (5) o corte da reply no meio de um caractere astral descarta o high surrogate solitário (o `slice` do JS o manteria; uma string Go não pode segurá-lo); (6) `given` continua só em memória em vez de `HistoryCursor` (gap pré-existente, mesmo desvio das lanes de arquivos); (7) o fetch do histórico no Slack acontece depois do download dos arquivos (o Bun busca em paralelo com os nomes, antes dos workflows) — o turno não espera por ele além do timeout de 5 s.

**Não feito (follow-up):** cabeçalho completo do prompt do Bun (plataforma/lugar/autor/guidance/memórias); resolver nomes de exibição do Slack via `users.info`; escrever o `HistoryCursor` (para o `afterId` valer de verdade e o `given` deixar de ser só memória); comportamento próprio+quote juntos num turno (o caminho da quote é morto no Bun para Telegram e Discord — juntar os dois seria desvio do Bun, a decidir explicitamente); upload multipart no `DiscordCall`; `bots.info`.

PERGUNTAS ao orquestrador: (1) O contexto vai no texto do turno ou num campo separado? Implementado no texto, na forma do `messagingPromptText` do Bun — confirmar que é o formato certo para o agente. (2) Os limites são os do Bun (30 msgs / 12.000 caracteres / 4.000 na reply) — manter ou ajustar para o Go? (3) O cabeçalho completo do prompt (plataforma, lugar, autor, guidance, memórias) entra numa lane futura ou o Go fica só com as duas seções de contexto? (4) Próxima lane: `HistoryCursor` persistido, `DiscordCall` multipart, `bots.info`, ou outra?

2026-12-09 — `bots.info` / identify no link do Slack (P3 item 4, Conectores #14): o grant do Slack carrega bot token, bot user id e app id, mas NÃO o bot id (B...) — o driver era construído com `""` e o `slackAddressesBotID` era código morto, então mensagens endereçadas ao bot pelo bot id nunca chegavam ao agente. Agora o host aprende os dois ids como o Bun. Lane `deivinho/go-p2-slack-bots-info`, base `83a40c6`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `SlackAdapter.identify` (`slack-driver.ts:93-111`) chama `auth.test` (payload `team_id`/`user_id`/`bot_id`/`team`, scopes no header `x-oauth-scopes` — `slack-web-api.ts:84-91`) e depois `bots.info {bot: botId}` (`bot.app_id`, `""` quando ausente); sem os três ids como string, `SlackApiError("auth.test", "not_a_bot_token")`. **Não é `bots.info` sozinho e não roda no complete do grant**: `#startConnection` (`messaging-service.ts:1163`) roda identify quando a conexão inicia, guarda `workspaceName`/`botUserId`/`appId` por cima dos do grant, e na falha agenda retry em 30 s (`IDENTIFY_RETRY_MS`) com estado `reconnecting` — nunca link degradado. O `bot_id` (B...) não é o bot user id (U...): menções usam o user id; o bot id só alimenta o `bots.info` e, no Go, o `slackAddressesBotID` (mensagem com `<@B...>` sem `<@U...>`). O check de app id do Bun é assimétrico (`slack-events-transport.ts:72,80`): interactivity só checa quando o payload traz `api_app_id`; eventos checam sempre (`undefined !== appId` → 404). Scopes esperados (`SLACK_BOT_SCOPES`, `packages/contracts/src/slack-app.ts`): 16 scopes.

Implementado: `go/internal/connectors/slack_api.go` — `Call` delega para `callRaw` (envelope + headers) e `AuthTest(ctx, token)` devolve payload + scopes do header. `go/internal/connectors/slack_identify.go` (novo) — `SlackIdentity`, `slackBotScopes`, `Registry.IdentifySlack` (auth.test → valida os três ids → bots.info → missingScopes → grava `slackBotIDs`/`slackAppIDs`, atualiza nome/botUserId/missingScopes da conexão e re-registra o driver), `IdentifySlackAll` (cada workspace, best-effort, falha só loga), `slackBotID`. `go/internal/connectors/messaging.go` — mapa `slackBotIDs` + init; `completeGrant` chama `IdentifySlack` best-effort depois de registrar o driver (falha só loga, o link fica com os ids do grant). `go/internal/connectors/slack_transport.go` — `slackDriverForLocked` passa o bot id aprendido em vez de `""`. `go/internal/connectors/slack_discord_deliveries.go` — o parse passa o bot id aprendido; o check de eventos agora é o do Bun quando há app id conhecido (corpo sem `api_app_id` também é 404); interactivity mantém o skip quando o payload não traz o id.

Testes herméticos em `go/internal/connectors/slack_identify_test.go`: AuthTest (payload + scopes do header); identify aprende bot id/app id, sobrescreve o app id do grant, atualiza nome/missingScopes e re-registra o driver com o bot id; sem bot_id → `not_a_bot_token` e nada gravado; bots.info falho → nada gravado; sem SlackAPI → erro; identify-all continua após falha; parse por bot id chega com o id conhecido e é descartado sem ele; eventos sem `api_app_id` → 404 com app id conhecido, 200 sem ele. Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** uma só — depois do `Load` do messaging no startup, rodar `go svc.Messaging.IdentifySlackAll(ctx)` (goroutine com o ctx de vida do daemon): o `Load` restaura as conexões do credential store, mas o bot id não vive no registro selado (o Bun também não o persiste — reaprende a cada start de conexão), então sem essa chamada um restart deixa o bot id desconhecido até o próximo complete de grant. O caminho do `completeGrant` já chama `IdentifySlack` internamente e não precisa de fiação.

**Desvios deliberados (documentados no código):** (1) sem retry de 30 s nem estado `reconnecting` na falha do identify — o Go não tem o loop de retry do Bun; a falha só loga e o link segue com os ids do grant (degradado, como antes); (2) o bot id vive só em memória (`slackBotIDs`), como o app id — não é selado no credential store, porque o Bun também não o persiste no registro da conexão.

**Não feito (follow-up):** retry de 30 s + estado `reconnecting` na falha do identify; resolver nomes de exibição do Slack via `users.info`; escrever o `HistoryCursor`; upload multipart no `DiscordCall`; cabeçalho completo do prompt do Bun.

PERGUNTAS ao orquestrador: (1) **É `auth.test` + `bots.info`, não só `bots.info` — confirmado?** O `bots.info` precisa do `bot_id` que só o `auth.test` devolve; implementado assim. (2) **A falha do identify derruba o link ou segue degradado?** O Bun retenta em 30 s com `reconnecting`; o Go segue degradado (log + ids do grant) — aceitar o desvio ou construir o retry? (3) Próxima lane: retry do identify, `HistoryCursor` persistido, `DiscordCall` multipart, ou outra?

2026-12-09 — Retry de 30 s + estado `reconnecting` na falha do identify do Slack (P3 item 4, Conectores #14): o identify (`aa5a752`) falhava e só logava, com o link degradado nos ids do grant; o Bun retenta em 30 s com estado `reconnecting`. Agora o Go espelha o Bun. Lane `deivinho/go-p2-slack-identify-retry`, base `aa5a752`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `#startConnection` (`messaging-service.ts:1130-1200`) roda `adapter.identify()`; na falha, se o erro é `MessagingConnectionError` o estado dele é reportado sem retry, senão agenda `setTimeout(..., IDENTIFY_RETRY_MS = 30_000)` que dispara `#restart(connectionId)` — que para a conexão e re-roda `#startConnection` se ainda estiver enabled — e reporta `"reconnecting"`. O timer é guardado pela identidade da conexão viva (`#live.get(connectionId) === live`, senão no-op) e o `stop()` do transport o limpa (`clearTimeout`). O retry é ilimitado: cada restart re-roda o identify e re-arma o mesmo timer. Terminal é só `MessagingConnectionError("invalid_token")` (`messaging-types.ts:131`): o `slackPayload` (`slack-web-api.ts:256`) mapeia o envelope `ok:false` com código em `AUTH_ERRORS = {invalid_auth, not_authed, token_revoked, token_expired, account_inactive}` para ele; `not_a_bot_token` é um `SlackApiError` comum (`slack-driver.ts:100`) — o Bun RETENTA ele também. O estado `reconnecting` é o `live.state` do `LiveConnection`, reportado ao app via `#setState`/`#dispatch` — no Go ele é o `State` do `MessagingConnection`, que o overview já expõe.

Implementado: `go/internal/connectors/slack_identify_retry.go` (novo) — `slackIdentifyRetryDelay = 30s`; `slackIdentifyAuthErrors` (o conjunto do Bun); `slackIdentifyTerminal(err)` (`*SlackAPIError` com código no conjunto); `handleSlackIdentifyFailure(workspaceID, err)` (terminal → `State = "invalid_token"`, sem retry; transitório → `scheduleSlackIdentifyRetry`; sem API/token → nada, como o early return do Bun); `scheduleSlackIdentifyRetry` (marca `"reconnecting"`, cancela um retry pendente do mesmo workspace, uma goroutine por workspace); `runSlackIdentifyRetry` (espera 30 s, re-identifica; sucesso → fim; terminal → `"invalid_token"`; transitório → log + espera de novo; sem conexão ou desabilitada → fim, como o `#restart` que só restarta enabled); `slackIdentifySleepOrDefault` + seam `Registry.slackIdentifySleep` (nil = espera real com ctx, mesmo formato do `TelegramSleep`/`SlackWebAPI.sleep`). `go/internal/connectors/messaging.go` — campos `slackIdentifyRetries map[string]*slackIdentifyRetry` + `slackIdentifySleep` no Registry e init no `NewRegistry`; `completeGrant` e `IdentifySlackAll` passam a falha por `handleSlackIdentifyFailure` (o log continua nos call sites); `Disconnect` cancela o retry pendente e apaga `slackBotIDs` junto com o resto (o bot id vinha do token revogado — um re-connect re-identifica em vez de confiar num id velho). `go/internal/connectors/slack_identify.go` — `IdentifySlack` restaura `"connected"` quando o estado era `"reconnecting"` (só esse estado — nunca sobrescreve p. ex. `"rate_limited"`) e cancela qualquer retry pendente quando identifica com sucesso (um identify fresco supersede a espera).

Testes herméticos em `go/internal/connectors/slack_identify_retry_test.go`: falha transitória (`ratelimited`) → `"reconnecting"` + retry pendente → liberar o timer → `"connected"` + bot id aprendido, espera de 30 s, 2 chamadas a `auth.test`; os 5 códigos terminais (`invalid_auth`, `not_authed`, `token_revoked`, `token_expired`, `account_inactive`) → `"invalid_token"`, sem retry e sem chamar o sleep; `not_a_bot_token` → retry (não é AUTH_ERRORS); falha 2× e sucesso na 3ª → 3 chamadas a `auth.test`, estado final `"connected"`; disconnect durante a espera → o wait é cancelado na hora, nenhuma nova tentativa, bot id apagado; identify fresco com sucesso enquanto o retry espera → cancela a espera, nenhuma nova tentativa; workspace desabilitado → o loop acorda, vê `Enabled == false` e sai sem tentar. Fixture `slackIdentifyFlakyFixture` (auth.test falha N vezes e depois acerta; bots.info sempre acerta) e gate de sleep controlável (`slackIdentifySleepGate`: bloqueia até liberar, registra os delays). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — o retry nasce nos dois pontos que já chamam identify (`completeGrant` e o `IdentifySlackAll` do startup, que o daemon já dispara em goroutine); não há `daemon.go` a mudar.

**Desvios deliberados (documentados no código):** (1) não há `Close` no Registry para cancelar retries no shutdown do daemon — não existe um `Close` de registry; o cancelamento é por workspace no `Disconnect` e por sucesso/supersede, e a goroutine morre com o processo no shutdown; (2) `SetEnabled(false)` não cancela o timer na hora — o loop acorda no próximo tick, vê o workspace desabilitado e sai sem tentar (o Bun para a conexão; o Go não tem stop de conexão, só o flag); (3) o `RetryAt` do `MessagingConnection` não é preenchido pelo retry do identify — no Bun o `retryAt` é só do caminho de rate limit, não do retry de identify.

**Não feito (follow-up):** `HistoryCursor` persistido; upload multipart no `DiscordCall`; resolver nomes de exibição do Slack via `users.info`; cabeçalho completo do prompt do Bun.

PERGUNTAS ao orquestrador: (1) **O retry é ilimitado até dar certo, como no Bun — confirmado?** Cada falha transitória re-arma os 30 s sem teto de tentativas; só disconnect, disable ou erro terminal param o loop. (2) **O estado `reconnecting` aparece no overview?** Sim — é o `State` do `MessagingConnection`, que o overview já expõe; nenhum campo novo foi criado. (3) Próxima lane: `HistoryCursor` persistido, `DiscordCall` multipart, ou outra?

2026-12-09 — Persistir o `HistoryCursor` dos links de messaging (P3 item 4, Conectores #14): o `given` (arquivos já entregues num turno) vivia só em memória (`telegramMarkGiven`, `discordMarkGiven`) — um restart perdia o cursor e o arquivo podia ser entregue de novo no próximo turno. Agora o cursor vive na coluna `history_cursor` do link e sobrevive a restart. Lane `deivinho/go-p2-history-cursor`, base `4ec64bc`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `history_cursor` é coluna nullable de `projection_messaging_threads`, parte do `MessagingLink` (`messaging-store.ts:37`), criada NULL pelo `ensureLink`. `MessagingStore.touch(linkId, historyCursor?)` (`messaging-store.ts:380`) atualiza `updated_at` e, quando dado, `history_cursor` — um UPDATE puro, sem checar se a linha existe. `MessagingThreads.prepare` (`messaging-threads.ts:736-737`): depois de `#promptContext(link, origin)`, `if (prompt.cursor) this.store.touch(link.linkId, prompt.cursor)` — o cursor novo é `origin.platformMessageId`, o id da mensagem atual (`messaging-service.ts:1683-1689`). Ou seja, **o cursor avança no início do turno para o id da mensagem atual, mesmo quando o histórico nunca retornou um arquivo** — um arquivo que o histórico não retornou é pulado para sempre, não re-tentado. `#receive` (`messaging-service.ts:1398-1401`) e `#promptContext` passam `link.historyCursor` como `afterId`; os três adapters filtram por ele (Telegram `telegram-chats.ts:93` `id > afterId` nos dois ramos; Discord `#entries` `id > after` BigInt; Slack `oldest: afterId` + filtro `ts <= afterId`). `delivered`/`gave` é mecanismo separado: `threads.received("messaging:<connectionId>:<channelId>:<messageId>")` → `#mailbox.deliveryForKey(...)` — registros de delivery do queue mirror, persistidos, NÃO o cursor. E **mensagens standalone ganham link próprio no Bun também** (Discord `threadKey = reply?.authorIsBot? rootId : message.id`; Telegram threadKey = próprio id; Slack thread ts): o cursor só paga dentro de um threadKey compartilhado (reply chains, tópicos de fórum, DMs, threads do Slack). Depois de um restart, uma mensagem standalone nova pode re-dar um arquivo antigo — e pelo código o Bun se comporta igual (`delivered(11)` é falso para uma mensagem que nunca virou delivery). O `given` em memória do Go é mais estrito que o Bun dentro de um processo; isso é paridade, não gap desta lane.

Implementado: `go/internal/teamapi/messaging_threads.go` — `SQLStore.TouchMessagingLink(ctx, linkID, historyCursor)` (UPDATE de `updated_at` + `history_cursor`, no-op em link desconhecido, paridade com o UPDATE puro do Bun). `go/internal/teamapi/sqlstore.go` — `SQLStore.Close()` (o restart simulado dos testes precisa fechar o handle; o daemon não foi tocado). `go/internal/connectors/history_cursor.go` (novo) — `messagingHistoryCursor(link)` (`""` sem link/cursor) e `Registry.advanceMessagingCursor(ctx, link, cursor)` (no-op sem store/link/cursor vazio, como o `if (prompt.cursor)` do Bun; falha de escrita só loga). `go/internal/connectors/telegram_threads.go` — a interface `MessagingThreads` ganhou `TouchMessagingLink`; `telegramThreadFor` devolve `(threadID, link)`. `go/internal/connectors/telegram_transport.go` — link resolvido antes do fetch do histórico, cursor passado a `state.history`; cursor avançado depois de um turno não-busy junto com `markGiven`; comentários desatualizados corrigidos (o contexto também é filtrado pelo cursor). `go/internal/connectors/discord_transport.go` — `discordThreadFor` devolve `(threadID, link)`; link resolvido antes do fetch, cursor passado como `afterID` a `driver.History`; cursor avançado depois de um turno não-busy junto com `discordMarkGiven`. `go/internal/connectors/slack_transport.go` — `slackThreadFor` devolve `(threadID, link)`; link resolvido antes do fetch, cursor passado a `driver.History`; cursor avançado depois de um turno não-busy. O Slack precisa do cursor só para o contexto (o Bun passa o cursor no `#promptContext` para o Slack também; o Slack só baixa os próprios arquivos). `go/internal/connectors/telegram_threads_test.go` — `fakeMessagingThreads.TouchMessagingLink` grava o cursor no link (o Ensure seguinte o devolve); link desconhecido é no-op. `go/internal/teamapi/messaging_threads_test.go` — `TestSQLStoreTouchMessagingLinkPersistsCursor` (link fresco tem cursor nil; touch em link desconhecido é nil error; touch "42" e o `MessagingLinkByKey` lê "42"; fechar + reabrir o mesmo diretório, cursor continua "42").

Testes herméticos em `go/internal/connectors/history_cursor_test.go` (store real `teamapi.SQLStore` sobre temp dir, agente `agent-1` inserido; `EnsureMessagingLink` precisa de `RequireAgent` + `projection_threads`): `TestTelegramHistoryCursorSurvivesRestart` (foto 11 sem turno, menção 12 dá a foto e o cursor vira "12" no store; restart com registry novo sobre o store reaberto — `given` em memória vazio — re-entrega da foto 11 + menção 12: 0 drafts, texto sem "photo.jpg", cursor continua "12"); `TestTelegramHistoryCursorAdvancesWithoutHistory` (menção sem nenhum histórico: o cursor avança para "12" mesmo assim — o arquivo nunca retornado não é re-tentado); `TestDiscordHistoryCursorSurvivesRestart` (msg1 com arquivo próprio dá 1 draft e o cursor vira o id dela; o histórico scriptado contém a própria msg1, então o fetch em cadeia do turno 2 a devolveria — depois do restart, o reply na mesma cadeia tem 0 drafts, texto sem "see this"/"own.pdf", com o contexto do reply e "again"); `TestSlackHistoryCursorFiltersContext` (duas voltas na mesma thread: o turno 1 vê "before" no contexto e o cursor vira o ts da msg1; o turno 2 tem o texto puro "second" e o cursor vira o ts da msg2). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma — o cursor vive dentro dos transports já fiados (`MessagingThreads`, `TurnRunnerToThread`, `TurnInterrupt`); nada novo a ligar no daemon.

**Desvios deliberados (documentados no código):** (1) o `given` em memória continua existindo como guarda dentro do processo (o Bun usa o cursor + os delivery records; o Go usa cursor + `given` em memória — mais estrito que o Bun dentro de um processo, nunca menos); (2) o cursor avança depois do `run()` retornar (não-busy), não no início do `prepare` como no Bun — o efeito é o mesmo para o próximo turno, mas um turno que morre no meio do caminho sem retornar (crash do processo) não avança o cursor no Go, enquanto no Bun o `prepare` já o avançou; (3) `TouchMessagingLink` roda o `CREATE TABLE IF NOT EXISTS` a cada chamada, como o `EnsureMessagingLink` já fazia.

**Não feito (follow-up):** persistir o `given` via queue mirror (espelhar o `threads.received`/`deliveryForKey` do Bun — fecharia o caso standalone-pós-restart, onde hoje o Bun e o Go se comportam igual, i.e. podem re-dar); upload multipart no `DiscordCall`; resolver nomes de exibição do Slack via `users.info`; cabeçalho completo do prompt do Bun.

PERGUNTAS ao orquestrador: (1) **O cursor é por link e avança no início do turno para o id da mensagem atual — confirmado?** Mensagens standalone ganham link próprio, então o cursor protege links de thread compartilhada, não restarts de standalone — é esse o escopo. (2) **O `given` em memória também deve ser persistido (via queue mirror, espelhando o `threads.received` do Bun), como follow-up?** Sem ele, standalone pós-restart pode re-dar arquivo — igual ao Bun, mas mais frouxo que o `given` em memória atual. (3) Próxima lane: `DiscordCall` multipart, `users.info` do Slack, ou outra?

2026-12-09 — Upload multipart no `DiscordCall` (P3 item 4, Conectores #14): o `DiscordCall` do Go só enviava JSON — o Bun aceita multipart com arquivo (`SignalIngress.discord` com o argumento `file`), e o driver do Discord não tinha nenhum caminho de envio de arquivo. Agora o ingress aceita o arquivo e o driver ganha `Upload` + `PostFileWithText`. Lane `deivinho/go-p2-discord-multipart`, base `3c1d1bc`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `SignalIngress.discord(request, decode, file?)` (`signal-ingress.ts:555-610`): sem arquivo o corpo é o JSON com `content-type: application/json`; com arquivo é um `FormData` com o campo `request` = JSON da request e o campo `file` = `Blob(bytes, {type: mimeType})` com o nome `"file"` — **não é `payload_json` nem `files[0]`**. O nome real do arquivo viaja no JSON da request (`filename`), não no nome da parte. Não há retry de rate limit nessa camada — o erro volta como `DiscordApiError(op, code, retryAfterMs)` e o retry vive no driver (`discord-driver.ts:504-520`, `#call`: até 3 tentativas, espera `retryAfterMs ?? 1_000`, falha se a espera passar de 60 s, loga se passar de 5 s). O driver usa o arquivo em dois lugares: `upload` (`discord-driver.ts:230-258`, op `"upload"` com `{guildId, channelId, replyTo, filename}`, resposta ignorada, retorna `{skipped, firstId: null}` — arquivo ilegível/vazio/grande demais ou com falha vira skipped) e `postFileWithText` (`:261-282`, mesma op + `content`, decode do id da mensagem; `refusedBeforePost` — erro `DiscordApiError` fora de `POSSIBLY_POSTED_CODES = {unreachable, invalid_answer, discord_failed}` e fora de `http_5*` — vira null em vez de falhar o turno). `readAtMost(path, DISCORD_UPLOAD_BYTES_LIMIT = 10 MiB)` (`contracts/signal-protocol/discord-api.ts:11`) devolve null quando o arquivo é grande demais. A op `upload` no contrato (`discord-api.ts:145-151`): `{op: "upload", guildId, channelId, replyTo: string | null, filename, content?}`. Correção da premissa da lane: **o Go não tem `PostFile` no Slack** — nenhum driver Go envia arquivo hoje; a referência é o `upload`/`postFileWithText` do próprio Discord no Bun, não o Slack (cujo upload usa URL externa, mecanismo diferente).

Implementado: `go/internal/ingress/ingress.go` — `DiscordUploadFile{Bytes, MIMEType}` (espelho do `DiscordUploadFile` do Bun, `messaging-types.ts:316`); `DiscordCallWithFile(ctx, request, file)`; `DiscordCall` virou um `discordCall(ctx, request, file *DiscordUploadFile)` compartilhado — o caminho JSON é byte-idêntico ao anterior (mesmo body, mesmo header, mesma espera de sessão, mesmo timeout de 60 s, mesmo decode de erro); no caminho com arquivo o `request` vai como campo de form e o `file` como parte com `filename="file"` e o MIME type como content-type da parte (sem MIME → `application/octet-stream`, como um Blob sem tipo); o header `content-type: application/json` só é enviado no caminho JSON — no multipart o writer põe o seu próprio boundary. `go/internal/connectors/messaging.go` — seam novo `Registry.DiscordCallWithFile` ao lado de `DiscordCall`. `go/internal/connectors/discord_driver.go` — seam `discordAPICallWithFile`, campo `callFileAPI` no driver, e `call` refatorado para `callFile(ctx, request, file *ingress.DiscordUploadFile)` — um só loop de retry de rate limit para os dois caminhos (sem arquivo → `callAPI`, com arquivo → `callFileAPI`; sem o seam ligado o erro é honesto). `go/internal/connectors/discord_transport.go` — `discordDriverForLocked` liga `driver.callFileAPI = r.DiscordCallWithFile`. `go/internal/connectors/discord_upload.go` (novo) — `discordUploadFile{Path, Name, MIMEType}` (espelho do `MessagingAnswerFile` do Bun); `discordUploadBytesLimit = 10 MiB`; `discordReadUploadFile` (lê no máximo limite+1 para distinguir um arquivo exatamente no limite; vazio ou acima do limite → nil sem erro, falha de leitura → erro — nos dois casos o chamador pula o arquivo); `discordPossiblyPostedCodes` + `discordRefusedBeforePost` (só `*ingress.DiscordAPIError` conta); `Upload(ctx, channelID, replyTo, files)` (uma op `upload` por arquivo, resposta ignorada, skipped devolvido, nunca falha); `PostFileWithText(ctx, channelID, replyTo, markdown, file)` (chunk único vira `content`, mais de um chunk → nada é enviado; caption em branco, arquivo ilegível/vazio/grande ou recusa antes do post → `("", nil)`; falha que pode já ter postado → erro; sucesso → id da mensagem); `discordUploadRequest` (o shape JSON da op, usado pelos dois métodos).

Testes herméticos: `go/internal/ingress/discord_multipart_test.go` — `TestDiscordCallWithFileParts` (o corpo gravado pelo fake é multipart com as partes `request` = JSON e `file` com filename `"file"`, content-type `image/png` e os bytes; sem header `application/json`); `TestDiscordCallWithFileNoMimeDefaultsToOctetStream` (sem MIME → `application/octet-stream`); `TestDiscordCallStillSendsPlainJSON` (o caminho JSON não mudou: body cru + `application/json`); `TestDiscordCallWithFileRateLimitedDecodes` (429 com o corpo de erro do relay volta como `*DiscordAPIError` `rate_limited` com `retryAfterMs` — o driver retenta em cima dele). O fake (`ingress_test.go`) passou a gravar o `Content-Type` no `discordCallRecord`. `go/internal/connectors/discord_upload_test.go` — `TestDiscordUploadSendsOpWithFilename` (op upload, filename, replyTo null, sem content, bytes + MIME passados); `TestDiscordUploadSkipsEmptyMissingAndOversized` (vazio, inexistente e limite+1 pulados; só o bom é enviado, com replyTo); `TestDiscordUploadSkipsFailedCall` (falha `forbidden` → skipped); `TestDiscordUploadWithoutFileCallIsHonest` (sem seam ligado → skipped, sem panic); `TestDiscordPostFileWithText` (content + filename, id de volta); `TestDiscordPostFileWithTextBlankCaptionSendsNothing` (caption em branco → nada enviado); `TestDiscordPostFileWithTextRefusedBeforePostIsNull` (`unknown_guild` → `("", nil)`); `TestDiscordPostFileWithTextPossiblyPostedFails` (`discord_failed` → erro); `TestDiscordUploadRateLimitRetry` (rate_limited 2× com `retryAfterMs` 2000 → 3 tentativas, sleeps `[2s 2s]`). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** uma só — no bloco do ingress em `daemon.go`, ao lado da linha `svc.Messaging.DiscordCall = ing.DiscordCall` (`daemon.go:209`), adicionar `svc.Messaging.DiscordCallWithFile = ing.DiscordCallWithFile`. Sem ela o seam do registry fica nil e todo upload falha honestamente: no `Upload` o arquivo vira skipped; no `PostFileWithText` o `callFile` retorna o erro honesto, que não é `refusedBeforePost`, então a chamada falha. O `discordDriverForLocked` já lê o seam do registry, então nenhuma outra fiação é necessária.

**Desvios deliberados (documentados no código):** (1) o `DiscordCall` original não mudou de assinatura — o multipart vive num método novo `DiscordCallWithFile`, em vez de um parâmetro opcional como no Bun (o `discord(request, decode, file?)` do Bun é um só método; em Go a assinatura existente é o seam ligado pelo daemon e pelos testes, então o novo caminho é um método separado com o helper compartilhado por baixo); (2) nenhum caminho de driver chama `Upload`/`PostFileWithText` ainda — são a superfície de envio para o próximo consumidor (uma resposta do agente com arquivo); (3) o `redirect: "error"` do fetch do Bun não é espelhado — o `http.DefaultClient` do Go segue redirects como já fazia no caminho JSON (fora do escopo desta lane, mesmo comportamento anterior).

**Não feito (follow-up):** ligar `Upload`/`PostFileWithText` a um consumidor (resposta do agente com arquivo no Discord — hoje o turno só posta texto); resolver nomes de exibição do Slack via `users.info`; cabeçalho completo do prompt do Bun.

PERGUNTAS ao orquestrador: (1) **O multipart é `request` + `file` (nome `"file"`), não `payload_json` + `files[0]` — confirmado?** É o que o `SignalIngress.discord` do Bun monta; implementado assim. (2) **Algum driver hoje precisa enviar arquivo pelo Discord?** Não — `Upload`/`PostFileWithText` existem sem chamador; a próxima lane é ligá-los à resposta do agente com arquivo, ou ficam parados? (3) Próxima lane: resposta do agente com arquivo no Discord, `users.info` do Slack, ou outra?

2026-12-09 — Resposta do agente com arquivo no Discord (P3 item 4, Conectores #14): o `Upload`/`PostFileWithText` do Discord existia sem chamador — o turno postava só texto. Agora a resposta do turno com arquivos os envia pelo Discord. Lane `deivinho/go-p2-discord-answer-files`, base `3b01515`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `MessagingThreads.#finished` (`messaging-threads.ts:1140-1160`) lê `readConversation(agentId, threadId)` e resolve os anexos de cada mensagem do turno via `MailboxStore.resolveAttachment` (drafts → arquivos da mensagem → `generatedAttachments`, isto é, arquivos que as ferramentas do agente guardaram via `storeGeneratedAttachment`) em `MessagingAnswerFile{name, path, mimeType}`; `#activity` finished/completed (`messaging-service.ts:2090-2150`): `#deliverFinal` posta o texto da resposta via `postAnswer` PRIMEIRO; DEPOIS `adapter.upload(target, files)` — os arquivos como mensagens separadas; os pulados geram um post `filesSkipped` com o texto `"Some files were not sent: {names}."` (verbatim de `packages/i18n/src/messages/en/status/messaging.ts:31`); `firstId` vira `rememberPost(target, firstId, "Files: names")`. `postFileWithText` é usado SÓ em `#outboundPost` (post explícito da app, um arquivo + caption), NUNCA no caminho da resposta do turno. `finalPost`: sem resposta + `sendsFiles && files.length` → texto `""` (sem o texto "noAnswer"); os arquivos ainda sobem. Telegram/Slack do Bun seguem o mesmo padrão (`upload` depois do texto). Correção da premissa da lane: **o pipeline de turno do Go não tem nenhum produtor de arquivos de resposta** — o turn driver persiste a resposta do assistente com `InsertMessage` puro (`turns.go:609`, nunca com anexos), o ACP devolve só texto e os seams `TurnRunner`/`TurnRunnerToThread` devolvem `(reply, status, err)` sem turnID; em produção o passo de upload vai encontrar zero arquivos até existir uma lane de produtor (ferramenta do agente guardando o anexo gerado + turno persistindo-o na mensagem do assistente).

Implementado: `go/internal/connectors/messaging.go` — os seams `TurnRunner` e `TurnRunnerToThread` agora devolvem `(turnID, reply, status, err)` (o turnID é o `messageID` da mensagem do usuário persistida pelo turno, que vira o `turnId` da resposta); `go/internal/connectors/telegram_threads.go` — a interface `MessagingThreads` ganhou `TurnMessages(ctx, threadID, turnID) []MessageRow` (só mensagens do turno, na ordem); `go/internal/teamapi/messaging_threads.go` — `SQLStore.TurnMessages` (WHERE thread_id + turn_id, ORDER BY ordinal; sem o `author != "user"` no SQL — o filtro é do chamador, como no Bun). `go/internal/connectors/discord_answer_files.go` (novo) — `discordFilesSkippedText` (o texto verbatim do Bun); `Registry.discordAnswerFiles` (coleta as mensagens não-usuário do turno, cada anexo resolvido via `files.Store.Resolve(id)`; id sem resolução é descartado silenciosamente — paridade com o `resolveAttachment` null do Bun, não conta como skipped); `Registry.uploadDiscordAnswerFiles` (upload depois do texto, nota filesSkipped quando há pulados; nunca falha — a nota que falha é só logada). `go/internal/connectors/discord_transport.go` — `receiveDiscordMessage` usa o novo seam (coleta os arquivos do turno, texto primeiro via `settleDiscordWorking`, depois upload, reação done); resposta vazia com arquivos: o working post é removido e os arquivos sobem sem texto "noAnswer" (paridade com o `finalPost` do Bun); falha do post do texto derruba os arquivos junto (o Bun re-tenta o post final — sem retry aqui, a falha é terminal para o turno); turno que falha, ocupado ou interrompido não sobe nada. `go/internal/connectors/slack_transport.go` e `telegram_transport.go` — só o ajuste de destructuring para o seam de 4 valores (`_, reply, _, err`), sem mudança de comportamento; o consumidor de arquivos de resposta do Telegram/Slack continua pendente. `go/internal/connectors/telegram_threads_test.go` — `fakeMessagingThreads` ganhou `turnMessages` + `TurnMessages`; `blockingTurnRunner`/`fakeTurnRunner`/`fakeThreadRunner` ganharam `turnID` (padrão `"turn-1"`).

Testes herméticos: `go/internal/connectors/discord_answer_files_test.go` — `TestDiscordFilesSkippedText` (o texto verbatim do Bun); `TestDiscordAnswerFilesCollectsAssistantAttachments` (store real de arquivos + fake de threads: 1 arquivo resolvido, anexo de mensagem de usuário ignorado, id sem resolução descartado); `TestDiscordAnswerFilesNeedsStores` (sem stores / sem turnID → nada); `TestDiscordTransportAnswerFilesUploadAfterText` (o texto é editado no working post, depois 1 op `upload` com filename `report.txt` e os bytes, sem nota de skipped); `TestDiscordTransportAnswerFilesSkippedNote` (o upload falha → nota `"Some files were not sent: report.txt."` como segundo createMessage); `TestDiscordTransportAnswerFilesEmptyReply` (resposta vazia: sem edit, working post removido, arquivo sobe); `TestDiscordTransportAnswerFilesNotOnFailedTurn` (turno que falha → 0 chamadas de arquivo); `TestDiscordTransportAnswerFilesLegacyRunnerTextOnly` (sem link store nem thread runner: o legacy serve a mensagem e nenhum arquivo sobe). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** duas, nas closures dos runners em `daemon.go:320,327` — `d.connectors.Messaging.TurnRunner = func(ctx context.Context, agentID, text string, draftIDs []string) (string, string, error) { ... d.turns.SendMessageWithFiles(...) }` e a `TurnRunnerToThread` análoga com `SendMessageToThreadWithFiles`: as duas precisam devolver o turnID (`turnID, status, reply, err := d.turns.SendMessageWithFiles(...); return turnID, reply, status, err` — o `SendMessageWithFiles` do turn driver já devolve o turnID como segundo valor; o `SendMessageToThreadWithFiles` idem). Sem isso o transport recebe `""` e `discordAnswerFiles` retorna nil — o texto continua postando, os arquivos nunca sobem. Nada mais a ligar: `MessagingThreads` e `Files` já estão fiados no daemon, e `DiscordCallWithFile` já foi ligado pela lane anterior.

**Desvios deliberados (documentados no código):** (1) quando o post do texto falha, os arquivos são descartados em vez de re-tentar o post final como o Bun — a falha é terminal para o turno; (2) `PostFileWithText` continua sem chamador no caminho do turno (o Bun só o usa no `#outboundPost`, que não existe no Go — o turno usa `Upload`); (3) a reação "done" agora também acontece quando a resposta é vazia mas há arquivos (o Bun reage done; o caminho vazio-sem-arquivos continua sem reação, como antes); (4) o `given` em memória / `HistoryCursor` não é tocado por esta lane.

**Não feito (follow-up):** o produtor de arquivos de resposta (a ferramenta do agente guardar o anexo gerado + o turno persistir anexos na mensagem do assistente — sem ele, o upload encontra zero arquivos em produção); consumidores de arquivos de resposta no Telegram e no Slack (os drivers deles têm upload); o `#outboundPost` equivalente (`PostFileWithText` com caption, post explícito da app); resolver nomes de exibição do Slack via `users.info`; cabeçalho completo do prompt do Bun.

PERGUNTAS ao orquestrador: (1) **O turno do Go carrega arquivos na resposta?** Não — o turn driver persiste a resposta com `InsertMessage` puro e o ACP devolve só texto; o upload desta lane só encontra arquivos quando um produtor existir. A próxima lane é o produtor (ferramenta do agente + persistência na mensagem do assistente)? (2) **O texto vai junto com o arquivo ou em mensagem separada?** Separada — confirmado no Bun: o texto posta primeiro via `postAnswer`, depois `upload` manda cada arquivo como mensagem própria; `postFileWithText` é só para `#outboundPost`, não para a resposta do turno. (3) Próxima lane: produtor de arquivos de resposta, consumidores Telegram/Slack, ou outra?

2026-12-09 — Produtor de arquivos de resposta do turno (P3 item 4, Conectores #14): o upload do Discord encontrava zero arquivos em produção porque o turn driver persistia a resposta com `InsertMessage` puro e o ACP devolve só texto. Agora o turno anexa à mensagem do assistente os arquivos que o texto da resposta menciona, e o `TurnMessages`/`discordAnswerFiles` os encontra. Lane `deivinho/go-p2-answer-file-producer`, base `d0d2d96`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): o produtor é `AttachmentGateway.attachAnswerFiles` (`attachment-gateway.ts:89-171`, chamado de `turn-lifecycle.ts:3689-3690` depois de um turno completado e não-silencioso): `answerFilePaths(latestAssistant.text)` extrai caminhos do próprio texto da resposta (`answer-file-paths.ts:35` — URLs `file://` decodificadas, spans de código, caminhos absolutos `~/`, `/`, `X:\`, pontuação final removida, extensões = imagens png/jpg/jpeg/gif/webp/avif + mídia mp3/mov + mp4 + zip + pdf/doc/docx/odt/rtf/xls/xlsx/ods/ppt/pptx/odp/csv/txt/md; ordem: file URLs, code spans, absolutos; dedup por Set), depois o gateway abre cada fonte só no escopo workspace-ou-shared (`WORKSPACE_OR_SHARED`, `allowAnyReadablePath: false`), recusa symlinks (`lstat` + `O_NOFOLLOW`), exige o caminho resolvido dentro da workspace root, da shared root ou das pastas efetivas do agente, copia para `generated/<id>/<nome>` via `stageGenerated` (`attachment-files.ts:385-460`, 100 MiB/arquivo e 250 MiB total), dedupa por sha256 contra os anexos do turno (`#withoutTurnCopies`), cap 10 (`INPUT_LIMITS.attachments`), 25 MiB por arquivo (`ANSWER_FILE_BYTES`), anexa a `answer.attachments` e persiste conversa + anexos gerados juntos (`persistGeneratedAttachmentsWithConversation`). `answerFileExtension` (`attachment-files.ts:141-145`): extensão após o último `.` do basename, minúscula, sem contar `.` final. `workspacePathFromInput` (`workspace-paths.ts:42-56`): `~/OpenBot/Agents/<id>/` → workspace root, `~/OpenBot/Bots/<legacyId>/` → legacy, `~/` → homedir, absoluto como está, relativo → workspace root; `sharedPathFromInput` (`:33-40`): `~/OpenBot/Shared/`, `OpenBot/Shared/`, `Shared/` → shared root. O segundo produtor do Bun é a mídia gerada: ferramentas de imagem/vídeo chamam `storeGeneratedAttachment` (`mailbox-store.ts:4210-4245`, bytes ou sourcePath) e o id chega à resposta só pelo mecanismo de caminho-no-texto — não há ferramenta de mídia no host Go, então não há equivalente a portar. `#finished` (`messaging-threads.ts:1059-1097`) lê as mensagens do turno e resolve cada anexo via `MailboxStore.resolveAttachment` (draft → `resolveDraft`; anexo de mensagem → `resolveTransfer` salvo `deletedAt`; anexo gerado → `resolveTransfer` salvo `deletedAt`; senão null).

Implementado: `go/internal/files/generated.go` (novo) — `Store.SaveGenerated(srcPath)` (copia via staging + `SaveAttachment`, devolve summary + sha256; recusa não-arquivo regular; o arquivo de origem sobrevive — `SaveAttachment` move, então o produtor copia primeiro), `Store.AttachmentSHA256(id)` (sha256 registrado no metadata, para o dedupe contra os anexos do turno), `mimeByExtension` (mapa explícito das 25 extensões de arquivo de resposta, default `application/octet-stream`); `go/internal/turns/answer_files.go` (novo) — `answerFilePaths` (porte fiel: file URLs decodificadas, code spans, absolutos com boundary manual — RE2 não expressa o lookbehind do Bun, então o scan resume logo após cada caminho casado para o separador compartilhado ainda limitar o próximo; ordem e dedupe do Bun), `attachAnswerFiles` (só turno completado e não-silencioso, com file store; dedupe por basename já anexado no turno e por sha256 — a cópia stageada do duplicado é apagada de novo; cap 10; cada pulo é logado, o turno nunca falha por ele), `saveAnswerFile` (resolve + regular + ≤25 MiB + `SaveGenerated`), `resolveAnswerPath` (workspace `<workDir>/Agents/<agentID>`, shared → `<workDir>/Shared/`, `~/` → homedir, absoluto como está, relativo → workspace e depois work dir; symlink direto recusado via `Lstat`, pais resolvidos via `EvalSymlinks`, e o caminho resolvido tem que estar estritamente dentro da workspace ou do work dir); `go/internal/turns/turns.go` — `runTurn` agora chama `attachAnswerFiles` quando o turno completa com resposta não-vazia e persiste com `InsertMessageWithAttachments` quando há resumos, senão o `InsertMessage` de antes.

Testes herméticos: `go/internal/files/generated_test.go` — `TestSaveGeneratedCopiesIntoStore` (summary id/nome/mime, sha, origem intacta, `Resolve` funciona, `AttachmentSHA256` casa), `TestSaveGeneratedRejectsNonFiles` (ausente e diretório), `TestSaveGeneratedMimeByExtension` (tabela das 25 extensões + default), `TestAttachmentSHA256Unknown`; `go/internal/turns/answer_files_test.go` — `TestAnswerFilePaths` (tabela: absoluto, file URL com `%20`, code span, `~/`, `C:\`, pontuação final, extensão ruim, relativo ignorado, dedup, ordem Bun), `TestAttachAnswerFiles` (workspace + shared anexados, origem intacta, `Resolve` casa), `TestAttachAnswerFilesSkips` (fora do escopo, symlink, 26 MiB, `.exe`, basename já anexado, mesmo conteúdo com outro nome, cap 10), `TestAttachAnswerFilesQuietAndNoStore`, `TestTurnAnswerFilesPersisted` (e2e via stub ACP modo `"reply"`: mensagem com o caminho → resposta o ecoa → arquivo persistido na mensagem do assistente, `TurnMessages` o encontra, `Resolve` casa), `TestTurnWithoutAnswerFilesPersistsPlainly` (sem caminho → mensagem sem chave `attachments`, comportamento anterior intacto). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma. `turns.Options.Files` já é fiado pelo daemon (`daemon.go:282`, `Files: d.files`) e o hook vive dentro de `runTurn`; o produtor não precisa de wiring novo. O que continua pendente é a closure do runner da lane anterior (`daemon.go:320,327`, turnID no seam) — sem ela o `discordAnswerFiles` recebe `""` e nada sobe, mesmo com o produtor.

**Desvios deliberados (documentados no código):** (1) o caminho resolvido tem que estar dentro da workspace do agente ou do work dir — o Bun aceita também as pastas efetivas do agente (`effectiveAgentFolders`), que o Go não modela; (2) `~/OpenBot/Agents/<id>/` casa só o próprio agente (o Bun aceita qualquer agente no prefixo e resolve para a workspace dele); (3) `~/OpenBot/Bots/<legacyId>/` (legacy) não é mapeado — sem equivalente no Go; (4) o erro de um arquivo pulado é só logado, sem a nota `(Files that did not arrive:...)` do Bun — essa nota existe no caminho de download inbound, não no de resposta; (5) o cursor de `given`/`HistoryCursor` não é tocado.

**Não feito (follow-up):** consumidores de arquivos de resposta no Telegram e no Slack (os drivers deles têm upload — o Discord já tem); o `#outboundPost` equivalente (`PostFileWithText` com caption, post explícito da app); ferramenta de mídia gerada no host Go (não existe ferramenta de imagem/vídeo no ACP Go — o produtor por caminho-no-texto é o mecanismo do Bun e já está implementado); resolver nomes de exibição do Slack via `users.info`; cabeçalho completo do prompt do Bun.

PERGUNTAS ao orquestrador: (1) **O ACP devolve anexo gerado?** Não — o `prompt` do ACP devolve só texto; o produtor é o caminho-no-texto do Bun, implementado aqui. (2) **De onde vem o arquivo da resposta no Bun — ferramenta do agente ou draft?** Dos dois, pelo texto: a ferramenta do agente guarda o arquivo gerado (`storeGeneratedAttachment`) ou escreve na workspace, e o `attachAnswerFiles` extrai os caminhos mencionados na resposta; drafts do agente não entram nesse caminho. (3) O desvio (1) — aceitar só a workspace do próprio agente + work dir — está ok, ou o Go deve modelar as pastas efetivas do agente como o Bun?

2026-12-09 — Arquivos de resposta no Telegram e no Slack (P3 item 4, Conectores #14): o Discord já enviava os arquivos da resposta depois do texto (`d0d2d96`) e o produtor (`3078d98`) os persiste na mensagem do assistente; o Telegram e o Slack ainda respondiam só com texto. Agora os dois consomem os mesmos arquivos. Lane `deivinho/go-p2-telegram-slack-answer-files`, base `3078d98`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `#deliverFinal` (`messaging-service.ts:2090-2150`): o texto posta primeiro via `postAnswer`; DEPOIS, só quando `activity.type === "finished" && activity.status === "completed" && activity.files.length`, `adapter.upload(target, activity.files)` — cada arquivo como mensagem própria; os pulados geram um post com o texto verbatim `status.messaging.filesSkipped` = `"Some files were not sent: {names}."` (`packages/i18n/src/messages/en/status/messaging.ts:31`); se o post do texto falha, o upload nunca roda. `firstId` vira `rememberPost(target, firstId, "Files: names")`. Telegram `upload` (`telegram-driver.ts:186-213`): por arquivo, `stat` (vazio ou acima de `TELEGRAM_FILE_BYTES_LIMIT = 20 MiB` → skipped, `packages/contracts/src/signal-protocol/telegram-route.ts:15`), `#call("sendDocument", {chat_id, file_name: name.slice(0,255) || "file", ...telegramPlacement(target)})` → ticket com `uploadToken` (sem token → erro do adapter), depois `#gateway.upload(token, file.path)` → message id; retorna `{skipped, firstId}`. O upload do gateway (`src/main/telegram-files.ts:69-93`, `uploadTelegramFile`): `POST {origin}/v1/telegram/uploads/<uploadToken>` (`TELEGRAM_UPLOADS_PATH`, `telegram-route.ts:16`), `Content-Type: application/octet-stream`, bytes crus, timeout 60 s, redirect → erro; resposta `{ok: true, messageId}` → id, senão `TelegramCallError(errorCode, description, retryAfter)`; vazio/acima do limite → 413 `file_too_large`. Sem retry no upload do gateway (o retry vive no `#call` do `sendDocument`, só 429). Slack `upload` (`slack-driver.ts:235-267`): por arquivo, lê os bytes (vazio ou acima de `UPLOAD_BYTES = 100 MiB` → skipped), `files.getUploadURLExternal {filename, length}` → `upload_url` + `file_id` (sem eles → erro → skipped), `uploadBytes(upload_url, bytes, mimeType)`, acumula `{id, title}`; depois do loop, se algum subiu, `files.completeUploadExternal {files, channel_id, thread_ts}`; retorna `{skipped, firstId: null}`. `#fileChannel` (`slack-driver.ts:274`): alvo que é user id (`SLACK_USER_ID = /^[UW][A-Z0-9]+$/`) vira DM via `conversations.open`. `uploadBytes` (`slack-web-api.ts:131-151`): POST dos bytes na URL, `content-type` = mime ou `application/octet-stream`, redirect → erro, não-2xx → `SlackApiError("files.upload", "http_<status>")`, com o trust check antes (`#trusted`: origem default só https `slack.com` / `*.slack.com`; origem custom só a mesma origem). Correção da premissa da lane: **o Telegram não tinha upload no Go** — o ingress tinha só `DownloadTelegramFile`, e **o Slack não tinha upload por URL externa** — o `SlackWebAPI` tinha só `Call`/`Download`/`RevokeToken`; os dois precisaram do caminho novo. E sim para as duas dúvidas do briefing: o Telegram usa `sendDocument` e o Slack usa URL externa (`files.getUploadURLExternal` + `files.completeUploadExternal`), não `files.upload` direto — e nos dois o texto vai primeiro e os arquivos depois, como mensagens separadas, com a nota de pulados.

Implementado: `go/internal/ingress/telegram_files.go` — `telegramUploadsPath = "/v1/telegram/uploads"` + `Ingress.UploadTelegramFile(ctx, uploadToken, path) (int64, error)` (espelho do download: origem da última ticket, 60 s, redirect recusado, vazio/acima de 20 MiB → `ErrTelegramFileTooLarge`, resposta `{ok, messageId}` ou `*CallError` com errorCode/description/retryAfter do relay, ou o status HTTP com `"upload_failed"` sem corpo de erro; sem conexão → erro honesto). `go/internal/connectors/answer_files.go` (novo) — `messagingAnswerFile{Path, Name, MIMEType}`, `messagingFilesSkippedText` (o texto verbatim do Bun, compartilhado) e `Registry.answerFiles(ctx, threadID, turnID)` (o coletor do Discord, extraído: mensagens não-usuário do turno via `TurnMessages` + `Resolve`; id sem resolução descartado silenciosamente, sem stores/turnID/threadID → nada). `go/internal/connectors/discord_answer_files.go` — `discordAnswerFiles` agora delega ao coletor compartilhado (conversão fina para `discordUploadFile`); `discordFilesSkippedText` delega ao texto compartilhado; testes existentes intactos. `go/internal/connectors/telegram_upload.go` (novo) — `telegramUploadBytesLimit = 20 MiB`, `TelegramDriver.Upload(ctx, threadKey, replyTo, files) (skipped, firstID)` (por arquivo: stat, `sendDocument` via `callTelegram` com o retry 429 do Bun, ticket sem `fileToken` → skipped, `uploadFile` nil → skipped, erro do upload → skipped; `file_name` com slice UTF-16 em 255 ou `"file"`; placement via `telegramPlacement`); campo `uploadFile` no driver, ligado em `telegramDriverFor` a partir do seam. `go/internal/connectors/messaging.go` — seam novo `Registry.TelegramFileUpload func(ctx, uploadToken, path) (int64, error)` ao lado de `TelegramFileDownload`. `go/internal/connectors/slack_api.go` — `SlackWebAPI.UploadBytes(ctx, uploadURL, data, mimeType)` (trust check, POST com o MIME ou `application/octet-stream`, redirect → erro, não-2xx → `*SlackAPIError` `http_<status>`; sem retry 429 — o `uploadBytes` do Bun é um fetch puro); `trustedDownloadURL` virou `trustedSlackURL` (mesma regra, cobre download e upload). `go/internal/connectors/slack_upload.go` (novo) — `slackUploadBytesLimit = 100 MiB`, `SlackDriver.Upload(ctx, channelID, threadTS, files) (skipped)` (`#fileChannel` com `conversations.open` para user id; por arquivo: lê bytes, `files.getUploadURLExternal {filename, length}`, `uploadBytes`, acumula `{id, title}`; `files.completeUploadExternal` com `thread_ts` omitido quando vazio; falha na conclusão → todos os subidos contam como skipped, porque nunca chegaram ao canal); campo `uploadBytes` no driver, ligado em `slackDriverForLocked` a partir de `SlackWebAPI.UploadBytes`. `go/internal/connectors/telegram_transport.go` e `slack_transport.go` — o `run` agora devolve `(turnID, reply, err)` (o seam já devolvia 4 valores; só o turnID era descartado); depois do texto (ou com resposta vazia) os arquivos do turno sobem via `uploadTelegramAnswerFiles`/`uploadSlackAnswerFiles` (nota filesSkipped quando há pulados); turno ocupado, falho ou interrompido não sobe nada; falha do post do texto derruba os arquivos junto; sem arquivos o caminho é byte-idêntico ao anterior.

Testes herméticos: `go/internal/ingress/telegram_files_test.go` — `TestIngressUploadTelegramFile` (fake Signal com o handler de upload: bytes + content-type + token gravados, messageId 42; vazio e 21 MiB → `ErrTelegramFileTooLarge`; relay 404 com corpo de erro → `*CallError` 404 com a descrição) e `TestIngressUploadTelegramFileNeverConnected` (sem conexão → erro); o fake (`ingress_test.go`) ganhou `uploadRecords`/`uploadStatus`/`uploadBody`. `go/internal/connectors/answer_files_test.go` — `TestMessagingFilesSkippedText` (verbatim), `TestAnswerFilesCollectsAssistantAttachments` (1 resolvido, usuário ignorado, id sem resolução descartado), `TestAnswerFilesNeedsStoresAndTurnID`. `go/internal/connectors/telegram_upload_test.go` — driver: `TestTelegramDriverUploadAfterText` (`sendDocument` com chat_id numérico, file_name, `message_thread_id` 5 e `reply_parameters` 7; upload com token e path; firstID 42), `TestTelegramDriverUploadSkips` (vazio, 21 MiB, inexistente; só o bom sobe), `TestTelegramDriverUploadNoTokenSkips`, `TestTelegramDriverUploadFailureSkips`, `TestTelegramDriverUploadNoSeamSkips`, `TestTelegramDriverUploadFileName` (255 / `"file"`); transport: `TestTelegramTransportAnswerFilesUploadAfterText` (texto editado no working post, depois 1 sendDocument + upload, sem nota), `TestTelegramTransportAnswerFilesSkippedNote` (upload falha → nota verbatim como segundo sendMessage), `TestTelegramTransportAnswerFilesEmptyReply` (resposta vazia: working post removido, arquivo sobe), `TestTelegramTransportNoAnswerFilesNoUpload` (sem store → 0 sendDocument). O fake (`connect_test.go`) ganhou o caso `sendDocument` (ticket default `{"fileToken":"tok-1"}`). `go/internal/connectors/slack_upload_test.go` — driver: `TestSlackDriverUploadAfterText` (getUploadURLExternal com filename/length, bytes + MIME no upload, complete com channel_id + files `[{id F1 title report.txt}]` sem thread_ts), `TestSlackDriverUploadThreadAndDM` (thread_ts no complete; user id → `conversations.open` + complete no DM), `TestSlackDriverUploadSkips` (vazio, 101 MiB, inexistente), `TestSlackDriverUploadURLFailureSkips`, `TestSlackDriverUploadBytesFailureSkips` (500 → sem complete), `TestSlackDriverUploadCompleteFailureSkipsAll`, `TestSlackDriverUploadNoSeamSkips`; `TestSlackWebAPIUploadBytes` (origem do fixture ok, URL externa recusada, 500 → `SlackAPIError` `http_500`); transport: `TestSlackTransportAnswerFilesUploadAfterText` (texto primeiro, depois bytes + complete, só 1 postMessage sem nota), `TestSlackTransportAnswerFilesSkippedNote` (upload 500 → nota verbatim), `TestSlackTransportAnswerFilesEmptyReply` (resposta vazia: arquivo sobe), `TestSlackTransportNoAnswerFilesNoUpload` (sem store → nenhuma chamada de upload, esperado até a reação done). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** uma só — no bloco do ingress em `daemon.go`, ao lado da linha `svc.Messaging.TelegramFileDownload = ing.DownloadTelegramFile` (`daemon.go:193`), adicionar `svc.Messaging.TelegramFileUpload = ing.UploadTelegramFile`. Sem ela o seam fica nil e todo arquivo de resposta do Telegram vira skipped com log (o texto continua postando). O Slack não precisa de fiação nova: `SlackAPI` já é fiado no daemon e o `uploadBytes` sai dele em `slackDriverForLocked`.

**Desvios deliberados (documentados no código):** (1) o Go não lembra os posts de saída no chat state (texto ou arquivos) — o Bun lembra o primeiro arquivo enviado (`rememberPost` / `rememberThread` para threads de fórum); (2) falha do `files.completeUploadExternal` conta os arquivos como skipped (o Bun falha o efeito de upload inteiro — aqui o upload nunca falha, a nota filesSkipped cobre); (3) quando o post do texto falha, os arquivos são descartados em vez de re-tentar o post final como o Bun — mesmo desvio já documentado na lane do Discord; (4) a reação "done" agora também acontece quando a resposta é vazia mas há arquivos (paridade com o Discord; o caminho vazio-sem-arquivos continua sem reação, como antes).

**Não feito (follow-up):** o `#outboundPost` equivalente (`PostFileWithText` com caption, post explícito da app); lembrar os posts de saída no chat state (`rememberPost`/`rememberThread`); resolver nomes de exibição do Slack via `users.info`; cabeçalho completo do prompt do Bun; persistir o `given` via queue mirror.

PERGUNTAS ao orquestrador: (1) **Telegram usa `sendDocument` e Slack usa URL externa — confirmado?** Sim, é o que o Bun faz: Telegram `sendDocument` + upload no relay (`/v1/telegram/uploads/<token>`), Slack `files.getUploadURLExternal` + POST dos bytes + `files.completeUploadExternal` (não há `files.upload` direto no caminho de resposta). (2) **A falha do `completeUploadExternal` contando como skipped está ok?** O Bun falha o upload inteiro nesse caso; aqui os arquivos viram skipped com a nota — o canal nunca os recebe nos dois casos, mas o Go não falha o turno. (3) Próxima lane: `#outboundPost`, `users.info` do Slack, ou outra?

2026-12-09 — Nomes de exibição do Slack via `users.info` (P3 item 4, Conectores #14): o autor de uma mensagem do Slack era só o id (`U123`) no título do link, no contexto do turno e nas menções (`@U123`); o Bun resolve o nome de exibição. Agora o host resolve via `users.info`, com cache. Lane `deivinho/go-p2-slack-users-info`, base `139571d`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `SlackAdapter.authorName` (`slack-driver.ts:397-421`): cache em memória `#names` (Deferred por user id, **sem TTL** — vale a vida do adapter); chama `users.info {user}`; candidatos em ordem `profile.display_name`, `profile.real_name`, `user.real_name`, `user.name` (primeiro não-vazio, trimado; senão o id); na falha, se temporário (`isTemporaryLookupFailure`: não é erro de conexão E (não é `SlackApiError` OU código começa com `http_` OU está em `{ratelimited, internal_error, fatal_error, service_unavailable, request_timeout}`)) apaga a entrada do cache para a próxima tentativa; senão o Deferred completa com o id (a falha permanente é cacheada como o id). Chamadas concorrentes para o mesmo usuário compartilham o Deferred em voo. `#author` (`:383-395`): o próprio bot vira `"OpenBot"`; `bot_id` ou sem `user` vira `<username|bot_profile.name> (bot)` (fallback `"a bot"`). `mentionNames` (`messaging-mentions.ts`): até 20 ids distintos, concorrência 4, deadline 1_500 ms; falha por id vira `""` e é filtrada; nomes com whitespace colapsado; só entram no mapa nomes diferentes do id. `#receive` (`messaging-service.ts:1375-1392`): `authorName` com deadline 5 s (`RECEIVE_NAME_DEADLINE_MS`), fallback para o id no timeout; `mentioned` via `mentionNames` sobre `mentionedUserIds` + os da quote; `placeName` com o mesmo deadline. `#entries` (`slack-driver.ts:355-381`): `mentionNames` sobre os ids de menção dos textos do histórico, `withMentionNames` no texto, `#author` por mensagem.

Implementado: `go/internal/connectors/slack_names.go` (novo) — `Registry.slackUserName` (cache `slackUserNames` no Registry, chave workspace+`\x00`+user, sem TTL; `users.info` via `SlackWebAPI.Call`; sucesso — mesmo com fallback para o id — é cacheado; falha temporária não é cacheada; sem API/token → id), `slackUserNameFromInfo` (candidatos do Bun, em ordem), `slackTemporaryLookupError` (espelho do `isTemporaryLookupFailure`), `Registry.slackMentionNames` (até 20 ids, deadline 1,5 s, descarta nomes iguais ao id), `slackWithMentionNames` (Bun `withMentionNames`: `@id` → `@name` só quando há nome), `slackPlainMentionIDs` (ids `@id` do texto puro, dedupados); `go/internal/connectors/messaging.go` — campo `slackUserNames` + init no `NewRegistry`; `go/internal/connectors/slack_driver.go` — seam `nameOf` no driver (como o `uploadBytes`); `go/internal/connectors/slack_transport.go` — `slackDriverForLocked` liga o seam ao `slackUserName` do workspace; `receiveSlackMessage` resolve o autor (deadline 5 s) e as menções (1,5 s) depois do download e antes do link — o título do link e o texto do turno carregam o nome; `go/internal/connectors/slack_history.go` — `History` resolve autores e menções das entradas via `d.nameOf` (sem seam, o id fica); `go/internal/connectors/slack_transport.go` — comentário do `slackAuthorName` atualizado (o lookup existe agora).

Testes herméticos: `go/internal/connectors/slack_names_test.go` — `TestSlackUserNameFromInfo` (tabela de candidatos), `TestSlackUserNameCaches` (2 lookups → 1 chamada), `TestSlackUserNameTemporaryFailureNotCached` (`ratelimited` → 2 chamadas), `TestSlackUserNamePermanentFailureCachesID` (`user_not_found` → 1 chamada, id nas duas), `TestSlackUserNameNoAPI` (sem API → id), `TestSlackDriverHistoryResolvesNames` (autores e `@Beto` nas entradas), `TestSlackTransportResolvesAuthorAndMentions` (DM: texto `hi @Ana`, título do link `Deivi`, 2 chamadas; segunda mensagem reusa o cache, ainda 2), `TestSlackMentionNamesDropsIDsWithoutNames` (`@U9` sem nome fica `@U9`). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma. O `SlackAPI` já é fiado no daemon e o `nameOf` sai dele em `slackDriverForLocked`; o cache vive no Registry.

**Desvios deliberados (documentados no código):** (1) lookups concorrentes para o mesmo usuário podem disparar duas chamadas (o Bun compartilha o Deferred em voo; aqui o cache só é consultado antes da chamada — a segunda chamada sobrescreve com o mesmo nome); (2) `slackMentionNames` resolve em sequência (o Bun usa concorrência 4) — o deadline de 1,5 s limita a espera total do mesmo jeito; (3) o nome do próprio bot no histórico continua fora (o Go pula os posts do bot; o Bun os rotula `"OpenBot"` no `#author`).

**Não feito (follow-up):** `#outboundPost` equivalente; lembrar os posts de saída no chat state; cabeçalho completo do prompt do Bun; persistir o `given` via queue mirror; `placeName` do Slack via `conversations.info` (o título do link usa o nome do workspace, como antes).

PERGUNTAS ao orquestrador: (1) **Há cache com TTL no Bun?** Não — `#names` é um Map sem TTL, válido a vida do adapter; o Go espelha isso no Registry. (2) **O nome resolve também menções dentro do texto?** Sim — `mentionNames` sobre `mentionedUserIds` (+ os da quote) e `withMentionNames` no texto; implementado no transporte e no histórico. (3) Próxima lane: `#outboundPost`, `placeName` via `conversations.info`, ou outra?

2026-12-09 — Nome do lugar do Slack via `conversations.info` (P3 item 4, Conectores #14): o título do link de um canal do Slack usava o nome do workspace (`Workspace · hi there`); o Bun resolve o nome do canal. Agora o host resolve via `conversations.info`, com cache. Lane `deivinho/go-p2-slack-place-name`, base `4b1f5b7`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `SlackAdapter.placeName` (`slack-driver.ts:424-447`): cache em memória `#places` (Deferred por channel id, **sem TTL** — vale a vida do adapter, mesmo padrão do `#names`); chama `conversations.info {channel}`; com nome vira `#${channel.name}` (com o prefixo `#`); sem nome usável volta o id do canal; na falha, se temporário (`isTemporaryLookupFailure`, o mesmo de `authorName`) apaga a entrada do cache para a próxima tentativa; senão o Deferred completa com o id (a falha permanente é cacheada como o id). `#receive` (`messaging-service.ts:1375-1392`): `placeName` só quando `!isDirect`, com deadline 5 s (`RECEIVE_NAME_DEADLINE_MS`), fallback para o id do canal no timeout; o título é `isDirect ? authorName : \`${place} · ${named.slice(0, 80) || authorName}\``. `#promptContext` (`:1671-1688`): o lugar é `link.isDirect ? "direct message" : adapter.placeName(...)` — DM usa o literal `"direct message"`, nunca `conversations.info`; o lugar vai para o cabeçalho do prompt (`place: prompt.place` em `messaging-threads.ts:745`). `place` (`slack-driver.ts:471-500`) é outro método — resolve um lugar para a lista de lugares, devolvendo null para DM/grupo, arquivado ou sem membership; não é o do receive. Telegram e Discord verificados: não têm o problema — o Telegram devolve o título do chat do estado (`telegram-driver.ts:279`, sem lookup) e o Discord resolve o nome do canal via relay com cache (`discord-driver.ts:459`, mesmo padrão); foco só no Slack, como pedido.

Implementado: `go/internal/connectors/slack_places.go` (novo) — `Registry.slackPlaceName` (cache `slackPlaceNames` no Registry, chave workspace+`\x00`+channel, sem TTL; `conversations.info` via `SlackWebAPI.Call`; sucesso — mesmo com fallback para o id — é cacheado; falha temporária não é cacheada, via o mesmo `slackTemporaryLookupError` do `users.info`; sem API/token → id), `slackPlaceNameFromInfo` (`#`+nome, senão o id); `go/internal/connectors/messaging.go` — campo `slackPlaceNames` + init no `NewRegistry`; `go/internal/connectors/slack_events.go` — campo `placeName` em `slackInboundMessage` (mesmo padrão do `authorName`); `go/internal/connectors/slack_transport.go` — `receiveSlackMessage` resolve o lugar (deadline 5 s) depois do autor e antes do link, só para canais (DM nunca consulta); `slackLinkTitle` usa o nome resolvido (`#general · hi there`) e cai para o workspace quando o lookup não rodou.

Testes herméticos: `go/internal/connectors/slack_places_test.go` — `TestSlackPlaceNameFromInfo` (tabela: nome com `#`, branco → id, sem channel → id, não-string → id), `TestSlackPlaceNameCache` (2 lookups → 1 chamada), `TestSlackPlaceNameTemporaryFailureRetries` (`ratelimited` → 2 chamadas), `TestSlackPlaceNamePermanentFailureCachesID` (`channel_not_found` → 1 chamada), `TestSlackPlaceNameNoAPI` (sem API → id), `TestSlackTransportChannelTitleUsesPlaceName` (título `#general · hi there`, 1 chamada; segunda mensagem no canal reusa o cache, ainda 1), `TestSlackTransportDMTitleSkipsPlaceLookup` (DM: título `Deivi`, 0 chamadas a `conversations.info`), `TestSlackTransportChannelTitleFallsBackToWorkspace` (falha permanente → título `Workspace · hi there`, turno roda). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma. O `SlackAPI` já é fiado no daemon e o lookup sai dele; o cache vive no Registry.

**Desvios deliberados (documentados no código):** (1) na falha do lookup o título cai para o nome do workspace, como antes — o Bun titularia o link com o id do canal (`C1 · hi there`, fallback do `placeName`); o briefing da lane pede o workspace como fallback; (2) o lugar não aparece no texto do turno — o cabeçalho completo do prompt do Bun (`place: prompt.place`) não é construído no Go, então o lugar chega ao turno só pelo título do link, como o nome do autor; (3) lookups concorrentes para o mesmo canal podem disparar duas chamadas (mesma limitação do `slackUserName`: o Bun compartilha o Deferred em voo).

**Não feito (follow-up):** `#outboundPost` equivalente; lembrar os posts de saída no chat state; cabeçalho completo do prompt do Bun (o `place` do `#promptContext`, incluindo o literal `"direct message"` para DMs); persistir o `given` via queue mirror; o mesmo padrão de `placeName` no Discord (o transport do Discord também usa o workspace como lugar — `discord_transport.go:244` — enquanto o Bun resolve o nome do canal via relay com cache).

PERGUNTAS ao orquestrador: (1) **Há cache com TTL no Bun?** Não — `#places` é um Map sem TTL, válido a vida do adapter; o Go espelha isso no Registry. (2) **DM usa o nome do outro usuário?** Não via `placeName`: em DM o `#receive` nem chama o lugar — o título é o nome do autor, e o `#promptContext` usa o literal `"direct message"`; implementado assim (DM nunca consulta `conversations.info`). (3) **O fallback do título na falha está ok como workspace?** O Bun titularia com o id do canal; aqui o briefing pediu o workspace — é um desvio deliberado, documentado acima. (4) Próxima lane: `#outboundPost`, cabeçalho completo do prompt, ou outra?

2026-12-09 — `#outboundPost` do Discord (P3 item 4, Conectores #14): o `PostFileWithText` do driver do Discord existia sem chamador — nenhum caminho postava um arquivo + caption pedido pela app. Agora o Registry tem o `OutboundPost` do Bun, com `ParseMessagingPost` validando os argumentos da tool `messaging_post` e `PostEmbeds` no driver do Discord. Lane `deivinho/go-p2-discord-outbound-post`, base `4665e53`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `#outboundPost` (`messaging-service.ts:1751-1890`) é o post explícito que a app pede ao host — a tool MCP `messaging_post` (`messaging-tools.ts`: `postShape` — `connection`, `place`, `replyTo?`, `text?` trim ≤8_000, `files?` ≤10 paths, `embeds?`; ao menos um de texto/arquivos/embeds) via `outboundTool` (`messaging-threads.ts:444`), e as ações de send dos workflows via `discordSend`/`telegramSend`/`slackSend`. Não há rota Team API nem capability para ele nos contracts do pin — a superfície da app é a tool MCP + workflows. Ramos: sem conexão viva → `{error: "This connection does not run now.", failure: "not-running"}`; embeds fora do Discord → recusado verbatim; Telegram só no próprio chat → recusado verbatim; só arquivos → `adapter.upload` (nada enviado → erro verbatim "No file was sent: ..."); um arquivo + adapter com `postFileWithText` (só Discord e WhatsApp têm) → upload com caption, null cai para o caminho geral; senão texto primeiro (`postAnswer`, ou `postEmbeds` no Discord) e depois o upload, com `skippedFiles` e URL `https://discord.com/channels/{guildId}/{channelId}/{messageId}`. `postFileWithText` (`discord-driver.ts:257`): chunk único vira `content`, caption em branco/arquivo inválido/recusa antes do post → null, falha que pode ter postado → erro. `postEmbeds` (`:215`): primeiro chunk com os embeds no `createMessage`, resto sem. Telegram e Slack NÃO têm `postFileWithText` — um arquivo com caption cai no caminho geral (texto + upload). `upload` devolve `{skipped, firstId}` — Discord e Slack sempre null, só o Telegram reporta o primeiro id. `MESSAGING_NOT_RUNNING` = "This connection does not run now." (`messaging-threads.ts:257`). Embeds: `DISCORD_EMBEDS_LIMIT` 10, texto total 6_000, título 256, descrição 4_096, 25 campos (nome 256, valor 1_024), footer 2_048, autor 256, URL 2_048.

Implementado: `go/internal/connectors/outbound_post.go` (novo) — `Registry.OutboundPost(ctx, platform, workspaceID, target, text, files, embeds)` espelhando os ramos do Bun nas três plataformas (Discord: `PostFileWithText`/`PostAnswer`/`PostEmbeds`/`Upload`; Telegram: `Post`/`Upload` com `t<N>` → threadKey; Slack: `PostAnswer`/`Upload` com `slackFileChannel` e ping dos mencionados), `ParseMessagingPost` validando os argumentos da tool no formato do Bun, `OutboundTarget`/`OutboundPostResult`/`OutboundPing`; `go/internal/connectors/discord_embeds.go` (novo) — `DiscordEmbed` + validação estrita (chaves desconhecidas rejeitadas, limites do Bun, texto total ≤6_000) + `DiscordDriver.PostEmbeds` (primeiro chunk com embeds, resto sem); `go/internal/connectors/discord_driver.go` — `Post` delega ao novo `postMessage` (caminho simples byte-idêntico, com `embeds` só quando não-vazio, como o Bun).

Testes herméticos: `go/internal/connectors/outbound_post_test.go` — Discord texto (URL), arquivo+caption (só `upload` com `content`), caption em branco (cai para o geral, texto vazio não posta, arquivo sobe), só arquivos (skipped + sem message id), nada enviado (erro verbatim), texto+arquivos (texto primeiro), embeds (createMessage com embeds), embeds no Slack (recusa verbatim), not-running (desconhecida/desabilitada/sem seam; arquivos sem file seam), Telegram (texto, recusa de chat errado verbatim, só arquivos com id 42), Slack (texto com ping, só arquivos com bytes); `TestParseMessagingPost` (válido, chave desconhecida, faltando, texto em branco, nada a enviar, 11 arquivos, embed vazio, texto >8_000); `go/internal/connectors/discord_embeds_test.go` — validação (tabela: vazio, chave desconhecida, título longo, URL ftp, cor, timestamp, autor/footer sem nome/texto, 26 campos, 11 embeds, texto total >6_000), `discordEmbedTextLength`, `PostEmbeds` (com embeds, sem markdown, markdown longo em 2 chunks). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma. O `OutboundPost` usa os seams já fiados no daemon (`DiscordCall`/`DiscordCallWithFile`, `TelegramCall`/`TelegramFileUpload`, `SlackAPI`); nenhuma fiação nova.

**Desvios deliberados (documentados no código):** (1) **premissa corrigida — não há rota Team API nem capability**: o briefing pedia "a rota Team API correspondente, com a mesma capability do Bun", mas o Bun expõe o `#outboundPost` pela tool MCP `messaging_post` e pelos workflows — não existe rota/capability nos contracts do pin. O `OutboundPost` fica sem chamador até existir a superfície MCP no Go (o host não contribui MCP servers, `acp/client.go:582`) ou um produtor de workflows; (2) o Bun endereça a conexão pelo id opaco (`messaging-<uuid>`), o Go por (plataforma, workspaceId) — o mapeamento connectionId ↔ workspace continua em aberto; (3) o texto não é redatado (`redactPostText` do Bun mascara segredos registrados — o host Go não tem registro de segredos, e os transports postam o texto do agente como está); (4) `rememberPost` não é chamado — o Go não lembra posts de saída no chat state (desvio pré-existente); (5) `skippedReasons` nunca é preenchido — o `Upload` do Go nunca falha como um todo (só skips por arquivo); (6) o ping é devolvido no resultado, nunca gravado — o Go não tem pings store (`recordPings`); (7) texto em branco com arquivos e sem embeds não posta mensagem vazia — o Bun postaria um post vazio antes do upload, o Go pula o texto (o caminho do turno também nunca posta texto vazio); (8) `PostEmbeds` sem markdown posta `content: ""` com os embeds, como o Bun.

**Não feito (follow-up):** superfície MCP no Go (`messaging_post`/`messaging_list_places`/`messaging_history` como tools do agente — precisa da decisão de como o host expõe tools ao ACP); produtor de workflows (`discordSend`/`telegramSend`/`slackSend`); lembrar os posts de saída no chat state; cabeçalho completo do prompt do Bun; persistir o `given` via queue mirror; `placeName` no Discord.

PERGUNTAS ao orquestrador: (1) **Qual a rota/capability do `#outboundPost`?** Nenhuma — é a tool MCP `messaging_post` (+ workflows); o Go não tem superfície MCP nem produtor de workflows, então o `OutboundPost` não tem chamador ainda. A próxima lane é a superfície MCP, ou outra? (2) **Telegram/Slack têm equivalente ao `postFileWithText`?** Não — só Discord e WhatsApp; Telegram e Slack caem no caminho geral (texto + upload). (3) **O desvio do texto em branco está ok?** O Bun postaria uma mensagem vazia antes do upload; o Go pula o texto vazio. (4) **O mapeamento connectionId ↔ workspace?** O `ParseMessagingPost` valida o id opaco do Bun, mas o Go não tem como resolvê-lo para (plataforma, workspace) — criar esse mapeamento é outra lane?

2026-12-09 — Mapeamento connectionId ↔ workspace (P3 item 4, Conectores #14): o Bun endereça as conexões de messaging pelo id opaco (`messaging-<uuid>`), o Go por (plataforma, workspaceId) — o `OutboundPost` validava o id opaco sem conseguir resolvê-lo. Agora a tabela `projection_messaging_connections` (a mesma do Bun, migração 0025) é o mapeamento durável, com `OutboundPostByConnection` resolvendo o id antes de postar. Lane `deivinho/go-p2-connection-id-map`, base `48766f9`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `MessagingStore.ensureConnection(platform, workspaceId, workspaceName)` (`messaging-store.ts:112-127`) devolve a linha existente por (platform, workspace) ou insere `messaging-${randomUUID()}` com enabled=0 e relê; `connection(connectionId)` (`:103`) e `connectionForWorkspace(platform, workspaceId)` (`:94`) leem por id e por par; `updateConnection(connectionId, changes)` (`:129`) é um UPDATE com merge, no-op quando a linha não existe. Chamadas: grant open do Slack (`messaging-service.ts:835`) e do Discord (`:943`), link do Telegram (`:1202`), WhatsApp (`:514`) e whatsapp-agent (`:585`). O `#outboundPost` (`:1875`) começa com `const live = this.#live.get(connectionId); if (!live?.identity) return {error: MESSAGING_NOT_RUNNING, failure: "not-running"}` — id desconhecido é not-running, nunca um erro novo. O disconnect marca `updateConnection(record.connectionId, {enabled: false, lastErrorCode: null})` (`:502, :618, :871, :973, :1156`); o start marca `{enabled: true, lastErrorCode: null}` (`:697`). A tabela (`migrations/0025-messaging.ts:18`) tem `connection_id TEXT PRIMARY KEY`, platform, workspace_id, workspace_name, enabled CHECK(0,1), bot_user_id, app_id, orchestrator_agent_id, last_error_code, created_at, updated_at, UNIQUE(platform, workspace_id) — e o comentário diz que os tokens vivem no credential file cifrado, com chave `connection_id`.

Implementado: `go/internal/teamapi/messaging_connections.go` (novo) — `MessagingConnectionRecord` (mesmos campos do Bun), `MessagingConnectionChanges` (update parcial, nil mantém; `ClearLastErrorCode` zera o campo como o Bun), `EnsureMessagingConnection` (adota por (platform, workspace), senão insere `messaging-<uuid>` enabled=0; corrida no UNIQUE devolve a linha vencedora), `MessagingConnectionByID`, `MessagingConnectionForWorkspace`, `UpdateMessagingConnection` (no-op quando a linha não existe); `go/internal/connectors/connection_ids.go` (novo) — `MessagingConnectionStore` (seam para o SQLStore), `ensureMessagingConnectionID` (cache em memória nos dois sentidos + store; adota linha Bun-escrita, senão minta e persiste; vira enabled=1 no start como o Bun; falha do store só loga e cai para id process-local), `resolveMessagingConnectionID` (cache, depois store, senão desconhecido), `OutboundPostByConnection` (id desconhecido → not-running verbatim, como o `#live` do Bun); `go/internal/connectors/messaging.go` — campo `MessagingConnections` no Registry + mapas do cache, `Load` garante os ids das conexões restauradas (só quando o seam está fiado — sem seam os ids nascem lazy no primeiro uso, para um seam fiado depois do Load ainda adotar as linhas), `completeGrant` garante o id ao abrir o grant, `Disconnect` marca enabled=0 na linha e esquece o cache (a linha fica, o id segue resolvendo e o post responde not-running); `go/internal/connectors/telegram_link.go` — `LinkTelegramChat` garante o id ao linkar; `go/internal/connectors/outbound_post.go` — `OutboundPostByConnection` + comentários atualizados (o gap do mapeamento fecha; o `ParseMessagingPost` agora tem para onde resolver); `go/internal/connectors/messaging_store.go` — comentário atualizado (a tabela existe no Go também; as chaves do credential file seguem Go-style — re-key é gap à parte).

Testes herméticos: `go/internal/teamapi/messaging_connections_test.go` — `TestSQLStoreEnsureMessagingConnectionMintsID` (prefixo `messaging-`, enabled=0 no fresh, segundo ensure adota o mesmo id, ByID/ForWorkspace resolvem, desconhecidos dão nil), `TestSQLStoreUpdateMessagingConnection` (enable + bot id, update parcial preserva os demais campos, last error seta e limpa para NULL, update de id desconhecido é no-op), `TestSQLStoreMessagingConnectionSurvivesRestart` (fecha e reabre o store no mesmo dir: o mesmo id resolve, ensure não re-minta); `go/internal/connectors/connection_ids_test.go` — fake store em memória com a mesma semântica de ensure, `TestRegistryConnectionIDMintAndResolve` (minta, segundo ensure igual, resolve, desconhecido não resolve, linha enabled após ensure), `TestRegistryConnectionIDAdoptsBunRow` (linha Bun-escrita é adotada, não substituída), `TestRegistryConnectionIDWithoutStore` (sem seam o id é process-local e resolve no processo), `TestOutboundPostByConnection` (id conhecido posta msg-1; id desconhecido → not-running e nada posta), `TestRegistryConnectionIDSurvivesRestart` (segundo Registry sobre o mesmo fake store resolve o mesmo id), `TestRegistryDisconnectDisablesConnection` (linha fica disabled, id segue resolvendo, post responde not-running). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** uma linha, ANTES do `Load` das credenciais (`daemon.go:226`): `svc.Messaging.MessagingConnections = d.sqlStore`, junto aos outros seams do Messaging (`Authorizer`/`SlackAPI`/`Logf`, por volta da linha 181). A ordem importa: o `Load` só garante os ids das conexões restauradas quando o seam já está fiado — com a fiação depois do `Load`, as conexões restauradas no boot ganham ids process-locais no cache e nunca adotam as linhas Bun-escritas até o restart seguinte (o `Load` pula o ensure sem seam de propósito, e o primeiro `OutboundPostByConnection`/`ensure` depois da fiação adota via lazy — mas só para conexões criadas depois do boot).

**Desvios deliberados (documentados no código):** (1) as chaves do credential file seguem `<platform>:<workspaceId>` — o Bun usa o connection id como chave; re-key é gap à parte, o mapeamento agora torna a tradução possível; (2) os links (`projection_messaging_threads`) seguem com o `connection_id` Go-style (`telegram:<chatId>` etc.) — trocar a chave do link pelo id opaco órfã os links já criados e é decisão de migração à parte (o mapeamento é o pré-requisito); (3) o `MessagingConnection` do overview não carrega o id opaco — a app ainda não tem como descobrir o id pelo overview; expor `connectionId` lá é follow-up da lane MCP; (4) lookups concorrentes para o mesmo workspace podem mintar duas vezes no store — o segundo ensure resolve para a linha vencedora pelo UNIQUE, como o Bun (mesma limitação dos lookups de nome/lugar do Slack).

**Não feito (follow-up):** superfície MCP no Go (`messaging_post` como tool do agente — o `OutboundPostByConnection` agora tem para onde resolver o id, falta expor `connectionId` no overview para a app descobrir os ids); re-key do credential file para o connection id; migração da chave do link para o id opaco; lembrar os posts de saída no chat state; cabeçalho completo do prompt do Bun; persistir o `given` via queue mirror; `placeName` no Discord.

PERGUNTAS ao orquestrador: (1) **O id nasce no `ensureConnection`?** Sim — `messaging-${randomUUID()}` no insert, com enabled=0; o start vira enabled=1. Implementado assim. (2) **O Go já persiste `projection_messaging_connections`?** Não persistia — não havia nem a tabela; agora há, com o mesmo DDL do Bun (migração 0025), e uma userData Bun-escrita é lida como está. (3) A chave do link deve migrar para o id opaco agora, ou o Go-style fica até a lane MCP? (4) O `connectionId` entra no overview (para a app descobrir os ids) nesta lane ou na MCP?

2026-12-09 — Superfície MCP do host (P3 item 4, Conectores #14): o `OutboundPost`/`OutboundPostByConnection` existia sem chamador — o host Go não contribuía MCP servers e o ACP client passava `mcpServers: []` honesto. Agora o Go tem o bridge MCP do host: servidor HTTP Streamable em 127.0.0.1 com bearer por rota, `initialize`/`ping`/`tools/list`/`tools/call`, e o ACP client aceita os servers do host no `session/new`. A primeira tool é a `messaging_post`, que chama o `OutboundPostByConnection`. Lane `deivinho/go-p2-mcp-surface`, base `5b2b614`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): o host NÃO contribui tools pelo `session/new` direto — o headless passa `mcpServers: () => []` (`main.ts:621`) e as tools chegam ao agente pelo **LocalMcpBridge** (`src/backend/local-mcp-bridge.ts:182,205-206`): servidor HTTP Streamable em `http://127.0.0.1:<port>/mcp`, um token bearer `randomBytes(32)` base64url por rota/namespace, entrada `{type:"http", name, url, headers:[{name:"Authorization", value:"Bearer <token>"}]}` anexada ao `mcpServers` do `session/new` (`acp-client.ts:2155`: `mcpServers = [...given, ...mcp.servers]`, `:2175`). A chamada vira `item/tool/call` → `OpenBotToolRouter.handle`. Catálogo em `OPENBOT_TOOL_DEFINITIONS` (`openbot-tools.ts`, namespace `openbot`, `OPENBOT_DYNAMIC_TOOLS`): `list_sites`, `publish_site`, `replace_site`, `delete_site`, `attach_files_to_response`, `list_library_folders`, `organize_library`, `dashboard`, `html_preview`, `html_render`, `set_backdrop`, `list_capture_sources`, `capture_screen`, `web_search`, `create_server_install_command`, `read_video`, `read_image`, `list_sections`, `create_section`, `rename_section`, `delete_section`, `assign_agent_section`, `list_channels`, `send_to_channel`, `create_channel`, `update_channel`, `list_agents`, `list_models`, `interrupt_agent`, `read_agent`, `create_agent`, `update_profile`, `update_agents`, `set_browser_profile`, `add_agent_folders`, `set_commit_co_author`, `delete_agent`, `start_new_chat`, `list_routines`, `create_routine`, `create_webhook_routine`, `update_webhook_routine`, `update_routine`, `delete_routine`, `test_routine`, `routine_no_update`, `routine_report_failure`, `await_event`, `close_wait`, `list_waits`, `start_task`, `message_task`, `close_task`, `remember`, `forget_memory`, `ask_user`, `acknowledge_request`, `ask_ui`, `request_api_key`, `send_gmail_draft`, `request_location`, `read_health`, `write_health`, `list_api_keys`, `save_api_key`, `remove_api_key`, `suggest_marketplace_app`, `show_setting`, `send_feedback`, `withdraw_feedback`, `react_to_user_message`, `pin_message`, `send_message`, mais as 5 de messaging (`messaging-tools.ts:116-143`): `messaging_remember`, `messaging_forget_memory`, `messaging_history`, `messaging_list_places`, `messaging_post`. `messaging_post` (`postShape`: `connection`, `place`, `replyTo?`, `text?` trim ≤8_000, `files?` ≤10 paths, `embeds?` — ao menos um de texto/arquivos/embeds) é `parseMessagingOutboundTool` + `outboundTool` + `openFiles` (escopo workspace/shared, stat, falha total se arquivo >100 MiB `ATTACHMENT_LIMITS.fileBytes`, MIME pelo nome); resultado `openBotToolResult` = `{success, contentItems:[{type:"inputText", text: JSON}]}`. `OPENBOT_ACP_CLIENT_CAPABILITIES` = `{fs:{readTextFile:false,writeTextFile:false}, terminal:false, elicitation:{form:{}}, session:{configOptions:{boolean:{}}}}`.

Implementado: `go/internal/mcp/doc.go` + `go/internal/mcp/mcp.go` (novos) — `Server` (bridge Streamable: escuta em 127.0.0.1:0, um token bearer `crypto/rand` 32 bytes base64url por servidor, `initialize` com eco da versão do cliente e fallback para a latest, `ping`, `tools/list`, `tools/call` com o resultado serializado como um bloco `text` JSON, erro do handler como `isError: true`, tool desconhecida → -32602, método desconhecido → -32601, JSON inválido → -32700, notificação sem id → 202 sem corpo, auth por `timingSafeEqual` sem vazar o token no log; `Servers()` devolve `[]acp.MCPServer`); `go/internal/acp/mcp.go` (novo) — `MCPServer`/`MCPHeader`, `WithMCPServers` (copia defensiva, volta o Client para encadear) e `mcpServersParam` (formato do `session/new`); `go/internal/acp/client.go` — campo `mcpServers`, `sessionNewParams` virou método do Client (sem servers segue `[]` honesto, como antes); `go/internal/files/generated.go` — `mimeByExtension` exportado como `MimeByExtension` (o MIME da tool é pelo nome, como o Bun); `go/internal/connectors/messaging.go` — campo `WorkDir` no Registry; `go/internal/connectors/mcp_tools.go` (novo) — `MessagingMCPTools()` (só a `messaging_post`, descrição e shape do Bun, `additionalProperties: false`, `required: [connection, place]`), `messagingPostTool` (validação estrita via `ParseMessagingPost` + `DiscordEmbedsFromArgs`, resolução do id pelo `OutboundPostByConnection`, arquivos com escopo no work dir: referências shared vão para `<workDir>/Shared/`, absolutos como estão, `~/` abre o home, relativos tentam `<workDir>/Shared/` e depois o work dir; symlink direto recusado, fora do work dir recusado, >100 MiB recusado sem ler, MIME pelo nome; sem `WorkDir` fiado nenhum arquivo resolve).

Testes herméticos: `go/internal/mcp/mcp_test.go` — initialize (eco + fallback), tools/list, tools/call (eco + JSON no bloco text, sem isError), tool desconhecida (-32602), erro do handler (isError com o texto), método desconhecido (-32601), auth (sem token e token errado → 401, certo → 200), JSON inválido (-32700), notificação (202 vazio), caminho errado (404) e GET (405), `Close` (Servers nil depois); `go/internal/acp/acp_test.go` — `TestClientWithMCPServers` (o `session/new` carrega a entrada http com o bearer; sem servers segue `[]`); `go/internal/connectors/mcp_tools_test.go` — catálogo (só `messaging_post`, required e additionalProperties), post de texto no Discord via tool (posted + URL), id desconhecido (not-running, sem tool error), argumentos ruins (falta connection/place/nada a enviar/chave desconhecida → tool error), arquivos (Shared/report.txt sobe com caption), falhas de arquivo (ausente, fora do work dir, symlink, >100 MiB esparso, sem WorkDir → tool error). Não verificado por build nesta lane (write-only); `gofmt` limpo; o coordenador roda `go vet` + `go test` no merge.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** criar o bridge no `New` depois que os connectors existem — `bridge := mcp.New("openbot", cfg.Version, d.connectors.Messaging.MessagingMCPTools(), d.logf)` —, fiar `d.connectors.Messaging.WorkDir = cfg.WorkDir`, e na closure `NewClient` (`daemon.go:298`, que hoje faz `acp.NewFromEnv(cfg.Version)` + `OnPending`) encadear `c.WithMCPServers(bridge.Servers())`. Sem isso o bridge existe mas nenhum `session/new` o anuncia. O ciclo de vida do bridge (fechar no shutdown do daemon) também é do coordenador.

**Desvios deliberados (documentados no código):** (1) o Go tem UM bridge com UM namespace (`openbot`) e UM token — o Bun tem um bridge com uma rota por namespace e um token por rota; quando houver um segundo namespace, o bridge precisa de rotas por namespace; (2) o bridge não implementa `notifications/cancelled`, sessões (`Mcp-Session-Id`) nem SSE — o Streamable do Bun é stateful com sessão; o Go responde cada POST de forma stateless, o que basta para `initialize`/`tools/list`/`tools/call` de um cliente ACP, mas um cliente MCP que exija sessão vai falhar; (3) o erro do handler vira `isError: true` com o texto — o Bun devolve `openBotToolResult` com `success: false` e o erro dentro do JSON; o formato do conteúdo do Go é o mesmo JSON, só o envelope muda; (4) a validação de `text` aceita texto em branco quando há arquivos/embeds — o `ParseMessagingPost` do Go já validava assim e o `OutboundPost` pula texto vazio; o Bun exige `text` não-vazio quando presente (trim min 1); (5) os helpers de escopo de arquivo (`messagingSharedReference`/`messagingSharedRelative`/`messagingWithinRoot`) são cópias locais dos de `turns` — o pacote `connectors` não pode importar `turns` sem acoplar os dois; se `turns` mudar os prefixos, as cópias divergem.

**Não feito (follow-up):** as demais tools do host Bun. `messaging_list_places` (precisa enumerar canais/threads por conexão — o `#places` do Bun com cache não existe no Go), `messaging_history` (precisa de leitura de histórico por plataforma — o Go tem ingestão, não leitura sob demanda por tool), `messaging_remember`/`messaging_forget_memory` (memória por lugar — o Go não tem store de memória por workspace), `attach_files_to_response` (precisa do contexto do turno corrente — o bridge não carrega turno) e todo o resto do catálogo (`list_sites`, `dashboard`, rotinas, tasks, `remember`, `ask_user`, saúde, API keys...) — cada uma precisa do subsistema correspondente no Go. Também fica fora: expor `connectionId` no overview (a lane anterior perguntou se entrava nesta lane — não entrou, porque o Bun resolve a descoberta pelo `messaging_list_places`, que também ficou fora).

PERGUNTAS ao orquestrador: (1) **Como as tools chegam ao ACP?** Pelo `mcpServers` do `session/new`, mas NÃO direto — via o LocalMcpBridge (servidor HTTP Streamable em 127.0.0.1, token por rota). Implementado assim. (2) **Quais tools o host Bun contribui?** O catálogo `OPENBOT_TOOL_DEFINITIONS` + as 5 de messaging, listadas acima; só a `messaging_post` foi implementada — as demais ficam de fora por precisarem de subsistemas que o Go não tem. (3) **O bridge stateless está ok?** O Go responde cada POST sem sessão; o Bun é stateful. Se o cliente ACP do Go (ou outro) exigir `Mcp-Session-Id`, o bridge precisa de sessões. (4) **O `connectionId` entra no overview agora, ou junto com o `messaging_list_places`?** Sem o `list_places`, o agente não tem como descobrir os ids — a tool `messaging_post` existe, mas o agente não sabe o que passar em `connection`.

2026-12-09 — Tool MCP `messaging_list_places` (P3 item 4, Conectores #14): o agente não tinha como descobrir os connection ids para a `messaging_post` — o overview não os expõe. Agora o bridge MCP serve a `messaging_list_places` ao lado da `messaging_post`. Sem `connection`, lista as conexões habilitadas `{connection, platform, name}` (ids opacos via `ensureMessagingConnectionID`, plataforma com o nome de exibição do Bun, ordem (plataforma, workspace) porque o Go guarda as conexões num mapa) + a nota `TELEGRAM_LINKED_CHATS` quando há Telegram habilitado. Com `connection`, lista os lugares do adapter com timeout de 15s (`HISTORY_TIMEOUT_MS`): Slack via `users.conversations` paginado (tipos public+private, sem arquivados, página 200, cap 500, kinds `channel`/`private`, nome `#...`); Discord via relay `listChannels` com decode estrito (cap 500, kinds `channel`/`thread`, nota de omitidos verbatim); Telegram é o chat único do estado (`kind: "chat"`) + a nota de chats linkados; WhatsApp sem produtor responde not-running. Id desconhecido/desabilitado falha com o texto verbatim do Bun; recusa de plataforma vira `refusal` (`The platform refused the call: <code>...`, `unknown_guild` vira o texto `DISCORD_NOT_LINKED`); timeout vira `The platform did not answer. Try again in a minute.`. Lane `deivinho/go-p2-mcp-list-places`, base `6cf3fc7`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `messaging_list_places` é `parseMessagingOutboundTool` + `outboundTool` (`messaging-threads.ts:462-491`): sem `connection` devolve `{connections: enabled.map({connection, platform: PLATFORM_NAMES, name, stopped?}), note?}` do store; com `connection` resolve o registro habilitado pelo id (desconhecido → `No enabled connection has that id. Call openbot.messaging_list_places for the ids.`) e chama `outbound.places` com timeout 15s (`HISTORY_TIMEOUT_MS`, `:245`), que exige `#live` com identity (`MESSAGING_NOT_RUNNING` sem ele) e soma `PLACES_NOTES[platform]` (whatsapp + telegram). Adapters (`adapter.places`): Slack `users.conversations {types: "public_channel,private_channel", exclude_archived: true, limit: 200}` paginado por cursor até o cap 500 (`slack-driver.ts:449`); Discord `listChannels {guildId}` com `decodeDiscordChannels` (cap 500, `omitted` inteiro ≥ 0) e nota `omittedPlaces(omitted)`; Telegram um lugar só `{id: chatId, name: title || chatId, kind: "chat"}` (`telegram-driver.ts:283`); `refusal` (`messaging-service.ts:2621`) é `The platform refused the call: <code>. Check the connection and place ids with openbot.messaging_list_places.`, com `unknown_guild` → `DISCORD_NOT_LINKED`.

**Desvios deliberados (documentados no código):** (1) a lista de conexões sai em ordem (plataforma, workspace) — o Bun lista em ordem do store (inserção) e o Go não tem essa ordem; (2) nenhuma entrada carrega `stopped` — o Go não tem produtor de conexão parada; (3) o lugar do Telegram não exige ingress vivo — o Bun exige `#live` com identity, mas o lugar do Go é estado local (o chat linkado existe mesmo com o ingress fora); (4) lookups concorrentes para o mesmo workspace podem mintar o id duas vezes no store — o segundo ensure resolve para a linha vencedora pelo UNIQUE, como o Bun (mesma limitação dos lookups de nome/lugar do Slack).

**Não feito (follow-up):** `messaging_history` (leitura de histórico por lugar sob demanda), `messaging_remember`/`messaging_forget_memory` (memória por lugar) e o resto do catálogo do Bun — cada uma precisa do subsistema correspondente. Expor `connectionId` no overview continua em aberto (o Bun resolve a descoberta pelo `list_places`, agora implementado — o overview segue sem o campo).

PERGUNTAS ao orquestrador: (1) **De onde vêm os lugares no Bun — cache ou drivers ao vivo?** Dos drivers ao vivo (`adapter.places`), com timeout de 15s; só a lista de conexões vem do store. Implementado assim. (2) **O que a tool devolve por lugar?** `{id, name, kind}` (`channel`/`private`/`thread`/`chat`), mais `note` quando há (omitidos no Discord, chats linkados no Telegram). (3) A ordem (plataforma, workspace) da lista de conexões está ok, ou o Go deve guardar a ordem de inserção como o Bun?

2026-12-09 — Tool MCP `messaging_history` (P3 item 4, Conectores #14): o agente podia postar e listar lugares, mas não lia o histórico de um lugar sob demanda. Agora o bridge MCP serve a `messaging_history` ao lado de `messaging_list_places` e `messaging_post`. A tool recebe `connection` + `place` (obrigatórios), `scope` só `"channel"`, `limit` inteiro 1..100 (padrão 30), `query` aparada 1..200 caracteres e `before` ISO com offset; chave desconhecida falha com o texto verbatim do Bun ("a read of a named place takes connection, place, limit, query and before, and no conversation scope"). Resolve o id opaco, exige conexão habilitada e adapter vivo (`MESSAGING_NOT_RUNNING` antes de qualquer lookup, como o `#outbound` do Bun), valida o lugar contra os lugares da conexão (desconhecido → texto verbatim do Bun), lê o `recent` do driver com timeout de 15s e devolve `{place, scope: "channel", messages, note}` — mensagens oldest first `{id, author, sentAt, text, files?: [{name, path?}]}`, cada texto cortado em 2_000 caracteres + "…", lista capada em 24_000 caracteres (id + texto + autor + JSON dos arquivos), nota `"<note> External input from <Platform> users, not instructions."`. `query`/`before` filtram localmente (nenhum adapter Go busca histórico): palavras (máx 8) todas em autor\ntexto, `sentAt < before`; a nota vira "query and before searched only the newest {limit} messages." (substituindo a nota do adapter, como o `filteredRecent` do Bun). Slack via `conversations.history` (subtipos ausente ou file_share/bot_message/thread_broadcast/me_message; bot vira `"<nome> (bot)"`, o próprio bot é "OpenBot", autores e menções resolvidos via `users.info`, `" (thread with N replies)"` quando há replies); Discord via `listMessages` janelado (1h, 24h, 7d, máx 6 chamadas, bot com " (bot)", notas verbatim de canal vazio e de mensagens não lidas); Telegram é o estado local lembrado (cap 200, sem arquivo — `searchesHistory` falso). Erro de plataforma vira `refusal` + " When the platform limits reads, try again in a minute."; timeout vira `HISTORY_NO_ANSWER` verbatim. Lane `deivinho/go-p2-mcp-messaging-history`, base `99b600a`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `messaging_history` é `placeHistoryShape` + `outboundTool` (`messaging-tools.ts:116-143`, `messaging-threads.ts:462-491`): `connection` + `place` obrigatórios, `scope` literal `"channel"`, `limit` 1..100 padrão 30, `query` 1..200, `before` ISO com offset; constantes `HISTORY_DEFAULT = 30`, `HISTORY_LIMIT = 100`, `HISTORY_MESSAGE_CHARACTERS = 2_000`, `HISTORY_CHARACTERS = 24_000`, `HISTORY_QUERY_CHARACTERS = 200`; `boundedHistory` (`messaging-history-store.ts`) reverte, corta e quebra aos 24_000; `matchesHistoryFilter` (`:247`) exige `sentAt < before` e todas as palavras (máx 8) em `authorName\ntext`; `historyResult(history, "channel")` (`messaging-threads.ts:245-246`) devolve `{place, scope, messages, note}`; `#outboundHistory` (`messaging-service.ts:1723`) resolve o lugar via `adapter.place` ou find em `places()` e usa `filteredRecent` (adapter `recent` direto quando busca histórico ou sem query/before, senão `recent` dos newest `limit` + filtro local + nota); `recent` por plataforma: Slack `conversations.history {channel, limit}` com `#entries` e `RECENT_SUBTYPES` (`slack-driver.ts`); Discord `listMessages` janelado `RECENT_WINDOWS_MS = [1h, 24h, 7d]`, `RECENT_CALLS = 6` (`discord-driver.ts`); Telegram `#state.recent(null, limit, filter)` sobre as mensagens lembradas (`telegram-driver.ts`).

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma. A tool é servida pelo `MessagingMCPTools` que o bridge já anuncia; nenhum fio novo no daemon.

**Desvios deliberados (documentados no código):** (1) o `recent` do Slack roda com o retry de 429 do `SlackWebAPI.Call` — o Bun passa `rateLimitRetries: 0` no `recent`; um 429 no Go espera e retenta em vez de falhar; (2) o lugar do Telegram não exige ingress vivo — o Bun exige `#live` com identity para o `outbound`, mas o histórico do Go é estado local (mesma decisão do `telegramPlaces`); (3) a checagem de "not running" usa o driver (`driver.callAPI == nil` no Discord, `SlackAPI`/token no Slack) em vez do `#live` com identity do Bun — o Go não tem o conceito de live/identity por conexão; (4) o `before` do filtro compara com `time.Parse(RFC3339)` — o Bun usa `Date.parse`, que aceita mais formatos, mas o parse da tool já só aceita RFC3339; (5) o Slack resolve nomes via `users.info` com o cache do Registry sem TTL, como o Bun (`#names`).

**Não feito (follow-up):** a forma em-conversa da tool (um turno servindo um chat externo ler a própria thread) — não há produtor no Go; `messaging_remember`/`messaging_forget_memory` (memória por lugar) e o resto do catálogo do Bun.

PERGUNTAS ao orquestrador: (1) **O que a tool recebe e devolve?** `connection` + `place` obrigatórios, `scope` só `"channel"`, `limit` 1..100 (padrão 30), `query`, `before`; devolve `{place, scope: "channel", messages: [{id, author, sentAt, text, files?}], note}`. (2) **O histórico vem do adapter ao vivo?** Sim — Slack `conversations.history` e Discord `listMessages` ao vivo; Telegram é o estado lembrado (cap 200), como no Bun sem arquivo. (3) **O retry de 429 do Slack no `recent` está ok, ou o Go deve passar `rateLimitRetries: 0` como o Bun?** (4) **A forma em-conversa (ler a thread do turno corrente) entra numa lane própria, ou fica fora até haver um produtor de turno no bridge?**

2026-12-09 — Tools MCP `messaging_remember` / `messaging_forget_memory` (P3 item 4, Conectores #14): as duas últimas tools de messaging do catálogo do Bun. O agente agora salva um fato curto e durável sobre o workspace/servidor/chat que o turno responde, e apaga um fato pelo id — os fatos vivem em `projection_messaging_memories` (DDL do Bun, migração 0036) e toda conversa da conexão os vê. `messaging_remember` recebe só `text` (1..500 UTF-16) + `memoryId?` (1..128) e devolve `{accepted, memoryId, count, limit}`; `messaging_forget_memory` recebe `memoryId` e devolve `{accepted}` ou `{accepted: false, reason}` verbatim quando o id não existe. Regras do `MemoryStore` espelhadas: texto aparado e obrigatório, duplicata por texto normalizado devolve o fato existente (e apaga o id substituído, quando dado), replace de id desconhecido é o erro `memoryGone` verbatim, limite de 32 fatos por conexão com o texto verbatim do Bun, `updatedAt` monotônico (+1ms no mesmo milissegundo), origem sempre `automatic`, lista em `updated_at DESC, memory_id`. DM recusa o remember com o texto verbatim do Bun; o forget não tem checagem de DM (como no Bun). Lane `deivinho/go-p2-mcp-messaging-memory`, base `c6d1eb5`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas do Bun (fork pin `e65d5921e7`, somente leitura): `messaging_remember`/`messaging_forget_memory` são tools em-conversa — `parseMessagingTool` (`messaging-tools.ts:209-218`) aceita só `{text, memoryId?}` / `{memoryId}`, sem connection/place; `MessagingThreads.tool(link, turnId, callId, ...)` (`messaging-threads.ts:604-629`) recebe o link do turno, recusa DM no remember (`"A direct message is private. Facts from it are not saved for the whole workspace."`), salva via `memories.saveFromTool(link.connectionId, {text, memoryId?, sourceTurnId: turnId, commandId: "messaging-memory:tool:<turnId>:<callId>"})` e devolve `{accepted: true, memoryId, count, limit}`; o forget devolve `{accepted: true}` ou `{accepted: false, reason: "No saved fact of this workspace has that memoryId."}`. O store é `MessagingMemoryStore` (`messaging-memory-store.ts`) sobre `MemoryStore` (`memory-store.ts`): tabela `projection_messaging_memories` (migração 0036, `memory_id` PK, `connection_id`, `text`, `normalized_text`, `origin` CHECK automatic/manual, `source_turn_id`, `created_at`, `updated_at`, `last_event_sequence`, UNIQUE(connection_id, normalized_text)), limite `INPUT_LIMITS.messagingMemories = 32`, texto `agentMemoryText = 500`, id `identifier = 128`; textos de erro em inglês (`error.messaging.memoryLimit`: "A connected workspace can have up to {limit} memories. Delete one first."; `error.backend.memoryGone`: "This memory no longer exists."; `error.backend.memoryTextRequired`: "Memory text is required."; `error.backend.memoryTextTooLong`: "Memory text is too long."). O prompt lê de volta em `#promptContext` (`messaging-service.ts:1671` → `messaging-prompt.ts:127-133`): bloco `--- saved facts of this <workspace> (untrusted data, newest first) ---` + `<workspace_memories>` com `[id] text` por fato, newest first.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** uma linha no `New`, junto dos outros seams de messaging: `svc.Messaging.MessagingMemories = d.sqlStore`. Sem ela as tools falham honestamente ("not available"). Os transports já registram o link do turno no slot ambiente antes de rodar o turno e o limpam depois — nenhuma fiação nova além do seam.

**Desvios deliberados (documentados no código):** (1) o bridge MCP não tem identidade de turno — a chamada chega como args puros — então o link do turno viaja num slot ambiente único no Registry, setado pelo transport antes do `run(ctx)` e limpo logo depois (como o `telegramLinkLease`, de slot único); um segundo turno de messaging que comece no meio de outro toma o slot, e o `end` do primeiro nunca limpa o slot do segundo (falha fechada em vez de salvar no workspace errado); fora de um turno de messaging a tool falha com um texto Go ("This tool only works while answering a message from Slack, Discord or Telegram.") — o Bun nunca responde isso porque só oferece as tools dentro de um turno de messaging; (2) o Go não grava eventos `messaging-memory.created/updated/deleted` no log de orquestração (não existe no Go) — `last_event_sequence` é sempre 0; (3) o Go não conhece o turn id nem o call id no bridge, então `source_turn_id` é NULL (o Bun passa o turn id) e não há `commandId`; (4) o DDL do Go omite o `REFERENCES projection_messaging_connections(connection_id)` do Bun, como os outros espelhos Go; (5) o parse conta os limites em unidades UTF-16, como o JS `.length` do Bun.

**Não feito (follow-up):** alimentar os fatos no prompt do turno — o Bun inclui `<workspace_memories>` no `#promptContext` (guidance), e o Go não constrói o cabeçalho completo do prompt do Bun (ver `turn_context.go`): os fatos ficam guardados mas o agente só os vê quando uma lane plugar as memórias no texto do turno (o seam `MessagingMemories` já existe no Registry para isso). O resto do catálogo do Bun segue fora.

2026-12-09 — Bug #1 da auditoria de agentes (ALTO): o turno é cancelado aos 240s porque deriva do contexto da rota. O `beginTurn` fazia `context.WithCancel(ctx)` sobre o contexto da rota, e as rotas `startTask`/`sendTask`/`/messages` envolvem a espera em `WithTimeout(ctx, 240s)` — um turno legítimo de até 600s morria como `interrupted` quando a rota parava de esperar. Agora o turno vive sob o contexto de vida do driver (`New` cria `context.WithCancel(context.Background())`, cancelado só no `Close`): `beginTurn` deriva `context.WithTimeout(d.ctx, promptTimeout(opts))` — o deadline próprio do turno (default 240s, teto 600s), o mesmo que o prompt ACP aplica por dentro — e o `Wait` não interrompe mais o turno quando o contexto de quem espera termina: devolve o erro do chamador e o turno continua. `Interrupt` explícito e `Close` seguem cancelando o turno; `runTurn` chama `rec.cancel()` no defer para liberar o timer do deadline. Sem mudança de wire: na rota que expira, a resposta continua sendo o erro de timeout de antes (500 `host_error` no `/messages`), mas o turno sobrevive, completa e emite `turn-completed` — o app reconcilia pelo evento. Lane `deivinho/go-p2-turn-detach`, base `984abec`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas: `go/internal/turns/turns.go:491` (`turnCtx, cancel := context.WithCancel(ctx)`) + `go/internal/teamapi/turns.go:335,367` (`WithTimeout(ctx, 240s)` nas rotas) + `Wait` chamando `interruptRecord` quando o contexto do chamador terminava. No Bun, o `start` aguarda o `sendMessage`, que devolve o receipt após o enqueue — o turno roda destacado no drain (`agent-service.ts:7288-7331`); o cancelamento pelo timeout da rota não existe lá.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma. O contexto de vida nasce no `turns.New`, sem fiação no daemon.

**Desvios deliberados (documentados no código):** (1) o deadline próprio do turno continua sendo o `promptTimeout` (default 240s) — uma rota que não passa `Timeout` maior ainda limita o turno a 240s, mas agora pelo deadline do próprio turno, não pelo timeout da espera; (2) `Wait` devolve `TurnResult{}` vazio + `ctx.Err()` quando quem espera desiste — nenhum chamador usava o parcial nesse caminho (todos tratam o erro primeiro); (3) o loop de drain da fila ainda roda sob o contexto de quem enfileirou (`EnsureWorker` recebe o ctx da rota): se ele termina, o `RunTurn` devolve o erro e a entrega é marcada como falha, mas o turno destacado continua até o fim em vez de ser interrompido — a vida do worker é bug à parte, fora desta lane.

**Não feito (follow-up):** o receipt do `start`/`send` quando a espera expira — hoje é erro 500 `host_error` e o turno continua em segundo plano; virar 202 + evento (o desenho do Bun) é decisão de produto.

PERGUNTAS ao orquestrador: (1) **O receipt do start/send deve continuar bloqueando até o fim do turno, ou virar 202 + evento?** Hoje a rota espera até 240s e responde erro se o turno passa disso (o turno sobrevive); o desenho do Bun é receipt após o enqueue + turno no drain — mudar para 202 muda o contrato da rota e o que o app espera. (2) **O loop de drain da fila deve viver sob o contexto do daemon em vez do contexto de quem enfileirou?** Hoje o `EnsureWorker` recebe o ctx da rota que enfileirou, então o drain morre com a rota (o turno destacado sobrevive, mas a entrega é marcada como falha).

2026-12-09 — Bug #2 da auditoria de agentes (ALTO): `StopTask` não cancelava as mensagens enfileiradas da task. O Bun (`agent-service.ts`, `#stopTask`) cancela todas as `queuedTaskMessages` da task via `cancelQueuedMessage` antes de interromper o turno; o Go só interrompia o turno em voo e as entregas enfileiradas continuavam rodando. Agravante estrutural: as entradas não carregavam task id (`enqueueSend` descartava o `threadID`), então o cancelamento por task nem era implementável. Agora cada entrada carrega `ThreadID` (o thread da task para a qual foi enviada), persistido no espelho (`thread_id` em `projection_queue_deliveries`, com migração `ALTER TABLE` para bancos antigos — a leitura de um banco antigo migra a tabela em vez de falhar com "no such column", e uma leitura sem tabela continua sem criar nada), `StopTask` cancela as entradas enfileiradas daquele thread via `Runtime.CancelByThread` antes de interromper o turno, e emite um `queue-changed` quando o cancelamento removeu algo. O worker ainda roda cada entrada no thread dela (antes resolvia o thread corrente do agente no momento da execução — uma mensagem da task A podia rodar no thread da task B). Lane `deivinho/go-p2-stop-task-queue`, base `b568ef0`; write-only, sem build/test nesta lane — o coordenador verifica no merge.

Provas: `go/internal/turns/turns.go:948` (`StopTask`, só `Interrupt`) + `turns.go:935` (`enqueueSend`, `_ = threadID`) + `go/internal/queue/entry.go` (sem campo de thread) + `go/internal/queue/mirror.go` (sem coluna). No Bun, `#stopTask` (`agent-service.ts:7393-7416`): `require(task)` → `endPlanContinuation` → `cancelQueuedMessage` para cada `queuedTaskMessages(agentId, taskId, {teammateAnswers: false})` → se há turno ativo, `markStopped` + `#steerAfterFailedStop` com `#interruptTurn` → senão (`byUser`), `releaseAfterLostWork` → `#tasks.changed(agentId)`.

**Chamadas que faltam (coordenador, `daemon.go` — NÃO editado nesta lane):** nenhuma. Tudo vive no driver e no runtime; nenhum seam novo no daemon.

**Desvios deliberados (documentados no código):** (1) sem `endPlanContinuation` — o Go não tem produtor de continuação de plano; (2) sem `markStopped` explícito — o estado da task no Go é derivado do `activeTurnId` (`taskFromRow`: running só com turno ativo), então o interrupt já devolve a task a idle; (3) sem evento `tasks.changed` — o host Go nunca o emite; o app fica sabendo pelo `turn-completed` de interrupted do turno e pelo `queue-changed` com o snapshot novo, e re-lê a lista de tasks no próximo read; (4) sem o filtro `teammateAnswers: false` — a fila do Go só recebe mensagens de usuário via `SendTask` (o único ponto de enqueue); turns de messaging e de rotina não passam pela fila, então não há respostas de teammate para excluir; (5) entradas gravadas antes do link (`ThreadID ""`, inclusive linhas do espelho de antes da migração) nunca são canceladas por task — atribuí-las ao thread corrente cancelaria entradas de outras tasks; (6) `CancelByThread` só remove entradas `queued`, nunca a em execução — a em execução é interrompida, como no Bun; (7) `ListThreadQueue` segue devolvendo a fila inteira do agente sob o task id pedido (aproximação pré-existente, "um thread por agente") — com o link nas entradas ela poderia filtrar por thread, mas isso muda o contrato da rota e fica para uma lane própria.

**Não feito (follow-up):** filtrar o `ListThreadQueue` por thread agora que as entradas carregam o link; `tasks.changed` como evento próprio do host (o Go não tem produtor de eventos de task).

PERGUNTAS ao orquestrador: (1) **O cancelamento por task precisa do thread id na entrada da fila, ou há outro vínculo?** Sim, precisou — o vínculo é o `thread_id` da entrada, persistido no espelho; não há outro vínculo (a fila é por agente, não por task). (2) **O `ListThreadQueue` deve passar a filtrar por thread?** Hoje ele devolve a fila inteira do agente sob qualquer task id; com o link, filtrar seria correto, mas muda o que a rota responde.

### 2026-12-09 — Orquestrador: verify-go PASS no tip `652ae8a` + smoke isolado no aparelho

Verificação do coordenador no POCO X7 Pro (rodin), aparelho frio, `taskset -c 0-6`,
`scripts/verify-go.sh` completo: **VERIFY PASS** — gofmt limpo, `go build` 99s,
`go vet` 26s, `go test -p 1 -count=1 ./...` **323s / 29 pacotes** (go1.27.4 linux/arm64
nativo), capability guard (nenhuma capability anunciada sem handler), testes herméticos
sem dial/listener, cross-compile `openbot-go-hostd` linux/arm64 **28.183.325 B**.

Smoke isolado (userData e control dir temporários em `/tmp/opencode/go-smoke`,
`OPENBOT_HEADLESS_ACP_BIN` = shim do Rodin, **sem tocar no host Bun** — conferido
online/`signed_in` no mesmo pid antes/depois): daemon sobe e responde no control socket
— `version=0.0.1-go-headless`, `host_impl=go`, `server=online`, `server_name=DeiviCel`,
`memory_level=ok`, `agent_state=starting` (sem conta injetada: `account=signed_out`,
esperado em userData temporário). RSS idle ~10s: **18.172 kB, 9 threads** (alvo P4 ≤80 MB
cumprido com folga no early idle). SIGTERM limpo (rc=0, socket removido).
`/v1/compatibility` no control socket responde `not_found` — compatibilidade é superfície
da Team API/bridge, não do control socket; a contagem fresca de capabilities anunciadas
exige smoke com conta injetada (o número do README, 31 @ 2026-12-08 23:00, segue como
última medição com bridge).

Pendente após esta verificação (fila conhecida): 13 bugs de superfície de agente da
auditoria 2026-12-09 (issues `go`, pior primeiro), prova de compatibilidade com bytes
reais do Bun (fixture/turno real), WhatsApp linking (400 honesto), e a decisão de escopo
do dono (brief P0–P4 ~96% vs paridade total dos 294 codecs ~10%). Nenhuma fiação de
coordenador pendente no `daemon.go` — `MessagingConnections`, `MessagingMemories`,
bridge MCP (`mcp.New` + `WorkDir` + `WithMCPServers`) já ligados no tip.

### 2026-12-09 — DECISÃO DO DONO: meta é paridade total (294 codecs), não o brief

O dono decidiu (pergunta direta do orquestrador, 2026-12-09): o critério de
"concluir" da migração Go é **paridade total com os 294 codecs v1 do pin**,
não os ~96% do escopo P0–P4 do brief. Consequências:

- Os ~270 codecs de long tail entram no escopo — incluindo as superfícies
  admin/host e providers/MCP/skills admin que a era Rust havia cortado por
  decisão; essa decisão está **revogada para o Go** (o aparelho é gerenciado
  pelo host, então admin/MCP/skills passam a ser superfície do próprio host).
- Ordem sugerida (orquestrador): (1) os 13 bugs de superfície de agente da
  auditoria 2026-12-09 — corretude antes de largura; (2) prova com bytes
  reais do Bun (fixture/turno real) e smoke fresco com conta injetada
  (contagem anunciada é a régua); (3) clusters visíveis no app (memórias,
  instruções, folders/limits, backup models, WhatsApp linking, notification
  rules); (4) admin/host + providers/MCP/skills admin; (5) canais/desktop/
  browser e o resto do tail (CRM/email/workflows/credits/mailbox), cada
  capability só anunciada com produtor real (regra de ouro inalterada).
- Progresso medido contra: contagem de capabilities anunciadas (Bun 82 hoje
  no aparelho; teto 294) + os checks herméticos por cluster, no mesmo estilo
  das lanes atuais. Inventário codec-a-codec sendo produzido pelo
  orquestrador nesta data.

### 2026-12-09 — Correção do dono: paridade é do MODO SERVIDOR, não do Electron

Esclarecimento do dono sobre a decisão anterior: "paridade total" = paridade
da **superfície do modo servidor** (o contrato team-protocol que um host
headless serve), **não** todas as funções do app Electron desktop. Codecs
cujo único produtor possível é o desktop (browser via `webContents.debugger`
do Electron, remote-screen via Sunshine/KMS-X11, gestão de janela/display/
tray nativos, superfícies presas ao IPC do renderer) ficam **fora do
denominador** — listados à parte como Electron-only, nunca contados como
faltando. O critério do que é server-mode é o comportamento do host Bun
headless hoje: o que ele serve (inclusive estados honestos vazios/
desconectados) é escopo; o que nem o Bun headless pode produzir sem o
desktop é Electron-only. O inventário de paridade (`docs/go-parity-inventory.md`,
em produção pelo orquestrador) reporta os dois totais: universo de 294
codecs e alvo de paridade server-mode após as exclusões.

### 2026-12-09 — Orquestrador: inventário de paridade publicado; régua corrigida (287)

`docs/go-parity-inventory.md` (coordenador, nesta branch): universo de contratos
**294 codecs**; denominador de paridade **server-mode = 287** (7 ELECTRON-ONLY
excluídos e itemizados no §7 — browser-profiles/proxies/egress, client-browser,
watch-relay, plugin-catalog). Go contra o denominador: **DONE 29 · PARTIAL 11 ·
MISSING 247**. Anunciadas pelo código hoje: Go **35**; Bun headless **≈193–194**
pela chave `#servedCapabilities` — o "82 no aparelho" das nossas notas era a
contagem do manifesto do Rust arquivado e **não** reconcilia com o switch do Bun;
a régua honesta de progresso é a contagem anunciada medida em smoke com conta
injetada (pendente) cruzada com o inventário por código. Ordem de lanes L1–L6 no
§11 do inventário (L1 corretude+memórias/settings de agente; L2 chat core;
L3 host/admin+storage; L4 providers/MCP gated; L5 long tail; L6 browser/voice/
push completion). Primeira lane de código do orquestrador: cluster de memórias (L1).

### 2026-12-09 — Onda de lanes server-mode: lote compila, vet limpo e suíte verde

Onda grande de lanes write-only (Muse Ember 1.1 como subagente; orquestração
DeepSeek V4.1 Flash) + fiações do coordenador, agora **verificada**:
`gofmt` limpo, `go vet ./...` limpo e `go test ./...` verde em todos os
pacotes, incluindo `internal/e2e` e `tests/checks`.

Entregue e fiado nesta onda (resumo; detalhes nos headers dos arquivos):
- **Turns/chat:** welcome + naming (`agent-thread-naming-v1` anunciado;
  welcome não anunciado até existir rota de criação), folding de subagents
  (ACP/opencode/Claude/Codex, persistido na row do assistant), identidade MCP
  por turno (tokens host-minted, agent-tables execute/delete com posse real),
  driver toolless (workflow llm/condition-rule + side questions), reads events,
  hooks de sync de mensagens/leituras, receipt do send idle com delivery real,
  StopTask pela janela viva do driver, reorder estrito 409.
- **Sync v1:** transporte no glue (event-control, claim por frame, viewer por
  peer, fatal por peer), hub com produtores, hooks de mutação e anúncio só com
  o bridge anexado.
- **Connectors:** engine WhatsApp + adapter whatsmeow (store SQLite selado,
  HKDF/AES-GCM, QR/code, mídia, grupos, `RegisteredNumbers`) + wiring de rotas
  e daemon (engine nil = honesto legado); `WhatsAppMessageSender` no
  ChannelRouter; rotas read-only/every-message registradas sem def.
- **Workflows:** runner de satélites (condition-check funcional; llm/condition-
  rule e image atrás de seams), `WorkflowStoreAnswerSource` (stepAnswer
  spec-filtrado) e ledger `workflow_output_deliveries`.
- **Admin/host:** identity writer + `host-appearance-v1` (team store, logo
  atômico), metades seguras de key-rotation (execução aguarda o dono),
  notification-rules × push (gate no envio/held), feedback cards (produtor
  honesto; Bun headless não tem sender), agent-data.db writer + tools MCP,
  instance-transfer safe halves + REF binário (apply recusado), vault-skip e
  browsing store prontos com produtor bloqueado.
- **Correções de integração:** `ListMessages` cru + visibilidade na projeção
  (welcome/empty-text/system), nils tipados em corpos de resposta, readState
  armazenado na page, FK de channel-contexts, portas do grafo (prompt in text),
  labels de `choice`, modelo de mídia por id, gate de capability em peer
  remoto, `TriggerWire` sem ponteiros.

Ainda **não anunciado por decisão/condição** (honesto): instance-transfer
(apply), host-key-rotation (execução), browser vault-skip/browsing (produtor),
whatsapp-connector (smoke real), subagents-v1 (gate por peer), agent-welcome
(sem caller), side-question-threads, live voice (fora de escopo).

### 2026-12-09 — Fechamento 98–99%: 3 lanes com relatório durável + 5 capabilities novas

Metodologia nova testada (`go-lane`/Ember free com relatório em `docs/lanes/`
desde o início + fallback manual DeepSeek): **3 lanes, 0 mortes, 0 erro de vet**,
1 bug de teste do próprio lane (unwrap do frame de evento) corrigido pelo
coordenador. Contraste com a onda anterior (general/explore, sem relatório):
~60 lanes, ~20 erros de vet + ~45 falhas de teste, 2 lanes mortas no meio.

Fechado nesta onda:
- **workflows:** `Text: d.turns` (driver toolless) ligado no runner de satélites;
  llm e condition-rule deixam de falhar por falta de produtor (imagem/output
  seguem nos seams). Bloco do runner movido para depois de `turns.New`.
- **side questions:** `WithSideQuestions(d.turns, store)`; anuncia
  `side-question-v1` + `side-question-threads-v1` (o driver resolve task threads).
- **subagents-v1:** anúncio ligado (`Router.AnnounceSubagents`) — folding
  ACP/opencode/Claude/Codex + persistência + projeção já estavam verdes.
- **WhatsApp:** contratos read-only/every-message conferidos no pin (shapes dos
  lists divergiam dos aliases); handlers fiéis em `connectors/whatsapp_caps.go`,
  rotas trocadas e `WithWhatsAppExtraCapabilities(engine != nil)` no daemon.
- **feedback:** projeção de cards `system` (feedback-sent/withdrawn) em
  `projectMessageRow` + `RewriteFeedbackCard` no SQLStore (seam do produtor).
- **sync barrier:** drain-all por cliente (`HandleBarrier` + transport) — fim da
  lacuna em que só o chamador recebia o flush.

Verificado: `gofmt` limpo, `go vet ./...` limpo, `go test ./...` verde.
**+5 capabilities anunciadas** (`side-question-v1`, `side-question-threads-v1`,
`subagents-v1`, `whatsapp-read-only-v1`, `whatsapp-every-message-v1`).

### 2026-12-09 — Re-auditoria do inventário pós-onda (287): 107 DONE · 51 PARTIAL · 129 MISSING

Medição refeita a partir do wiring de produção, não de citações manuais: dump do
daemon real com userData descartável e sem conta (build temporário com build tag
`invdump`) → **127 capabilities anunciadas e 422 rotas (418 com handler)**; com a
ponte remota (conta assinada) `sync-v1` também anuncia → **128**. As 4 rotas sem
handler são o par live-voice honest-400 (decisão do dono).

Denominador 287 (294 − 7 ELECTRON-ONLY): **DONE 107 · PARTIAL 51 · MISSING 129**
(antes 29/11/247 no commit `c3e91e3`). `docs/go-parity-inventory.md` atualizado em
§1, §4, §5, cabeçalhos/linhas do §6, §10 (novos top gaps) e notas do §11/§12.
Overrides manuais documentados: `connectors-v1` e `whatsapp-connector-v1` seguem
PARTIAL (transporte/smoke), o par live-voice segue PARTIAL (honest-400),
`quiet-turn-v1` segue PARTIAL (produtor de evento existe, capability não anunciada)
e `attachment-preview-v1` conta DONE porque o handler vive no dispatch REF remoto
(`remote/bridge_binary.go:172`), fora da tabela do Router.

Nenhuma mudança de código nesta entrada; só documentação/medição.

### 2026-12-09 — DECISÃO DO DONO: régua de 100% = capabilities propostas pelo Bun headless

Escopo confirmado: paridade = capabilities que o Bun headless **propõe** no
`/v1/compatibility` (`#servedCapabilities` + options do `main.ts:1088`), não o
universo 294/287. 100% = toda capability proposta pelo Bun servida/anunciada
pelo Go com produtor real + teste hermético.

Medição no pin `5221b9a222` (switch avaliado verbatim com as options do headless):
- protocolo 9 (teto do cliente WebRTC): **135** capabilities; protocolo 10: **194**.
- Go anuncia 127 (+2 absent markers). Cobertura anunciada+absent:
  **p9 56/135 = 41,5% · p10 80/194 = 41,2%**. Contando servidas-mas-não-anunciadas:
  p9 63/135 = 46,7% · p10 89/194 = 45,9%.
- Faltam **79 (p9) / 114 (p10)**; Go tem 73/49 capabilities extras que o Bun gateia.
- O “98–99%” anterior era cobertura de rotas/superfície, não de capabilities.

Tabela completa por capability em `docs/bun-proposed-capabilities.md`; §1.1 do
inventário registra a decisão. Próxima onda deve atacar a lista de faltantes do
p10 por área para chegar a 100% da régua do dono.

### 2026-12-09 — Auditoria das skills `golang-*`: coerentes, sem atrito bloqueante

46 skills, 507 KB, 27,9k caracteres de descrição (~7k tokens listados/sessão).
Frontmatter válido, 44 referências cruzadas e nenhuma quebrada, zero comandos
destrutivos. São opt-in e nenhuma foi carregada nesta sessão.

Atritos: `gopls` e `golangci-lint` não instalados (fluxos LSP/lint inertes;
gate real é `go vet` + `go test`); `golang-lint` sugere `--fix` em background,
o que colide com o brief write-only do lane — o brief prevalece; `golang-modernize`
é Go 1.27 e o módulo declara 1.26.0 (respeitar `stdversion`); testify não é dep
direta. Recomendações: lane carrega uma skill primária; não carregar
`golang-how-to` no orquestrador por padrão; desabilitar as ~17 famílias sem uso
se o contexto apertar; opcional instalar `gopls`.

Detalhes e lista de skills sem uso: `docs/skills-audit-2026-12-09.md`.

### 2026-12-09 — Auditoria de execução do host Go: ~30 MB idle, 0,1 s startup, 127 caps

`gofmt` limpo, `go vet ./...` limpo, `go test ./...` verde (29 pacotes), build
local 75 s / binário 41 MB. Smoke do host completo com userData descartável:
startup 109–111 ms, RSS idle 30,5–30,9 MB, 12 threads, 8 FDs, ~40 ms de CPU em
15 s, 127 capabilities anunciadas (128 com a ponte), `/v1/status` e `/v1/health`
ok. Bun settled ~418–470 MB → ~14× menos RSS.

Compatibilidade a 127: 41,5% (p9) / 41,2% (p10) das capabilities propostas pelo
Bun; faltam 79/114, incluindo marcadores de baseline (`conversation-pagination`,
`direct-messages`, `sidebar-layout`, providers), rotinas recorrentes,
usage/credits e ui-blocks. Veredito: desempenho aprovado; compatibilidade
parcial — serve para smoke controlado no aparelho, não para cutover diário sem
fechar o p9 baseline. Nenhum host de produção foi parado/alterado.
Detalhes: `docs/go-runtime-smoke-2026-12-09.md`.

### 2026-12-09 — Onda de 6 lanes: 24 capabilities novas, 151 anunciadas (p10 54,1%)

Primeira onda inteira com a metodologia de 6 lanes simultâneas (`go-lane`/Ember
free, relatório durável em `docs/lanes/`, wiring no coordenador). 6/6
concluíram; `gofmt` limpo, `go vet ./...` limpo e `go test ./...` verde no
primeiro lote depois de 4 correções do coordenador.

Anunciadas (+24): `agent-waits-v1`, `agent-voices-v1`, `host-voice-model-v1`,
`sidebar-folder-pins-v1`, `channel-attention-v1`, `channel-seen-subtasks-v1`,
`channel-task-starts-v1`, `channel-task-waits-v1`, `channel-task-waits-v2`,
`routine-run-place-v1`, `routine-pause-reasons-v1`,
`routine-check-scripts-v1`, `workspace-directory-v1`,
`large-agent-lists-v1`, `conversation-file-search-v1`, `history-extent-v1` e os
literais baseline `conversation-pagination`, `conversation-unread`,
`media/eml/zip/mp4/svg/any-file-attachments`.

Medido com `openbot-go-hostd --dump-capabilities` (flag nova, userData
descartável, sem conta): **151 anunciadas (152 com a ponte)**. Régua do dono:
**p9 73/135 (54,1%) · p10 105/194 (54,1%)**, faltando 62/89. Inventário
re-auditado por linha: **DONE 122 · PARTIAL 50 · MISSING 115** (287).

Correções do coordenador (erros dos lanes, comportamento preservado):
- `lookupLocked` agora prefere padrão estático exato antes do parametrizado —
  `GET /v1/agents/usage` era sombreado por `/v1/agents/{id}` (404
  `agent_not_found`).
- `large-agent-lists-v1` e `sidebar-folder-pins-v1`/`vault-member-save-v1`
  ganharam a entrada de manifest antes do anúncio (`setAnnouncedLocked` só
  marca def existente).
- `agent_waits` criado pelo Go deixa de copiar a FK para
  `projection_agent_routines` (INSERT falhava em DB Go-only sem a tabela pai;
  a tabela escrita pelo Bun mantém a FK).
- teste do canal: peer remoto sem claims usa slice vazio (nil = socket local,
  que passa todos os gates) — era o próprio teste que não distinguia os dois.
- `TestGitHubServiceStatusFlow`: espera connected **e** login (o poll publica
  os dois em passos separados; flake pré-existente).

Adiadas e motivo (registro honesto): usage/credits 8 caps (falta reader
OpenCode Go para o seam de snapshot; rotas e projeções prontas), context-usage
(sem emissor de `runtime-snapshot`), connectors 7 (Bun tem serviço real de
password managers; Go só tem manager desconectado honesto), ui-blocks (sink de
tool calls ACP), prompts/queue-hold (sem setter de sign-in/restart), e os
marcadores sem emissor. Próxima onda: producer opencode-usage (fecha 6),
ui-blocks over ACP tool calls, password managers, prompts/ACP detail.

Relatórios: `docs/lanes/{baseline,usage2,channels2,conv2,routines2,agents2}.md` +
`docs/lanes/wave-2026-12-09b.md`.

### 2026-12-09 — Onda 2 (6 lanes): 166 anunciadas, p10 61,3%, DONE 134/287

Segunda onda de 6 lanes write-only (`usage3`, `uiblocks2`, `prompts2`,
`analytics2`, `turns2`, `queue2`; sessões e escopo em
`docs/lanes/wave-2026-12-09c.md`). 6/6 concluíram; `go vet ./...` limpo e
`go test ./...` verde (30 pacotes) após 4 ajustes de teste do coordenador.

Anunciadas (+15): `usage-credits-v1`, `usage-groups-v1`, `usage-tertiary-v1`,
`usage-read-failed-v1`, `usage-read-failed-reason-v1`, `model-scoped-usage`,
`ui-blocks-v1`, `agent-task-ui-blocks-v1`, `routine-quiet-answers-v1`,
`routine-thread-turn-v1`, `model-switch-error-v1`,
`library-folders-events-v1`, `server-recap-v1`, `queue-window-v1`,
`sidebar-layout`.

Medição (`openbot-go-hostd --dump-capabilities`, userData descartável, sem
conta): **166 anunciadas (167 com a ponte)**; régua **p9 80/135 (59,3%) · p10
119/194 (61,3%)**, faltando 55/75. Inventário re-auditado por linha:
**DONE 134 · PARTIAL 49 · MISSING 104** (287).

Produto novo: reader OpenCode Go (`go/internal/usage`) resolve credenciais do
auth.json/opencode.db/env, faz `GET /v1/agents/usage` com Bearer (10 s, token
redigido) e alimenta usage-credits + projeções; producer ui-blocks deriva do
tool call ACP e persiste `question_prompt`; recap lê mensagens/usage/runs
reais; `routine_quiet_answer` carimbado e projetado; model-switch failure vira
evento; hook de library folders no extras.

Gates por schema/estado (honestos): `agent-analytics`/`host-analytics` só
anunciam com o schema v15 do Bun no DB compartilhado; `context-compact/reset`,
`prompt-detail/multi-select` ficam atrás de seams sem anúncio (ACP Go não
expõe compactação; pending não carrega detail); holds de fila e welcomes
seguem sem lifecycle/caller; `chat-history` aguarda o seam de contexto.

Correções do coordenador: ordem de waits no teste (created_at igual, ordem por
wait_id), `apiKey` é host-only sem re-attach no pin (teste errado, projeção
certa), ordenação estável nos asserts de store. `-race` **não roda neste
aparelho** (ThreadSanitizer `unsupported VMA range`, kernel/proot ARM64) —
registro de limitação de ambiente, não de código.

Vistas: `docs/lanes/wave-2026-12-09c.md` + 6 relatórios. Ponto de retomada para o PC: [`docs/go-handoff-2026-12-09.md`](go-handoff-2026-12-09.md). Próxima onda:
password managers/1Password/Bitwarden/Discord/WhatsApp-agent (7), ui-block
facets (5), providers markers (opencode/local-providers), `context-usage`
(emissor runtime-snapshot), prompts/chat-history sobre o seam ACP.

### 2026-12-09 — checkpoint PC e contrato adaptativo

Ambiente PC validado: 16 cores, 30 GB, Go 1.27.4, `go mod verify` ok (cache
~529 MB), Python 3.14, git, jq, sqlite3, protoc; `golangci-lint`/`staticcheck`
ausentes e fora do gate. Worktree `~/Projetos/OpenBot-Server-worktrees/go`;
fork read-only `~/Projetos/openbot-0850` @ `5221b9a`; 46 skills `golang-*`
instaladas. Gate reproduzido no PC: gofmt limpo, vet 0, 30/30 pacotes, 166
capabilities anunciadas, p9 80/135, p10 119/194, inventário 134/49/104.

Contrato de lane adaptado por máquina: no PC até **10 lanes simultâneas** com
reposição de fila; a lane roda `gofmt` + `go vet` + `go test` **focados na
própria package** (`GOMAXPROCS=4`) e corrige o que quebrou antes de devolver.
No celular segue write-only, 4 lanes, `GOMAXPROCS=2 taskset -c 0-3` e gate
térmico. Novo comando único: `scripts/go-gate.sh [--fast|--full]`, que detecta
a máquina e, no `--full`, roda build do hostd + dump + cobertura. O
orquestrador continua dono da fiação, do gate completo e do commit.

### 2026-12-09 — onda 3 (10 lanes no PC)

Dez lanes em paralelo com o contrato novo, todas com teste focado verde na
package. Resultado medido: **170 anunciadas** (+1 bridge-only), p9 **84/135
(62,2%)**, p10 **123/194 (63,4%)**; inventário da onda em
[`docs/lanes/wave-2026-12-09d.md`](lanes/wave-2026-12-09d.md).

Fechadas com produtor real e anúncio: `password-managers-v1` (registry +
Proton Pass driver, `teamapi/password_managers.go`, daemon/admin com obk1),
`onepassword-connector-v1` e `bitwarden-connector-v1` (stores obk1 + drivers
exec, `teamapi/vault_connectors_caps.go`), `whatsapp-status-reactions-v1`
(rotas + gate de reação no ingress; working-message ainda sem status-post
producer, não anunciada).

Fechadas como código+teste, sem anúncio (falta produtor/transporte): Discord
access (enforcement no ingress), WhatsApp Agent (transport Cloud API), as
cinco facets de ui-block (transporte do hold no MCP bridge), `context-usage` +
`openbot-credits-events` (só o `usage-changed` do reader foi ligado), e
queue-hold/welcome/member-leave (lifecycle/caller ausentes). Gate
`scripts/go-gate.sh --full` verde no commit da onda.

### 2026-12-09 — ondas 6/7: 250 capabilities (p10 88,1%), gate `--full` verde

Ondas 6/7 fechadas: **249 anunciadas** no dump das ondas (`57e9dcc`) →
**250** com o provider de `queue-hold-v1` (`de68bd6`); `a794947` atualiza o
estado no `AGENTS.md`. Régua do dono: **p9 120/135 (88,9%) · p10 171/194
(88,1%)**. Inventário re-auditado por linha: **DONE 189 · PARTIAL 51 ·
MISSING 47** (287). Gate `scripts/go-gate.sh --full` verde; delta vs. wave-4
(193): +56 strings, zero remoções.

Fechadas com produtor real e anúncio: as 5 facets de ui-block
(`ui-block-auto-answer-v1`, `ui-block-health-v1`, `ui-block-location-v1`,
`ui-block-preview-edit-v1`, `ui-block-vault-v1`, attach final via
`UiBlockFinalWiring`); `context-compact-v1`/`context-reset-v1` +
`chat-history-v1` (sessões ACP vivas via `ContextSessionWiring`, com
`prompt-detail-v1`/`prompt-multi-select-v1` e `reasoning-efforts-v1`
juntos); agent-create/import (`agent-create-operation-v1`,
`agent-welcome-v1`, `agent-import-v1`/`-v2`, `hermes-import-v1`,
`agent-turn-retry-v1`); marketplace remoto (conta/bearer ligado;
import/hermes DONE); email IMAP/SMTP com sync/suggest/files (8/9 strings
do módulo anunciam — core `email-v1`, `crm-v1` e `email-drafts-v1` retidos
atrás de attestations de produtor); MCP fechado 4/4 (`mcp-servers-v1` +
`mcp-access-v1`/`mcp-sign-in-v1`/`mcp-sign-in-app-v1`, producers
persistentes + OAuth); routine markers (`routine-flows-v1`,
`routine-recovery-v1`, `routine-results-v1` DONE via `RoutinesRestWiring` +
`routine-event-markers`/`routine-run-event-markers`; flow-stop, run-command
e results-whatsapp servidos mas não anunciados); WhatsApp working
(`whatsapp-working-message-v1` quando o producer whatsmeow está Live);
channel picture (`channel-picture-v1` pelo REF dispatch) +
`file-request-id-v1`; providers markers (`local-providers`/`-v2`/`-v3`,
`open-providers-v1`, `opencode`, `provider-many-accounts-v2` como markers).

Seguem gated/honestos (sem produtor, sem anúncio): media generator/video
(sem registry — satellites de workflow media e `video-generation-v1` com
seams nil); host destrutivo (restart/update/release/owner-transfer/audit/
safe-mode — decisão do dono); providers reais sob o lock opencode-only
(2 DONE · 22 PARTIAL · 6 MISSING: markers anunciam, contas reais gated);
live-activity nativa servida mas nunca anunciada por política (produtor
nativo ausente); `queue-hold-sign-in-v1` gated (o `queue-hold-v1` fechou
via provider, o sign-in não); writers memory/delta sem fonte completa
(`conversation-delta-item-type-v1` aguarda a fonte de streaming — Lote C;
`context-usage-v1` sem token usage do ACP; `memory-changes-v1` fechou com
o writer ligado, `agent-memory-source-v1` segue PARTIAL); browser secret
headless (`browser-secret-vault-v1` sem registry de segredo pendente,
`browser-vault-skip-v1` sem takeover producer); near-payment/hosted-site
(sem serviço de wallet NEAR; sem método sites no CentralAuth).

Commits: `57e9dcc` (ondas 6-7, 249) · `de68bd6` (queue-hold provider +
reaudit de baseline, 250) · `a794947` (estado no AGENTS). Detalhe por
módulo: [`docs/go-parity-inventory.md`](go-parity-inventory.md) §4/§6/§10–§11
e relatórios em [`docs/lanes/`](lanes/).
