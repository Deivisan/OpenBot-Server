package routines

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Área hermética da lane routines_events_finish: TestRoutine
// (produtor do teste manual webhook) e RevokeRoutineWebhooks
// (verbo de revogação + fila de pendentes + caminho transacional).
// Stores temporárias apenas (t.TempDir, como openWebhookTestStore).

type eventsFinishEnv struct {
	s       *Store
	w       *WebhookStore
	exec    *fakeExecutor
	keys    *fakeWebhookKeys
	changed []string
}

func openEventsFinishEnv(t *testing.T, exec Executor) *eventsFinishEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	s := NewStore(db, func(_ context.Context, id string) (bool, error) {
		return id == "agent-1", nil
	})
	env := &eventsFinishEnv{s: s, keys: newFakeWebhookKeys()}
	if fe, ok := exec.(*fakeExecutor); ok {
		env.exec = fe
	}
	env.w = NewWebhookStore(s, cipher, env.keys, exec, func(agentID string) {
		env.changed = append(env.changed, agentID)
	})
	return env
}

func (e *eventsFinishEnv) seedStartedReceipt(t *testing.T, routineID string) {
	t.Helper()
	result, err := e.w.ReceiveWebhook(context.Background(), Owner{Kind: "agent", ID: "agent-1"}, routineID, WebhookReceivedEvent{
		DeliveryID: "delivery-finish-1",
		EventType:  "push",
		Data:       map[string]any{"kind": "sale"},
		ReceivedAt: time.Now().UTC(),
	})
	if err != nil || result.Kind != "started" {
		t.Fatalf("ReceiveWebhook seed = %+v, %v, want started", result, err)
	}
}

func TestFinishTestRoutineRunsVerbatim(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{})
	created, _ := saveTestWebhookRoutine(t, env.w, "agent-1", strptr("push"),
		[]WebhookFilter{{Pointer: "/kind", Value: "sale"}}, true)
	env.changed = nil

	if err := env.w.TestRoutine(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID); err != nil {
		t.Fatalf("TestRoutine: %v", err)
	}
	if len(env.exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(env.exec.calls))
	}
	call := env.exec.calls[0]
	if call.Kind != "manual" || call.Source == nil || *call.Source != "test" || call.Quiet {
		t.Fatalf("run context = %+v, want manual/test/not-quiet", call)
	}
	if call.Routine.Instruction != created.Instruction || strings.Contains(call.Routine.Instruction, "external event") {
		t.Fatalf("run instruction = %q, want verbatim %q (sem envelope)", call.Routine.Instruction, created.Instruction)
	}
	runs, err := env.s.ListRuns(ctx, "agent-1", created.ID, 50)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = %+v, %v, want 1 run", runs, err)
	}
	run := runs[0]
	if run.Source == nil || *run.Source != "test" || run.Status == nil || *run.Status != "succeeded" {
		t.Fatalf("run = %+v, want source test + succeeded", run)
	}
	if run.Instruction == nil || *run.Instruction != created.Instruction {
		t.Fatalf("stored run instruction = %v, want verbatim", run.Instruction)
	}
	receipts, err := env.w.ListReceipts(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID, 50)
	if err != nil || len(receipts) != 0 {
		t.Fatalf("receipts = %+v, %v, want none (teste manual não gera receipt)", receipts, err)
	}
	if len(env.changed) != 1 || env.changed[0] != "agent-1" {
		t.Fatalf("changed = %v, want [agent-1]", env.changed)
	}
}

func TestFinishTestRoutinePausedStillRuns(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{})
	created, _ := saveTestWebhookRoutine(t, env.w, "agent-1", nil, nil, false)
	env.changed = nil

	// O teste manual do Bun não tem gate de active (só a entrega
	// responde ignored/inactive): pausada, ainda testa.
	if err := env.w.TestRoutine(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID); err != nil {
		t.Fatalf("TestRoutine paused: %v", err)
	}
	if len(env.exec.calls) != 1 {
		t.Fatalf("executor calls = %d, want 1", len(env.exec.calls))
	}
}

func TestFinishTestRoutineExecutorFailureAnswersSuccess(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{err: errors.New("turn failed")})
	created, _ := saveTestWebhookRoutine(t, env.w, "agent-1", nil, nil, true)
	env.changed = nil

	if err := env.w.TestRoutine(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID); err != nil {
		t.Fatalf("TestRoutine with failing turn: %v, want nil (run row carrega a falha)", err)
	}
	runs, err := env.s.ListRuns(ctx, "agent-1", created.ID, 50)
	if err != nil || len(runs) != 1 || runs[0].Status == nil || *runs[0].Status != "failed" {
		t.Fatalf("runs = %+v, %v, want 1 failed run", runs, err)
	}
	if len(env.changed) != 1 {
		t.Fatalf("changed = %v, want 1 (run existe, como no RunNow)", env.changed)
	}
}

func TestFinishTestRoutineNotFoundAndNoExecutor(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{})
	created, _ := saveTestWebhookRoutine(t, env.w, "agent-1", nil, nil, true)
	owner := Owner{Kind: "agent", ID: "agent-1"}

	if err := env.w.TestRoutine(ctx, owner, "no-such-routine"); !IsNotFound(err) {
		t.Fatalf("unknown routine: err = %v, want not_found", err)
	}
	if err := env.w.TestRoutine(ctx, Owner{Kind: "agent", ID: "agent-2"}, created.ID); !IsNotFound(err) {
		t.Fatalf("foreign owner: err = %v, want not_found", err)
	}
	if err := env.w.TestRoutine(ctx, Owner{Kind: "channel", ID: "c1"}, created.ID); !IsNotFound(err) {
		t.Fatalf("channel owner: err = %v, want not_found", err)
	}
	if len(env.exec.calls) != 0 {
		t.Fatalf("executor called on 404s: %d calls, want 0", len(env.exec.calls))
	}

	// Sem executor a recusa é honesta e acontece ANTES de qualquer
	// run row (nenhum run fingido).
	bare := openEventsFinishEnv(t, nil)
	seeded, _ := saveTestWebhookRoutine(t, bare.w, "agent-1", nil, nil, true)
	bare.changed = nil
	err := bare.w.TestRoutine(ctx, Owner{Kind: "agent", ID: "agent-1"}, seeded.ID)
	if !IsInvalid(err) || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("no executor: err = %v, want invalid not-available", err)
	}
	runs, err := bare.s.ListRuns(ctx, "agent-1", seeded.ID, 50)
	if err != nil || len(runs) != 0 {
		t.Fatalf("runs after refused test = %+v, %v, want none", runs, err)
	}
	if len(bare.changed) != 0 {
		t.Fatalf("changed after refused test = %v, want none", bare.changed)
	}
}

func TestFinishRevokeForgetFalseKeepsReceipts(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{})
	created, _ := saveTestWebhookRoutine(t, env.w, "agent-1", strptr("push"),
		[]WebhookFilter{{Pointer: "/kind", Value: "sale"}}, true)
	env.seedStartedReceipt(t, created.ID)

	if err := env.s.RevokeRoutineWebhooks(ctx, "agent", []string{created.ID}, false); err != nil {
		t.Fatalf("RevokeRoutineWebhooks: %v", err)
	}
	if _, err := env.w.LoadWebhookRoutine(ctx, "agent-1", created.ID); !IsNotFound(err) {
		t.Fatalf("load after revoke: err = %v, want not_found (rota revogada)", err)
	}
	receipts, err := env.w.ListReceipts(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID, 50)
	if err != nil || len(receipts) != 1 {
		t.Fatalf("receipts after forget:false = %+v, %v, want 1 preservado (conversão)", receipts, err)
	}
	pending, err := env.s.PendingWebhookRevocations(ctx)
	if err != nil || len(pending) != 1 || pending[0] != created.RouteID {
		t.Fatalf("pending = %v, %v, want [route %s]", pending, err, created.RouteID)
	}
	// Idempotente: revogar de novo é sucesso e não duplica a fila.
	if err := env.s.RevokeRoutineWebhooks(ctx, "agent", []string{created.ID}, false); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	pending, err = env.s.PendingWebhookRevocations(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending after second revoke = %v, %v, want 1", pending, err)
	}
}

func TestFinishRevokeForgetTrueDropsReceiptsAndAgentKey(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{})
	created, secret := saveTestWebhookRoutine(t, env.w, "agent-1", strptr("push"),
		[]WebhookFilter{{Pointer: "/kind", Value: "sale"}}, true)
	env.seedStartedReceipt(t, created.ID)
	keyName := WebhookSecretKeyName(created.ID)
	if err := env.keys.Save(ctx, "agent-1", keyName, secret); err != nil {
		t.Fatalf("keys.Save: %v", err)
	}

	if err := env.w.RevokeRoutineWebhooks(ctx, "agent-1", []string{created.ID}, true); err != nil {
		t.Fatalf("WebhookStore.RevokeRoutineWebhooks: %v", err)
	}
	receipts, err := env.w.ListReceipts(ctx, Owner{Kind: "agent", ID: "agent-1"}, created.ID, 50)
	if err != nil || len(receipts) != 0 {
		t.Fatalf("receipts after forget:true = %+v, %v, want none (delete)", receipts, err)
	}
	if has, _ := env.keys.Has(ctx, "agent-1", keyName); has {
		t.Fatalf("agent key still present after revoke, want dropped")
	}
	pending, err := env.s.PendingWebhookRevocations(ctx)
	if err != nil || len(pending) != 1 || pending[0] != created.RouteID {
		t.Fatalf("pending = %v, %v, want [route]", pending, err)
	}
	// A linha da rotina sobrevive ao revoke (o DeleteRoutine é
	// quem a apaga); só a rota/receipts somem.
	bare, ok, err := env.s.loadRoutineBare(ctx, "agent-1", created.ID)
	if err != nil || !ok || bare.ID != created.ID {
		t.Fatalf("loadRoutineBare = %+v ok=%v err=%v, want a rotina preservada", bare, ok, err)
	}
}

func TestFinishRevokeTxHelper(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{})
	created, _ := saveTestWebhookRoutine(t, env.w, "agent-1", strptr("push"), nil, true)

	// O caminho do coordenador: o helper dentro da transação de
	// SaveRoutine/DeleteRoutine (forma forget:false aqui).
	tx, err := env.s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := revokeRoutineWebhooksTx(ctx, tx, "agent", []string{created.ID}, false); err != nil {
		_ = tx.Rollback()
		t.Fatalf("revokeRoutineWebhooksTx: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, err := env.w.LoadWebhookRoutine(ctx, "agent-1", created.ID); !IsNotFound(err) {
		t.Fatalf("load after tx revoke: err = %v, want not_found", err)
	}
	pending, err := env.s.PendingWebhookRevocations(ctx)
	if err != nil || len(pending) != 1 || pending[0] != created.RouteID {
		t.Fatalf("pending = %v, %v, want [route]", pending, err)
	}
}

func TestFinishPendingRevocationsClearAndValidation(t *testing.T) {
	ctx := context.Background()
	env := openEventsFinishEnv(t, &fakeExecutor{})
	first, _ := saveTestWebhookRoutine(t, env.w, "agent-1", nil, nil, true)
	second, _ := saveTestWebhookRoutine(t, env.w, "agent-1", nil, nil, true)

	if err := env.s.RevokeRoutineWebhooks(ctx, "agent", []string{first.ID, second.ID}, true); err != nil {
		t.Fatalf("revoke both: %v", err)
	}
	pending, err := env.s.PendingWebhookRevocations(ctx)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %v, %v, want 2 routes", pending, err)
	}
	if err := env.s.ClearWebhookRevocation(ctx, first.RouteID); err != nil {
		t.Fatalf("ClearWebhookRevocation: %v", err)
	}
	pending, err = env.s.PendingWebhookRevocations(ctx)
	if err != nil || len(pending) != 1 || pending[0] != second.RouteID {
		t.Fatalf("pending after clear = %v, %v, want [second route]", pending, err)
	}
	// Limpar de novo (já drenada) é sucesso idempotente.
	if err := env.s.ClearWebhookRevocation(ctx, first.RouteID); err != nil {
		t.Fatalf("second clear: %v", err)
	}

	// Validações honestas e no-ops.
	if err := env.s.RevokeRoutineWebhooks(ctx, "workflow", []string{first.ID}, false); !IsInvalid(err) {
		t.Fatalf("ownerKind workflow: err = %v, want invalid", err)
	}
	if err := env.s.RevokeRoutineWebhooks(ctx, "agent", []string{""}, false); !IsInvalid(err) {
		t.Fatalf("empty id: err = %v, want invalid", err)
	}
	if err := env.s.RevokeRoutineWebhooks(ctx, "agent", nil, false); err != nil {
		t.Fatalf("empty list: err = %v, want nil", err)
	}
	if err := env.s.RevokeRoutineWebhooks(ctx, "agent", []string{"missing"}, true); err != nil {
		t.Fatalf("unknown id: err = %v, want nil (no-op idempotente)", err)
	}
	if err := env.s.ClearWebhookRevocation(ctx, ""); !IsInvalid(err) {
		t.Fatalf("clear empty: err = %v, want invalid", err)
	}
}

func TestFinishRevokeOnFreshStoreWithoutWebhookTables(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := NewStore(db, nil)

	// Nunca houve tabela webhook: revogar é no-op bem-sucedido
	// (o ensured hook do Save/Delete não pode quebrar um banco novo).
	if err := s.RevokeRoutineWebhooks(ctx, "agent", []string{"missing"}, true); err != nil {
		t.Fatalf("revoke on fresh store: %v", err)
	}
	pending, err := s.PendingWebhookRevocations(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %v, %v, want empty", pending, err)
	}
	if _, ok, err := s.loadRoutineBare(ctx, "agent-1", "missing"); err != nil || ok {
		t.Fatalf("loadRoutineBare missing = ok %v err %v, want false/nil", ok, err)
	}
}
