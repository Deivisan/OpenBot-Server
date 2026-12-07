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

## O que ainda não está corrigido (não é regressão)

- Ponte WebRTC: backpressure no `send`, `resumed` no `peer-ready`, `permission_denied` e
  canal `desktop` fatais (issue #9).
- Mobile Connect no host headless: retorna `null` (issue #9).
- Capabilities ausentes: sidebar pins, context compaction sizes, check scripts se
  `routineRunPlaces` não estiver no `main.ts` do fork pinado.
