# Upstream #13808 — reply draft and measurement plan

Status: **draft, not posted**. The measurements in the "Tests" section are
pending (next session) — no number below is invented.

## What happened

- `#13807` (issue, author **Deivisan**): do not load the desktop UI renderer
  when the host runs as a server.
- `#13808` (PR, author **Deivisan**, draft): the language-rewrite branch plus
  `packages/server-headless`. The branch is not based on upstream `main`, so
  the PR shows **9,852 files / +1,795,759 lines** — unreviewable as a PR.
- `#24120` (PR, author **NorbertBodziony**, **merged 2026-12-05**, 10 files,
  +22/−3): the core change of #13808, with
  `Co-authored-by: Deivisan <153784551+Deivisan@users.noreply.github.com>` and a
  changelog fragment. This is already upstream.
- Maintainer comment on #13808: thanked the measurements, explained the four
  adjustments made in #24120, refused the `packages/server-headless` part
  **as it is** (second host runtime, Electron stub, dependencies outside the
  catalog), asked for a **focused design issue** with memory numbers compared
  to the small change, and flagged the inconsistency: changelog says ~350 MB /
  11% CPU, PR body says 212 MB / ~1% CPU.

## Reply draft (EN, ready to paste)

> Thanks Norbert — this is exactly the review I was hoping for, and #24120 is
> the right shape. The credit means a lot.
>
> You're right on every point. I'll keep `packages/server-headless` out of
> #13808 and open a focused design issue with the architecture and a
> reproducible comparison against the small change. The 1.8M-line diff was my
> mistake (the branch was not based on upstream `main`); I won't repeat that.
>
> On the numbers: 350 MB / 11% was a peak reading of the full Electron tree
> (main + renderer + GPU) during startup/agent work, while 212 MB / ~1% was a
> host-only idle median. Mixing those was on me. I'm re-measuring both on this
> device, same workload, and will publish the methodology, median/p95 and
> exactly what is included. My rewrite is deliberately device-specific: this
> phone is the target, and I was trying to avoid paying for a full Electron
> renderer tree (nine Electron processes showed up here in my earlier run) on a
> host with no screen. Whether that is worth a second runtime is exactly the
> decision I want to bring to the issue with data, not opinion.
>
> I'll correct the issue/PR text and the changelog once the re-measurement is
> in, and link #24120. Thanks again for taking the core change.

## PT-BR (para revisão)

> Obrigado, Norbert — era exatamente esse tipo de review que eu queria, e o
> #24120 está no formato certo. O crédito significa muito.
>
> Você está certo em todos os pontos. Vou manter o `packages/server-headless`
> fora do #13808 e abrir uma issue de design focada, com a arquitetura e uma
> comparação reproduzível contra a mudança pequena. O diff de 1,8M de linhas
> foi erro meu (o branch não estava baseado no `main` do upstream); não vou
> repetir.
>
> Sobre os números: 350 MB / 11% foi leitura de **pico** da árvore Electron
> inteira (main + renderer + GPU) durante startup/trabalho do agente, enquanto
> 212 MB / ~1% foi mediana de **host ocioso**. Misturar os dois foi erro meu.
> Estou re-medindo os dois neste aparelho, mesma carga, e vou publicar a
> metodologia, mediana/p95 e exatamente o que entra. Minha reescrita é
> deliberadamente específica para este dispositivo: o alvo é este celular, e eu
> estava tentando não pagar por uma árvore Electron inteira (nove processos
> Electron apareceram aqui na medição anterior) num host sem tela. Se isso vale
> um segundo runtime é exatamente a decisão que quero levar para a issue com
> dados, não com opinião.
>
> Vou corrigir o texto da issue/PR e o changelog quando a re-medição estiver
> pronta, e linkar o #24120. Obrigado de novo por pegar a mudança central.

## What to correct, in order

1. **#13807** — comment linking #24120 (core change shipped) and either close it
   as completed or retitle it so the remaining discussion is explicitly the
   runtime, not the renderer. Do not leave the old numbers there.
2. **#13808** — do not push the mega branch. Comment with the split plan
   (design issue first; small PRs based on upstream `main`; runtime as an
   opt-in package only if approved). Keep it open as a draft or close it in
   favor of the issue — decide after the design issue exists.
3. **New issue** — design + measurements + cost/benefit of a second runtime vs
   the #24120 small change, with the `approved` label request per
   `CONTRIBUTING.md`.
4. **Changelog/PR body** — only after the re-measurement: replace 350/212 MB
   and 11/1% with one methodology and clearly labelled numbers.

## Measurement plan (execute next session)

Device: POCO X7 Pro (Dimensity 8400-Ultra, 12 GB), Arch Linux ARM chroot,
Android 16/HyperOS. One host per `control.sock` — never two at once.

| Host | Source / version | Idle PSS | Idle CPU | Turn peak PSS | Turn CPU time | Processes | Notes |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Electron (newest upstream `main`, server mode) | `OPENBOT_SERVER=1`; main + renderer + GPU + utility | — | — | — | — | — | also measure pre-#24120 (renderer loaded) for the delta |
| Bun (`packages/server-headless`) | fork pin | — | — | — | — | — | |
| Go (`openbot-go-hostd`) | 0.3 | — | — | — | — | — | |
| Rust (`openbot-headlessd`) | 0.0.5 (aa4fcd7) | — | — | — | — | — | production host |

Method:

- **PSS** from `/proc/<pid>/smaps_rollup` summed over the host process tree;
  **RSS** as a secondary. Record process count and the full tree.
- **CPU** as CPU-time delta from `/proc/<pid>/stat` over a fixed 60 s window
  (not instantaneous %; the phone governor makes % noisy). Report one simple
  turn separately (wall time, CPU time, peak PSS).
- **Three runs per host**, report median and p95; cold start (control socket
  ready) measured once per run.
- **Isolation**: scratch copy of `openbot.db` per host; Signal publish off for
  the runtime comparison (`OPENBOT_HEADLESS_PUBLISH`/`SIGNAL=0`), then one
  "connected" pass for the production Rust host (Signal/WebRTC included) and,
  if possible, for Bun/Go.
- **Agent child**: measure the OpenCode ACP child separately and state whether
  each number includes it. The host-only delta is the architecture number; the
  agent is common to all hosts.
- **Electron**: newest upstream build, server mode; Xvfb/`--no-sandbox` if the
  chroot has no display. Measure main + renderer + GPU + utility. Reproduce
  the "renderer loaded vs not" delta with #24120 reverted/applied if feasible.
- **Environment**: same charger state, same background apps, note temperature;
  keep the screen off; no app connected during the runtime pass.
- **Artifacts**: keep raw `smaps_rollup`, `/proc/stat` deltas and the exact
  commands under `/root/openbot-0.0.5/measure-<date>/`; publish the method, not
  just the totals.

## Tests checklist (next session)

- [ ] Inventory hosts and versions; record the exact commit/binary hashes.
- [ ] Electron newest server-mode: idle, connected, one turn; pre/post #24120.
- [ ] Bun host: same.
- [ ] Go host: same.
- [ ] Rust host: same; compare with the production numbers already recorded
      (14–16 MB PSS idle, 9.5 MiB in the 2026-12-12 session).
- [ ] Fill the table, compute medians/p95, reconcile 350/212 MB and 11/1% CPU.
- [ ] Write the design issue with the table and the cost/benefit.
- [ ] Correct #13807/#13808/changelog; post the reply; ask for `approved`.
