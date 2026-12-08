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
  e pidfile. `OPENBOT_HEADLESS_VERSION` default `0.0.1-go-headless`.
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

