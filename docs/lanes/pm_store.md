---
lane: pm_store
status: done
model: muse-ember-1.1-free
session: unknown
host: pc
updated: 2026-12-09T14:43:33-03:00
---

# Lane pm_store — password-managers-v1 (driver + store cifrado) — DONE

## Arquivos criados
- `go/internal/vault/pm_store.go` (642 l) — constantes/limites do contrato,
  `ConnectMethod`+decode, interface `PasswordManagerDriver`, registry
  `PasswordManagersService` (refusal/list/connect/cancel/disconnect/signInPage/
  onChanged/load/dispose), `WireStatus`, `AllowedSignInPage`, `PMRecordStore`
  (envelope `{version:1, record}` obk1, atômico 0600, serializado, guarda
  `current()` do Bun).
- `go/internal/vault/pm_store_driver.go` (1113 l) — `ProtonPassDriver` sobre
  `ProtonPassCLIRunner` injetável (default: exec argv sem shell, env allowlist +
  overrides, timeout, captura capada 8MiB, streaming); fluxos key/browser/
  extra-password (pipe FIFO via `mkfifo` + poll nonblock, espelho do Bun),
  cancel/disconnect/load/dispose, mapeamento de falhas CLI→mensagens EN fixas.
- `go/internal/vault/pm_store_test.go` — registry (fake driver), decode, store.
- `go/internal/vault/pm_store_driver_test.go` — driver com CLI fake roteirizado.

## Implementado (paridade Bun @5221b9a)
- Serviço registra drivers por ID (duplicado = erro), recusa manager
  desconhecido/método não ofertado com os textos EN do catálogo
  (`error.connector.passwordManagerUnknown/Method`), extra-password conta
  como browser no refusal — igual ao Bun.
- Bun headless/nativo registra **só ProtonPassDriver** neste serviço;
  1Password/Bitwarden são conectores separados (lanes próprias). `List()`
  reporta só drivers registrados — aqui, protonpass.
- Store: envelope idêntico ao Bun (`openbot-protonpass-connector-v1.json`),
  seal obk1 via `store.Cipher`, escrita atômica 0600, máx. 64KiB, restore em
  abort mid-write. Token/encryptionKey só em memória/env do CLI — nunca em
  argv, erro, log (pacote sem logger) ou arquivo em plaintext (teste verifica).
- Driver: status signing-in(step/signInUrl)/connected(vaultNames
  shared-first, expiresAt)/failed(error+errorCode)/disconnected[browser,key];
  key valida `pst_...::...` (com strip do prefixo env); browser captura a
  signInUrl allowlisted do stdout streamado, garante vault "Shared with
  OpenBot", `agent create` 1y; cancel aborta e limpa erro; disconnect =
  stop+clear+rm dataDir; falhas CLI mapeadas plan/expired/extra-password →
  mensagens fixas (nunca ecoa saída do CLI).

## Adiados (documentados no código, não fabricados)
- Fill do agente (`loginsFor/secretFor`, índice de logins, `#agentCall`) —
  fora das 4 rotas; `loginCount` fica `null` e Load sem refresh em background.
- Installer gerenciado do `pass-cli` (Bun baixa binário pinado): seam
  `InstallCLI` injetável; sem ele, fallback `LookPath("pass-cli")`; sem CLI,
  connect falha honesto (install-failed), nunca connected falso.
- Pipe extra-password Windows (named pipe): só FIFO Linux/Android.

## Capability anunciada?
**Não** (rotas são do coordenador). Produtor pronto para anunciar quando o
coordenador fiar rotas + `WithPasswordManagers`: o driver é real (exec) e
degrada honesto sem CLI. Recomendação: anunciar junto da fiação.

## Linhas do coordenador (exatas)

### 1. `go/internal/teamapi/teamapi.go` — capabilityDefs (~linha 762, após o def `vault-v1`)
Atual:
```go
			Announced: false,
		},
		{
			// Vault v2 adds the apiKey kind and the `key` reveal
```
Inserir entre `},` e `{`:
```go
		{
			// Password managers (password-managers-v1.ts).
			Name: "password-managers-v1",
			Routes: []RouteRef{
				{Method: "POST", Path: "/v1/admin/password-managers/list"},
				{Method: "POST", Path: "/v1/admin/password-managers/connect"},
				{Method: "POST", Path: "/v1/admin/password-managers/cancel"},
				{Method: "POST", Path: "/v1/admin/password-managers/disconnect"},
			},
			Announced: false,
		},
```
(Opcional: `ensureCapabilityDefLocked` cria o def se ausente; o def acima
mantém o manifesto completo.)

### 2. Novo `go/internal/teamapi/password_managers.go` (espelhar `vault_import.go`)
- `PasswordManagersRoutes(s *vault.PasswordManagersService) []Route` — 4 rotas
  POST/Admin, Capability `vault.PMCapability`:
  - list → `Result{200, map[string]any{"managers": svc.List()}}`
  - connect → decode exato `{manager, method}` (manager string ≤64;
    `vault.DecodeConnectMethod(raw["method"])`); `svc.Connect`:
    `ErrPMRefused`/`ErrPMInvalidMethod` → 400 com o texto do erro.
  - cancel/disconnect → `{manager}`; idem.
- `WithPasswordManagers(s) []string` — anexa rotas,
  `ensureCapabilityDefLocked(vault.PMCapability, routeRefsOf(routes))`,
  `setAnnouncedLocked`, retorna `[]string{vault.PMCapability}`; nil = no-op.

### 3. `go/internal/daemon/admin.go` — imports atuais (linhas 18-27)
Adicionar `"github.com/Deivisan/OpenBot-Server/go/internal/store"` e
`"github.com/Deivisan/OpenBot-Server/go/internal/vault"`.

### 4. `go/internal/daemon/admin.go` — após `WithVaultImport` (~linha 150)
Atual:
```go
	attachedVaultImport := d.router.WithVaultImport(d.vault)
	d.logf("daemon: vault import attached: %v", attachedVaultImport)
```
Depois:
```go
	if d.vault != nil {
		if cipher, cerr := store.EnsureCipher(store.KeyPath(d.userData)); cerr != nil {
			d.logf("daemon: password managers unavailable: %v", cerr)
		} else if driver, derr := vault.NewProtonPassDriver(vault.ProtonPassDriverOptions{
			Store:         vault.NewPMRecordStore(filepath.Join(d.userData, "openbot-protonpass-connector-v1.json"), cipher),
			DataDirectory: filepath.Join(d.userData, "provider-state", "protonpass-host"),
		}); derr != nil {
			d.logf("daemon: password managers unavailable: %v", derr)
		} else if pmSvc, serr := vault.NewPasswordManagersService([]vault.PasswordManagerDriver{driver}); serr != nil {
			d.logf("daemon: password managers unavailable: %v", serr)
		} else {
			if lerr := pmSvc.Load(context.Background()); lerr != nil {
				d.logf("daemon: password managers did not load: %v", lerr)
			}
			attachedPM := d.router.WithPasswordManagers(pmSvc)
			d.logf("daemon: password managers attached: %v", attachedPM)
		}
	}
```
Dispose no shutdown do daemon (onde o router é encerrado):
`pmSvc.Dispose(ctx)` — guardar o `*vault.PasswordManagersService` num campo
do daemon se quiser teardown; sem ele, Dispose só é necessário para
cancelar attempt em curso no exit (o processo morre junto; aceitável adiar).

## Testes executados (PC, focados)
```
GOMAXPROCS=4 go build ./internal/vault          # ok
GOMAXPROCS=4 go vet ./internal/vault            # ok (VET_OK)
GOMAXPROCS=4 go test ./internal/vault -run 'TestPMProton|TestPMService|TestPMRecord|TestPMDecode|TestPMAllowed' -count=1 -v
  # 21 testes PASS (key/invalid/prefix, failure mapping plan/expired/extra,
  # browser+signInUrl, browser extra-password, not-asked, cancel,
  # disconnect+reconnect, load expired, pipe open/close, refusal table,
  # wire clamp+cap32, refused connect, signInPage, decode table, store
  # round-trip sem plaintext, unreadable hasGARbage/v2/oversized/missing,
  # current-guard/rollback, AllowedSignInPage table)
GOMAXPROCS=4 go test ./internal/vault -run 'TestPM' -count=1 -race   # ok 1.091s
GOMAXPROCS=4 go test ./internal/vault -count=1                      # ok (pacote inteiro, sem colisão)
```
Herméticos: `t.TempDir`, fake driver, fake CLI runner — zero rede/processo real
(exceto `mkfifo` em TempDir no teste do pipe).

## Blocker reportado por outras lanes — CORRIGIDO na origem (2026-12-09T14:43-03:00)
Outras lanes compilaram o snapshot pré-fix e viram `invalid map key type
func(PasswordManagerStatus)` (~184/215) + mismatch de assinatura do `signIn`
(~401). Correção já aplicada em `pm_store_driver.go` (e, pelo mesmo motivo,
`pm_store.go`):
- listeners: `[]pmListener{id, fn}` com unsubscribe por id (func não é
  comparável, não pode ser chave de map) — `pm_store_driver.go:183`,
  `pm_store.go:233`; nenhum `map[func...]` restante no pacote.
- `signIn` adaptado para `func(_ context.Context, att *pmAttempt) error`
  (usa `att.ctx`), casando com `start` — `pm_store_driver.go:648`.
Reconfirmação fresca após gofmt (worktree `go/`):
```
GOMAXPROCS=4 go build ./internal/vault   # BUILD_OK
GOMAXPROCS=4 go vet ./internal/vault     # VET_OK
GOMAXPROCS=4 go test ./internal/vault -run 'TestPM' -count=1
  ok  github.com/Deivisan/OpenBot-Server/go/internal/vault  0.073s
GOMAXPROCS=4 go test ./internal/vault -count=1
  ok  github.com/Deivisan/OpenBot-Server/go/internal/vault  0.078s
```
Lanes bloqueadas: recompilar — o erro era do snapshot anterior ao fix,
não do estado atual do worktree.

## Riscos/divergências honestas
- `loginCount` null até a lane de fill; browser sem CLI real nunca foi
  exercitado contra `pass-cli` de verdade (só runner fake roteirizado nos
  mesmos argv/env do Bun).
- Truncamento wire conta runes (house style do pacote vault), Bun conta
  unidades UTF-16 — diferença só em caracteres fora do BMP nos campos clampados.
- `Load` não faz o refresh em background do Bun (índice do fill); record
  expirado no disco ainda assim vira failed/expired, igual ao Bun.
- Concorrência: um attempt por vez (start cancela o anterior, igual ao Bun);
  `Disconnect` espera goroutines via WaitGroup (sem segurar lock).

## Rascunho para docs/go-migration-prompt.md (Progresso)
- lane pm_store: `password-managers-v1` — registry `PasswordManagersService`,
  `PMRecordStore` cifrado (envelope Bun) e `ProtonPassDriver` exec injetável
  (key/browser/extra-password/cancel/disconnect) em `go/internal/vault/pm_store*.go`;
  21 testes herméticos + race verdes no PC. Rotas/capability pendentes de
  fiação do coordenador (linhas em `docs/lanes/pm_store.md`); capability NÃO
  anunciada. Fill (`loginsFor/secretFor`) e installer do pass-cli adiados
  como seams documentadas.
