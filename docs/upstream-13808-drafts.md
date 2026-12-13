# #13807 / #13808 — rascunhos de correção (não postados)

Status: **posted** on 2026-12-13 (owner-authorized): issue
<https://github.com/nightly-labs/openbot/issues/30269>, comment on #13807
(<https://github.com/nightly-labs/openbot/issues/13807#issuecomment-7673739963>),
comment on #13808 and the PR closed as superseded
(<https://github.com/nightly-labs/openbot/pull/13808#issuecomment-7673740482>).
**#13807 was closed as completed**; **#30269 is open** (awaiting `approved`);
the reply comment on #13808 was edited to the past tense with #30269 and the
corrected numbers. The number-correction texts below are now reflected in
#30269; the changelog entry for #24120 is qualitative and needs no change.

Contexto: o comentário-resposta do #13808 foi postado em 2026-12-13
(<https://github.com/nightly-labs/openbot/pull/13808#issuecomment-7663239629>) e
depois editado para o tom de concluído, com #30269 e os números corrigidos.
Não republicar. A issue de design foi postada como #30269; o #13808 foi
fechado como superseded e o #13807 foi fechado como **completed**.

## 1. Comentário para #13807 (issue — renderer em host de servidor)

EN, pronto para colar:

> This landed upstream as #24120 (merged 2026-12-05, `Co-authored-by: Deivisan`),
> so the renderer part of this issue is done: a server no longer loads the
> desktop UI renderer into the hidden window. I re-measured it on the target
> phone with the same 0.88.0 bundle, same database copy: renderer loaded
> 773.6 MiB PSS / 7 processes vs renderer skipped 537.5 MiB / 6 processes —
> ~236 MiB and one process saved. The CPU delta did not reproduce at idle in
> my scratch state (~14% of one core in both variants, dominated by the
> Electron main process); the saving is memory, as #24120 says.
>
> I propose closing this as completed. The remaining question — whether a
> screenless host should run Electron at all — is a runtime decision, not a
> renderer one; I am opening a separate design issue for it as an opt-in
> package, and I will link it here. (The old "350 MB / 11% CPU" wording mixed
> an absolute stock reading with the 212 MB / ~1% delta; the corrected
> numbers and method are in the design issue.)

PT-BR (para revisão do dono): o mesmo texto, em resumo — o #24120 já entregou a
parte do renderer; propomos fechar o #13807 como concluído; a discussão de
runtime continua na issue de design (opt-in); os números antigos foram
separados (350 MB absoluto ≠ 212 MB de delta; 11% absoluto ≠ ~1% de delta).

## 2. Comentário para #13808 (PR — branch de rewrite)

EN, pronto para colar **somente depois que a issue de design existir** (trocar
`#<issue>` pelo número):

> Split plan, as promised: the core change of this PR is already upstream as
> #24120 (merged 2026-12-05) and stays there. The rest is not going to be
> merged as a branch: the 9,852-file / +1.79M-line diff comes from a branch
> that is not based on `main`, which was my mistake.
>
> The runtime is now proposed separately as an **opt-in package**, not a
> mainline replacement: #<issue> has the architecture, the measured
> cost/benefit against #24120, the dependency policy and the maintenance
> proposal. This runtime is my personal port of the host to Rust (with Bun/Go
> variants), built for this phone's RAM/CPU/battery; the measurements ran with
> several agents of mine in parallel on the device. Any future code would be
> small PRs based on `main`; no more pushes to this branch.
>
> Once #<issue> is open I will close this PR as superseded, unless you prefer
> to keep it open as a draft. On the numbers: 212 MB / ~1% was the renderer
> delta at 0.74→0.75 (RSS self-monitor, `/proc` CPU over 150 s); ~350 MB was
> the absolute post-patch tree, and 11% was an absolute stock reading — three
> different measurements, now separated with one method in the issue.

PT-BR: plano de split; #24120 fica; branch não será mergeada; runtime vira
pacote opt-in na issue #<issue>; fechar este PR como superseded depois que a
issue existir; números antigos separados por medição.

## 2b. Resumo PT-BR para o seu texto humano

Pontos para usar (e não inventar além disto):

- **Criação pessoal**: o runtime é um porte/adaptação **seu** do host para
  Rust (com variantes Bun e Go no caminho), feito para este aparelho. Não é
  um rewrite genérico nem uma proposta de substituir o Electron por padrão.
- **Objetivo**: máximo desempenho com o menor consumo de RAM e de CPU — e CPU
  aqui é a proxy de bateria e calor. O alvo é um celular que também é servidor.
- **Coleta real**: as medições foram feitas no seu celular de uso, com vários
  agentes rodando em paralelo e o repositório sendo atualizado durante a
  campanha; um host por vez, métricas por processo. O agente é o real (OpenCode
  Rodin, `opencode v2.4.6`), não um fake.
- **Números**: Electron 0.88.0 server mode ~537,5 MiB PSS / 6 processos /
  ~14,4% de um core / 9,1 s de cold start, mesmo com o #24120 (renderer
  pulado). Rust 6,6 MiB / 1 processo / 0,02% / 0,23 s. Go 35,3 MiB / 0,03% /
  1,9 s. Bun 660,6 MiB de árvore / 3 processos / 1,9% / 5,8 s.
- **#24120**: vale manter — é pequeno, já está mergeado e economiza
  ~236 MiB PSS no 0.88.0 (ou ~212 MB no 0.75.0). Ele **não** transforma o
  Electron em host pequeno, e o delta de CPU não reproduziu no idle.
- **Números antigos**: 212 MB / ~1% era **delta** do renderer (0.74→0.75);
  ~350 MB era o **absoluto** pós-patch; 11% era leitura absoluta do host stock.
  Não misturar.
- **Pedido**: issue de design com label `approved` para o runtime como pacote
  **opt-in**; de preferência com o teste de conformidade de protocolo no
  mainline. Não pedir merge do branch de 1,8M de linhas.
- **Bateria**: não medimos mAh por host; a comparação de CPU é a proxy. Pode
  dizer que 14,4% de um core ocioso vs 0,02% é a diferença que aparece em calor
  e consumo ao longo do dia, sem prometer número de bateria.
- **O que evitar**: dizer que o Rust "substitui" o Electron; dizer que o #24120
  resolve o custo de servidor; dizer que os números antigos eram todos da mesma
  medição; prometer paridade de 100% das rotas sem o teste de conformidade.

## 3. Correção de números (changelog / corpo do PR / docs do fork)

O que os números mediam (detalhe em
[`upstream-13808-measurements.md`](upstream-13808-measurements.md)):

- **212 MB** = delta de memória do renderer (app tree p50 571 → 359 MB, 0.74.0
  → 0.75.0, monitor de RSS do próprio app, 2026-11-21).
- **~1%** = delta de CPU do mesmo patch (`/proc/<pid>/stat` em 150 s).
- **~350 MB** = valor **absoluto** da árvore depois do patch (p50 359 MB,
  arredondado) — não é a economia.
- **11%** = leitura **absoluta** do host stock, sem janela/método registrados —
  não é o custo do renderer; o delta medido foi ~1%.

Medição nova (0.88.0, mesmo aparelho, PSS externo): renderer carregado
773.6 MiB vs skip 537.5 MiB → **~236 MiB** e 1 processo; CPU de ambos ~13–15,5%
de um core ocioso. Ou seja: a economia de memória reproduz (e cresceu com a
versão); o delta de CPU não reproduz no estado ocioso/oculto; "350 MB de
economia" nunca foi o que o número dizia.

### 3a. Cabeçalho do `openbot-gui-less` (script do aparelho, `/usr/local/bin`)

Trocar o trecho "~11% de CPU e ~350 MB de RAM no rodin" por algo como:

> ... em modo servidor ele ainda carrega o renderer do UI React numa janela
> invisível. Medido no rodin em 2026-11-21 (0.74→0.75): a árvore p50 cai
> 571 → 359 MB (**delta ~212 MB, −37%**) e o processador economiza **~1% de um
> core**; o patcher evita o renderer, não o processo principal do Electron.
> Re-medido em 2026-12-13 no 0.88.0: 773.6 → 537.5 MiB PSS (~236 MiB) e 1
> processo; CPU ociosa ~13–15,5% em ambos. Ver
> `docs/upstream-13808-measurements.md`.

### 3b. `docs/headless-bun-module-roadmap.md` (fork), linha ~32

Manter o delta e rotular o CPU como delta:

> - Renderer patch on the same host: app tree p50 571 MB → 359 MB
>   (**−212 MB, −37%**); window renderer 232 → 73 MB; one Chromium process
>   less. CPU delta small at idle (**~1% of one core**, `/proc` deltas over
>   150 s); the win is memory. PR #13808 / issue #13807 / merged as #24120.

### 3c. Corpo do PR #13808 (se o dono quiser editar)

Substituir qualquer frase com "350 MB" ou "11%" por:

> Memory: the renderer patch (merged as #24120) saves ~212 MB of app-tree RSS
> at p50 on 0.75.0 (571 → 359 MB, −37%), or ~236 MiB PSS on 0.88.0
> (773.6 → 537.5 MiB). CPU: the measured delta is ~1% of one core at idle; the
> ~11% figure was an absolute stock reading, not the renderer cost. Full
> method and raw values: `docs/upstream-13808-measurements.md`.

### 3d. Changelog upstream do #24120

O fragmento mergeado é qualitativo ("uses less memory and less processor
time") — não cita número, então **não precisa de correção**. Se quiserem um
número no release note, usar: "saves about 212 MB of app-tree RSS at p50
(0.75.0, renderer loaded vs skipped)". Não usar 350 MB como economia.

## 4. Estado final da postagem (2026-12-13)

1. ✅ Issue de design publicada e **aberta**: #30269
   (<https://github.com/nightly-labs/openbot/issues/30269>); o label `approved`
   é decisão do maintainer. O corpo inclui a reconciliação 350/212 MB e 11/1%
   e linka #13807/#13808. A primeira tentativa (#30266) foi fechada pelo bot
   de política por não usar o formulário; a #30269 usa e passou (workflow
   `success`).
2. ✅ #13807 comentado com o link e **fechado como completed**
   (<https://github.com/nightly-labs/openbot/issues/13807#issuecomment-7673739963>).
3. ✅ #13808 comentado com o plano de split e **fechado como superseded**
   (<https://github.com/nightly-labs/openbot/pull/13808#issuecomment-7673740482>).
4. ✅ O comentário-resposta de 2026-12-13 no #13808 foi **editado**: passou para
   o tom de concluído, cita #30269 e traz a reconciliação correta dos números
   (212 MB/~1% = delta; ~350 MB = absoluto; 11% = leitura absoluta do stock).
5. ⏳ Se o maintainer pedir, publicar o doc de medições (gist/comentário); o
   corpo da #30269 já é autossuficiente.
6. ✅ Não republicar o comentário antigo; a edição acima é a correção única.
   O changelog do #24120 é qualitativo e não precisa de mudança.
