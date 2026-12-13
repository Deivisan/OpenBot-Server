# Tear no dia a dia

[`anomalyco/tear`](https://github.com/anomalyco/tear) é o kit da Anomaly
(mesma turma do OpenCode/SST) para achar **bugs de concorrência, estado e
protocolo** em software real. Duas metades:

- **property-based testing (PBT)**: você escreve uma regra que vale para toda
  entrada; o Tear gera entradas, encolhe a que falha até o menor caso e imprime
  um token `tpbt2_…` para reproduzir exato.
- **model-based testing (MBT)**: você descreve as ações que um usuário/cliente
  pode tomar; o Tear roda sequências (inclusive concorrentes) contra o **app
  real**, com relógio, aleatoriedade e rede sob controle, e encolhe a falha até
  uma sequência mínima.

Ele **não** é profiler e **não** substitui a tabela Electron × Bun × Go × Rust
de [`handoff-13808.md`](handoff-13808.md).

## É CLI?

Sim. O binário `tear` é o centro de tudo:

| Comando | Para quê |
| --- | --- |
| `tear test <arquivo>` | roda um modelo `*.tear.ts` / `*.system.ts` / `*.tear.tsx`, um crate Rust ou um host |
| `tear test --listen <ADDR>` | espera um host “discar” (celular/emulador) |
| `tear test --plant-bug` | liga o bug plantado no app para provar que o teste pega |
| `tear test --runs N` / `--seed` / `--schedule` | quantidade, semente e política de concorrência |
| `tear test --record` | grava a execução (screenshots no browser) |
| `tear pin` | grava um token/lastro em `tear.pins.json` (regressão) |
| `tear export` | transforma token/pin em teste Vitest/Jest/Bun standalone |
| `tear view` | reproduz uma gravação ou explora a árvore de estados |
| `tear det` | imprime/roda no ambiente determinístico (Ring 0–2) |
| `tear pbt` | roda a suíte de conformidade de PBT entre linguagens |
| `tear doctor` | checa host/ambiente |
| `tear init` | cria um projeto de teste (TS, Rust, etc.) |

Instalação hoje:

- **TypeScript/Node**: `bun add -d @anomaly/tear` (npm `@anomaly/tear`, 0.3.1).
- **Rust**: os crates ainda **não estão no crates.io**; use
  `tear-pbt = { git = "https://github.com/anomalyco/tear", rev = "…" }` e
  `cargo test`. O `tear init --lang rust` escreve essa dependência.
- O binário `tear` vem no pacote npm (`bin/tear.mjs`).

O projeto é novo (criado em 2026-12-10, branch padrão `dev`), então **pin de
commit** é obrigatório em qualquer uso sério.

Neste repo o CLI já está preparado em `tools/tear/`:

```sh
cd tools/tear
bun install
bunx tear --help
bunx tear doctor
```

`tear doctor` passou neste aparelho (linux/aarch64; cargo, rustc, bun, node e
ffmpeg presentes; Swift é opcional e não está instalado). Para imprimir a
skill de agente do Tear: `bunx tear skill`.

## Ele clica nas coisas?

Depende do host:

| Alvo | O que o Tear faz | “Clica”? |
| --- | --- | --- |
| **Browser / frontend de Electron/Tauri** | `browser({ act, observe })` abre um Chromium headless real e o `act` recebe a `page` do Playwright: `page.click`, `page.fill`, `page.evaluate`, eventos reais, DOM real. Relógio, `Math.random`, `fetch`, `EventSource` e `WebSocket` passam pelo switch determinístico. | **Sim**, no DOM real (não é pixel/coordenada) |
| **App de desktop/servidor (Node/Bun/Rust/Swift)** | `host({...})` ou `js({...})` roda o **código real** e chama as funções/rotas; `act` executa a ação, `observe` lê o estado. | Não “clica”; dirige a API/código |
| **Celular (Android/iOS)** | O app **disca** para o `tear test --listen` por socket/TCP; o teste é compilado no app (Kotlin/Swift) e dirige o **modelo/estado** do app. | **Não** por pixel nem por accessibility id; não é Maestro/Detox/Appium |
| **UI React Native do OpenBot** | O host mobile do Tear não olha a tela; para a UI em si, continue com monitor virtual/Maestro/Detox. O Tear serve para o **protocolo e o estado** por trás da UI. | Não |

Ou seja: para a página web/Electron, ele clica de verdade; para o celular, ele
testa o estado e o protocolo, não a tela.

## No dia a dia

### 1. Bug de corrida/protocolo (o caso desta semana)

1. Descreva as ações: `send`, `interrupt`, `retry`, `cancel`, `reconnect`,
   `restart`, `edit`.
2. Rode `tear test modelo.tear.ts --runs 50`.
3. Falhou? O Tear encolhe para a menor sequência e imprime um token.
4. Prove que o teste pega o bug: `--plant-bug` (o app lê `ctx.bug` e ativa o
   caminho ruim).
5. Fixe a regressão: `tear pin` e/ou `tear export` para um teste normal.

É o fluxo que combina com o nosso caso: bolha otimista, fila, ids, evento fora
de ordem, peer morrendo por resposta 200 onde o contrato quer 204.

### 2. Regra de uma função pura (PBT)

```rust
use tear_pbt::prelude::*;

#[tear_pbt::test(runs = 200)]
fn round_trip(xs: Vec<i32>) {
    let mut a = xs.clone();
    a.reverse();
    a.reverse();
    assert_eq!(a, xs);
}
```

`cargo test` roda; a falha mínima fica em `.tear-failures/` e o replay é
`PBT_REPLAY=tpbt2_… cargo test nome_do_teste`. Em TypeScript, o equivalente é
`@anomaly/tear/pbt` dentro de `bun test`/Vitest/Jest/node:test.

### 3. UI web com ordem de eventos

Use o host `browser` quando o bug é “a resposta chegou antes do evento” ou “o
timer disparou entre duas requisições”. Ele clica/preenche o DOM real via
Playwright, mas com o relógio e a rede determinísticos; um bug que aparece 1 em
100 cargas vira uma sequência reproduzível com screenshot.

### 4. Regressão barata

`tear export` gera um teste Vitest/Jest/Bun sem depender do runner do Tear.
Bom para CI e para não prender o projeto à versão `dev`.

## O piloto deste repo

`tools/tear/pilot-queue/` é um crate **fora do workspace** (não entra nos gates
normais) com dois property tests sobre o `openbot-queue` real:

1. `build_queued_entry` usa **um id** para delivery e mensagem e injeta os dois
   no body replayed;
2. `queue_store::insert` → `queue_store::load` preserva `delivery_id`,
   `message_id`, `__openbotQueueMessageId` e `__openbotQueueDeliveryId` (o
   caminho de restart que causou a bolha “Não confirmada”);
3. texto com NUL (`"\0"`) é rejeitado com 400 antes de chegar ao mirror — o
   primeiro run do Tear gerou exatamente esse caso e mostrou que o `INSERT`
   montado com literal SQL quebrava com 500 (texto SQL do SQLite termina em
   NUL). A correção está em `build_queued_entry` e tem teste unitário no
   `openbot-queue`.

Rodar (de preferência no DeiviHome, não no celular):

```sh
cd tools/tear/pilot-queue
cargo test
```

O primeiro run busca o commit pinado do Tear e compila o SQLite bundled; os
próximos reaproveitam o target. Para provar que o teste pega o bug antigo:

```sh
git worktree add /tmp/openbot-prefix aa4fcd7^
mkdir -p /tmp/openbot-prefix/tools/tear
cp -r tools/tear/pilot-queue /tmp/openbot-prefix/tools/tear/
cd /tmp/openbot-prefix/tools/tear/pilot-queue
cargo test   # falha no id, com caso mínimo e token de replay
git worktree remove /tmp/openbot-prefix --force
```

Evidência de 2026-12-13: no commit `aa4fcd7^` o property test falhou com
`"hello"` (o menor caso), mostrando dois UUIDs diferentes para delivery e
mensagem; o replay token foi
`tpbt2_VFBCVAIA9qImF6iA640BAwElcXVldWVkX2VudHJ5X2FuZF9yZWNlaXB0X3NoYXJlX29uZV9pZAISdGVzdHMvcXVldWVfaWRzLnJzAxASsfH3e2_cjOGBv7S-NIxtAwACAAACAAACAAUAAAMEAAMBAAEDAQEDAgEsRVQH`.
O fix `aa4fcd7` faz o teste passar.

O primeiro run **atual** também achou um caso que não era o alvo: texto com NUL
(`"\0"`) quebrava o `INSERT` do mirror (o SQL do SQLite termina em NUL) e
virava 500. `build_queued_entry` agora rejeita NUL com 400 e o `openbot-queue`
tem teste unitário para isso.

## Onde não vale a pena

- **Performance**: PSS/CPU é medição, não teste de propriedade. Continua no
  `handoff-13808.md`.
- **Aparência/tela**: screenshot e “clicar por coordenada” são Playwright/
  Maestro/Detox; o Tear não olha pixels.
- **UI React Native**: o host mobile do Tear não dirige a tela; use-o para o
  protocolo/estado.
- **Produção**: mantenha em `dev-dependencies`/`tools`; nunca como dependência
  de runtime.

## Estratégia para o upstream

O Tear resolve o buraco que o Norbert apontou no #13808: em vez de um PR de 1,8
milhão de linhas, um **modelo pequeno e revisável** dos invariantes da fila,
com replay token. O caminho continua o combinado: primeiro o piloto aqui,
depois a issue de design com os números, e só então propor o teste upstream.

## Links

- Repo: <https://github.com/anomalyco/tear>
- Docs: <https://github.com/anomalyco/tear/tree/dev/web/book/src/content/docs>
- CLI: <https://github.com/anomalyco/tear/blob/dev/web/book/src/content/docs/reference/cli.mdx>
- Mobile: <https://github.com/anomalyco/tear/blob/dev/web/book/src/content/docs/mbt/mobile.mdx>
- Browser: <https://github.com/anomalyco/tear/blob/dev/web/book/src/content/docs/mbt/browser.mdx>
- PBT Rust: <https://github.com/anomalyco/tear/blob/dev/web/book/src/content/docs/pbt/rust.mdx>
