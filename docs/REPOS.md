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
   periodicamente. Pin shipped: `5bf596b5ad` (v0.88.0, merge de `8d840bf6c5`,
   162 commits sobre o pin anterior `5221b9a222`/v0.87.0; zero conflitos,
   overlay intacto; tsc 0 erros + quality-gates 18/18 + bridge + remote-host
   PASS). **Promovido em 2026-12-12** (fast-forward da branch de trabalho,
   decisão do dono); a branch `sync/upstream-0.88` aponta para o mesmo commit.
   Exceção única e listada: os dois patches de duas linhas do bridge P0
   (`src/backend/browser-cdp.ts`, `src/backend/browser-host.ts`) e o changelog
   deles. `scripts/check-host-sync.sh` mede o overlay desde o merge do último
   release (não contra `upstream/main`, que diverge do tag) e falha em qualquer
   outro arquivo do upstream editado.
3. **O produto consome o fork por caminho.** `OPENBOT_HEADLESS_WORKDIR` aponta para a
   árvore do fork no aparelho (`/opt/openbot`). Não há submódulo: o módulo instala a
   árvore, e o host Bun roda de lá.
4. **Release do produto só com os dois hosts verdes.** `scripts/verify-headless.sh
   --fork <worktree>` roda os gates dos dois; a troca `openbot-host-mode rust|bun` é
   testada no aparelho.

## Estado atual

- `OpenBot-Server`: **uma branch**, `master` (default). Tags `v0.0.2-rust` … `v0.0.4-rust`.
- Fork: branch de trabalho `headless-server-mode-0850` @ `5bf596b5ad` (pin shipped,
  v0.88.0; promovido em 2026-12-12). A branch `sync/upstream-0.88` aponta para o
  mesmo commit. As branches `headless-server-mode` e
  `headless-server-mode-0813` são histórico antigo (a `-0813` é ancestral da atual; a sem
  sufixo **não** é — tem commits próprios).

## Pin e verificação

O fork é **pinado por commit**, não por "última versão": shipped
`5bf596b5ad` (v0.88.0; branch `sync/upstream-0.88` no mesmo commit).
Para subir o pin:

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

O logo do resultado: `ahead=12, behind=0, overlay=18 arquivos, foreign=0`.

## Se você procurar "openbot" no GitHub

- `Deivisan/openbot` — fork do upstream, dependência do host Bun.
- `Deivisan/OpenBot-Server` — o produto.
- Qualquer outro nome (`openbot-android-server`, `OpenBot-Android-Server`) é URL antiga
  ou inexistente; o GitHub redireciona o nome antigo para `OpenBot-Server`.
