# Abrir issue no upstream OpenBot sem cair no bot de política

Registro do que aprendemos com #30266 (fechada) e #30269 (aberta). Vale para
qualquer issue futura no repo `nightly-labs/openbot`.

## Regra de ouro

**Use o formulário**, não uma issue em branco:
<https://github.com/nightly-labs/openbot/issues/new/choose> (Feature request ou
Bug report). Para contribuidores externos, o workflow `Contribution policy`
(`.github/workflows/contribution-policy.yml`, lógica em
`scripts/contribution-policy.ts`) comenta, marca `invalid` e fecha como
`not_planned` qualquer issue que não traga as respostas obrigatórias do
formulário.

## Como o bot decide

1. O workflow roda em `issues: [opened, labeled]` — na abertura e quando um
   mantainer adiciona o label `approved`.
2. `formSections()` quebra o corpo da issue em headings **`### <label>`** e
   guarda o texto até o próximo `###`.
3. `missingAnswers()` exige que todo campo `required: true` do YAML exista,
   não esteja vazio, não seja `_No response_` e tenha ao menos dois caracteres
   alfanuméricos. Para `checkboxes`, cada opção obrigatória precisa estar
   marcada exatamente como `- [x] <texto>`.
4. Se nenhum formulário estiver completo: label `external`, label `invalid`,
   comentário padrão e close `not_planned`.

Consequência: headings `##` (dois sustenidos) **não** contam. Foi por isso que a
#30266 caiu: o corpo tinha `## Problem`, `## Proposal`, etc., e o parser não viu
nenhum campo `###`.

## Campos obrigatórios do `feature_request.yml`

Labels exatas (o parser compara o texto do heading):

- `Type of request` (dropdown; qualquer opção válida, ex. `New feature`)
- `Problem`
- `Who has this problem?`
- `Current workaround`
- `Proposed behavior`
- `Fit with OpenBot`
- `Security and local-data impact`
- `Do you plan to send a pull request?` (dropdown; ex.
  `Yes, after a maintainer approves this issue`)
- `Checklist`, com as três opções marcadas:
  - `- [x] I searched the existing issues and discussions, and this is not a duplicate.`
  - `- [x] I read CONTRIBUTING.md.`
  - `- [x] I will not open a pull request for a feature or a behavior change before a maintainer adds the \`approved\` label.`

`Out of scope` é opcional. Campos extras com `###` são permitidos; só não podem
duplicar/renomear os obrigatórios.

## Esqueleto mínimo

```md
### Type of request

New feature.

### Problem

...

### Who has this problem?

...

### Current workaround

...

### Proposed behavior

...

### Fit with OpenBot

...

### Security and local-data impact

...

### Do you plan to send a pull request?

Yes, after a maintainer approves this issue.

### Checklist

- [x] I searched the existing issues and discussions, and this is not a duplicate.
- [x] I read CONTRIBUTING.md.
- [x] I will not open a pull request for a feature or a behavior change before a maintainer adds the `approved` label.
```

## Checklist antes de criar

- [ ] Abrir pelo formulário (web) ou, via API, reproduzir os `###` exatos acima.
- [ ] Todos os campos obrigatórios preenchidos, sem `_No response_`.
- [ ] As três checkboxes marcadas com `- [x]`.
- [ ] Título claro; o template usa `[Feature]: ...` quando aberto pelo form.
- [ ] Não colar link relativo do repo local (vira 404 no upstream).
- [ ] Se editar depois, manter os `###` e as checkboxes: o bot revalida quando
      o label `approved` for adicionado.

Validador local que espelha o bot:
`/root/openbot-0.0.5/measure-2026-12-13/raw/validate-issue-form.py`
(`pipeline: gh issue view <n> --json body --jq .body | python3 validate-issue-form.py`).
Resultado em 2026-12-13: **#30269 PASS**, **#30266 FAIL** (todos os campos
obrigatórios ausentes, porque usava `##`).

## Tempo de resposta observado

- #30266: criada 14:05:48Z → label `external` 14:06:18Z (~30 s) → `invalid` e
  close 14:06:21Z (~33 s no total).
- #30269: criada 14:08:51Z → label `external` 14:09:14Z (~23 s); nenhum close.
- O atraso é a fila do GitHub Actions, não um SLA fixo; ~20–35 s é o observado
  neste repo. O comentário/close do bot, quando falha, vem ~1–3 s depois do
  label.

## Fatos sobre limpeza

- GitHub **não permite ao autor apagar uma issue**; a #30266 permanece fechada
  com `invalid`/`external`. Isso é o estado correto: fechada, sem links de
  entrada, e a #30269 é a canônica.
- Se for necessário, um administrador do repo pode apagar; não é preciso.
- Editar uma issue fechada não re-dispara o workflow (o trigger é `opened` ou
  label `approved`), mas o corpo deve continuar válido para a revalidação no
  `approved`.
