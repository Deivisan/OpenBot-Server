# Termux (sem root)

O host roda direto no Termux — sem chroot e sem container. O controlador é o
mesmo de `bun/`, só configurado para o `$HOME` e para não usar `runuser`.

```sh
pkg install bun git
sh termux/install.sh          # clona o OpenBot, instala dependências e o controlador
openbot start
openbot status --json
```

O `install.sh` cria:

| Caminho | O que é |
|---|---|
| `~/.local/bin/openbot-headless` | controlador (mesmo arquivo de `bun/`) |
| `~/.local/bin/openbot` | atalho que já aponta a config |
| `~/.config/openbot-headless.conf` | config com `ALLOW_UNPRIVILEGED=1` |
| `~/.local/state/openbot/` | estado + `host.log` |

## Supervisão com termux-services

```sh
pkg install termux-services
mkdir -p ~/.termux/service/openbot
cp termux/service-openbot/* ~/.termux/service/openbot/
sv-enable openbot      # sobe e mantém
```

O unit só chama `openbot start` e segue o log; o próprio controlador já traz o
`start.lock` e o `manual-stop`, então reiniciar o serviço não duplica host.

## O que não funciona aqui

- O **painel do KernelSU** (não há KernelSU no Termux). Use a CLI.
- **Navegador / tela**: não existe no host headless, em nenhum dos caminhos.
- Sem root não há integração com o Android (bateria, temperatura etc. continuam
  disponíveis só para o próprio Termux via `/proc`).
