# Auditoria — host headless e ACP no rodin (2026-12-07)

> **Snapshot — not a living document.** 2026-12-07 ACP host audit. Statements here were true
> (or believed) at that date/commit and may be superseded. Current state:
> [`README.md`](README.md) index in `docs/` (living vs snapshot), root
> `README.md`, `ROADMAP.md`, `CHANGELOG.md` Unreleased.


Documento de trabalho, em PT-BR de propósito (dono é o leitor). Complementa
[`measured.md`](measured.md) e as issues [#7](../../issues/7), [#8](../../issues/8) e
[#9](../../issues/9). **Nada foi aplicado**: nem config do ACP, nem código do app, nem
do bridge. Tudo abaixo é leitura de código, `/proc`, banco e logs.

Instância auditada no momento da medição: host Bun PID 4387 (`packages/server-headless/src/main.ts`),
`opencode acp` PID 4641, servidor privado do ACP PID 4662, opencode 2.4.5.

## 1. Os dois sintomas relatados

### 1.1 "Aparece servidor offline e logo a resposta chega"

Cadeia de eventos, do host até a tela:

```mermaid
sequenceDiagram
  participant H as host Bun
  participant P as peer WebRTC
  participant A as app (workspace)
  H->>P: burst de eventos + tool output
  P--xP: canal events satura (sem backpressure)
  P->>A: state:"offline" (falha do peer)
  Note over A: controller.offline() imediato
  P->>P: reconecta em background
  P->>A: state:"online" + eventos pendentes
  A->>A: resposta aparece atrasada
```

Duas causas somadas, ambas já mapeadas em [#9](../../issues/9):

1. **O bridge headless não tem backpressure.** `packages/server-headless/src/headless-webrtc-bridge.ts`
   configura `bufferedAmountLowThreshold` (linha 699) mas não existe espera por
   `bufferedAmount` baixo antes de enviar. Em rajada (resposta longa + saída de tool +
   eventos de sessão) o canal `events` enfileira, o peer estoura o próprio watchdog de
   canais e reporta falha.
2. **O app não tem carência no `offline`.** `server-connection.tsx:174-193`
   (`handleConnectionUpdate`) chama `controller.current?.offline(error)` no primeiro
   `state:"offline"`. Não há debounce por estado; o `lostAfterMs` existente
   (`server-connection.tsx:173,419`) só cobre o retorno do app do background, não esta
   transição. O peer continua vivo no host e a reconexão entrega os frames depois —
   exatamente o "offline, e aí chega a resposta".

Fator agravante: o peer recria a sessão de Signal em qualquer blip
(`case "ready"` / `case "peer-ready"`, linhas 406 e 446 do bridge), sem checar `resumed`,
o que descarta o estado útil e força um novo handshake — tempo em que a tela já está
"Offline".

### 1.2 "Abre offline e depois volta a online"

Causa: um rótulo e um timer, nenhum dos dois é o host.

- `apps/mobile/src/features/workspace/model/server-status.ts:28` — `serverStatusLabel`
  devolve "Offline" para `state === "connecting"` quando `initialConnectionPending` é
  falso. Ou seja: **toda** reconexão normal de 2 s pinta "Offline" em vez de "Conectando".
- `apps/mobile/src/features/workspace/context/mobile-workspace-context.tsx:416` —
  `FIRST_CONNECTION_WAIT_MS = 5_000`: depois de 5 s o app zera `initialConnectionPending`
  mesmo que a conexão ainda esteja em curso (`limitFirstConnection`, linhas 1903-1923).
  Cold start medido do host é **6–9 s** ([`measured.md`](measured.md#lifecycle)); no
  cold start o app sempre chega aos 5 s ainda conectando e escreve "Offline".
- `packages/team-client/src/remote-recovery.ts` — fases `waiting` e `cooldown` também
  caem em `offline` via `applyServerRecovery` (`server-status.ts:32-54`), então uma
  retentativa com backoff aparece como servidor caído.

O bug 1.2 é, portanto, **puramente de apresentação**: corrige-se mexendo no rótulo e no
timer, sem tocar no transporte.

## 2. Medições desta instância

Coletadas com `ps`/`/proc`, banco aberto em modo somente leitura.

### 2.1 Memória (RSS, árvore de processos)

| Processo | RSS | Pico (VmHWM) |
|---|---:|---:|
| host Bun (4387) | 402 MiB | 550 MiB |
| `opencode acp` (4641) | 85 MiB | — |
| `opencode.exe serve --stdio` (4662), servidor privado do ACP | 354 MiB | 543 MiB |
| `opencode-pty` daemon (12705) | 10 MiB | — |
| **árvore do host** | **~851 MiB** | — |

O par `acp` + `serve --stdio` responde por **~440 MiB**, mais que o próprio host Bun.
Cada sessão ACP fala com esse servidor privado, que nasce por instância de `acp`.

**Segunda instância, fora do OpenBot:** `opencode` PID 17656 roda com dados de
`/home/deivi` (`serve --service` PID 17674, 260 MiB) e trouxe MCPs próprios
(exa, git, firecrawl, tavily — ~30 MiB de nodes) e um `llama-bench` de **1.599 MiB**
rodando dentro dele. A árvore inteira somou 2.090 MiB. Não é do host e não foi tocada;
fica registrado porque qualquer leitura de memória global vai atribuir isso ao OpenBot.

Custo de um `acp` sozinho, em laboratório (HOME temporário, config vazia): 112 MiB no
`initialize`; com a config real (3 providers, 16 modelos) sobe para 134 MiB; só com a
permissão e um provider, 118 MiB. `initialize` leva 0,6–0,8 s e `session/new` 1,3–2,4 s.
Leitura: **o catálogo de providers custa ~16 MiB**; o resto do peso (354 MiB) é o
servidor privado, não a config.

### 2.2 Disco e estado

| Item | Tamanho |
|---|---:|
| `opencode.db` | 190 MiB (freelist: 2.979 páginas ≈ 12 MiB livres) |
| `opencode.db-wal` | 13,8 MiB |
| `log/opencode.log` | 13,6 MiB (~5 MiB/h com nível INFO) |
| `shell/` | 6,6 MiB |
| sessões / mensagens / parts | 328 / 20.047 / 14.853 |

Maiores tabelas: `session_message` 98 MiB, `session_part` 56 MiB, `kv` 15 MiB.
Não há poda: nada é apagado quando uma sessão antiga deixa de existir.

### 2.3 Watches e sessões

- 84 watches inotify em 2 instâncias, dentro de 4662; os logs mostram watchers em
  `/`, `/etc`, `/var`, `/var/lib` e `/home/deivi/Projetos`, por *location* de sessão
  (inclusive `ram-log`, que escreve a cada minuto).
- 50 sessões listadas pelo servidor ACP; a maioria `opencode-go/deepseek-v4.1-flash`,
  esta conversa em `opencode/deepseek-v4.1-flash-free`.
- O cliente libera thread ociosa cedo (`acp-client.ts:465` `ACP_SESSION_IDLE_RELEASE_MS`
  = 5 min, `acp-client.ts:475` `ACP_IDLE_SESSION_LIMIT` = 1), mas o **servidor privado**
  do ACP não cai junto — ele vive enquanto o `acp` estiver de pé.

### 2.4 O que não foi medido

- CPU ocioso do ACP: a medição caiu dentro de um turno ativo, então os números estavam
  contaminados. Medir depois de um turno, com a árvore parada.
- Throughput real do canal `events` sob rajada: exige teste de carga no bridge, não
  feito aqui.
- Quanto cada watch custa em CPU: precisa de `strace -c` em janela sem turno.

## 3. O que já está certo (para não "consertar" de novo)

- Fechamento de thread ociosa a 5 min e limite de 1 sessão ociosa: `acp-client.ts:465,475,648`.
- Retenção de trabalho em background a 10 min: `acp-client.ts:275`.
- `snapshots` não custa nada neste cenário: o cwd dos agentes
  (`/var/lib/openbot/OpenBot/Agents/<id>`) não é worktree Git, e o OpenCode não tira
  snapshot fora de Git. Desligar não economiza memória; só remove o `/undo`.
- MCP não está na config global: `openbot` (21 tools) e `openbot_browser` (7) são
  injetados **por sessão** pelo host e são necessários. Cortar da config não adianta.
- `formatter` já está desligado por default e não há LSP rodando agora.

## 4. ACP: opções candidatas (nenhuma aplicada)

Defaults verificados na documentação e nos `strings` do binário 2.4.5.

| Opção | Default hoje | Efeito esperado | Risco | Como verificar |
|---|---|---|---|---|
| `experimental.location_idle_timeout` | 60 min | solta serviços e watchers da pasta quando ocioso; recria na volta (~0,1–0,9 s) | recarga perceptível ao voltar numa sessão parada há muito tempo | medir RSS/watch antes e depois de 15 min ocioso |
| `update` | `notify` | tira checagem de rede periódica | nenhum no host (quem atualiza o opencode é o OpenBot) | procurar requests de update no log |
| `watcher.ignore` | vazio | corta watches em `ram-log`, `/data`, `node_modules`, `.git/objects`, `*-wal` | edição nesses caminhos deixa de ser percebida (hoje quase não é usada) | contar watches em `/proc/4662/fdinfo` |
| `logLevel` | `info` | 13,6 MiB/h → quase zero de escrita | perde diagnóstico de falha do provider | tamanho do log após 1 h |
| `provider.kilo` e `provider.local` | carregados | ~16 MiB e 10 modelos a menos no catálogo | se o dono usa, deixa de existir | sessões recentes que citam esses providers |
| `compaction` (auto) | ligado | necessário para sessão longa | desligar estoura contexto | — |
| `share` | `manual` | irrelevante aqui (nada é compartilhado) | nenhum | — |

**Sobre o banco:** 190 MiB com 12 MiB livres. `VACUUM` recuperaria isso e reescreveria o
arquivo (precisa de espaço livre ≈ tamanho do banco, ~200 MiB, e de parar o host ou
aceitar o lock). Podar sessões antigas é possível, mas mexe em histórico de conversa —
é decisão do dono, não otimização óbvia.

## 5. Risco que não é performance

`/var/lib/openbot/.config/opencode/opencode.json` guarda `apiKey` em texto plano para
`nvidia` e `kilo`, e a chave do `opencode-go` está no ambiente do host. Todos os agentes
rodam como uid 0, então qualquer agente lê as duas coisas. Vale tratar como item de
segurança separado (arquivo com 600 + chaves em keystore do host), independente do
resto desta auditoria.

## 6. Prioridade sugerida

1. **Correção barata e sem risco (app):** rótulo de `connecting` e o timer de 5 s. Resolve
   o sintoma 1.2 inteiro e metade do 1.1.
2. **Bridge (médio risco):** backpressure no canal `events`, respeitar `resumed`,
   serializar Signal, liveness. É a causa raiz do 1.1 e o grosso da [#9](../../issues/9).
3. **ACP conservador:** `location_idle_timeout` 15 min + `update: disable` +
   `watcher.ignore`. Ganho pequeno de RSS, redução real de I/O.
4. **Higiene:** rotação do log, `logLevel: warn`, e decisão sobre `VACUUM`/poda do banco.
5. **Segurança:** chaves fora de texto plano.

## 7. Reproduzir as medições

```bash
# memória da árvore do host
ps -eo pid,ppid,rss,args | grep -E 'bun run packages/server-headless|opencode acp|opencode.exe serve'

# watches inotify do servidor privado do ACP
python3 - <<'PY'
import os,re
pid="4662"
tot=inst=0
for fd in os.listdir(f"/proc/{pid}/fdinfo"):
    t=open(f"/proc/{pid}/fdinfo/{fd}").read()
    if "inotify" in t: inst+=1; tot+=len(re.findall(r"^inotify wd:",t,re.M))
print(inst,"instâncias,",tot,"watches")
PY

# banco (somente leitura)
sqlite3 "file:/var/lib/openbot/.local/share/opencode/opencode.db?mode=ro" \
  "select name, round(sum(pgsize)/1048576.0,1) mb from dbstat group by name order by mb desc limit 8;"
```
