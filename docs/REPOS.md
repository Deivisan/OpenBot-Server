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
2. **Follow official releases without mixing histories.** The fork's
   `headless-server-mode-0850` branch and the official desktop checkout have
   separate lifecycles. After an upstream history rewrite, compare the official
   release tag, the historical fork base and the current contract separately.
3. **O produto consome o fork por caminho.** `OPENBOT_HEADLESS_WORKDIR` aponta para a
   árvore do fork no aparelho (`/opt/openbot`). Não há submódulo: o módulo instala a
   árvore, e o host Bun roda de lá.
4. **Release do produto só com os hosts verdes de verdade** (Rust + Bun; o Go não entra em release enquanto estiver pausado/sem merge). `scripts/verify-headless.sh
   --fork <worktree>` roda os gates dos dois; a troca `openbot-host-mode rust|bun` é
   testada no aparelho.

## Estado atual

- `OpenBot-Server`: **várias branches** — `master`, `rust` (trabalho atual do
  host Rust, host de referência), `go` (host Go divergente, pausado em
  2026-12-09, sem decisão de merge/arquivamento), `bun`, `main` e tópicos.
  Tags `v0.0.2-rust` … `v0.0.4-rust`. Versão de referência do host Rust:
  **0.0.5** (Cargo and `module/module.prop`). A local 0.0.5 package does not
  change the published 0.0.4 tag or establish remote CI status.
- Fork test pin: `headless-server-mode-0850` @ `7ca17a9b41`, based on
  `f0e05f8ef1` (2026-12-07). This is a frozen fixture, not the branch tip.
  As branches `headless-server-mode` e
  `headless-server-mode-0813` são histórico antigo (a `-0813` é ancestral da atual; a sem
  sufixo **não** é — tem commits próprios).

## Pin e verificação

O fork é **pinado por commit**, não por "última versão": `7ca17a9b41` (2026-12-07). Para
subir o pin:

```sh
scripts/check-host-sync.sh --json          # estado atual (base, ahead/behind, overlay, drift)
# Review history and contract changes before attempting any merge.
scripts/check-host-sync.sh --repo ~/Projetos/openbot
# After an upstream rewrite, measure against the branch's actual base:
scripts/check-host-sync.sh --repo ~/Projetos/openbot --base v0.87.0
```

O script falha (exit 1) se o fork tocar **qualquer arquivo do upstream** — só
`packages/server-headless/`, `.github/workflows/headless.yml`, `bun.lock`,
`docs/` e `changelog.d/` podem aparecer no diff. `--max-behind N` transforma o atraso
em falha; o workflow
[`.github/workflows/host-sync.yml`](../.github/workflows/host-sync.yml) roda isso todo dia
às 06:00 UTC com orçamento de 500 commits.

**Nota (2026-12-11):** o checkout real do fork em uso está 16 commits à frente do
pin (`785382c9`, branch `headless-server-mode-0850`), mas os contratos são
idênticos — `git diff 7ca17a9b41 785382c9 -- packages/contracts/src` sai vazio —
então as medições feitas contra o pin continuam válidas. O pin **não** muda: ele
é a base das medições; o checkout à frente só registra que o fork andou sem tocar
os contratos.

**Upstream rewrite (2026-12-12):** the official v0.88.0 release is `2c2216a71a`
and official main was `e2eeafc706`. The old fork uses the previous history;
its 0.87 branch tip and a 0.88 sync candidate are not substitutes for the
pin. Keep official tags under `refs/tags/upstream/` locally when names
collide; do not force-update the fork's existing tags. An overlay audit
against rewritten main does not distinguish inherited files from fork
edits. Audit the original overlay against its known historical base first.
`check-host-sync.sh` now auto-detects this: when `upstream/main` is not an
ancestor of the branch, it measures against the branch's nearest release tag
(`--base` overrides) and reports the real overlay instead of thousands of
false foreign files. The fork tip still has two type-only edits to upstream
files (`src/backend/browser-cdp.ts`, `src/backend/browser-host.ts`); they are
real drift and need a fork decision. `changelog.d/` additions are additive
and allowed by the check.

## Se você procurar "openbot" no GitHub

- `Deivisan/openbot` — fork do upstream, dependência do host Bun.
- `Deivisan/OpenBot-Server` — o produto.
- Qualquer outro nome (`openbot-android-server`, `OpenBot-Android-Server`) é URL antiga
  ou inexistente; o GitHub redireciona o nome antigo para `OpenBot-Server`.
