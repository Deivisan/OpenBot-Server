# Módulo família KernelSU — OpenBot Android Server

Um **adaptador de painel** para o host headless do OpenBot. O host roda no celular; o painel é
uma das várias formas de gerenciá-lo (shell, botão Ação, control socket e seu próprio cliente
fazem o mesmo).

> Documento espelhado: [`README.md`](README.md) (inglês). Os dois andam juntos.

## O que ele não é

- **Não é** o produto e **não é** a única forma de controlar o bot — ele só embrulha o
  `openbotctl`, que você chama na mão.
- **Não** depende de versão específica de KernelSU. Precisa de um gerenciador de root que rode
  scripts de módulo; o painel WebUI ainda precisa da bridge no estilo KernelSU (`ksu.exec`).
  Sem a bridge você perde o painel, nunca o host.
- **Não** adiciona navegador nem renderer de desktop. Automação do aparelho (intents, input,
  capturas) é outra coisa e vem do nível de acesso que você conceder.

## O que ele entrega

- Cartão de energia: **Ligar / Desligar** (o desligar pede confirmação e é fixo — sobrevive a
  reboot e login).
- RAM do aparelho ao vivo (usada/total/livre), RSS da árvore do host, CPU em 0–100 % de todos os
  núcleos, carga, threads, swap, bateria, temperatura, número de núcleos.
- Conta: email, servidor, estado remoto, última mensagem do Signal.
- **Reiniciar**, **Logs**, **Auto: on/off** (boot).
- As ações respondem em ~30 ms; o painel mostra cada estágio que observa e pinta com os últimos
  valores conhecidos antes do primeiro refresh.

### Métricas para scrape

`openbotctl metrics --json` imprime **uma linha** de JSON só com números — feito para healthcheck,
scrapers estilo Prometheus e CI:
`{"ram_total_mb":…,"ram_used_mb":…,"ram_pct":…,"swap_used_mb":…,"rss_mb":…,"threads":…,"cpu_pct":…,"load1":…,"battery_pct":…,"temp_c":…,"cores":…}`.
Sem `--json`, imprime os mesmos campos como linhas `chave=valor`. Lê só o `/proc` (nunca entra no
chroot): os campos do aparelho vêm de `host_metrics`, `rss_mb` é o RSS da **árvore** do host
(`host_tree_rss_mb`), `threads` é a contagem `Threads:` do pid do host (a mesma definição do
`status` do controller) e `cpu_pct` é o delta de ticks da árvore numa janela curta de amostragem
de 0,4 s, como percentual de **todos** os núcleos (0–100). Com o host parado, responde do mesmo
jeito: `rss_mb`, `threads` e `cpu_pct` são `0` e os campos do aparelho seguem reais — nunca erro,
nunca JSON inválido.

## Idiomas do painel

O painel abre em **PT-BR** e tem um seletor **PT | EN** no rodapé. A escolha segue
`window.OPENBOT_CONFIG.lang` → preferência salva (`localStorage`, chave `openbot.lang`) →
`navigator.language` → `pt-BR`, e toda string nova precisa entrar na tabela `I18N` com a
tradução em inglês. Além do texto estático, as strings dinâmicas de status/ação passam pelo
mesmo `t()`, então os dois idiomas ficam completos.

Convenção do repositório: tudo que é publicado é em inglês, a interface é PT-BR. Veja
[`../CONTRIBUTING.md`](../CONTRIBUTING.md#language).

## Arquivos

```
module.prop        id · name · version · webuiIcon/banner
post-fs-data.sh    conserta dono/modo/contexto SELinux do webroot (página em branco = contexto errado)
service.sh         boot: sobe o host + watchdog
action.sh          botão "Ação" do KernelSU -> openbotctl diag
uninstall.sh       para host e watchdog antes de remover
bin/openbotctl     ponto de entrada único (status/metrics/on/off/restart/logs/autostart/action/diag/version)
bin/watchdog.sh    ressuscita o host (respeita manual-stop / Auto, nunca corre com um start)
bin/openui.sh      abre o painel com os extras de intent que a WebUIActivity exige
bin/liberar-ram.sh libera RAM (kill-all + drop_caches), imprime antes/depois
bin/restart-watchdog.sh  deixa exatamente um watchdog rodando
webroot/           index.html + ícone + banner (o painel; ícone oficial do OpenBot)
```

## Instalação

```sh
zip -r OpenBot-Android-Server.zip . -x '.*'
# gerenciador família KernelSU -> Módulos -> Instalar -> reboot
sh /data/adb/modules/OpenBot/bin/openui.sh     # ou o cartão do módulo
```

Tudo é configurável: `OPENBOT_MODULE_STATE` (dir de estado), `ARCH_ROOT` (caminho do chroot),
`OPENBOT_HEADLESS_ENTRY` (caminho do controlador) e, no painel,
`window.OPENBOT_CONFIG = { module, ctl, state }` para outro id de módulo.

## Modo de host

O host padrão nesta branch é o host Bun — o `packages/server-headless` do fork
(`bun run packages/server-headless/src/main.ts` em `OPENBOT_HEADLESS_WORKDIR`,
sem `OPENBOT_HEADLESS_HOST_BIN` no conf vivo). O `openbot-headlessd` em Rust
está arquivado na branch `rust`; troque com `openbot-host-mode rust|bun|status`
só como rollback manual (ver [`../docs/REPOS.md`](../docs/REPOS.md)).

O `bun/install.sh` cria `/etc/openbot-headless-bun.conf` e
`/etc/openbot-headless-rust.conf` (rollback) e aponta o conf vivo para bun; o
`openbot-host-mode` também cria os dois sob demanda, então a troca nunca
responde "sem rust.conf" num aparelho novo.

## Estado

| Caminho | Significado |
|---|---|
| `/data/adb/openbot/manual-stop` | parado pelo usuário (fixo) |
| `/data/adb/openbot/autostart` | `1`/`0` — botão Auto |
| `/data/adb/openbot/module.log` | boot, consertos, ações do watchdog |
| `/data/adb/openbot/last-action.json` | resultado da última ação em background |
| `/data/adb/openbot/webui.log` | diagnóstico do painel (abertura / erros / ações) |

## Notas da bridge WebUI (família KernelSU)

Medido contra a implementação família KernelSU disponível na época:

- A activity exige os extras **`id`** e **`name`**; sem eles ela chama
  `finishAndRemoveTask()` na hora (parece que "a interface não abre").
- `ksu.exec(cmd)` com **um** argumento é síncrono e devolve só a **última linha** do stdout
  (`ShellUtils.fastCmd`). Use sempre `ksu.exec(cmd, '{}', cb)`.
- A página é servida de `webroot/` pelo shell root — contexto SELinux (`system_file`) ou modo
  errado mostram página **em branco**.

Se outro gerenciador implementar outra bridge, mantenha o `openbotctl` no meio: é a única parte
que o painel precisa, e funciona de qualquer shell.

## Arte

`webroot/icon.png` é o **ícone oficial do app OpenBot** (redimensionado), usado para identificar
o projeto que este módulo serve. Nome e arte do OpenBot pertencem a
[nightly-labs/openbot](https://github.com/nightly-labs/openbot); veja `../LICENSE`.

## Licença

MIT para o módulo e os scripts. O OpenBot upstream mantém a licença dele.
