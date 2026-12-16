# OpenBot-Server: revisão estática de Go, Rust e Bun

Data: 2026-12-16. Documento de engenharia; não é certificação de release nem resultado de testes em aparelho.

## Bases

- [Go `09cd6d2`](https://github.com/Deivisan/OpenBot-Server/tree/09cd6d2bbc8c21ca9fc3f44a1f9177faafc7bcf1): host Go, filas, rotinas, persistência, transporte e controle.
- [Rust `0a2374f`](https://github.com/Deivisan/OpenBot-Server/tree/0a2374f35799510dfebf799a7e0b6b4b835a047f): daemon Rust, contratos, persistência, painel, distribuição e CI.
- [Bun `9c09d2a`](https://github.com/Deivisan/OpenBot-Server/tree/9c09d2a98519c1365d43f956daeef27ec7f9afd7): controlador, painel, inicialização e distribuição. O núcleo TypeScript é uma dependência em outro repositório: não foi auditado aqui.

## Fila de melhorias

| Prioridade | Componente | Critério de aceite proposto |
|---|---|---|
| 1 | Evidência de compilação Rust | Separar check pulado de aprovado. A [execução deste HEAD](https://github.com/Deivisan/OpenBot-Server/actions/runs/49051850602) passou estrutura, mas não jobs Rust. A [execução relevante anterior](https://github.com/Deivisan/OpenBot-Server/actions/runs/49051525478) parou na preparação; corrigir a entrada de toolchain e validar a referência completa dos contratos. |
| 1 | Estado efetivo do agente (Go/Rust) | Distinguir configuração solicitada, pendente e confirmada. Mostrar indisponibilidade explicitamente e preservar a escolha após reconexão. |
| 1 | Fila e rotinas (Go/Rust) | Garantir que edição, ordenação e cancelamento confirmados sejam refletidos na execução. Um teste com executor simulado deve demonstrar idempotência, recuperação e distinção entre descarte e adiamento. |
| 1 | Prontidão e feedback (Bun/módulo) | Separar processo rodando, controle respondendo e versão efetiva; só informar sucesso de atualização ou reinício quando a operação tiver um resultado correlacionado. |
| 2 | Operação e instalação (Bun/módulo) | Instalação reproduzível com versão explícita, modo efetivo verificável pelas duas raízes e rollback com saúde confirmada. |
| 2 | Desempenho (Go/Rust/Bun) | Isolar transferência e telemetria antes de otimizar; medir volume, concorrência, RSS/PSS e latência em ambiente descartável. Não usar o banco de produção como fixture. |
| 2 | Interface | Diferenciar indisponível de desligado, cache de leitura atual, e resultados aguardando de concluídos. Manter acessibilidade e evitar poluir o painel com atualizações redundantes. |

## Limites e próximos passos

Três análises estáticas, com inventário inicial e leitura dirigida dos fluxos de maior impacto. Não foi revisão linha a linha de todos os arquivos. Não foram executados código, testes, builds, instalações ou comandos no aparelho. Não houve mudança de código. Contagens de rotas, suites e capacidades não certificam paridade. O checklist B8 já validado em aparelho não é reaberto por este relatório.

Para a próxima etapa, escolher uma correção por vez, preservar os contratos atuais e definir um cenário de aceite independente antes de alterar o código. Tratar qualquer achado sensível em canal privado, não nesta nota pública.
