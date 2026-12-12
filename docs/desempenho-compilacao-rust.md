# Desempenho desta compilação Rust no Arch

**Para o agente OpenCode que já está compilando o OpenBot-Server.** Esta nota não é um pedido de iniciar outro Cargo nem de editar o Rust agora. Avalie as hipóteses, preserve o trabalho atual e diga o que dá para medir depois desta rodada. O checkout local da branch `rust` e o worktree da sessão partem de `3896a71`; o worktree tem alterações locais. Não troque de checkout nem use outro commit só porque o handoff antigo cita outro pin.

## O que foi observado

- Comando em foco: `cargo check --locked --manifest-path rust/openbot-headlessd/Cargo.toml -p openbot-rpc -j 14`. Toolchain observada: Rust 1.100.1. O Arch tem 16 CPUs lógicas e cerca de 30 GiB de RAM.
- No trecho quente, um `rustc --crate-name openbot_rpc` usava uma CPU lógica inteira. `-j14` permite até 14 jobs independentes, mas não transforma um crate em 14 jobs. A meta é reduzir tempo total sem OOM, não atingir 100% no gráfico.
- A tentativa anterior foi morta pelo OOM killer com cerca de **21,4 GiB de RAM anônima residente** no `rustc`. É um valor observado antes da morte, não o pico máximo possível.
- Às 15h31 de 11/12/2026, a tentativa atual tinha **29 min** sem resultado final. O `rustc` tinha **4,2 GiB residentes, 14,0 GiB de máximo residente observado (VmHWM) e 15,1 GiB no swap (VmSwap)**. O swap total estava cheio. A queda de RSS é compatível com páginas movidas para swap; **não indica, sozinha, fase final**. Não some VmHWM e VmSwap como se tivessem sido medidos no mesmo instante. O ajuste de prioridade do OOM protege o compilador, mas não cria memória e pode transferir o risco para outros processos.
- Não temos média de execuções comparáveis concluídas. `cargo check` não gera binário: sucesso no check não equivale a build, testes ou release ARM64.

## Hipótese de código a validar

`openbot-rpc` tem cerca de **10 mil linhas de produção** em 15 arquivos Rust no total, incluindo os arquivos de teste na contagem de arquivos. `rpc.rs::dispatch_http` chama `dispatch_part1` a `dispatch_part4` em sequência. São quatro funções `async` de 856 a 1.237 linhas; os arquivos têm, juntos, 461 linhas contendo `.await`. A checagem dos estados assíncronos grandes é uma hipótese de gargalo, não um diagnóstico de fase interna do compilador. Os arquivos já são separados; continuam sendo uma única unidade de compilação.

## Ordem de trabalho sugerida, depois que este check encerrar

1. **Estabeleça a referência.** Use o mesmo commit/diff, toolchain, target, flags, limite de jobs e condição de cache; registre esses dados, além de saída, tempo, pico de RAM e pressão de memória. Não compare check incremental com build release a frio e não limpe os caches existentes. Não lance dois Cargos pesados juntos. Se houver OOM, separe-o de timeout e de erro Rust pelo código de saída e pelo log do kernel.
2. **Teste a menor refatoração útil.** Pilote em `crates/openbot-rpc/src/rpc/dispatch_part4.rs`: extraia alguns braços assíncronos grandes para handlers nomeados, deixando o `match` só despachar. Preserve ordem e precedência das rotas, autenticação, respostas, eventos e efeitos colaterais. Não adicione boxing global por palpite. Compare o mesmo check antes/depois e rode o conjunto de testes de contrato relevante, inclusive paridade com Bun quando aplicável.
3. **Se o gargalo permanecer, avalie limites de crate.** Use os crates de features existentes quando fizer sentido e mantenha o RPC como camada de adaptação. Grupos independentes (por exemplo, anexos e conversas) podem depender de contratos comuns sem depender uns dos outros. Evite ciclos, inclusive as dev-dependencies dos crates de features que já puxam RPC nos testes. Só proponha um crate novo se o grafo ou a invalidação incremental realmente melhorarem.
4. **Aproveite as CPUs quando houver trabalho independente.** Mantenha `-j14` como teto, não como requisito. Num teste controlado posterior, compare o teto atual com um valor menor se os jobs simultâneos aumentarem a pressão de memória. Melhorar o tempo do crate crítico vale mais do que encher todas as CPUs numa fase que já satura RAM. Linker e LTO são assunto da build, não a primeira alavanca pra este check.

### Medição sugerida para a próxima execução aprovada

A partir da raiz do checkout, sem outro Cargo pesado rodando:

```sh
cargo check --locked --manifest-path rust/openbot-headlessd/Cargo.toml -p openbot-rpc -j 14 --timings
```

Guarde o relatório em `target/cargo-timings/`; se não houver resultado terminal, reporte como inconclusivo. Para RAM, compare `memory.peak` do grupo exclusivo do job (se disponível), ou registre `VmHWM` do `rustc` antes que saia; não misture métricas de grupo com métricas de processo. Registre também swap/pressão e eventuais OOMs. Consulte o [Cargo Book](https://doc.rust-lang.org/stable/cargo/commands/cargo-check.html) e o [handoff local](compile-handoff.md), mantendo o checkout e o diff atuais.

**O que eu quero do agente:** dizer se a extração em `dispatch_part4` faz sentido neste diff, apontar os primeiros handlers candidatos e separar hipótese, métrica observada e resultado verificado. Não fazer push nem mudar configuração do sistema com base nesta nota.
