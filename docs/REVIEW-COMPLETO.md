# Review completo — OpenBot-Server Rust (branch `rust`, HEAD `6c1b243`)

> **Snapshot — not a living document.** 2026-12-11 full review at `6c1b243`, before fix phases 1–3. Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.
>
> **Resolução (2026-12-11, fases 1–3 de correção):** os bloqueadores e "deve corrigir"
> deste review foram corrigidos nas fases 1 (segurança), 2 (semântica de turno) e 3
> (estrutura/concorrência/contratos/testes/docs) — branch `rust`, de `f7df765` em diante.
> Achados do review do Claude: 19/19 `fixed` em `review/claude/findings.json`.
> Restam, fora de correção de código: compilação/testes no PC do dono, e decisões dele
> (keystore/rotação, wallet, import apply do instance-transfer, PR `rust`→`main`,
> settlement de rotinas de canal que exige contrato novo, profile `panic=abort`).
> Capabilities anunciadas caíram de 147 para **134** por desanúncio honesto.


Data: 2026-12-11. Somente leitura, nada compilado/editado/commitado. 7 revisores em paralelo, um por ângulo, sobre o projeto inteiro (8 crates).

## Números medidos e conferidos

| Medida | Valor | Conferência |
|---|---|---|
| Linhas de Rust (8 crates) | 96.207 (56,6k produção + 32,1k teste + examples) | wc -l |
| Capabilities anunciadas | 147 | array rpc.rs:788, 147 distintas ✅ |
| Rotas de contrato atendidas | 570/587 = 97,1% | recontagem contra pin 7ca17a9b41 ✅ |
| Codecs v1 | 191/195 = 97,9% | faltam instance-transfer ×3 + watch-relay ✅ |
| Guard de capabilities | PASS (147 caps, 246 rotas) | rodado de verdade, exit 0 ✅ |
| Testes | 586 marcadores (584 contados por bloco) | razão teste/prod 0,57 |
| unwrap/expect em produção | 8 + 55 = 63 (1,1/1000 linhas) | zero panic!/todo! em produção |
| unsafe | 2 blocos, ambos justificados | acp.rs:1554, side_question.rs:622 (teste) |
| Compilado/testado no CI | 3/8 crates verdes (core, queue, signal) | resto compila no PC do dono |

**Ressalva central dos números:** 139 das 570 rotas "atendidas" (24,4%) despacham para erro honesto (400). Cobertura funcional pelo critério do arm: 431/587 = **73,4%**. E várias capabilities anunciadas são CRUD sem efeito no turno (ver fidelidade B4 e segurança 7) — o 97,1% é superfície, não função.

## 🔴 Bloqueadores (consolidado dos 7 ângulos)

### Semântica de turno (fidelidade)
- **B1. Sessão ACP única compartilhada** por todos os agentes/threads/tasks/canais, cwd fixo, sem contexto do agente (memórias/instruções/skills/tools não chegam ao agente). Reset de um agente apaga o contexto de todos. `acp.rs:976-990`, `rpc_shared.rs:270-285,342`. Bun: sessão por thread, cwd = workspace do agente, developerInstructions por agente.
- **B2. 1 turno global por vez; interrupt global** ignora agent_id e pode cancelar turno alheio. `rpc_shared.rs:343`, `rpc.rs:1266-1271`. Bun: 2/8/16 simultâneos.
- **B3. Timeout duro de turno 180s** (fila 360s) mata turno longo. `rpc_shared.rs:39-41`. Bun: sem teto equivalente.
- **B4. Capabilities anunciadas sem efeito no turno**: memórias, instruções, folders, backup-models, limites, cache-TTL, plan-card — CRUD real, consumidor nenhum. App mostra ligado, não faz nada (pior que 400 honesto).
- **B5. POST de mensagem síncrono** no fast-path: roda o turno inteiro antes do 202. `rpc.rs:1220-1240`. Bun responde queued de imediato.

### Segurança
- **S1. ACP auto-aprova permissão de ferramenta** quando não há cliente capaz recente: escolhe primeira opção allow* (ou primeira qualquer) em silêncio. `acp.rs:1359-1479,1615-1655`. Correto seria cancelled.
- **S2. Signal entrega files/desktop a peer não autenticado**: gate pré-auth cobre só rpc/events; bind_channel é last-wins sem auth. `signal.rs:2119-2125,1232-1243`.
- **S3. Instance transfer pode exportar estado do host**: workspace vindo do JSON armazenado sem trava contra userData/home; denylist não cobre hosts.yml/.netrc/openbot.db etc.; sem scan de conteúdo. `instance_transfer.rs:335-365`.

### Docs
- **D1. Instalação do README não instala o host Rust** (manda Bun/docker/Termux na branch antiga). Contradiz "100% Rust". `README.md:174-210`.
- **D2. Handoff de compilação sem pin de commit e sem compilador C** nos pré-requisitos (rusqlite bundled precisa de cc). `docs/compile-handoff.md:11-46`.

### Testes
- **T1 (suspeito). `server_audit.rs:434`** captura função `new_uuid` sem `()` em format! — ou build de testes de features-a não compila, ou scratch dir é constante e testes compartilham diretório. Verificar com `cargo test -p openbot-features-a --no-run` no PC.

## 🟠 Deve corrigir (principais, por ângulo)

**Fidelidade:** missedPolicy ignorada pelo scheduler (rotinas "skip" disparam atrasadas); split-brain de config entre hosts (keys em opencode.json texto plano 0600 vs envelope cifrado do Bun); skills uninstall não remove arquivos; GET agents/status hardcoded; workflows CRUD sem execução; canais sem mailbox/contexto; retry pode reenviar resposta do agente como prompt; anexos viram lista de paths (imagem não é vista) e limite de 10 não aplicado; atividade do turno (tool calls/plano) invisível; erros com códigos/mensagens próprios.

**Segurança:** settings::mutate apaga seção corrompida ao salvar por cima; temp previsível sem O_EXCL/O_NOFOLLOW + diretório settings 0755 (padrão repetido em ~10 arquivos); responder aprovação retorna sucesso mesmo se escrita falhar; capabilities anunciadas sem efeito (queue-hold não segura a fila, local-servers não sobe nada, remote-chat-content é gate fingido, skills disable não desabilita, agent folders sem consumidor); stop de canal não para o turno e resume duplica turno; operationId ignorado (retry duplica); idempotência só por requestId sem hash (replay de resposta errada entre peers); download com metadata plantada lê arquivo arbitrário; file-complete emitido mesmo com erro de leitura; limpeza de storage segue symlink da raiz; instructions escapa do workdir via subpasta symlink; MCP list devolve segredos, probe HTTP segue redirect com Authorization e lê corpo sem cap; duplicate agent copia parcial em silêncio (pode copiar userData); queue persistência best-effort com sucesso ao cliente; socket de controle chmod depois do bind com erro ignorado; remote publish pode publicar host errado e usa token longo como fallback.

**Concorrência (39 itens, sem deadlock determinístico):** cancel/kill global sem dono (check-then-act); set_model fora do turn lock; EOF do agente não limpa estado (waiters penduram até 600s, não respawna); request() vaza entrada em pending; respond_to_* destrutivo (responder pela rota errada apaga o pedido); abort de send_chat deixa turn_context e deltas vazando pro próximo turno; shutdown não mata netos nem fecha quase nada (SIGTERM pode não sair); lock de sessão segurado até ~180s no cold start; escrita no stdin sem timeout; buffers unbounded (chunks, held, pending, canais do signal, fila, conexões ICE); lock global da fila através de SQLite; scheduler serializa 8 turnos e manual fura o lock; retry fura a fila; spawn por mensagem sem bound/dono; forwarder vaza por reconnect; broadcast lag sem resync; seq de evento fora do send lock (inversão N/N+1); idempotência pendura para sempre se executor panica; auth global × múltiplas conexões (fechar um peer desautentica outro); on_close de canal stale derruba conexão viva; callbacks de mensagem sem ordem (auth corre com frame seguinte); connect/hello/send sem timeout; tarefas de fundo sem supervisão (panic mata scheduler em silêncio); TOCTOU socket/pidfile; RMW de arquivo sem lock com tmp de nome fixo (~10 arquivos perdem update concorrente); compact mirror fora do lock; sweep de files apaga anexo consumido em uso; sync IO + fsync no runtime async como padrão.

**Contratos:** advanced schedule aceita e trunca fora de faixa (257→1 vira cron do mês errado em silêncio); guard não checa rota de 33/147 anunciadas (22%, justamente as mais novas); limite em chars onde codec é UTF-16 (39 ocorrências, aceita 2× em emoji); summary da transferência não capa lista em 500.

**Testes:** corrida de env var em features-c (OPENCODE_CONFIG sem lock compartilhado — flakiness real); headlessd (binário) com 1 teste, remote.rs e handlers HTTP com zero; loop principal do signal (~347 linhas) sem teste de integração; DB compartilhado cross-crate da queue depende de disciplina de ids; módulos grandes com 1-4 testes gigantes; sem fuzz/property nos codecs; 415 remove_dir_all manuais sem RAII.

**Docs:** crate README uma rodada atrasado (145/568/504 testes vs 147/570/586); HEAD errado na atribuição da medição (179a9cd era 145/568); ROADMAP nega capability anunciada e mantém percentual aposentado; AGENTS.md contradiz estado atual em vários pontos (gate verde, 542 marcadores, sqlite3 spawns que não existem, rotas "faltantes" já servidas, codegen-units); limitations/protocol com spec errada em 2 pontos; architecture.md da era Bun com variável de ambiente errada; tamanho/RSS do binário inconsistentes (1,2MB/5MB vs 11MB/15MB, binário atual nunca medido); nenhum doc registra o estado real de CI (3/8) — ROADMAP/AGENTS afirmam "gate verde" que o handoff nega.

**Qualidade Rust:** nenhum bloqueador provável de compilação por leitura estática (484 refs cross-crate, aridade, imports, enums, struct literals, deps — tudo confere). Gate de fmt vai falhar (10/15 arquivos recentes com diff, 93 hunks — `cargo fmt --all` resolve). Clippy -D warnings provavelmente reclama: format_push_string ×30, too_many_arguments ×6, ptr_arg, unnecessary_map_or ×2, single_match. expect que derruba o daemon (browser_proxies.rs:600, panic=abort). Mega-funções (app_sim 5.377 linhas) = risco de OOM do rustc. Deps declaradas e não usadas inflam build (rpc declara 9 sem uso).

## ✅ O que está bom (conferido nos 7 ângulos)

- Números de capa honestos e reproduzíveis; guard PASS de verdade; 0 arms sombreados; shapes das superfícies novas fiéis aos codecs.
- Disciplina de 400 honesto / não anunciar sem produtor é real na maior parte: vault, secrets, host update, near-wallet, connectors, live-voice etc. servidos-mas-não-anunciados ou 400 explícito.
- Export de workflow com scan forte e fail-closed; instance transfer com O_NOFOLLOW, contenção, limites e temp seguro; side-question com permissão sempre cancelled e grupo próprio; signal auth (ES256+JWKS, Ed25519, claims cruzadas) sólida; provider settings nunca devolve segredo.
- Worker da fila bem defendido (deadline/abort/epoch, testes de spy); chunk sink com geração; ordem de locks do ACP consistente; poison recovery onde importa; canais bounded onde existem; idempotência com join in-flight.
- Testes: nenhum vazio/trivial, features-c 0,98 e rpc 0,73 de razão, isolamento por UUID, polling com deadline, queue recusa tocar DB real em teste.
- Código disciplinado para 96k linhas sem compilar: 0 panic!/todo! em produção, 2 unsafe justificados, hygiene de lock boa.

## Leitura final

A superfície (rotas, shapes, contratos, honestidade de anúncio) está muito fiel — 97,1% é real como superfície. O problema concentrado é **semântica de turno**: sessão única sem contexto do agente, serialização global, timeout de 180s e features anunciadas que não chegam ao agente fazem o comportamento percebido ficar bem abaixo do número de capa (cobertura funcional ~73% pelo critério do arm, menos ainda contando CRUD sem efeito). Segurança tem 3 furos pontuais sérios (auto-allow, pré-auth no signal, export sem trava de workspace) sobre uma base disciplinada. Compilação provavelmente passa no PC; fmt e clippy vão reclamar primeiro. Docs novos (measured, decisions, handoff) são bons; a cauda (crate README, AGENTS.md, ROADMAP, architecture, instalação) descreve rodadas anteriores.
