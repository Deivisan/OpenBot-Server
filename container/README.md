# Container (Docker / Podman)

Mesmo host, sem Android. Duas formas suportadas (o `compose.yaml` é o mesmo arquivo):

```sh
docker build -t openbot-android-server . && docker compose up -d
podman build -t openbot-android-server . && podman-compose up -d   # ou: podman compose
```

O build clona `OPENBOT_REPO` no ref `OPENBOT_REF` (padrão: o fork com
`packages/server-headless`). Para usar o upstream com a sua própria árvore:

```sh
docker build \
  --build-arg OPENBOT_REPO=https://github.com/seu-usuario/openbot \
  --build-arg OPENBOT_REF=sua-branch \
  -t openbot-android-server .
```

Notas:

- `/data` é o userData (volume `openbot-data`). Faça backup dele.
- O contrato com o painel é um **unix socket** em `/run/openbot-headless/control.sock`.
  Para usar de outro container/host, monte esse diretório (`-v`).
- O host baixa o runtime do agente na primeira execução: deixe a rede liberada.
- O container **não** tem navegador. `browser-control`/`browser-view` não existem
  (ver `../docs/limitations.md`).
