# Auditoria das skills `golang-*` — coerência e atrito

Data: 2026-12-09. Ambiente: OpenCode V2 no aparelho, `~/.config/opencode/skills/`. Escopo: as 46 skills `golang-*` instaladas (samber/cc-skills-golang), o uso delas pelos agentes `go-orchestrator`/`go-lane` e o atrito com este repo.

## Veredito

**Coerentes e não bloqueantes.** As 46 skills vêm do mesmo pacote, têm frontmatter válido, todas as 44 referências cruzadas `samber/cc-skills-golang@<id>` apontam para skills instaladas e nenhum corpo contém comando destrutivo (`rm -rf`, `sudo`, `curl|sh`, force-push, DROP). Elas são opt-in: só entram no contexto quando o agente chama a tool `skill`; nesta sessão nenhuma foi carregada e nada travou.

O atrito real é pequeno e operacional, não de conteúdo:

1. **`gopls` não está instalado.** `golang-how-to` e `golang-gopls` declaram `gopls` como dependência/bin. As partes de LSP (definição, referências, rename semântico) ficam inertes; o resto do texto continua útil. Não houve erro por isso, mas um lane que tente o fluxo LSP pode gastar tempo ou tentar `go install`.
2. **`golangci-lint` não está instalado.** O gate do repo é `go vet ./...` + `go test ./...` (`.github/workflows/go.yml:60,63`); a skill `golang-lint` recomenda instalar e até rodar `golangci-lint run --fix` em background. No **celular** isso conflita com o brief write-only do lane (“não compile/teste/commite”); no **PC** (desde 2026-12-09) a lane pode rodar `vet`/`test` focados, mas `golangci-lint` continua fora do gate e não deve instalar dependência. O brief do lane prevalece; a skill é referência.
3. **`golang-modernize` é escrita para Go 1.27.** O toolchain é `go1.27.4`, mas o `go.mod` declara `go 1.26.0`: APIs 1.27-only aparecem no `stdversion`; a própria skill avisa para respeitar o directive. Não é erro, é disciplina.
4. **`golang-testing` fala de testify**, mas o módulo não tem testify direto (só transitivo no `go.sum`); os testes usam `testing` da stdlib. A seção testify fica dormente.
5. **`golang-how-to` se descreve como “always active” e manda carregar 2–5 skills por tarefa.** Se o orquestrador obedecer ao pé da letra, cada tarefa ganha dezenas de milhares de tokens. O `AGENTS.md:100-104` já define o uso correto: o **lane** carrega a skill do domínio; o orquestrador não precisa carregar o hub.

## Números

- 46 skills, 507.258 bytes de corpo, 27.896 caracteres de descrição (~7k tokens listados em toda sessão, ~1,4% de um contexto de 500k).
- 44 referências cruzadas, 0 quebradas.
- 0 comandos destrutivos nos corpos.
- Descrições mais longas: `golang-gopls` (922), `golang-safety` (876), `golang-refactoring` (834), `golang-security` (820).
- Duas descrições com “always”: `golang-how-to` e `golang-observability`.

## Aderência ao repo (deps reais)

Deps diretas do `go/`: `gorilla/websocket`, `pion/webrtc/v4`, `go.mau.fi/whatsmeow`, `google.golang.org/protobuf`, `modernc.org/sqlite`.

- **Núcleo útil:** `golang-how-to` (só como roteador), `golang-context`, `golang-concurrency`, `golang-error-handling`, `golang-safety`, `golang-testing`, `golang-database` (SQLite), `golang-naming`, `golang-code-style`, `golang-refactoring`, `golang-project-layout`, `golang-performance`, `golang-benchmark`, `golang-troubleshooting`, `golang-security`, `golang-lint` (referência), `golang-modernize`, `golang-dependency-management`, `golang-pkg-go-dev`, `golang-popular-libraries`, `golang-documentation`, `golang-cli` (flags do hostd), `golang-continuous-integration` (`.github/workflows/go.yml`).
- **Sem uso neste repo (candidatas a desabilitar se o contexto apertar):** `golang-graphql`, `golang-grpc`, `golang-google-wire`, `golang-uber-dig`, `golang-uber-fx`, `golang-samber-do`, `golang-samber-lo`, `golang-samber-mo`, `golang-samber-ro`, `golang-samber-hot`, `golang-samber-oops`, `golang-samber-slog`, `golang-spf13-cobra`, `golang-spf13-viper`, `golang-swagger`, `golang-gopls` (sem gopls), `golang-observability` (sem Prometheus/OTel no host), `golang-structs-interfaces`/`golang-design-patterns`/`golang-data-structures` (opcionais, não “sem uso”, mas menos críticas).

## Recomendações

1. Manter o texto do `go-lane` e deixar explícito por máquina: no celular “skills são referência; não rode `go`, `golangci-lint` nem benchmarks na lane”; no PC pode `gofmt`/`vet`/`test` focados, sem `golangci-lint` e sem benchmark. Isso remove a colisão real (`golang-lint --fix` vs write-only).
2. Não carregar `golang-how-to` no orquestrador por padrão; no lane, carregar **uma** skill primária do domínio (o brief já pede).
3. Se o contexto voltar a apertar: desabilitar as ~17 skills sem uso listadas acima corta ~30% da listagem (~2k tokens/sessão) sem perder nada do domínio.
4. Opcional: instalar `gopls` (`go install golang.org/x/tools/gopls@latest`) se quisermos os fluxos de navegação/rename; hoje são inertes mas não quebram nada.
5. Respeitar `go 1.26.0` do módulo ao aceitar sugestões do `golang-modernize`; o toolchain 1.27.4 compila, mas `stdversion` acusa API acima do directive.

## Evidência

- Skills: `~/.config/opencode/skills/*/SKILL.md`; contagem/frontmatter/regex de comandos destrutivos e referências cruzadas por script local.
- Gate do repo: `.github/workflows/go.yml:60,63`.
- Uso pretendido: `AGENTS.md:100-104`, `.opencode/agents/go-lane.md:37-39`.
- Deps: `go/go.mod` (require direto).
- Toolchain: `go version` → `go1.27.4-X:nodwarf5 linux/arm64`; `go.mod` → `go 1.26.0`.
- **Addendum PC (2026-12-09):** mesmas 46 skills instaladas em
  `~/.config/opencode/skills` no PC (linux/amd64); `gopls`/`golangci-lint`
  continuam ausentes; a lane no PC roda `gofmt` + `go vet` + `go test` focados
  (`GOMAXPROCS=4`, até 10 lanes), sem benchmark e sem instalar dependência.
