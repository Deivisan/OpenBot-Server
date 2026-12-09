---
lane: feedback_final
status: done
model: Muse Ember 1.1 Free
session: ses_da3e56d7bffeRc9imBdo0rk7pE
host: pc
updated: 2026-12-09T15:48:08-03:00
---

# Lane feedback_final

Objetivo: fechar/decidir `feedback-withdraw-v1`, `phone-feedback-v1`,
`memory-changes-v1`, `media-approval-choice-v1` (MISSING no inventário).
Só arquivos novos `go/internal/teamapi/feedback_final_*`. Sem editar
`feedback_*.go`, `rout_ext.go`, `pending_inputs.go`, `webhooks_misc*.go`,
`daemon*.go`. Attach `WithFeedbackFinalCapabilities` anuncia só com
produtor real + teste.

## Início (2026-12-09)

- Ambiente: worktree PC do brief (`nproc=16`; `/sys/class/thermal` existe,
  mas o brief declara Host PC e manda build/test focado — prevalece o brief).
  Skills: golang-how-to, golang-database, golang-testing.
- Fork auditado @5221b9a: `memory-changes-message.ts` (mensagem system
  `${turnId}:memory-changes`, itemType `memory-changes`, texto por contagem),
  `turn-lifecycle.ts:3839` + `memory-review.ts:444` (produtores),
  `attention-registry.ts` (`pendingMediaApproval`/`respondToMediaApproval`/
  `respondToCreditsHold`, linhas 810–900/1321–1360),
  `route-media-approval-choice.ts` (read de ausente = `{media:null,hold:null}`).

## Auditoria — estado atual do Go

| Capability | Produtor Go hoje | Decisão desta lane |
|---|---|---|
| `feedback-withdraw-v1` | `FeedbackMemoriesWithdrawSource` (store) + attach `WithFeedbackMemoriesCapabilities`, já fiado no daemon (`admin.go:81,343` via `NewFeedbackWiring`) | Novo attach garante withdraw sobre a store (alias+construtor, hooks remotos opcionais), idempotente com o attach anterior |
| `phone-feedback-v1` | Rota+seam `PhoneFeedbackSource` (`feedback_routes.go`); nenhum sender no host (holds ACP sem slot phone; paridade headless Bun) | **Gated**: gate typed-nil; anuncia só com source real não-nula; sem sender a rota responde 400 honesto pós-gates |
| `memory-changes-v1` | Projeção pura `RoutExtWithConversationMemoryChanges` (testada); **nenhum writer** carimba a mensagem; `ConversationMessage` sem campo | **Writer hook real**: interface + collector + `(*SQLStore).WriteMemoryChangesMessage` (linha system `${turnId}:memory-changes`, paridade Bun) + projetor da linha; anuncia só com writer **e** cert de projeção fiada (coordenador) |
| `media-approval-choice-v1` | Rotas/seam em `rout_ext.go` (400 sem source); `ChannelTailPendingMediaApproval` honesto mas nunca lê o registry nem guarda ofertas; muted real em `WebhookMiscMediaMuted`; daemon passa nil (`daemon.go:455,581`) | **Registry real**: `FeedbackFinalMediaRegistry` memória com mint/read/respond/hold/muted (muted delegado ao store real), liveness via `PendingInputSource`; anuncia só com registry + store + 5 rotas rout_ext |

## Arquivos planejados

- `feedback_final_withdraw.go` — alias/construtor do produtor store.
- `feedback_final_phone.go` — gate typed-nil do sender (sem sender → gated).
- `feedback_final_memory.go` — writer hook (interface, collector, SQLStore, texto, projetor).
- `feedback_final_media.go` — registry de ofertas/holds de mídia.
- `feedback_final_caps.go` — `FeedbackFinalDeps` + `WithFeedbackFinalCapabilities`.
- `feedback_final_test.go` — testes herméticos (fakes existentes, t.TempDir, SQLite temp).

## Entrega (2026-12-09)

Arquivos criados (só novos, prefixo `feedback_final_`, `go/internal/teamapi/`):

- `feedback_final_withdraw.go` — `FeedbackFinalWithdrawSource`
  (alias do produtor store existente) + `NewFeedbackFinalWithdrawSource`
  (hooks remotos/rewrite opcionais; nil hoje ⇒ `signedOut`).
- `feedback_final_phone.go` — `FeedbackFinalPhoneGate`: gate typed-nil
  do sender; nil/typed-nil ⇒ `(nil,false)`, nunca anuncia nem panica.
- `feedback_final_memory.go` — writer hook completo: interface
  `FeedbackFinalMemoryChangesWriter`, collector por passe
  (`Record`/`Flush`), texto por contagem (strings en do Bun),
  `(*SQLStore).WriteMemoryChangesMessage` (linha system
  `${turnId}:memory-changes`, idempotente, cap 50, trunc 500 UTF-16)
  e `projectFeedbackFinalMemoryChangesRow`.
- `feedback_final_media.go` — `FeedbackFinalMediaRegistry`:
  `RegisterMediaOffer` (mint), leitura com liveness via
  `PendingInputSource`, respond (modelo validado vs oferta,
  owner-only 403, choice via `TakeMediaApprovalChoice` uma vez),
  hold (continue stands / enable admin-only / skip-mute resolvem),
  muted delegado ao store real.
- `feedback_final_caps.go` — `FeedbackFinalDeps` +
  `WithFeedbackFinalCapabilities` (registra/upgrada rotas feedback,
  troca handlers de mídia, gates por produtor; defs antes do anúncio).
- `feedback_final_test.go` — 11 testes herméticos.

Descoberta durante a lane: `WithRoutExt` pré-assegura os defs
`feedback-withdraw-v1`/`phone-feedback-v1` (`rout_ext.go:261-262`),
o que faz `WithFeedbackRoutes` retornar cedo sem registrar rotas —
em produção a rota de withdraw pode nunca ter sido registrada
embora o attach anterior a anunce (`Capabilities()` filtra não
servidas). O attach desta lane registra/upgrada as rotas por
presença de ROTA (upsert), fechando o buraco sem editar
`feedback_routes.go`.

Implementado vs bloqueado:

- **Anunciadas pelo attach (com produtor+teste)**: `feedback-withdraw-v1`
  (Store); `media-approval-choice-v1` (registry real + store + 5 rotas
  rout_ext; mints dependem do futuro gateway credit-media — sem mint,
  read = `{media:null,hold:null}` honesto e respond = 409).
- **Não anunciadas**: `phone-feedback-v1` (sem sender no host; rota
  registrada responde 400 `unsupported` pós-gates); `memory-changes-v1`
  (writer entregue; falta fiação do coordenador L2–L4 + cert).
- Testes: `GOMAXPROCS=4 go test ./internal/teamapi -run TestFeedbackFinal -count=1 -v`
  → **ok (11/11 PASS)**; `go build ./internal/teamapi` ok; `go vet` limpo;
  vizinhos `TestFeedback|TestRoutExt|TestWebhookMisc` ok (0.049s).
  (Coordenador notou falha inicial `not announced` — causa: anúncio
  antes do ensure do def; corrigido na origem movendo
  `setAnnouncedLocked` para depois de `ensureCapabilityDefLocked`.)

## Linhas do coordenador

**L1 — `go/internal/daemon/daemon.go`**, após o bloco
`WithPendingInputs(d.turns, ...)` (linhas 818–827 atuais), inserir:
```go
	mediaApprovalRegistry := teamapi.NewFeedbackFinalMediaRegistry(d.turns, teamapi.WebhookMiscMediaMutedInDir(userData))
	if announced := d.router.WithFeedbackFinalCapabilities(teamapi.FeedbackFinalDeps{
		Store:         d.sqlStore,
		MediaApproval: mediaApprovalRegistry,
		// Phone: nil (sem sender; gated honesto).
		// MemoryChangesWriter + MemoryChangesProjectionWired: só após L2–L4.
	}); len(announced) > 0 {
		d.logf("daemon: feedback final capabilities announced: %v", announced)
	}
```
Efeito hoje: anuncia withdraw + media-approval-choice; phone/memory off.

**L2 — `go/internal/teamapi/memory_review_job.go`** (produtor do stamp):
`MemoryReviewJobDeps` (linhas 69–106): adicionar campo
`OnMemoryChanges func(ctx context.Context, threadID, turnID string, changes []RoutExtConversationMemoryChange)`;
`applyReview` (linha 587): passar a devolver também os changes dos ops
aplicados (shapes do `applyReview` do fork: saved/updated/forgotten;
recusa de guarda ⇒ notChanged); `reviewAgent` (linha 462): após
`applyReview`, gerar turnId sintético de review (`review-<randhex>`,
identifier válido — o Bun usa `${REVIEW_TURN_PREFIX}${uuid}`) e chamar
`OnMemoryChanges(ctx, threadID, turnID, changes)` (threadID via o
`RequireAgent` já usado em `loadExcerpt`). No daemon (deps do job,
linha 1008): `OnMemoryChanges: func(ctx context.Context, threadID, turnID string, changes []teamapi.RoutExtConversationMemoryChange) { _ = d.sqlStore.WriteMemoryChangesMessage(ctx, threadID, turnID, changes) }` (com log do erro).

**L3 — `go/internal/teamapi/store.go:268`** (`ConversationMessage`), após `ItemType`:
```go
	MemoryChanges []RoutExtConversationMemoryChange `json:"memoryChanges,omitempty"`
```

**L4 — `go/internal/teamapi/conversation.go:59-63`** (`projectMessageRow`, branch system), antes:
```go
	case "system":
		// Feedback cards (feedback-sent/withdrawn) are the only
		// system rows projected to the chat; anything else stays
		// hidden.
		return projectFeedbackCardRow(row)
```
depois:
```go
	case "system":
		if message, changes := projectFeedbackFinalMemoryChangesRow(row); message != nil {
			message.MemoryChanges = changes
			return message
		}
		return projectFeedbackCardRow(row)
```
Com L2–L4 fiados, somar ao literal de L1: `MemoryChangesWriter: d.sqlStore, MemoryChangesProjectionWired: true`.

**L5 (futuro, produtor por turno)** — `go/internal/turns/turns.go:731-733`
(`finishTurn`, após `rec.result = result =`): quando o driver passar a
estagiar outcomes de memória por turno (hoje não há staging), flush do
collector do turno via `WriteMemoryChangesMessage(ctx, rec.threadID, rec.id, changes)`.

## Rascunho p/ docs/go-migration-prompt.md (Progresso)

> Lane feedback_final: attach `WithFeedbackFinalCapabilities` fecha
> feedback-withdraw-v1 (store; corrige rotas nunca registradas pelo
> def pré-assegurado do rout_ext) e media-approval-choice-v1
> (registry real com mint/read/respond/hold + muted real; mints
> aguardam gateway credit-media). phone-feedback segue gated sem
> sender; writer hook de memory-changes entregue (SQLStore +
> collector + projetor), anúncio aguarda fiação L2–L4 do coordenador.

## Riscos/divergências honestas

- Registry de mídia anuncia sem minter: read/respond são ausências
  verdadeiras (nunca oferta fabricada de hold ACP genérico); grupo de
  holds por turno do Bun vira entrada única até existir wallet/gateway.
- `continue` no credits hold devolve o hold standing (sem wallet para
  re-checar saldo — caso "still blocked" do Bun); `enable` resolve.
- Stamp de memória sem redaction MCP (host sem o hook no caminho de
  memória); textos truncados a 500 UTF-16 como no Bun.
- Anúncio de memory-changes exige a cert do coordenador: ligar a cert
  sem L2–L4 anunciaria projeção inexistente.

