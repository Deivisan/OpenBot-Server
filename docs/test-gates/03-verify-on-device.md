# Verificar as correções no aparelho

Correções de 2026-12-06/07. Todos os comandos abaixo são **read-only** ou rodam em
instância isolada (`tests/smoke.sh` usa `/tmp`). Nada aqui reinicia o host de produção.

Pré-requisito, dentro do chroot Arch como root:

```sh
git clone https://github.com/Deivisan/OpenBot-Server ~/Projetos/OpenBot-Server
cd ~/Projetos/OpenBot-Server
sh bun/install.sh
```

## 1. Controller: não força mais o modelo

```sh
openbot-headless config
grep -n 'MODEL' /etc/openbot-headless.conf 2>/dev/null || echo "sem modelo fixado"
```

Esperado: `model :` vazio e nenhum `OPENBOT_HEADLESS_MODEL` no conf. Se estiver vazio, um
restart não reescreve mais o modelo do primeiro agente.

## 2. Status honesto

```sh
openbot-headless status --json
```

Esperado: além de `running`/`phase`, os campos `stale`, `remote_signal`, `remote_peers` e
`loopback`. `remote` continua existindo (alias). Com o host parado, `stale=0` e
`phase=offline`; com o host vivo e o socket lento, `stale=1` em vez de `starting`.

## 3. `openbotctl` acha o host Rust sem chroot

```sh
ARCH_ROOT=/nonexistent sh /data/adb/modules/OpenBot/bin/openbotctl status --json
```

Esperado com o host Rust rodando: `running":"1"` e o `pid` do `openbot-headlessd`.
Antes, aparecia `running":"0"`.

## 4. Host Rust

```sh
openbot-headless status | grep -E 'version|host_impl'
```

Esperado: `host_impl=rust`. Com `OPENBOT_HEADLESS_HOST_BIN` apontando para o binário,
`/v1/logs?n=2` devolve poucas linhas mesmo com log grande (tail, não arquivo inteiro).

## 5. Contrato e ACP (isolado, sem LLM)

```sh
cd ~/Projetos/OpenBot-Server/rust/openbot-headlessd
cargo build --release
sh tests/smoke.sh     # 26 checks: socket, pidfile, /v1/logs, PID reciclado, SIGTERM
sh tests/acp.sh       # request agente→cliente respondido, thought filtrado
```

Esperado: `PASS` nos dois. O `acp.sh` precisa de `python3` (existe no Arch ARM).

## 6. Painel

Abra o painel e deixe o host ocupado por alguns segundos (um turno). O painel **não deve**
piscar "Desligado" quando a resposta do status atrasar; ele mantém o último estado e
mostra "sem resposta — último estado conhecido".

## 7. Superfície 0.0.5 (app Android)

Com o host Rust ativo (`openbot-host-mode status` → `rust`), no app:

1. `openbot-headless status | grep -E 'version|host_impl'` → `0.0.5-headless` e `host_impl=rust`.
2. Chat: mandar mensagem (streaming), **anexar arquivo**, interromper turno.
3. Tasks: abrir a aba Tasks, criar task, responder na thread e mandar reply com anexo.
4. Rotinas: abrir o canvas (flows), salvar posição, conectar link, criar uma rotina
   "once" e apagar.
5. Fila: mandar 2 mensagens rápido; com o host ocupado a segunda aparece como `queued`.

Nada disso reinicia produção. Para provar a persistência da fila, use instância
isolada (`OPENBOT_HEADLESS_CONTROL_DIR`/`OPENBOT_HEADLESS_WORKDIR` em `/tmp`):
enfileirar, matar o host, subir de novo e ver a entrega voltar como `queued`.

## O que ainda não está feito (por decisão, não é regressão)

- **Mobile Connect** no host headless retorna `null` (issue #9) — é o único item de app
  que continua vazio.
- **Canais/conectores, push/live-activity, browser, voz live, desktop remoto, adapters
  de protocolo 4–8** — fora de escopo por decisão (ROADMAP P2/P3).
- **Admin de providers/MCP/skills e host admin** — o `opencode.json` é a fonte de verdade
  e o painel/`openbotctl` já gerenciam o aparelho (ROADMAP P2).
- `queue-hold-v1`, `ui-blocks-v1`, `context-usage-v1` e afins: **não anunciados** porque o
  host não tem produtor para o campo; anunciar daria botão que falha.
