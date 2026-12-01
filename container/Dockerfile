# OpenBot Android Server — host headless em container (Docker ou Podman)
#
#   docker build -t openbot-android-server .
#   podman  build -t openbot-android-server .
#
# A imagem clona o OpenBot no build (fonte: OPENBOT_REPO/OPENBOT_REF) e roda o
# entrypoint do server-headless como usuário não-root.
FROM oven/bun:1.4.5-slim

ARG OPENBOT_REPO=https://github.com/Deivisan/openbot
ARG OPENBOT_REF=headless-server-mode
ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates curl tini \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /app
RUN git clone --depth 1 --branch "$OPENBOT_REF" "$OPENBOT_REPO" . \
 && (bun install --frozen-lockfile || bun install)

ENV HOME=/home/openbot \
    OPENBOT_HEADLESS_CONTROL_DIR=/run/openbot-headless \
    OPENBOT_HEADLESS_USER_DATA=/data \
    OPENBOT_HEADLESS_MODEL=opencode/deepseek-v4.1-flash-free \
    OPENBOT_HEADLESS_WORKDIR=/app \
    PORT=44103

RUN useradd -m -u 1000 openbot \
 && mkdir -p /run/openbot-headless /data \
 && chown -R openbot:openbot /run/openbot-headless /data /app

COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 755 /usr/local/bin/entrypoint.sh

USER openbot
EXPOSE 44103
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD test -S /run/openbot-headless/control.sock || exit 1

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/entrypoint.sh"]
