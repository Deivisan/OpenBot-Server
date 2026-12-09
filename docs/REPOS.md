# Repositórios — quem é produto e quem é dependência

Existem dois repositórios, e **não são dois produtos**. A confusão é fácil porque os dois
contêm código de servidor.

| Repositório | Papel | O que o usuário instala |
|---|---|---|
| [`Deivisan/OpenBot-Server`](https://github.com/Deivisan/OpenBot-Server) | **Produto.** Módulo KSU, painel, controller `/usr/local/bin/openbot-headless`, host Rust (`rust/openbot-headlessd`), docs, releases, tags. | Sim: o zip do módulo e o host |
| [`Deivisan/openbot`](https://github.com/Deivisan/openbot) | **Fork do upstream** `nightly-labs/openbot`. Guarda `packages/server-headless` — o host Bun que reaproveita ~4.900 arquivos do app Electron. | Não diretamente: o módulo instala essa árvore em `WORKDIR` (`/opt/openbot`) |

## Regras

1. **Uma fonte de verdade por artefato.** O módulo/controller/Rust só mudam aqui; o host
   Bun só muda no fork. Nada é copiado de um para o outro.
2. **O fork segue o upstream, não o contrário.** A branch de trabalho é
   `headless-server-mode-0850`; ela é rebaseada/mergeada em cima de `upstream/main`
   periodicamente (último sync: `upstream/main` @ `f0e05f8ef1`, 94 commits depois de
   v0.85.0, merge `78844db8ce`).
3. **O produto consome o fork por caminho.** `OPENBOT_HEADLESS_WORKDIR` aponta para a
   árvore do fork no aparelho (`/opt/openbot`). Não há submódulo: o módulo instala a
   árvore, e o host Bun roda de lá.
4. **Release do produto só com os dois hosts verdes.** `scripts/verify-headless.sh
   --fork <worktree>` roda os gates dos dois; a troca `openbot-host-mode rust|bun` é
   testada no aparelho.

## Estado atual

- `OpenBot-Server`: **uma branch**, `master` (default). Tags `v0.0.2-rust` … `v0.0.4-rust`.
- Fork: branch de trabalho `headless-server-mode-0850` @ `7ca17a9b41`, sincronizada com
  `upstream/main` @ `f0e05f8ef1` (2026-12-07). As branches `headless-server-mode` e
  `headless-server-mode-0813` são histórico antigo (a `-0813` é ancestral da atual; a sem
  sufixo **não** é — tem commits próprios).

## Pin e verificação

O fork é **pinado por commit**, não por "última versão": `5221b9a222` (2026-12-08
noite, #23 live voice gated sobre `e65d5921e7`: merge de `feat/livevoice-gated`
— capability `live-voice-v1` só com `OPENBOT_HEADLESS_LIVE_VOICE=1`, codex fora
da lista off; deployado no aparelho com Codex 0.174.0 instalado e sign-in
ChatGPT do dono, probe `codex available` no log; `voice-check` PASS pós-merge,
tsc JS pulado por MemAvailable < 3 GB na hora — boot real validou a integração.
Ainda em 2026-12-08 o dono removeu o #23 do escopo: o plano Go não tem direito
ao realtime do Codex (404 na OpenAI) — Codex desinstalado do aparelho, envs
removidas do conf, código gated dormente neste pin).
Pin anterior: `e65d5921e7` (2026-12-08,
wave2 Bun 100% sobre a base v0.87: skills, push, vault, conectores, voz, extras e
bridge P1 mergeados via `integration/wave2`, suíte completa verde — quality-gates
18/18, bridge, remote-host, tsc JS limpo — e deployado no aparelho com tour virtual
e push registration 200 confirmados; `check-host-sync` ok c/ overlay 29 e as
exceções limitadas acima). Rollback do #23 no aparelho = remover as três envs
Codex/live-voice do conf (backup `*.bak-prelivevoice-20261208`) + restart — a
flag desligada volta ao comportamento `e65d5921e7` sem trocar a árvore; rollback
geral = voltar a árvore para `e65d5921e7` (ou `cc0641efd4`/`acfd6bb64c`) +
`bun install` + restart. Para subir o pin:

```sh
scripts/check-host-sync.sh --json          # estado atual (ahead/behind, overlay, drift)
git -C ~/Projetos/openbot merge upstream/main
scripts/check-host-sync.sh --repo ~/Projetos/openbot
```

O script falha (exit 1) se o fork tocar **qualquer arquivo do upstream** — só
`packages/server-headless/`, `.github/workflows/headless.yml`, `bun.lock` e `docs/` podem
aparecer no diff. `--max-behind N` transforma o atraso em falha; o workflow
[`.github/workflows/host-sync.yml`](../.github/workflows/host-sync.yml) roda isso todo dia
às 06:00 UTC com orçamento de 500 commits.

**Exceções limitadas (sync v0.87, 2026-12-08).** Três desvios nomeados, cada um com
condição de saída — nenhum é cheque em branco:

| Arquivo | Por quê | Limite/guard | Sai quando |
|---|---|---|---|
| `changelog.d/deivinho-bridge-p0s.md` | Fragmento de changelog do fork no diretório do upstream (arquivo novo, aditivo) | Caminho exato único na allowlist | O fragmento for consumido num release upstream |
| `src/backend/browser-cdp.ts` | Cast type-only p/ o tsconfig headless (que puxa o arquivo c/ tipos do stub Electron) passar no tsc | Diff fork-side ≤ 10 linhas (script falha acima) | Os tipos do stub/alvo se alinharem |
| `src/backend/browser-host.ts` | Idem (casts de `webContents`/narrowing, sem mudança de runtime) | Diff fork-side ≤ 30 linhas | Idem |

O `package.json` raiz **não** é exceção: o fork chama o typecheck direto
(`bun run --cwd packages/server-headless typecheck` no `headless.yml`).

O logo do resultado (pós-wave2): `ahead=70, behind=0, overlay=29 arquivos, foreign=0`.

## Se você procurar "openbot" no GitHub

- `Deivisan/openbot` — fork do upstream, dependência do host Bun.
- `Deivisan/OpenBot-Server` — o produto.
- Qualquer outro nome (`openbot-android-server`, `OpenBot-Android-Server`) é URL antiga
  ou inexistente; o GitHub redireciona o nome antigo para `OpenBot-Server`.
