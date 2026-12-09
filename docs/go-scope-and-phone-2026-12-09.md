# Go host — decisões de escopo e execução no celular (2026-12-09)

Decisões do dono nesta data, para não reabrir sem pedido:

- **Sem gerador de imagem/vídeo agora.** As 5 caps de mídia
  (`video-generation-v1`, `workflows-media-{account,clips,size,transparent}-v1`)
  ficam **gated**. O adapter HTTP existe (`media_gateway_*`) e só anuncia com
  `OPENBOT_MEDIA_GATEWAY_{URL,TOKEN,MODEL_IMAGE,MODEL_VIDEO,SUPPORT}` + health.
  Não configurar nem anunciar sem um vendor real.
- **Browser completo fora de escopo.** `browser-secret-vault-v1` e
  `browser-vault-skip-v1` seguem sem produtor (Electron/takeover), não anunciadas.
- **Sites, wallet e phone sender fora de escopo**
  (`hosted-site-event-markers`, `near-payment-v1`, `phone-feedback-v1`).
- **Sem auto-update.** Nada de host-update/restart automático; `host-update-v1`
  continua gated e o deploy é manual.
- **Caps account-gated ficam prontas** para quando o celular estiver conectado:
  `context-usage-v1`, `conversation-delta-item-type-v1`,
  `agent-publish/install/update-v1` (prova em `account_caps_proof`; com conta
  signed-in o host anuncia 266 caps).

## Estado atual medido

- Gate `./scripts/go-gate.sh --full` **verde**: 30 pacotes ok, dump 256 caps,
  p9 124/135 (91,9%), p10 177/194 (91,2%), 17 missing no dump sem conta.
- Com conta signed-in: **266**; com media gateway configurado: +5 (gated por env).
- O que resta sem fonte/decision: agent-error-link (Codex-only),
  browser ×2, hosted-site, near-payment, openbot-credits, phone-feedback,
  queue-hold-sign-in (sem auth ACP), remote-desktop (ELECTRON-ONLY).

## Executar no celular (manual, sem auto-update)

No PC, o artefato arm64 já foi cross-buildado em
`/tmp/opencode/openbot-go-hostd-linux-arm64` (ELF aarch64 estático, ~47 MB).
Também dá para compilar no celular (Termux/Arch proot):

```sh
cd ~/Projetos/.wt/server-go/go
GOMAXPROCS=2 taskset -c 0-3 \
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -o /tmp/openbot-go-hostd ./cmd/openbot-go-hostd
```

Instalar (root, chroot Arch em `/data/arch`; faça backup antes):

```sh
cp /data/arch/usr/local/bin/openbot-go-hostd \
   /root/openbot-backup-go-hostd-$(date +%s) 2>/dev/null || true
cp /tmp/openbot-go-hostd /data/arch/usr/local/bin/openbot-go-hostd
chmod 755 /data/arch/usr/local/bin/openbot-go-hostd
openbot-host-mode go          # cria/usa openbot-headless-go.conf e reinicia
openbot-headless status --json
```

Ou copiar do PC para o celular (adb/scp) e repetir os passos. Validar sem
derrubar nada:

```sh
curl --unix-socket /run/openbot-headless/control.sock \
  http://openbot/v1/status
curl --unix-socket /run/openbot-headless/control.sock \
  http://openbot/v1/health
```

Rollback imediato: `openbot-host-mode bun` (host shipped). O PC também roda o
host Go localmente com dirs temporários para smoke:

```sh
D=$(mktemp -d); W=$(mktemp -d); C=$(mktemp -d)
OPENBOT_HEADLESS_CONTROL_DIR=$C OPENBOT_HEADLESS_USER_DATA=$D \
  OPENBOT_HEADLESS_WORKDIR=$W /tmp/opencode/go-hostd &
curl --unix-socket "$C/control.sock" http://openbot/v1/status
```

Não ativar auto-update nem reiniciar o host Bun de produção; a conexão do app
e a conta ficam por sua conta no celular.
