# Handoff de compilação — OpenBot-Server, branch `rust`

> **Status 2026-12-12: fechado no PC.** O pin histórico abaixo (`4b9822a`) já
> foi ultrapassado; a validação final rodou no worktree isolado e foi
> incorporada em `3555fa3` + `7a85c5c` (branch `rust`). Resultado local:
> **723 testes release/0 falhas**, Clippy `-D warnings`, e2e remoto **463
> extras**, smoke + ACP AArch64 musl/GNU sob QEMU, bundle 0.0.5 empacotado e
> instalado em raiz falsa. O GitHub Actions remoto não foi reexecutado. **A
> única pendência é o teste no celular** — procedimento e prompt em
> [`android-astra-handoff.md`](android-astra-handoff.md). As instruções abaixo
> ficam como registro do método, não como pendência.

## Contexto

O código da branch `rust` foi escrito sem compilar na nuvem (a VM e o runner são fracos demais para o crate maior).
Você compila no seu PC, que é rápido, e valida se está tudo verde.
Se algo falhar, você manda o erro de volta (ver "Se falhar" no fim) e a correção é escrita aqui.

**Pin deste handoff: commit `4b9822a`** (branch `rust`, fim da fase 2 de
correção, 2026-12-11; a fase 3 mexe só em docs). Valide exatamente esse
commit — `git checkout 4b9822a` — ou registre no relatório qual commit você
validou, se a branch já andou. Estado de CI conhecido: 3/8 crates verdes no
GitHub Actions por partes (core, queue, signal), 6/8 `cargo check` no review
do Claude, resto é este handoff no seu PC. Nenhum gate está afirmado verde
antes da sua execução.

## Pré-requisitos

- Rust stable com clippy e rustfmt:

```sh
rustup toolchain install stable
rustup component add clippy rustfmt
```

- **Compilador C (`cc`)** — obrigatório: o `rusqlite` com SQLite embutido
  (`bundled`) compila o SQLite de C durante o build; sem `cc` o build falha
  antes de qualquer crate nosso. Arch: `sudo pacman -S base-devel`;
  Debian/Ubuntu: `sudo apt-get install -y build-essential`. Confira com
  `cc --version`.
- Linker `lld` (usa menos memória no link grande; é o que o CI usa):
  - Arch: `sudo pacman -S lld`
  - Debian/Ubuntu: `sudo apt-get install -y lld`
- Python 3 (para o guard de capabilities e o gate completo).
- `curl`, `openssl` e `sqlite3`: o smoke e o ACP falam com o host via `curl --unix-socket`, e o e2e remoto (`remote-e2e.sh`) exige os três mais o Python 3 — ele confere e para se faltar algum. Arch: `sudo pacman -S curl openssl sqlite`; Debian/Ubuntu: `sudo apt-get install -y curl openssl sqlite3`.
- Bun (opcional, mas com efeito desigual: sem ele, a checagem de sintaxe do painel no gate é **pulada**; já os gates do host Bun, que só rodam com `--fork` e sem `--fast`, **falham** sem Bun — não são pulados).
- Só para o binário do aparelho (aarch64): target + gcc cross:

```sh
rustup target add aarch64-unknown-linux-gnu
# Arch: pacote aarch64-linux-gnu-gcc (AUR) | Debian/Ubuntu: sudo apt-get install -y gcc-aarch64-linux-gnu
```

- Só para o guard de capabilities completo e para os gates do host Bun: um clone do fork `Deivisan/openbot` (branch `headless-server-mode-0850`), porque os contratos ficam lá, em `packages/contracts/src`. Sem o fork, o gate roda só o self-test do guard e pula o guard completo (ver passo 7).

## Ordem sugerida (do barato ao caro — não é estritamente do menor ao maior)

A ressalva importa: `openbot-features-a`, `-b` e `-c` têm o `openbot-rpc` como **dev-dependency**, então `cargo test` neles já compila e linka o rpc e já exercita o dispatcher pelos testes HTTP deles. Ou seja, o primeiro crate de features que você testar paga a compilação do crate pesado — ele não é um degrau barato e isolado, e erro de compilação do rpc pode aparecer já ali. Por isso a ordem abaixo isola antes o `cargo check` do rpc: se ele passar, o que falhar nos features é dos features (ou dos testes), não da compilação básica do rpc.

Pare no primeiro erro e mande o erro de volta — não precisa continuar a lista.
Todos os comandos abaixo rodam a partir de `rust/openbot-headlessd`, salvo onde indicado.

```sh
git fetch origin rust
git checkout 4b9822a   # pin deste handoff (ou registre o commit validado)
cd rust/openbot-headlessd
export RUSTFLAGS="-C link-arg=-fuse-ld=lld"   # igual ao CI; opcional, mas ajuda no link
```

1. Formatação (foi feita à mão, pode falhar — se falhar, rode o segundo comando e siga):

```sh
cargo fmt --all -- --check
cargo fmt --all
```

2. Testes crate a crate, do barato ao caro (com a ressalva acima: os três features já exercitam o rpc via dev-dependency, então o `cargo test -p openbot-rpc` depois deles roda os testes **próprios** do rpc — não é o primeiro contato com ele):

```sh
cargo test -p openbot-core
cargo test -p openbot-queue
cargo test -p openbot-signal
cargo check -p openbot-rpc
cargo test -p openbot-features-a
cargo test -p openbot-features-b
cargo test -p openbot-features-c
cargo test -p openbot-rpc
cargo test -p openbot-headlessd
```

3. Clippy (é o comando do CI e do gate local — release, bins e examples, warning vira erro):

```sh
cargo clippy --release --bins --examples -- -D warnings
```

   Opcional, mais rígido (pega também o código de teste; não é o gate):

```sh
cargo clippy --workspace --all-targets -- -D warnings
```

4. Build release completo (bins e examples, igual ao CI):

```sh
cargo build --release --bins --examples
```

5. Smoke e ACP (precisam do binário release do passo anterior):

```sh
sh crates/openbot-headlessd/tests/smoke.sh
sh crates/openbot-headlessd/tests/acp.sh
```

6. Guard de capabilities (da raiz do repo; troque `<fork>` pelo caminho do seu clone do fork). O self-test roda sozinho; o guard completo precisa dos contratos resolvidos — sem `--protocol` apontando para um diretório de contratos existente (ou com zero rotas de contrato atribuídas), ele **falha alto** em vez de passar no vazio:

```sh
cd ../..
python3 scripts/check-capability-routes.py --self-test
python3 scripts/check-capability-routes.py --rpc rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs --protocol <fork>/packages/contracts/src
```

7. Gate completo local (da raiz do repo), `scripts/verify-headless.sh`. O que ele roda de fato, na ordem: sintaxe dos scripts shell, sintaxe do JS do painel, controller (`status --json`), host mode (rust é o padrão), build release (bins e examples), clippy release `-D warnings`, guard de capabilities, `cargo test --release`, `cargo fmt --check`, smoke, ACP e o e2e remoto offline. Ele **não para no primeiro erro**: acumula as falhas, imprime os segundos de cada passo e termina com `VERIFY PASS` ou `VERIFY FAILED` — exceção: sem o binário release, ele para antes do smoke/ACP/e2e. Os modos, fiéis ao script:

   - **Sem `--fork` e sem `OPENBOT_CONTRACTS`**: o guard completo **não roda** — só o self-test dele, e o passo imprime `SKIP capability routes (no fork)`. Isso não é falha. Com `--fork <fork>` (contratos em `<fork>/packages/contracts/src`) ou com `OPENBOT_CONTRACTS` apontando para os contratos, o guard completo roda.
   - **Bun ausente**: a checagem do painel é pulada (`skip bun não encontrado`), mas os gates do host Bun (abaixo) **falham** sem Bun.
   - **`--fork <fork>` sem `--fast`**: além do guard completo, roda a checagem de overlay aditivo do fork (`check-host-sync.sh --no-fetch`) e os três gates do host Bun (`quality-gates`, `webrtc-bridge-check`, `headless-remote-host-check`).
   - **`--fast`**: pula o e2e remoto **e** os gates do fork (overlay + host Bun), mesmo com `--fork`. O guard completo, porém, continua rodando se houver `--fork` ou `OPENBOT_CONTRACTS`.
   - **`--with-agent`** (opt-in): soma o e2e com provider real.

```sh
scripts/verify-headless.sh --fork <fork>
# ou, sem o fork (guard completo pulado, só o self-test):
scripts/verify-headless.sh
# loop interno:
scripts/verify-headless.sh --fast
```

## Avisos práticos

- `openbot-rpc` é o crate pesado: um único `rustc` dele chegou a ~14 GiB de RSS no runner do GitHub (medição de 2026-12-08; local, 12,7 GiB). No seu PC deve passar, mas feche o resto se faltar RAM.
- Se faltar RAM, as alavancas são: `CARGO_BUILD_JOBS=1` (um crate por vez, igual ao CI) e `CARGO_PROFILE_DEV_DEBUG=0` (menos debug info nos testes). Exemplo: `CARGO_BUILD_JOBS=1 cargo test -p openbot-rpc`.
- Atenção: `scripts/verify-headless.sh` força `CARGO_BUILD_JOBS=$(nproc)` se a variável não estiver setada. Para limitar, sete antes: `CARGO_BUILD_JOBS=1 scripts/verify-headless.sh`.
- Como dito na ordem sugerida: `openbot-features-a`, `-b` e `-c` compilam o `openbot-rpc` como dev-dependency nos testes e já exercitam o dispatcher. O teste deles também paga o custo do rpc. Não é erro, é esperado demorar.
- A primeira compilação demora (baixa e compila todas as dependências). As seguintes reaproveitam o cache em `target/`.

## Binário aarch64 (aparelho)

Comandos iguais aos do job `rust-aarch64` do CI (`.github/workflows/ci.yml`), a partir de `rust/openbot-headlessd`:

```sh
export CARGO_BUILD_JOBS=1
export CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=aarch64-linux-gnu-gcc
export CC_aarch64_unknown_linux_gnu=aarch64-linux-gnu-gcc
export RUSTFLAGS="-C link-arg=-fuse-ld=lld"
cargo build --release --target aarch64-unknown-linux-gnu --bin openbot-headlessd
```

O binário sai em:

```
rust/openbot-headlessd/target/aarch64-unknown-linux-gnu/release/openbot-headlessd
```

Confira com `file` e `sha256sum` nesse caminho, igual ao CI faz no resumo do job.
Nota: esse build é `gnu` (linkado com a glibc do cross gcc). O README do crate fala de um binário `musl` estático de release antiga — não é o que o CI atual produz.

## Se falhar, o que mandar de volta

Sem resumir o erro. Mande:

1. O comando exato que você rodou.
2. O erro exato e completo do rustc/clippy/teste: arquivo, linha e mensagem, com o bloco inteiro (não só a primeira linha).
3. Em qual crate parou.

Se forem muitos erros, mande a saída inteira num arquivo ou cole tudo — erro resumido não dá para corrigir sem compilar aqui.

## O que NÃO fazer

- Não abrir PR da branch `rust` para a branch padrão sem decisão sua registrada — isso é decisão do dono, não passo deste handoff.
- Não deployar no aparelho por esta via. Compilar aqui é só validar; o deploy no aparelho é seu, pelo fluxo normal (artefato do CI).
