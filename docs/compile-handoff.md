# Handoff de compilação — OpenBot-Server, branch `rust`

## Contexto

O código da branch `rust` foi escrito sem compilar na nuvem (a VM e o runner são fracos demais para o crate maior).
Você compila no seu PC, que é rápido, e valida se está tudo verde.
Se algo falhar, você manda o erro de volta (ver "Se falhar" no fim) e a correção é escrita aqui.

## Pré-requisitos

- Rust stable com clippy e rustfmt:

```sh
rustup toolchain install stable
rustup component add clippy rustfmt
```

- Linker `lld` (usa menos memória no link grande; é o que o CI usa):
  - Arch: `sudo pacman -S lld`
  - Debian/Ubuntu: `sudo apt-get install -y lld`
- Python 3 (para o guard de capabilities e o gate completo).
- Bun (opcional: o gate usa para checar o painel e, com `--fork`, os gates do host Bun; sem ele essas partes são puladas/falham).
- Só para o binário do aparelho (aarch64): target + gcc cross:

```sh
rustup target add aarch64-unknown-linux-gnu
# Arch: pacote aarch64-linux-gnu-gcc (AUR) | Debian/Ubuntu: sudo apt-get install -y gcc-aarch64-linux-gnu
```

- Só para o guard de capabilities: um clone do fork `Deivisan/openbot` (branch `headless-server-mode-0850`), porque os contratos ficam lá, em `packages/contracts/src`.

## Ordem sugerida (do menor ao maior)

Pare no primeiro erro e mande o erro de volta — não precisa continuar a lista.
Todos os comandos abaixo rodam a partir de `rust/openbot-headlessd`, salvo onde indicado.

```sh
git checkout rust
git pull
cd rust/openbot-headlessd
export RUSTFLAGS="-C link-arg=-fuse-ld=lld"   # igual ao CI; opcional, mas ajuda no link
```

1. Formatação (foi feita à mão, pode falhar — se falhar, rode o segundo comando e siga):

```sh
cargo fmt --all -- --check
cargo fmt --all
```

2. Testes crate a crate, do menor ao maior:

```sh
cargo test -p openbot-core
cargo test -p openbot-queue
cargo test -p openbot-signal
cargo test -p openbot-features-a
cargo test -p openbot-features-b
cargo test -p openbot-features-c
cargo check -p openbot-rpc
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

6. Guard de capabilities (da raiz do repo; troque `<fork>` pelo caminho do seu clone do fork):

```sh
cd ../..
python3 scripts/check-capability-routes.py --self-test
python3 scripts/check-capability-routes.py --rpc rust/openbot-headlessd/crates/openbot-rpc/src/rpc.rs --protocol <fork>/packages/contracts/src
```

7. Gate completo local (da raiz do repo). Ele roda tudo de uma vez: sintaxe dos scripts, painel, controller, build release, clippy, guard, `cargo test --release`, fmt, smoke, ACP e o e2e remoto offline. Com `--fork`, roda também os gates do host Bun. Com `--fast`, pula o e2e remoto.

```sh
scripts/verify-headless.sh --fork <fork>
# ou, sem o fork:
scripts/verify-headless.sh
```

## Avisos práticos

- `openbot-rpc` é o crate pesado: um único `rustc` dele chegou a ~14 GiB de RSS no runner do GitHub (medição de 2026-12-08; local, 12,7 GiB). No seu PC deve passar, mas feche o resto se faltar RAM.
- Se faltar RAM, as alavancas são: `CARGO_BUILD_JOBS=1` (um crate por vez, igual ao CI) e `CARGO_PROFILE_DEV_DEBUG=0` (menos debug info nos testes). Exemplo: `CARGO_BUILD_JOBS=1 cargo test -p openbot-rpc`.
- Atenção: `scripts/verify-headless.sh` força `CARGO_BUILD_JOBS=$(nproc)` se a variável não estiver setada. Para limitar, sete antes: `CARGO_BUILD_JOBS=1 scripts/verify-headless.sh`.
- `openbot-features-a`, `-b` e `-c` compilam o `openbot-rpc` como dev-dependency nos testes. Ou seja: o teste deles também paga o custo do rpc. Não é erro, é esperado demorar.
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
