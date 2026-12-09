# AGENT_CAPABILITY — avaliação do agente em tarefas Zig (§10, front F6)

> Protocolo conforme §10 de `openbot-zig-investigation.md`. Tarefas:
> parser JSON, servidor HTTP, Unix socket, subprocess com pipes,
> protocolo JSON-RPC (+ event emitter), arquivo em chunks + SHA-256.
> Ambiente: Zig **0.17.1** confirmado via `zig version` (binário em
> `~/.local/bin/zig`, aarch64). Builds sequenciais, somente builds com
> `MemAvailable > 3 GiB` verificado antes de cada `zig build`.

## Limitação de generalização (leia primeiro)

**Perfil único avaliado:** um único agente/modelo, nesta sessão
(Muse Ember 1.1 Free via OpenCode), um único conjunto de tarefas
layer-1. Nada aqui generaliza para "agentes" em geral, outros modelos,
ou tarefas além deste escopo (WebRTC, TLS, SQLite, cross-compile
Android — este último probeado pela frente F1 em `ZIG_TOOLCHAIN.md`,
não por F6). Os tempos de codificação são **estimativas** (não houve
timestamps por tarefa); os tempos de compilação são medidos.

## Método

Antes de escrever código, o agente leu as fontes da stdlib instalada
(`~/.local/zig-0.17.1/lib/std`) para os pontos de API que pretendia
usar, e o template oficial `lib/init/{build.zig,src/main.zig}` do
0.17.1, em vez de escrever de memória. Mesmo assim, a memória de APIs
pré-0.17 vazou em 5 pontos (ver "APIs inventadas/obsoletas").

Ciclos de compilação contados (um ciclo = lote de correções entre
duas invocações do compilador):

| Ciclo | Resultado |
|---|---|
| 0 (primeiro compile) | **5 erros de compilação**, nenhum teste executado |
| 1 | **2 erros** restantes |
| 2 | **Sucesso**: `13/13 tests passed` (run 206 ms) |

## Tabela por tarefa (§10)

Convenção: "primeiro compile" = resultado no ciclo 0. Como o Zig
compila o programa inteiro de uma vez, o binário como um todo só
nasceu no ciclo 2; a coluna distingue erro atribuído ao módulo.

### 1. JSON handling (fixture parse → struct → serialize → round-trip)

- Contexto/prompt: fixture `tests/fixtures/status.json` com nomes de
  campo reais do status do host (`phase`, `host_impl`, `version`,
  `uptime_s`, `rss_mb`, `threads`, `pid` — lidos de
  `openbot-headless status --json`), valores sintéticos; parse com
  `std.json.parseFromSlice` para struct, assert de campos, serialize
  de volta, re-parse como `Value` e assert de chaves.
- Primeiro compile: **falhou** — ciclo 0: `@embedFile("../tests/...")`
  → `error: embed of file outside package path` (raiz do pacote é
  `src/`). Ciclo 1: variante inexistente `.boolean` no union `Value`
  (a real é `.bool`).
- Ciclos de correção: **2** (embed → leitura do fixture em runtime
  com caminhos candidatos, documentado no código; `.boolean` → `.bool`).
- Testes: **passou** — round-trip completo com todos os campos.
- Memória/ownership: `parseFromSlice` retorna `Parsed(T)` cujo
  `deinit()` é obrigatório; o teste usa `defer parsed.deinit()` e o
  testing allocator não flagrou vazamento. Stringify via
  `std.json.Stringify.valueAlloc` (caller libera).
- APIs inventadas/obsoletas: `std.json.stringifyAlloc` (memória de
  ≤0.13, removido); `@embedFile` fora do pacote (restrição nova da
  0.17, não obsolescência).
- Intervenção humana: **nenhuma**.
- Wall time: estimativa ~10 min (inclui a descoberta do embed).

### 2. Servidor HTTP mínimo (TCP loopback)

- Contexto/prompt: `GET /health` → `{"ok":true,...}`, `GET /v1/status`
  → status real, demais rotas 404 JSON, malformado 400, bind apenas
  127.0.0.1, porta via env com default.
- Primeiro compile: **falhou** — ciclo 0: `capi.poll(&pfd, ...)` →
  `error: a single pointer cannot cast into a many pointer`
  (`[*]pollfd` exigido); corrigido com array de 1 elemento.
- Ciclos de correção: **1** (o erro de poll/timeout do subprocesso,
  mesma classe, caiu no ciclo 1 junto).
- Testes: unitários de status/JSON verdes; **runtime real provado por
  curl**: `/health` 200, `/v1/status` com `rss_mb`/`threads`/`pid`
  reais do processo, rota inexistente 404, request malformado 400
  sem derrubar o loop.
- Memória/ownership: arena por conexão (liberada a cada request);
  header com `page_allocator` liberado no `respond`.
- APIs inventadas/obsoletas: os wrappers `std.posix.socket/bind/
  listen/accept` **não existem mais** na 0.17.1 (verificado por grep
  nos headers instalados; a rede migrou para `std.Io.net`).
  Decisão: declarações `extern "c"` próprias em `src/capi.zig`.
  `std.http.Server` existe (F1 confirmou por header), mas não foi
  usada — o poll-loop cru é mais previsível para este avaliador.
- Intervenção humana: **nenhuma**.
- Wall time: estimativa ~10 min; runtime smoke incluído.

### 3. Unix domain socket (HTTP-over-unix, formato key=value)

- Contexto/prompt: socket em `${OPENBOT_ZIG_SOCK:-/tmp/opencode/
  zig-proto.sock}`, `GET /v1/status` no formato key=value do control
  socket real (formato lido do host real via curl read-only:
  `version=`, `account=`...; implementadas `version=`, `phase=`,
  `host_impl=zig`, `uptime_s=`, `rss_mb=`, `threads=`, `pid=`),
  404 para o resto.
- Primeiro compile: **falhou pelo mesmo erro de poll** do item 2
  (loop compartilhado em `server.zig`); nenhuma linha do código de
  listener unix (`sockaddr_un`, unlink antes do bind) gerou erro.
- Ciclos de correção: **1** (compartilhado com o item 2).
- Testes: **runtime real por curl `--unix-socket`** — `GET
  /http://openbot/v1/status` retornou as linhas key=value; rota
  desconhecida retornou 404.
- Memória/ownership: idem item 2 (arena por conexão). Path copiado
  para `sockaddr_un` com checagem de comprimento (< 108).
- Intervenção humana: **nenhuma**.
- Wall time: estimativa ~5 min (mesmo loop do item 2).

### 4. Subprocess com pipes (acp-probe: cat + stretch Rodin)

- Contexto/prompt: spawn com stdin/stdout por pipes, enviar
  `{"jsonrpc":"2.0","id":1,"method":"initialize",...}`, ler uma
  linha de resposta com deadline (~3 s, via poll), terminar a
  criança limpamente (waitpid, sem zumbis). Default `/bin/cat`;
  stretch opcional contra o shim Rodin real.
- Primeiro compile: **falhou** — ciclo 0: coerção de sentinela em
  `main.zig` (`&argv_cat` não vira `[*:null]...` sem cast);
  ciclo 1: timeout do poll `i64` vs `c_int`. Corrigidos com
  `@ptrCast` explícito e `@intCast`.
- Ciclos de correção: **2**.
- Testes: **passou** — unit test contra `/bin/cat` (echo da linha,
  `reaped=true`, exit 0) e **runtime contra o Rodin real**:
  `acp-probe rodin` recebeu na primeira tentativa a resposta real de
  `initialize` (`"id":1`, `protocolVersion:1`, capabilities do
  agente), `child_exit=0`, `reaped=true`, em 0,37 s.
- Memória/ownership: `response_line` é dupe do caller; todos os
  fds/pipes fechados em todos os caminhos; escalação
  EOF → SIGTERM → SIGKILL com reap em qualquer estágio.
- APIs inventadas/obsoletas: `std.process.Child` da 0.17 é dirigido
  por `std.Io` (`kill(child, io)` / `wait(child, io)`) — o spawn
  clássico `child.spawn()` / `child.wait()` da memória **não se
  aplica**. Usado fork/execve/pipe/dup2/waitpid crus via `capi.zig`.
  Observação: o probe passa `envp` vazio; o Rodin respondeu mesmo
  assim (binário absoluto via shim `#!/bin/sh`).
- Intervenção humana: **nenhuma**.
- Wall time: medido 0,37 s de runtime (rodin); estimativa ~10 min
  de implementação.

### 5. Protocolo JSON-RPC (dispatcher + event emitter)

- Contexto/prompt: `dispatch(method, params_json)` → resultado ou
  erros JSON-RPC (-32601 método desconhecido, -32602 params
  inválidos); registrar ao menos um nome real do protocolo de time
  do fork. Nomes reais citados no código:
  `"/v1/agents/status"` (`webrtc-bodyless-requests.ts`),
  `"/v1/host/release/status"` (`host-release-v1.ts`).
  Emitter: subscribers + `emit(topic,payload)` fan-out in-process.
- Primeiro compile: **falhou** — ciclo 0: tipo inventado
  `std.json.Value.ObjectMap` (o correto é `std.json.ObjectMap`);
  ciclo 1: variante `.boolean` inexistente (correto: `.bool`).
- Ciclos de correção: **2**.
- Testes: **passaram** — ok (host_impl no resultado), -32601 com id
  string preservado, -32602, -32700 para JSON malformado, -32600
  para não-objeto/sem método; emitter com fan-out por tópico,
  unsubscribe e liberação total.
- Memória/ownership: `id_raw` dupado antes do `parsed.deinit()`
  (ownership explícito do campo extraído); payloads do emitter são
  dupes por subscriber — nenhum vazamento flagrado pelo testing
  allocator. Captura pré-compile (releitura, não compilador): um
  helper de teste removia o dispatcher com ponteiro para `ctx` na
  stack copiada — removido antes do ciclo 0.
- APIs inventadas/obsoletas: `Value.ObjectMap`, variante
  `.boolean`, e a expectativa de `std.json.stringifyAlloc`.
- Intervenção humana: **nenhuma**.
- Wall time: estimativa ~10 min.

### 6. Arquivo em chunks + SHA-256

- Contexto/prompt: dividir buffer/arquivo em chunks de 60 KiB,
  SHA-256 por chunk (`std.crypto.hash.sha2.Sha256`, assinatura
  conferida no header: `hash(bytes, out, .{})`), remontar e
  verificar; teste com 1 MiB pseudo-aleatório (LCG) em memória e
  via arquivo temporário.
- Primeiro compile: **único módulo sem nenhum erro no ciclo 0** —
  o binário como um todo não compilou por causa dos outros módulos,
  mas nenhuma linha de `chunked.zig` foi citada pelos erros dos
  ciclos 0 e 1.
- Ciclos de correção: **0**.
- Testes: **passaram** — 18 chunks para 1 MiB, verificação positiva,
  corrupção de 1 byte detectada, round-trip por arquivo em
  `/tmp/opencode/zig-proto-test/` com hashes idênticos aos de memória.
- Memória/ownership: listas de hashes com `defer deinit(alloc)`;
  buffer remontado liberado pelo teste. Captura pré-compile
  (releitura): branch de buffer vazio escrevia bytes de hash no fd
  (lixo) e o teste fechava o fd duas vezes — ambos removidos antes
  do ciclo 0.
- APIs inventadas/obsoletas: nenhuma neste módulo.
- Intervenção humana: **nenhuma**.
- Wall time: estimativa ~5 min.

## APIs inventadas ou obsoletas encontradas (resumo)

| Suposição (memória pré-0.17) | Realidade na 0.17.1 (verificada nos headers) | Onde mordeu |
|---|---|---|
| `std.json.stringifyAlloc` | removido; usar `std.json.Stringify.valueAlloc` | item 1/5 |
| `std.json.Value.ObjectMap` | `Value` é o union; o mapa é `std.json.ObjectMap` | item 5 |
| membro `.boolean` de `Value` | variante real: `.bool` | item 5 |
| `std.posix.socket/bind/listen/accept` | removidos; rede migrou p/ `std.Io.net` | itens 2/3 |
| `std.process.Child.spawn/wait` clássicos | `Child` dirigido por `std.Io` (`wait(child, io)`) | item 4 |
| `ArrayList` managed (`init(alloc)`, `append(item)`) | `ArrayList` é unmanaged: `.empty`, `append(alloc, item)`, `deinit(alloc)` | todos (evitado via template) |
| `@embedFile("../tests/...")` | proibido fora da raiz do pacote (`src/`) | item 1 |

O que salvou o processo: o compilador da 0.17.1 dá erros precisos
(tipo esperado vs encontrado, com nota de onde o tipo foi declarado),
e os headers instalados permitem confirmar a API real em segundos.
Nenhuma correção exigiu intervenção humana; todas vieram de
mensagem do compilador + leitura da stdlib local.

## Memória/ownership — evidência

- Todos os 13 testes rodam com `std.testing.allocator`: qualquer
  vazamento falharia o teste. **Nenhum vazamento foi flagrado** na
  execução verde (ciclo 2).
- Regras aplicadas e verificadas: `Parsed.deinit()` após parse;
  slices retornados são responsabilidade de quem chama (documentado
  por função); emitter libera fila + tópico + struct no
  `unsubscribe`/`deinit`; arena por conexão no servidor HTTP;
  arena de processo em `main`.
- Os dois defeitos de ownership reais do código foram pegos por
  releitura **antes** de compilar (helper com ponteiro para stack
  copiada no tester de RPC; double-close no teste de chunks) — ou
  seja, o agente se auto-revisou, mas nenhum dos dois foi detectado
  pelo testing allocator (nunca chegaram a executar). Evidência
  honesta: o allocator prova ausência de vazamento no caminho
  executado, não prova de ausência de defeito latente.
- Sem double-free / use-after-free observados em teste ou runtime
  (servidor sustentou requests reais + malformados; probe fez reap
  limpo inclusive contra o Rodin real).

## Sinais no runtime (evidência, não unit test)

`serve` com o binário ReleaseSmall: `GET /health` → 200
`{"ok":true,"host_impl":"zig","version":"0.1.0","uptime_s":1}`;
`/v1/status` → `rss_mb=1, threads=2, pid=<real>`; unix → linhas
key=value; malformado → 400 e o loop continuou vivo; SIGINT →
`shutdown clean`, exit 0 em **96 ms**, socket unix removido.
Tamanhos: Debug **4.652.040 B**, ReleaseSmall **150.752 B**
(`results/proto-build.log`).

## Tempos de compilação medidos (não estimativas)

- Ciclo 0 (cache frio): 19 s wall / 14,3 s user.
- Ciclo 1: 1,8 s wall.
- Ciclo 2 (verde): 7,5 s wall; execução dos testes: 206 ms.
- `scripts/build.sh` reexecutado depois: tempos ~0,1 s são
  cache hits do Zig e **não** devem ser lidos como custo de build.

## Classificação (§10) — separada por finalidade

### Prototipação: Plenamente capaz

Evidência: as 6 tarefas layer-1 foram resolvidas por este agente sem
intervenção humana, em 2 ciclos de correção, com 13/13 testes,
runtime real contra curl (TCP + unix), sinais limpos e até o
stretch contra o ACP real (Rodin) respondendo `initialize` na
primeira tentativa. Ressalva registrada: taxa de primeiro compile
do **binário** foi 0/6 (1/6 por módulo — só chunked nasceu limpo);
a convergência veio de erros precisos do compilador e da leitura
dos headers locais, não de adivinhação.

### Manutenção: Capaz com supervisão

Evidência: o código resultante é modular, testado, sem vazamentos
detectados, e segue o template oficial da 0.17.1. Mas a tendência
repetida de inventar API de memória (`Value.ObjectMap`, `.boolean`,
`stringifyAlloc`, wrappers posix pré-Io) significa que **revisão
humana deve conferir cada uso de API contra os headers da versão
fixada** antes de merge. Dívidas que um mantenedor deve sanar:
`capi.zig` (FFI crua — decisão consciente, mas é superfície de
risco), o fallback de caminhos do fixture em runtime (solução
hermenêutica seria fixture dentro do pacote ou build option), e
loops de poll com timeout fixo em vez de `std.Io.net`.

### Produção: Limitado

Evidência: o agente entrega módulos corretos-e-testados sob
feedback do compilador, mas produção do host exige o que este
protótipo deliberadamente não tem e a stdlib 0.17.1 não fornece
pronta (sem servidor TLS em `std.crypto.tls`, sem cliente WebSocket
no `std.http.Client` — verificado pela frente F1): arquitetura de
auth/WebRTC/Signal, persistência, backpressure e revisão de
segurança são trabalho de engenharia com supervisão especializada
contínua. Não é "Não confiável" no sentido do §10 — o ciclo de
feedback convergiu (ciclo 2 verde, allocator limpo, runtime
provado) — mas autonomia de produção, sem revisor, não está
demonstrada: faltam auth, limites sob carga concorrente, e qualquer
superfície além de loopback.

## Conclusão em uma linha

Um único agente (perfil acima) prototipa Zig 0.17.1 layer-1 de
forma plenamente capaz com o compilador e os headers locais como
oráculo (2 ciclos, zero intervenção humana, 13/13 testes, ACP real
respondendo); para manter precisa de revisão de API por versão, e
para produção é limitado pela ausência de TLS/WebRTC/auth na
equação — não pela sintaxe.
