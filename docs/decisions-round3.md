# Decision log — rodada 3 do port Rust (Fase 1: raciocínio e decisão)

> **Snapshot — not a living document.** round-3 decisions (2026-12-11). Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


- Repo: `Deivisan/OpenBot-Server`, branch `rust`, HEAD `61f2ed8` (base das decisões).
- Data: 2026-12-11. Decidido pelo coordenador da rodada 3 com delegação do Deivi
  ("decida as coisas corretamente").
- Método: 5 lanes de pesquisa só-leitura contra o original Bun (`bun/`, fork
  `Deivisan/openbot`, pin `7ca17a9b41`) e os docs do repo (AGENTS.md,
  docs/measured.md, docs/rust-remote-protocol.md, docs/architecture.md).
- Princípio: host honesto — 400 onde falta implementação real; nunca 200 falso
  nem dado inventado. Nada especulativo: sem evidência, o item vai para
  "pergunta ao Deivi" em vez de ser decidido no escuro.
- Line references are against the base above (`61f2ed8`): round-3 edits shift
  them. E.g. the dispatch fallback `_ =>` arm cited as `rpc.rs:4585` (base,
  arm spans 4585–4588) sits at `rpc.rs:4694` after the round-3 edits (HEAD
  `5a19c06`); the remaining D3 arm is at `rpc.rs:4303` after the edits.

## A. As 48 rotas em 15 capabilities zero-served

Verificado pela lane A com o guard existente: 15 capabilities, 48 rotas, 0 servidas.
O Bun headless constrói o `TeamApiServer` real mas sem `nearWallet`,
`instanceTransfer`, `admin` e `watchRelay` (`main.ts:249-258`); capabilities não
listadas em `#servedCapabilities` são servidas por padrão.

### A1–A5. Portar com implementação real (5 capabilities, 9 rotas)

| Decisão | Capability | Rotas | Justificativa |
|---|---|---|---|
| R3-A1 | `browsing-memory-v1` | 2 | Só get/set de preferência `{enabled}` (Bun: store JSON em userData, default `false`). O Rust já tem o padrão settings-por-seção. |
| R3-A2 | `memory-review-v1` | 2 | Get/set de `{interval, choices}`; o scheduler que consome o intervalo vive no AgentService do Bun, não na rota. |
| R3-A3 | `claude-user-setup-v1` | 2 | Get/set de `{enabled}`, default `false`; o fluxo de setup é do cliente desktop, não da rota. |
| R3-A4 | `shared-tables-v1` | 2 | `list → []` e `delete → 409` **é** o comportamento verdadeiro do Bun sem produtor de tabelas — estado vazio verdadeiro, não dado inventado. Listas não vazias exigiriam implementar tabelas compartilhadas (novo produtor). |
| R3-A5 | `feedback-withdraw-v1` | 1 | O Bun headless serve de verdade; lógica: agente desconhecido → 404, mensagem sem card → `{status:"notFound"}`. O host Rust nunca arquiva feedback, então `notFound` com o shape exato é a resposta verdadeira. O ramo `withdrawn` fica fora (exige remetente de feedback — decisão do Deivi + credencial/serviço que o host não tem). |

Anunciar as 5 após implementar. Caveat registrado pela lane: braços de estado-vazio
verdadeiro seguem o precedente de `vault list` e `agent-fast-mode /models`.

**Correction — R3-A1–R3-A4 (F-R1, coordinator decision):** the justification
above was framed as parity with the Bun headless host, which is wrong for
these four: in the Bun headless host these routes are 400 (no `admin`
producer — `main.ts` does not pass one), so headless parity would mean 400.
The correct basis is **parity with the desktop / `AgentService`**: on the
desktop these four are real settings-backed preferences, and the Rust host
has a real producer for them — the settings store (settings-per-section).
The R3-B3 rule ("announce exactly what has a producer") is therefore
satisfied, and no data is faked: the 200s return the stored preference (or
its true default). Recorded as a **deliberate divergence** from the Bun
headless host; see "Deliberate divergences" in `docs/measured.md`. (R3-A5
is not affected: the Bun headless serves `feedback-withdraw` for real.)

### A6–A9. Portar como 400 honesto, sem anunciar (4 capabilities, 20 rotas)

| Decisão | Capability | Rotas | Justificativa | O que desbloqueia |
|---|---|---|---|---|
| R3-A6 | `near-wallet-v1` | 16 | Carteira NEAR Intents: SDK + gateway com partner key + passkey + estado cifrado. Nada disso existe no host; o Bun headless também responde 400. | Integração NEAR Intents + decisão do Deivi + segredos que o host não tem. |
| R3-A7 | `context-compact-v1` | 2 | Exige compactador sobre sessão de provider (409 com turno ativo). O host não tem compactador (`compact-availability` sempre false). **Maior divergência de paridade deste lote: o Bun headless serve de verdade.** | Implementar compactação + semântica de recusa — decisão de mecanismo do Deivi. |
| R3-A8 | `host-key-rotation-v1` | 1 | `rotate` exige `admin.hostKey`; sem keystore (HA-5: sem keystore, 400 honesto e nunca anunciar). | Decisão do keystore pelo Deivi + onde guardar a chave nova; rotação invalida pareamento Signal. |
| R3-A9 | `browser-secret-handoff` | 1 | Responde a pedido de segredo pendente do navegador; sem engine de navegador, nunca há pedido pendente (mesmo fundamento do `respond-and-save`, já 400). | Motor de navegador com fluxo de pedido de segredo — fora do escopo do host. |

Braços explícitos no padrão de `secrets.rs` (400, body não inspecionado), com teste
unitário. **Nota de métrica:** braços honest-400 inflam a contagem "rotas atendidas"
(o AGENTS.md já alerta que ela conta honest-400 como atendida) — registrar o número
separado por decisão, não misturar com rotas que funcionam de verdade.

### A10–A15. Fora do escopo (6 capabilities, 19 rotas)

| Decisão | Capability | Rotas | Justificativa | O que desbloqueia |
|---|---|---|---|---|
| R3-A10 | `instance-transfer-v1` | 5 | Migração da instância inteira; `apply` = restore destrutivo. HA-10: projeto separado, `apply` só com decisão do dono; sem backup de `openbot.db` antes de upgrade. | Decisão do dono sobre o `apply` + estratégia de backup; `summary`/`export` (só leitura) podem vir antes, como projeto separado. |
| R3-A11 | `instance-transfer-chunks-v1` | 7 | Mesmo projeto (chunks de 8 MB, sha256). | Idem. |
| R3-A12 | `instance-transfer-full-copy-v1` | 2 | Mesmo projeto (cópia total com digest). | Idem. |
| R3-A13 | `telegram` | 3 | **Camada errada:** `/v1/telegram/*` é servido pelo relay `remote/api`, não pela Team API. Sem bot tokens, webhook ou ingress no host. | Produtor canal Telegram + decidir onde vive o receptor de webhook (relay vs host). |
| R3-A14 | `watch-relay` | 1 | **Camada errada:** servido pelo relay; o lado do host são comandos de relógio sobre Signal, subsistema inexistente no Rust. | Subsistema watch sobre Signal + roteamento pelo relay. |
| R3-A15 | `watch-relay-v1` | 1 | `GET /v1/watch/setup` devolve `{hostId, watchKey}` de subsistema inexistente; gerar keypair só para responder seria promessa falsa. | Decisão do Deivi de implementar o subsistema watch (keypair — tangencia o keystore — + snapshot/comandos + relay). |

Nenhum braço a adicionar: o fallback (`rpc.rs:4585`, `unsupported_operation` 400)
já responde honestamente.

## B. Fidelidade

### R3-B1 (D1) — Conectores: 400, como o Bun headless. Reverter o 200 vazio da L4.

Confirmado no Bun: o guard é idêntico em todos os arquivos de rota de conectores,
sempre antes de `readJson` — 400 `error.team.connectorsUnsupported` quando a
dependência não existe, inclusive para reads. No headless a dependência não existe
(`main.ts` passa só 6 options; o construtor não cria defaults). O 200 vazio da L4
imita o host errado: no desktop a dependência existe mesmo com zero conectores, e
os reads devolvem o shape vazio real; no headless o subsistema não existe. O host
Rust também não tem subsistema de conectores. Manter reads em 200 e writes em 400
é uma divisão sem correspondente no Bun. Não há anúncio, então o 400 não quebra UI
(o cliente gateia por capability). Reads passam a 400 `connectorsUnsupported`,
checado antes de ler o body (nunca ler token/credencial do body rejeitado).

**Complement (round 3, phase 2 — R3-B1 complement, commit `755d439`):**
`POST /v1/admin/connectors/messaging/overview` changed from 200
`{connections: []}` to 400 `connectorsUnsupported`. The Bun guard covers
`messagingOverview` like every other connector read (same guard file,
before `readJson`): the 200 empty imitated the desktop, where the subsystem
exists even with zero connectors. The host has no connector subsystem, so
the honest answer is the guard's 400, checked before the body is read.

**Wire shape (D5):** the error on the wire is `invalid_request` with the
message "connectors are unavailable on this host"
(`connectors::connectors_unavailable()`). `error.team.connectorsUnsupported`
is the name of the Bun error, not the code on the wire — the Rust 400 is
"in the spirit of the Bun `error.team.X`", i.e. the same refusal expressed
in the Rust host's error convention (`invalid_request` + message), not a
byte-for-byte copy of the Bun error name.

**Pergunta aberta (não decidível aqui):** o app mobile retenta sondas
`admin/connectors/*` em 400 a ponto de o 200 vazio ser necessário para "manter o
burst quieto"? A lane não encontrou referência a `admin/connectors` no mobile nem
re-verificou a medição citada no patch da L4. Se o 400 gerar retry agressivo no app
real, isso é argumento para um carve-out documentado — divergência deliberada do
Bun, não paridade — e precisa de evidência do comportamento do app (teste no
aparelho, com o Deivi).

### R3-B2 (D2) — Side question via ACP: manter o 400 honesto + não anunciar. Não portar via ACP.

O Bun headless anuncia e serve de verdade (`side-question-v1` sem gate; gera texto
sem tools via profile client direto do provider, sem persistir na conversa). O host
Rust não tem produtor: o único provider é o opencode via ACP, `prompt()` usa a
sessão única compartilhada, sem modo tool-less nem sessão descartável. Portar por
cima de `prompt()` seria infiel em três pontos (polui o histórico, teria tools, sem
profile client direto). Registrar como lacuna de fidelidade conhecida.

**Pergunta ao Deivi, se quiser o port real:** o side question deve ser portado com
um cliente direto de provider (como o Bun), ou aceita-se um turno ACP numa sessão
descartável — e, nesse caso, o opencode ACP tem algum modo comprovado de desabilitar
tools e descartar a sessão, ou turno descartável com tools habilitadas e sem
persistência no thread é aceitável?

### R3-B3 (D8) — Anúncios: manter a regra "anunciar exatamente o que tem produtor".

Nada de anunciar por paridade com o Bun headless. Medido no pin: o Bun headless
anuncia 144 (protocolo 10) e o Rust 140, mas a interseção é de só 49 — divergências
legítimas nos dois sentidos (Rust anuncia 91 que o headless não tem; o headless
anuncia 95 que o Rust não tem, quase todas sem produtor no Rust). O `/v1/compatibility`
do Rust continuará diferente do Bun headless — e deve continuar. Guard
`scripts/check-capability-routes.py` + teste pinado continuam como gate.

**Exceção a verificar na Fase 2:** `agent-routines-v1` é anunciada pelo Rust mas não
existe no registro do Bun — verificar se é nome legítimo ou erro de digitação.

**Outcome (round 3, phase 2 — D3, commit `fc42887`):** verified as a
legitimate host-only marker. No such capability exists in the Bun
`TEAM_CAPABILITY_REGISTRY` (checked against pin `7ca17a9b41`; there is no
`routines-v1` either). The Bun serves the routine CRUD routes
(`GET/POST /v1/agents/{id}/routines`, `PATCH/DELETE .../routines/{id}`,
`POST .../routines/{id}/test`, `GET .../routines/{id}/runs`) with no
capability gate at all (`route-agent-routines.ts`, dispatched
unconditionally from `route-agents.ts`), and the app does not gate the
routines UI on any capability. The Bun's routine surface is instead split
into granular `routine-*-v1` / `routines-once-v1` capabilities. The Rust
name follows the `agent-*-v1` convention so `/v1/compatibility` advertises
the real producer (routine CRUD over `projection_agent_routines` plus the
30 s scheduler tick); the guard treats it as a host-only marker with no
contract routes to check. Exception closed — no rename.

### R3-B4 (F-R5) — `claude-user-setup/update`: non-boolean `enabled` is a 400. Deliberate divergence.

`POST /v1/admin/host/claude-user-setup/update` rejects a non-boolean
`enabled` with 400 `invalid_request` ("claude user setup enabled is
invalid"). The Bun coerces instead (`body.enabled === true` — anything
that is not `true` becomes `false`). The Rust host follows the codec, which
requires a boolean: a coercion would only hide a broken client, and every
other settings update on this host rejects a non-boolean the same way.
Deliberate divergence from the Bun wire behaviour; see "Deliberate
divergences" in `docs/measured.md`.

### R3-B5 (F-R4) — `browser-secrets/respond` and `respond-and-save` stay 400. No code change.

Both routes stay honest 400 (`invalid_request`, "browser secrets are
unavailable on this host" / R3-A9 handoff 400): the Bun's 409 branch for
these routes only exists when the capability **is announced** — it answers
a pending secret request, and a pending request can only exist where the
capability (and the browser engine behind it) exists. This host announces
neither capability and has no browser engine, so there is never a pending
request to answer; the 400 is the Bun-headless analogue. No code change
(coordinator decision).

## C. Funcionalidades

| Decisão | Item | Decisão | Justificativa |
|---|---|---|---|
| R3-C1 | D5 e-mail `preferences.enabled` | **Manter como está — nada a fazer** | A flag já é uma seção local real (`email: {enabled}`, default `false`, lida/gravada via settings). Ligar a flag não liga nada — honesto. O Bun headless nem liga o serviço (400 `serverTooOld` para tudo de `email-v1`); o Rust é aqui *mais* capaz que o headless. Registrar a divergência consciente em `docs/measured.md` (Rust 200 em `settings`/`set-settings` onde o headless dá 400). |
| R3-C2 | D9 routine check scripts | **Adiar** | Portar de verdade é grande: modelo de workspace por agente → spawn com timeout → confinamento → setter via routine tools/ACP → gancho no scheduler. Nada disso existe; valor baixo (opt-in, por rotina, raro); o estado atual já é honesto e não anunciado. |
| R3-C3 | D10 media `muted` | **Portar com implementação real — pequeno** | Unificar numa única fonte de verdade: `muted` escreve `media-approval-credits.askWhenBlocked = !muted` e `muted/read` lê `!askWhenBlocked`; eliminar a seção separada `media-approval-muted` (ou mantê-la como espelho — preferir eliminar). Manter a capability **não anunciada** (`read`/`respond`/`hold` continuam 409/`{media:null,hold:null}`). No host single-user a lista por membro é irrelevante (só o dono, que é admin). |
| R3-C4 | D11 DM store | **Fora do escopo** | Exige modelo de membros/identidade multiusuário que não existe (host single-user — não há outro membro com quem trocar DM) + 3 tabelas de projeção + event sourcing + 5 rotas. Sem membros, qualquer DM seria dado inventado. Manter o 400 honesto na `page` + `unsupported_operation` nas demais. Desbloqueador: identidade multi-membro. |
| R3-C5 | D14 literais de erro → i18n | **Fora do escopo — manter os literais em inglês** | O texto no fio do Bun já é inglês (`sourceText` retorna a string-fonte; a localização acontece no cliente) e o backend do Bun **casa erros pelo texto em inglês**. Traduzir quebraria o matching do app e divergiria do texto de fio. Portar os catálogos seria grande, com benefício zero visível. Registrar a justificativa em `docs/measured.md` ou no header de `rpc_shared.rs`: literais em inglês são paridade de fio, não dívida. |

## D. Segurança e tipos

| Decisão | Item | Decisão | Justificativa |
|---|---|---|---|
| R3-D1 | S2 segurança — ROLLBACK no tail | **Corrigir agora — pequeno** | Erro no tail não faz ROLLBACK (`rpc_shared.rs:766-790`). Risco latente hoje (callers atuais usam `BEGIN…COMMIT` explícitos), mas a invariante é implícita: um futuro caller com `BEGIN` sem `COMMIT` deixaria a conexão persistente compartilhada em transação aberta. Fix: mesmo ROLLBACK em todos os retornos de erro do tail (ou um único ponto de saída com rollback se `!is_autocommit()`). Teste: caso tail-com-falha (não coberto hoje). |
| R3-D2 | S3 segurança — timeout-com-abandono | **Corrigir agora — pequeno** | `tokio::time::timeout` descarta o `JoinHandle` sem cancelar a task bloqueante, que segura o `Mutex<Connection>`: travamento em cascata + phantom commit (write aplica depois da falha reportada). Fix: remover o timeout externo dos três wrappers e confiar no lock timeout interno + `busy_timeout` — paridade com o Bun (que não tem timeout de query nem abandono; o chamador aguarda). Alternativa descartada: canal de ator dedicado (esforço médio, muda arquitetura). |
| R3-D3 | S2 tipos — arm duplicado `POST /v1/browser-secrets/respond-and-save` | **Corrigir agora — trivial (1 linha)** | O arm da part2 (`rpc.rs:1949`) vence sempre; o da part4 (`rpc.rs:4266`, o correto — pertence à capability `browser-secret-vault-v1`, tem módulo dedicado e teste que afirma a mensagem da part4) é inalcançável. Fix: remover a linha da cadeia da part2. A rota continua 400; só a mensagem muda para a esperada pelo teste. |
| R3-D4 | S3 tipos — `Result<(),()>` em `queue_store.rs` | **Corrigir agora — pequeno (<1 h)** | 8 assinaturas apagam a causa do erro. Trocar por `Result<_, SqliteError>` (tipo nomeado do core, já existente); callers usam `.is_err()`/`?`/`.expect()`, compatível. Sem mudança de comportamento — só diagnóstico. |

## E. Testes (S4–S6) e docs (S1–S4)

**Decisão de escopo (coordenador):** as definições exatas de S1–S4 e S4–S6 são
**irrecuperáveis a partir dos arquivos** — o relatório final da rodada 2 não existe
em nenhum arquivo acessível (verificado pela lane: `missions/openbot-rust-100/`,
repo inteiro, `~/workspace`). Em vez de inventar, adota-se a lista de defeitos
verificáveis levantada pela lane como escopo operativo da Fase 2:

| Decisão | Item | Decisão |
|---|---|---|
| R3-E1 | Docs D1 — `docs/measured.md` sem a recontagem | **Corrigir agora.** Adicionar seção "Rust host completeness (2026-12-11)" com tabela + método + nota de que honest-400/empty-shape contam como "served" (não é cobertura útil). |
| R3-E2 | Docs D2 — seção "Honest shapes" inexistente | **Corrigir agora.** Criar a seção em `docs/rust-remote-protocol.md` (ou `docs/limitations.md`): os 4 shapes (real, empty-shape, honest 400, honest 404) + regra "só anuncia o que tem rota". |
| R3-E3 | Docs D3 — `docs/limitations.md:25-28` contradiz a rodada 2 | **Corrigir agora.** Reescrever: o que é honest-shape servido vs o que continua ausente (ex.: push sender, voice engine). |
| R3-E4 | Docs D4 — `rust/openbot-headlessd/README.md:33` ("51 capabilities… 294 v1 codecs") | **Corrigir agora.** Qualificar a linha histórica (o denominador 294 não se reproduz; o certo: 195 codecs v1 com rotas atribuídas). |
| R3-E5 | Docs D5 — tabela "Round 2 surfaces" (`rust-remote-protocol.md:815-825`) | **Verificar e corrigir se preciso.** Recontar a linha host/misc e o total 126 com o método do guard; reconciliar "25" do commit `0bd0ea3` vs "24" da tabela. |
| R3-E6 | Testes T1 — export de workflow nunca executado (caveat F2) | **Executar, não reescrever** — incluir na primeira bateria da Fase 3 (`cargo test -p openbot-features-b workflows`). Se falhar, vira bug real. |
| R3-E7 | Testes T3 — demais testes da rodada 2 nunca executados | **Executar** — a Fase 3 roda ao menos `cargo test` por crate alterada antes de qualquer decisão de "adiar/descartar" item de teste. |
| R3-E8 | Testes — nenhum teste falta no código | **Não criar trabalho de teste novo** até a suíte existente ser executada (zero `todo!`/`unimplemented!`/`#[ignore]` em `crates/`). |

## F. F6c — CLI `sqlite3` restante

| Decisão | Item | Decisão |
|---|---|---|
| R3-F1 | 7 ocorrências em `openbot-rpc` (`core_http_tests.rs` 6, `limits.rs` 1) | **Entra nesta rodada.** Todas em `#[cfg(test)]`, mecânicas, padrão rusqlite já em uso no mesmo crate. Esforço pequeno (~1–2 h + bateria do crate). |
| R3-F2 | 31 spawns restantes em `mod tests` de `openbot-features-a/b/c` | **Fora desta rodada — item explícito de rodada futura.** Mesmo padrão; esforço adicional estimado em ~2–3 h. Não ampliar o escopo agora. |

## G. Fase 2 — work items W9–W10 (landed, not previously in this log)

W9 and W10 did not exist in the repo/docs before phase 2; they are
recorded here so the log covers the fixes that landed on top of the
round-3 decisions.

| Item | What landed | Basis |
|---|---|---|
| W9 | `POST /v1/admin/connectors/messaging/overview` answers the honest 400 `connectorsUnsupported` instead of 200 `{connections: []}` (commit `755d439`); same commit fixed the `vault.rs` test to assert the error frame (`error.status` / `error.code` / `error.message`), not a `result` frame — an `Err(RpcError)` arm answers a top-level error frame. | R3-B1 complement (see above). |
| W10 | Timeout-with-abandonment removed from `queue_store.rs` (commit `5a19c06`): no outer `tokio::time::timeout` around the blocking SQLite tasks in `run_read` / the write path — the task always runs to completion and the caller relies on the lock timeout + `busy_timeout` instead of abandoning a write that could commit unseen. | Complement of R3-D2 (S3 security — timeout-with-abandonment). |

## H. Fase 2 — itens implementados sem registro explícito (landed, not previously in this log)

Three fixes landed in phase 2 whose principle is in this log but whose
implementation itself was never recorded. They are logged here so the log
covers what actually shipped.

| Item | What landed | Basis |
|---|---|---|
| H1 | Rollback when a script leaves a transaction open (commit `bd81dfa`, test in `179a9cd`): `sqlite_exec_script_sync` and `sqlite_exec_script_with_tail_sync` now treat a script that `BEGIN`s without `COMMIT` as a caller error — roll back and return `Err` — even when the script and the tail both succeed. R3-D1 only required the rollback on error paths; a successful script that never committed left the shared persistent connection inside an open transaction for the next writer. | Extension of R3-D1 (S2 security — ROLLBACK no tail). |
| H2 | Codec-id validation in feedback withdraw (commit `7526bdb`): `agentId`/`messageId` are now validated by `is_codec_id` — any non-empty string up to 128 UTF-16 units, no charset restriction, following the Bun codec — instead of the global `is_identifier`, which is stricter (it guards path construction in `files.rs`, where widening it would be a traversal risk). Same commit: hidden agents answer the same 404 as unknown agents (the Bun route treats both the same way), and integral floats such as `20.0` count as their integer (`as_safe_u64`, Bun `Number.isSafeInteger` semantics). | Principle is R3-A5 (`feedback-withdraw-v1`); the validation itself was not explicit in the log. |
| H3 | `POST /v1/admin/host/media-approval-credits/update` rejects a non-boolean `agents` or `askWhenBlocked` with 400 `invalid_request` (commit `caa7ca9`, test `media_approval_credits_rejects_non_boolean_flags`). Before, `.and_then(Value::as_bool)` silently swallowed e.g. `{"askWhenBlocked": "yes"}` and answered 200 with the flag unchanged — while `media_muted` rejects a non-boolean `muted`, and `muted` is just `!askWhenBlocked`, so the two spellings of one flag could not disagree. | Principle is R3-B4 (non-boolean `enabled` is a 400); B4 decides only `claude-user-setup`. |

## Perguntas ao Deivi (não decidíveis por nós)

1. D1: o app retenta sondas `admin/connectors/*` em 400 a ponto de o 200 vazio ser necessário? (Só evidência de comportamento do app resolve; teste no aparelho.)
2. D2: side question deve ser portado com cliente direto de provider, ou aceita-se turno ACP descartável — e o opencode ACP tem modo comprovado de desabilitar tools/descartar sessão?
3. Keystore/rotação de chave (A8): o dono quer keystore? Onde guardar a chave nova? (Rotação invalida o pareamento Signal.)
4. Instance transfer (A10–A12): o dono quer o `apply`? Com qual estratégia de backup antes de restore?
5. Wallet NEAR (A6), watch (A14–A15), Telegram (A13): alguma dessas entra no roadmap do host, ou ficam fora por decisão de produto?
6. Context-compact (A7): qual mecanismo de compactação o host deve ter?
7. A1–A4 (F-R1, escalation): if the criterion is strict parity with the
   Bun headless host, these four capabilities go back to 400 — the headless
   host has no `admin` producer for them. The coordinator decided they stay
   200 on desktop/`AgentService` parity (real settings-store producer, no
   fake data), but that call is the owner's, not ours.

## Contagem por decisão (48 rotas)

- Portar real: 9 rotas (5 capabilities).
- 400 honesto explícito: 20 rotas (4 capabilities).
- Fora do escopo: 19 rotas (6 capabilities).
- Total: 48 rotas, 15 capabilities, 0 indecidíveis.

## Apêndice — Commits da rodada 3

The W1–W8/FX1–FX7 lane labels were never recorded in the repo, so this table
maps the round-3 commits directly to the decisions they implement. Range:
`61f2ed8..179a9cd` (base `61f2ed8` is the round-2 final-report HEAD; 20 commits).

| Commit | What | Decision(s) |
|---|---|---|
| `33f4cbe` | Decision log round 3 (48 routes, fidelity, security, types, tests, docs) | This log (Fase 1). |
| `564b75a` | Serve 5 real capabilities (browsing-memory, memory-review, claude-user-setup, shared-tables, feedback-withdraw) | R3-A1–R3-A5 (+ F-R1 correction basis). |
| `00250d2` | Honest 400 for wallet/compact/key-rotation/handoff, connector reads, dedupe respond-and-save | R3-A6–R3-A9, R3-B1, R3-D3. |
| `6c80928` | Unify `muted` with `askWhenBlocked` | R3-C3. |
| `539d34d` | Rollback on tail failure, drop abandoning timeout | R3-D1, R3-D2. |
| `2ed0c21` | Name sqlite error type in `queue_store.rs` | R3-D4. |
| `82df5ac` | Measured recount, honest shapes, limitations | R3-E1, R3-E2, R3-E3. |
| `ee50ddb` | Seed fixtures via rusqlite, drop sqlite3 CLI | R3-F1. |
| `fc42887` | Document `agent-routines-v1` as host-only marker | R3-B3. |
| `755d439` | Messaging overview answers honest 400, fix vault test assertion shape | W9 (R3-B1 complement; see §G). |
| `5a19c06` | Drop abandoning timeout in `queue_store.rs` | W10 (complement of R3-D2; see §G). |
| `bd81dfa` | Rollback when script leaves transaction open | Extension of R3-D1 (see §H, H1). Note: this commit also added a stray `scripts/__pycache__/check-capability-routes.cpython-312.pyc`, removed by `bc1518d`. |
| `bc1518d` | Drop stray `__pycache__` artifact from fx3 commit | Cleanup of `bd81dfa`; no decision. |
| `caa7ca9` | Reject non-boolean `askWhenBlocked` and `agents` | Extension of R3-B4 (see §H, H3). |
| `7526bdb` | Codec-id validation and hidden-agent 404 for feedback withdraw | Extension of R3-A5 (see §H, H2). |
| `bf2af36` | Fix stale comments and check names | Docs hygiene on round-3 code; no decision. |
| `14823dd` | Assert update values in RouteChecks | Test follow-up of R3-A1–R3-A3 (e2e asserts the written `enabled`/`interval` round-trip); no new decision. |
| `cc54dcd` | Refresh status numbers to round 3 recount | R3-E1 (numbers at the round-3 recount). |
| `7c7967e` | Record round 3 divergences and W9/W10 in decision log | R3-C1 (divergences in `measured.md`), §G (W9/W10). |
| `179a9cd` | Cover rollback when script leaves transaction open | Test for `bd81dfa`; extension of R3-D1 (see §H, H1). |

Decisions with no commit (by design or deferred): R3-A10–A15 (out of scope),
R3-B2 and R3-B5 (no code change), R3-C2/C4/C5 (deferred / out of scope),
R3-F2 (explicit future-round item), R3-E6–E8 (test execution, Fase 3).
R3-E4/E5 (crate-README stale figure, round-2 surfaces table check) are
addressed by the FX9 docs patch, not by a code commit.

## Adendo (2026-12-11) — leva de código 100%

Este adendo registra as decisões e os fatos da leva de código 100% da
rodada 3. Ele não reescreve as decisões originais acima: onde uma premissa
anterior caiu, o adendo diz isso explicitamente e vale a partir daqui.

### R3-A16 — Mudança de diretriz: código 100% sem compilar aqui

Diretriz do dono em 2026-12-11: parar de iterar CI e terminar o código.
A compilação por partes via CI deixa de ser bloqueador; o código é
escrito 100% sem compilar neste ambiente, e a compilação passa a ser
feita pelo dono no PC, guiada pelo handoff em `docs/compile-handoff.md`.
Consequência prática: correções que só a compilação revela ficam para a
passada no PC, e nenhuma lane desta leva deve gastar ciclo esperando CI
verde para avançar a escrita.

### R3-A17 — Context-compact e side-question: premissas de R3-A7/R3-B2 caíram

As premissas que mantinham `context-compact-v1` em 400 honesto (R3-A7) e
o side-question fora do port (R3-B2) não se sustentam:

- **Context-compact** é um handoff host-side: rotacionar a sessão e
  semear a nova com o histórico renderizado a partir do banco, com
  orçamento de 32k caracteres. Não exige compactador sobre sessão de
  provider. A rota `compact-task` responde 409 **só para tarefa
  aberta** (paridade Bun/opencode: tarefa aberta não compacta); o
  resto é validação — corpo inválido é 400 e tarefa desconhecida é
  404. Não é "sempre 409".
- **Side-question** é um segundo processo `opencode acp` descartável,
  tool-less. Não há "cancel ao fim": durante a execução, pedidos de
  permissão são respondidos como **cancelled** (nada é aprovado), e ao
  fim o processo descartável é **morto** — não se cancela um turno numa
  sessão que continua existindo. Não polui a sessão compartilhada nem
  persiste na conversa.

Ambos são implementáveis de verdade com o que o host já tem; deixam de
ser lacuna de fidelidade conhecida e entram como implementação real.

### R3-A18 — Instance-transfer: summary e export v1 servidos, sem anunciar; import continua fora

Revisão parcial de R3-A10–R3-A12, só na parte de leitura:

- `summary` é servido, mas **não anunciado**, com contagens reais —
  das **tabelas e do filesystem** (não só do banco) — nada de número
  inventado.
- `export` v1 é servido sem settings: `includeSettings: true` responde
  400 por request (a recusa é da requisição, não da capability), e o
  mesmo vale para pedidos de **history**, **channel** e
  **serverPrefs** — recusados por request, não servidos em silêncio.
  `shared` fica fora do pacote e `userData` também, **exceto o avatar,
  que entra a partir de `userData`**. Há teto de 100 MiB e a capability
  continua sem anúncio.
- `import`, `apply`, chunks e full-copy continuam fora. O `apply` é um
  merge aditivo e irreversível de settings/shared: só entra com decisão
  explícita do dono, como já dizia R3-A10.

### R3-A19 — Segredos no export de workflow: coleta na hora do export

Em vez de um registry global de segredos, a coleta acontece no momento
do export, varrendo as fontes onde segredo pode estar salvo: apiKeys,
headers, MCP, environment de provider e proxy. Se um segredo coletado
aparecer no pacote, o export é recusado. A cobertura tem limites
explícitos, não é "qualquer segredo salvo":

- só entram segredos com **mínimo de 8 caracteres** — **exceto os de
  proxy**, coletados sem esse mínimo;
- a coleta é filtrada por **nome/sensitive**: só campos cujo nome ou
  marcação indicam segredo são varridos, então um segredo guardado
  num campo de nome genérico pode escapar;
- resíduo conhecido e aceito por ora: segredo que vive **só em
  memória** não é coberto pela coleta (o machine token é o exemplo
  conhecido, não o único caso possível).

A lane FX-D torna esse caminho **fail-closed** — o que não apaga os
limites de coleta acima, que continuam sendo a cobertura real onde a
coleta acontece.

### R3-A20 — Correções de robustez da leva

- Worker: abort + await em vez de timeout-com-abandono — a task
  detachada ressuscitava o agente depois da falha reportada (mesma
  família de R3-D2/W10, agora no worker).
- Mutex envenenado: recupera o guard com rollback, em vez de propagar
  o veneno para os próximos chamadores. O rollback é **só do lock da
  conexão SQLite** — não é um tratamento genérico para todo mutex do
  host.
- Chunk-sink com guard por geração: chunk de geração velha não escreve
  no sink da geração atual.
- Migração preguiçosa da seção legada `media-approval-muted` para a
  fonte única de R3-C3, sem passo de migração separado. Na leva, ela
  disparava **só em `muted/read`** — a leitura do snapshot de credits
  ainda respondia o default pré-migração até um `muted/read` rodar;
  a lane FX-G estende o mesmo disparo à leitura e ao update do
  snapshot de credits.
- Isolamento dos testes de QUEUES por namespace, para um teste não
  enxergar fila de outro.
- Guard de capabilities fail-loud **sem contratos resolvidos**: se o
  diretório de contratos não existe ou rende zero rotas de contrato
  atribuídas, o guard falha alto em vez de passar no vazio. Não é
  "sem `--protocol`" em si — o default pode resolver dentro do fork; e
  no gate local sem `--fork`/`OPENBOT_CONTRACTS` o guard completo nem
  é invocado (só o self-test, com SKIP explícito).
- Os 31 spawns da CLI `sqlite3` que restavam em testes (item R3-F2,
  antes fora da rodada) foram convertidos para rusqlite.
- Texto falso de `#[path]` removido de 55 arquivos, onde o atributo
  citado em comentário não correspondia ao código.

### R3-A21 — D9 routine-check mantido fora: sem produtor/setter

O routine-check (R3-C2) continua fora, agora com o bloqueador nomeado:
não há produtor nem setter no host. O único setter é a routine tool do
agente, e o host não expõe tools do agente via MCP — o `session/new`
sobe com `mcpServers: []`. O desbloqueador é expor as tools do agente
via MCP. É o mesmo bloqueador do produtor de agent-waits:
`await_event`, `close_wait` e `list_waits` são tools do agente no Bun,
e sem esse canal o host não tem quem produza os waits.

### R3-A22 — Superfícies honest-400 restantes, explicitadas

O que continua 400 honesto e sem anúncio, cada um pelo seu motivo:

- `near-wallet-v1` (R3-A6): exige SDK, partner key e passkey.
- `host-key-rotation-v1` (R3-A8): sem keystore; e a rotação invalida o
  pareamento Signal.
- `browser-secret-handoff` (R3-A9): sem engine de navegador, nunca há
  pedido pendente.
- `telegram` e `watch` (R3-A13–R3-A15): camada relay, não Team API.
- Conectores: 400 como o Bun headless (R3-B1/D1), checado antes de ler
  o body.
- Demais superfícies sem produtor ou sem segredo: registradas nos
  headers dos respectivos módulos, que são a fonte do motivo de cada
  uma.

Nenhuma dessas superfícies é anunciada: vale a regra de R3-B3, anunciar
exatamente o que tem produtor.

### R3-A23 — Perguntas abertas ao dono

1. Keystore e rotação de chave (R3-A8/R3-A22): o dono quer keystore?
   Onde guardar a chave nova, sabendo que a rotação invalida o
   pareamento Signal?
2. Import de instance-transfer (R3-A18): o `apply` entra? Com qual
   estratégia de backup antes do merge irreversível?
3. Wallet, watch e telegram entram no roadmap do host, ou ficam fora
   por decisão de produto?
4. Tools do agente via MCP (R3-A21): expor esse canal desbloqueia o
   routine-check e o produtor de agent-waits — vale o investimento?
5. `rust-crate.yml`: push-markers ou dispatch na branch default?
6. D1 (R3-B1): carve-out dos conectores só com evidência de retry
   agressivo no aparelho; sem evidência, o 400 fica.
