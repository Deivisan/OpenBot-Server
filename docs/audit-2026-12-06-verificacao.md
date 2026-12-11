# Verificação da auditoria de 2026-12-06 — item a item

> **Snapshot — not a living document.** 2026-12-06 audit verification. Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


Status de cada achado de [`audit-2026-12-06.md`](audit-2026-12-06.md) contra o código,
sem execução no aparelho. Legenda:

- ✅ **confirmado** — o código diz literalmente o que a auditoria afirma (linha citada).
- 🟡 **parcial** — o fato existe, mas a descrição/impacto precisa de ajuste.
- ❓ **não verificável daqui** — depende de runtime, aparelho, log ou repo externo.
- ❌ **refutado** — a auditoria errou.

## Como foi verificado

| Repo | Ref | Método |
|---|---|---|
| `OpenBot-Server` (então `openbot-android-server`) | `rust` @ `895e912` | leitura direta de `bun/openbot-headless`, `rust/openbot-headlessd/src/*.rs`, `module/bin/*`, `module/webroot/index.html`, `docs/*` |
| `Deivisan/openbot` (fork) | `origin/headless-server-mode-0850` | leitura sem checkout: `git show <ref>:packages/server-headless/src/{main,headless-remote-host,headless-webrtc-bridge}.ts` |

O fork **não** foi alterado nesta verificação.

## Placar

| # | Achado | Status | Evidência |
|---|---|---|---|
| 1 | `send()` sem backpressure | ✅ | bridge `L279-293`: `for (const frame of frames) target.send(frame)` — sem `bufferedAmount`, sem prazo |
| 2 | `peer-ready` ignora `resumed` | ✅ | bridge `L437-440`: `const existing = ...; if (existing) this.#closeConnection(...)`; a string `resumed` não aparece no arquivo |
| 3 | Sem refresh TURN (45 min) e `ready` sem `connectionId` não reconfigura | ✅ | bridge `L397-412`: `if (message.connectionId === null) { emit("signalReady"); return; }`; só chama `setConfiguration` para a conexão do `connectionId`; nenhum timer de 45 min no arquivo |
| 4 | Sem sonda de liveness (`turn-refresh` 4 min, prazo de `ready` 30 s) | ✅ | ausência total de `turn-refresh` e de deadline no arquivo |
| 5 | `hello` sem `goAway` | ✅ | bridge `L321-330`: hello com `type/version/peer/token/multiplex` |
| 6 | Sinal processado em paralelo | ✅ | bridge `L343`: `void this.#handleSignal(...).catch(...)`; sem `signalChain` |
| 7 | `pathRestored` nunca emitido | ✅ | bridge `L632-642`: só `pathLost`; `pathRestored` não existe |
| 8 | Publicação one-shot | ✅ | fork `main.ts` `L356-370`: `accountReady.then(...)` única chamada a `remoteHost.start()`; sem retry nem assinatura de `centralAuth` |
| 9 | Controller força modelo e `main.ts` sobrescreve o 1º agente | ✅ | controller `L40` + `L271/L282` sempre exportam `OPENBOT_HEADLESS_MODEL` (default `opencode/deepseek-v4.1-flash-free`); fork `main.ts` `L383-385` faz `updateAgent(listAgents()[0])` |
| 10a | `permission_denied` terminal para host | ✅ | bridge `L42`: `TERMINAL_SIGNAL_CODES = {session_revoked, authentication_required, permission_denied}` |
| 10b | `#closeHost` não emite `disconnected` do host | ✅ | bridge `L753-766`: fecha conexões (emitindo por peer) e remove o host; nenhum evento com o `peerId` do host |
| 11 | `SIGNAL_HOME_WATCH_CAPABILITY` não importado | ✅ | usado em bridge `L414`; imports em `L21-33` não o incluem — `ReferenceError` em runtime quando chegar `host-waiting` |
| 12 | `acp.rs` resolve request pendente e não responde ao agente | ✅ | `acp.rs` `L108-116`: `pending.remove(&id)` → `tx.send(Ok({}))` e `continue`; nenhuma escrita de resposta ao agente |
| A1 | Status usa o socket Signal, não os peers | ✅ | fork `headless-remote-host.ts` `L70,L114-115,L126-128`; `main.ts` `hostStatus()` monta `phase` a partir de `teamApiPort` e manda o estado remoto só em `message` |
| A2 | Exceção em `addIceCandidate` fecha o socket inteiro | ✅ | bridge `L343-350` + `ice-candidate` sem try/catch → `#failSignal(host,"protocol_error",…)` |
| A4 | `attempts` zera no `open`, não no `ready` | ✅ | bridge `L206` (reset no `open`) vs `L397` (`ready` não zera) |
| A5 | Sem retry de publicação | ✅ | mesmo item 8 |
| A6 | `host-waiting` quebra o handler | ✅ | mesmo item 11 |
| A7 | `curl --max-time 4` → `phase=starting`/`offline` | ✅ | controller `L172-175`; painel `module/webroot/index.html` `L706-716` renderiza `{running:'0', phase:'offline'}` quando o status volta vazio (não usa o cache salvo) |
| §5.1 | Publicação one-shot | ✅ | item 8 |
| §5.2 | Sobrescrita do modelo | ✅ | item 9 |
| §5.3 | `pathChanged`/`memberConnected`/`closeSession` são no-op | ✅ | fork `headless-remote-host.ts` `L118-120` |
| §5.4 | `reserveTurn`/`subscribe` no-op; `turnLimit()` só por RAM total | ✅ | fork `main.ts` `L131-146` (+ `hostTurnLimits` em `L222`) |
| §5.5 | Versões `0.0.3` vs `0.0.4` | ✅ | fork `main.ts` `L250` e `L263` (`appVersion: "0.0.3-headless"`) vs `L295` e `L335` (`0.0.4-headless`) |
| §5.6 | Default `openbot-headless-test` | ✅ | fork `main.ts` `L20,L32,L33,L239` |
| §5.7 | `OPENBOT_OPENCODE_PATH` não repassado | ✅ | fork lê a variável (`main.ts` `L58`), mas o controller só repassa `OPENBOT_HEADLESS_ACP_BIN` (controller `L254-257`) |
| §5.8 | `mcpServers: () => []` | ✅ | fork `main.ts` `L215-216` |
| §5.9 | SIGHUP desliga o host | ✅ | fork `main.ts` `L424-425` inclui `SIGHUP` |
| §5.10 | Backoff zera no `open`, sem jitter, sem hold de 60 s | ✅ | bridge `L206`, `L374-380` (`MIN * 2 ** attempts`, sem jitter, teto 30 s) |
| §5.11 | `goAway` ausente no hello | ✅ | item 5 |
| §5.12 | `moveSignal` não derruba clientes com `rpc` fechado | ✅ | bridge `L188-215`: só troca o socket e reconecta; nenhuma varredura de `rpc` |
| §5.13 | Sem reconfirmação de clientes | ✅ | bridge não tem `CLIENT_RECONFIRM_MS` nem marcação "não confirmado" |
| §5.14 | `connection.connect()` por reflexão | ✅ | bridge `L660-672` (`(connection as unknown as {connect?}).connect`) |
| §6.1 | Modelo forçado | ✅ | item 9 |
| §6.3 | `--max-time 4` | ✅ | controller `L174` |
| §6.4 | `OPENBOT_OPENCODE_PATH`/`PUBLISH` não repassados | ✅ | controller `L263-285` (env explícito, só `ACP_BIN` condicional) |
| §6.5 | `remote=` recebe o campo `server` | ✅ | controller `L376`: `$1=="server"` → `remote`; a API chama de `server` o estado loopback |
| §6.7 | `$acp_env` sem aspas | ✅ | controller `L272` e `L283` |
| §6.6/§9.6 | "Watchdog confere duas vezes" vs "respawn ~6 s" | 🟡 | o watchdog **confere duas vezes** de fato (`module/bin/watchdog.sh` L38-46: `status` → `sleep 5` → `status`). O "~6 s" de `measured.md` L19 não vem do watchdog (intervalo 60 s): vem do caminho `openbotctl on`/restart. A doc `architecture.md` está correta; o número do `measured.md` é que está sem contexto |
| §7.2.1 | `acp.rs` agente→cliente | ✅ | item 12 |
| §7.2.2 | Chunks misturam tipos de update | ✅ | `acp.rs` `L117-127`: concatena qualquer `params.update.content.text`, sem filtrar `sessionUpdate` |
| §7.2.3 | `turn_limit=16` fixo | ✅ | `main.rs` `L91` (string fixa) |
| §7.2.4 | `/v1/chat` sem streaming/cancel | ✅ | `main.rs` `L142-168` |
| §7.2.5 | Pidfile velho com PID reaproveitado | ✅ | `main.rs` `L270-279`: só testa `PathBuf::from("/proc/{pid}").exists()` |
| §7.2.6 | `/v1/logs` lê o arquivo inteiro | ✅ | `main.rs` `L199`: `read_to_string` |
| §7.2.7 | `timeout_s` sem teto | ✅ | `main.rs` `L154`: `unwrap_or(180)` sem `.min(...)` |
| §7.2.8 | Versão ambígua entre hosts | ✅ | `main.rs` `L258`: mesma env/default do host Bun; status sem `host_impl` |
| §7.2.9 | `account`/`server` constantes | ✅ | `main.rs` `L84-85` |
| §7.2.10 | Warm-up sempre ligado | ✅ | `main.rs` `L334-353` |
| §7.2.11 | `mcpServers: []`, `clientCapabilities: {}` | ✅ | `acp.rs` `L190-201` |
| §9.10 | Wrapper: `-d "$@"` e `input tap "$@"` | ✅ | `docs/access-and-control.md` `L93-94` |
| §13.1 | Como o painel traduz `phase` | ✅ respondido | `module/webroot/index.html` `L603-628` (orb verde só em `phase=online`), `L669-671` (rótulo "remoto" lê `p.remote`, que é o estado loopback), `L706-716` (status vazio → "Desligado", sem cache) |
| §13.2 | `monitor.rs` e CI | ✅ respondido | `monitor.rs`: só `/proc` (meminfo, RSS, threads, load, hostname); **não** reporta estado de conta/Signal. O CI daqui (`.github/workflows/ci.yml`) cobre shell, estrutura, build+smoke do host Rust — nenhum job roda `tsc`; gate de tipos do pacote `server-headless` não existe em lugar nenhum (é o P0.5) |
| §13.3 | MCPs/HOME do serviço | ❓ | precisa rodar `opencode mcp list` como `openbot` com o `HOME` real |
| §13.4 | Diferenças upstream > 0.85.0 | ❓ | precisa diff contra `upstream/main` |
| §13.5 | Logs reais de uma queda falsa | ❓ | precisa do log do host no aparelho |

## O que a verificação acrescenta

1. **O painel é pior do que a auditoria supôs.** Ela suspeitava de timeout de 4 s; o
   código mostra que, quando o `status` volta vazio, o painel **descarta o último estado
   bom** e renderiza `running=0/phase=offline` (`index.html` L706-716). Ou seja: um
   event loop ocupado por 4 s pinta "Desligado" com o host vivo. Além disso o próprio
   controller devolve `running=0` quando `bun_pid` falha, e `bun_pid` depende de
   `/proc` + `ps` — outro caminho para o mesmo falso negativo.
2. **`remote` no status sempre foi o estado loopback.** O nome convida ao erro de leitura
   (o painel chama de "remoto"). Qualquer correção de honestidade (P1.1) precisa
   **adicionar** campos novos (`remote_signal`, `remote_peers`) e manter `remote` como
   alias, senão o painel quebra.
3. **A doc do watchdog está certa; o `measured.md` está sem contexto.** O "~6 s" mede o
   caminho de restart manual, não o ciclo do watchdog (60 s + duas checagens + 150 s de
   `openbotctl on`).
4. **Dois itens de P0 são de uma linha e independentes do resto:** o import que falta
   (`SIGNAL_HOME_WATCH_CAPABILITY`) e o default de modelo no controller. São os
   primeiros candidatos a commit.

## Questões abertas (precisam de aparelho)

- `oom_score_adj` (§6.8) e LMK: comportamento do chroot no kernel do rodin.
- `HOME`/`XDG_CONFIG_HOME` do serviço `openbot` e a lista real de MCPs.
- Se o `opencode` 2.4.5 emite `agent_thought_chunk` com `content.text` (define se o
  filtro do §7.2.2 muda a resposta visível).
- Se `permission_denied` para host é realmente "relay velho" no servidor atual (a
  auditoria afirma pelo código do renderer; vale confirmar com um frame real).
