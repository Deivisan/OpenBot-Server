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
bin/openbotctl     ponto de entrada único (status/on/off/restart/logs/autostart/action/diag/version)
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

O host padrão é o `openbot-headlessd` em Rust que este repositório entrega
(`OPENBOT_HEADLESS_HOST_BIN=/usr/local/bin/openbot-headlessd` em
`/etc/openbot-headless.conf`). Troque com `openbot-host-mode rust|bun|status`:
`bun` é o rollback — o `packages/server-headless` do fork, mantido como
referência de protocolo (ver [`../docs/REPOS.md`](../docs/REPOS.md)).

O `bun/install.sh` cria `/etc/openbot-headless-rust.conf` e
`/etc/openbot-headless-bun.conf` e aponta o conf vivo para rust assim que
`/usr/local/bin/openbot-headlessd` existe; o `openbot-host-mode` também cria os
dois sob demanda, então a troca nunca responde "sem rust.conf" num aparelho novo.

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
