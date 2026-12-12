# Releases — o que entra, o que prova e o que se testa no aparelho

Três artefatos, três ciclos. Nenhum release sai sem log de gate; "PASS" sem saída
colada não conta.

| Artefato | Onde vive | Versão | Quem consome |
|---|---|---|---|
| **Módulo KSU** (controller bash + painel + watchdog) | este repo, `module/` | `module/module.prop` | Android (KSU) |
| **Host Rust** | este repo, `rust/openbot-headlessd` | `Cargo.toml` + `OPENBOT_HEADLESS_VERSION` | painel, `openbotctl`, CLI |
| **Host Bun** (headless, WebRTC/team API) | fork `Deivisan/openbot`, `packages/server-headless` | `OPENBOT_HEADLESS_VERSION` + `appVersion` no `main.ts` | app Android, desktop |

## 1. Regras de versão

1. **Uma constante por artefato.** `OPENBOT_HEADLESS_VERSION` não pode divergir do
   `appVersion` dentro do mesmo host (o app lê `OpenBot-App-Version`).
2. **O status diz quem respondeu.** `/v1/status` carrega `version` e, no Rust,
   `host_impl=rust`. O painel mostra a versão; suporte não depende de adivinhar.
3. **Versão do agente é runtime, não documentação.** `opencode` efetivo entra no status
   (`agent_version`), porque o host escolhe a build mais nova sozinho.
4. **Sem tag sem gate.** Tag só depois de todos os gates PC verdes e do relatório do
   aparelho anexado ao release.
5. **Nenhum release é de um host só.** `scripts/verify-headless.sh --fork <worktree>`
   roda os gates dos dois; as versões de ambos sobem juntas, e a troca
   (`openbot-host-mode rust|bun`) tem que funcionar no aparelho com o mesmo módulo.

## 2. Gates de PC (obrigatórios, sem LLM, sem rede)

Um comando roda tudo:

```sh
scripts/verify-headless.sh --fork /caminho/do/worktree-0850
```

Ele executa a tabela abaixo (shell, painel, controller, Rust e, com `--fork`, os gates
do host Bun). `--with-agent` é opt-in e usa provider real — não faz parte do gate.

| Gate | Comando | Cobre |
|---|---|---|
| Bash | `bash -n bun/openbot-headless module/bin/*` | sintaxe do controller/ctl |
| Controller | `bash bun/openbot-headless status --json` + cache/stale | contrato do status |
| Painel | JS parse + contrato de campos | não quebra a UI |
| Rust smoke | `sh rust/openbot-headlessd/tests/smoke.sh` | socket, pidfile, logs, SIGTERM |
| Rust ACP | `sh rust/openbot-headlessd/tests/acp.sh` | agente→cliente, filtro de chunk |
| Bun gates | `bun packages/server-headless/scripts/quality-gates.ts` | 12 gates do host Bun |
| Build do host Bun | `bun build packages/server-headless/src/main.ts` | imports resolvem após sync com upstream |

Proibido no gate de PC: `e2e-agent.sh` (precisa de provider), qualquer teste que use a
conta real, qualquer coisa que dependa da rede do aparelho.

## 3. Gates de dispositivo (Android ARM, sem LLM)

Detalhe e comandos: [`test-gates/01-device-inventory.md`](test-gates/01-device-inventory.md).
O mínimo que fecha um release:

| Gate | Prova |
|---|---|
| Boot | após reboot, um host, um watchdog, `start rc=0` |
| Start/stop/restart | idempotentes, mesmo pid / pid novo, `manual-stop` pegajoso |
| Watchdog | `SIGKILL` → respawn dentro de 90 s, sem `opencode` órfão |
| Chroot fora | `status` responde (`chroot=down`), não trava |
| Carga | `status` responde com host travado e devolve `stale=1` |
| Recursos | RSS/threads/fds estáveis por 3 min; comparar com `docs/measured.md` |
| Rede (só host Bun) | Wi-Fi↔dados sem restart; `remote_signal`/`remote_peers` voltam |

Testes destrutivos rodam preferencialmente em **instância de teste** (`OPENBOT_HEADLESS_ENTRY`,
`OPENBOT_MODULE_STATE`, runtime/userData separados) ou em aparelho reserva — mas produção
**pode executar** com ordem do dono (decisão de 2026-12-12): deploy, restart, troca de
host e envio de mensagens pelo app oficial estão autorizados, com backup antes e
`status` conferido depois. Produção não é read-only.

## 4. Fluxo de um release

1. `git status` limpo; branch do release registrada explicitamente (hoje o trabalho do host Rust é a branch `rust` — o repo tem várias branches, não uma só) e `headless-server-mode-0850` (fork).
2. Rodar a tabela §2 inteira e colar a saída no PR/commit do release.
3. Subir a versão nos pontos do §1, rodar `CHANGELOG` com **dados medidos** e a lista
   **"o que mudou para quem usa"**.
4. Tag + push. Release notes com: gates verdes, números (RSS, latência, turnos),
   limitações conhecidas e o roteiro do §3 para quem for testar no aparelho.
5. Se um gate falhar, o release não existe — corrige ou rebaixa o escopo.

## 5. Estado atual (2026-12-12; o bloco de 2026-12-07 abaixo é histórico)

- Versão de referência: **0.0.5** (workspace Cargo, todos os crates,
  `module/module.prop` e o bundle AArch64 local). Artefatos binários
  **publicados** ainda 0.0.4; nenhum release/tag das rodadas 2–3 / fases de
  correção foi feito. O bundle local está pronto em
  `~/Downloads/OpenBot-Server-0.0.5-arm64-local/` com `SHA256SUMS`.
- Hosts: Rust (branch `rust`, referência), Bun (fork pinado,
  referência/rollback), Go (branch `go` divergente, pausado em 2026-12-09,
  sem merge/decisão registrada — não entra em release).
- Gates de PC: a revisão local de 2026-12-12 rodou **723 testes release**,
  Clippy `-D warnings`, e2e remoto **463 extras** e smoke + ACP AArch64
  musl/GNU sob QEMU — todos verdes no PC do dono. O GitHub Actions remoto não
  foi reexecutado; nenhum gate remoto é afirmado verde.
- O binário AArch64 final já rodou **no celular** em runtime isolado
  (4.836 KiB PSS, 10 threads, 10 fds), com o host Go ativo intacto. Ainda
  faltam app oficial, rádio, Doze e reboot.
- Watchdog: no snapshot do DeiviCel **não há processo watchdog** e
  `watchdog.pid` está vazio; o gate §3 exige iniciá-lo/validá-lo ou registrar
  a falha. O módulo instalado é 0.1/10; o ZIP 0.0.5 (versionCode 5) não deve
  ser instalado.
- Capabilities anunciadas: **135** (guard PASS 135/248). **38** rotas de
  contrato da `v0.88.0` (41 do `main`) não têm braço Rust; todas ficam
  desanunciadas.
- **Única validação pendente: o aparelho.** Procedimento, hashes e prompt
  único em [`android-astra-handoff.md`](android-astra-handoff.md). Sem o
  relatório do aparelho, a regra §1.4 continua impedindo a tag.

Histórico (2026-12-07):

- Host Bun: sincronizado com `upstream/main` (94 commits desde v0.85.0), 12/12 gates então.
- Host Rust: testes de contrato e ACP automáticos; falta o harness de dispositivo.
- Módulo: painel não regride mais para "Desligado" sem prova; `openbotctl` reconhece o
  host Rust no fallback sem chroot.
- Pendente para o primeiro release "bom de verdade": P0 da ponte WebRTC (issue #9),
  `events.jsonl` + status tipado no `openbotctl` (issue #7) e o harness de dispositivo.
