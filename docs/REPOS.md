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
4. **Release do produto só com os hosts verdes de verdade** (Rust + Bun; o Go não entra em release enquanto estiver pausado/sem merge). `scripts/verify-headless.sh
   --fork <worktree>` roda os gates dos dois; a troca `openbot-host-mode rust|bun` é
   testada no aparelho.

## Estado atual

- `OpenBot-Server`: **várias branches** — `master`, `rust` (trabalho atual do
  host Rust, host de referência), `go` (host Go divergente, pausado em
  2026-12-09, sem decisão de merge/arquivamento), `bun`, `main` e tópicos.
  Tags `v0.0.2-rust` … `v0.0.4-rust`. Versão de referência do host Rust:
  **0.0.5** (workspace Cargo); `module/module.prop` ainda 0.0.3 e artefatos
  publicados 0.0.4 (drift conhecido até o release). CI: 3/8 crates verdes no
  Actions por partes, 6/8 `cargo check` no review, resto no PC do dono —
  nenhum gate afirmado verde no HEAD atual.
- Fork: branch de trabalho `headless-server-mode-0850` @ `7ca17a9b41`, sincronizada com
  `upstream/main` @ `f0e05f8ef1` (2026-12-07). As branches `headless-server-mode` e
  `headless-server-mode-0813` são histórico antigo (a `-0813` é ancestral da atual; a sem
  sufixo **não** é — tem commits próprios).

## Pin e verificação

O fork é **pinado por commit**, não por "última versão": `7ca17a9b41` (2026-12-07). Para
subir o pin:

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

**Nota (2026-12-11):** o checkout real do fork em uso está 16 commits à frente do
pin (`785382c9`, branch `headless-server-mode-0850`), mas os contratos são
idênticos — `git diff 7ca17a9b41 785382c9 -- packages/contracts/src` sai vazio —
então as medições feitas contra o pin continuam válidas. O pin **não** muda: ele
é a base das medições; o checkout à frente só registra que o fork andou sem tocar
os contratos.

O logo do resultado: `ahead=12, behind=0, overlay=18 arquivos, foreign=0`.

## Se você procurar "openbot" no GitHub

- `Deivisan/openbot` — fork do upstream, dependência do host Bun.
- `Deivisan/OpenBot-Server` — o produto.
- Qualquer outro nome (`openbot-android-server`, `OpenBot-Android-Server`) é URL antiga
  ou inexistente; o GitHub redireciona o nome antigo para `OpenBot-Server`.
