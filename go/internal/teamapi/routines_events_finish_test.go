package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Área hermética da lane routines_events_finish (manifest/def,
// adapter do tester e o gate de anúncio com produtores reais sobre
// stores temporárias — reusa openEventsTestEnv de
// events_routines_test.go, que monta WebhookStore/Store reais).

func seedFinishScheduleRoutine(t *testing.T, env *eventsTestEnv) routines.Routine {
	t.Helper()
	name, instruction, timezone := "Daily", "Summarise", "UTC"
	created, err := env.ss.SaveRoutine(context.Background(), "a1", "", routines.RoutineInput{
		Name:        &name,
		Instruction: &instruction,
		Timezone:    &timezone,
		Schedule:    json.RawMessage(`{"kind":"daily","time":"09:00"}`),
	})
	if err != nil {
		t.Fatalf("SaveRoutine seed: %v", err)
	}
	return created
}

func seedFinishWebhookRoutine(t *testing.T, env *eventsTestEnv) routines.WebhookRoutine {
	t.Helper()
	name, instruction, timezone, eventType := "Sales hook", "React to sales", "UTC", "push"
	created, _, err := env.ws.SaveWebhookRoutine(context.Background(), "a1", "", routines.WebhookSaveInput{
		Name:        &name,
		Instruction: &instruction,
		Timezone:    &timezone,
		EventType:   &eventType,
		Filters:     []routines.WebhookFilter{{Pointer: "/kind", Value: "sale"}},
	})
	if err != nil {
		t.Fatalf("SaveWebhookRoutine seed: %v", err)
	}
	return created
}

func finishRouterContains(t *testing.T, r *Router, name string) bool {
	t.Helper()
	for _, announced := range r.Capabilities() {
		if announced == name {
			return true
		}
	}
	return false
}

func TestFinishWithEventsRoutinesAnnouncesWithRealTester(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, false)
	scheduler := routines.NewScheduler(env.ss, env.exec)
	tester := NewRoutinesEventTester(scheduler, env.ws)
	if tester == nil {
		t.Fatalf("NewRoutinesEventTester(nil-check): got nil with both producers wired")
	}

	r := NewRouter(newFakeStore(), "test")
	announced := r.WithEventsRoutines(EventsRoutinesDeps{
		Webhooks:  env.ws,
		Schedules: env.ss,
		Tester:    tester,
	})
	if len(announced) != 1 || announced[0] != EventsCapability {
		t.Fatalf("WithEventsRoutines = %v, want [events-v1]", announced)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate: %v (anunciado exige handler nas 7 rotas)", err)
	}
	if !finishRouterContains(t, r, EventsCapability) {
		t.Fatalf("Capabilities = %v, want events-v1 presente", r.Capabilities())
	}

	// Webhook: o 404 do Scheduler.RunNow cai no WebhookStore.TestRoutine
	// (instrução verbatim, sem envelope, source test).
	hook := seedFinishWebhookRoutine(t, env)
	before := len(env.exec.calls)
	body := fmt.Sprintf(`{"id":%q,"owner":{"kind":"agent","id":"a1"}}`, hook.ID)
	res := r.Dispatch(ctx, "POST", "/v1/admin/events/routines/test", json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("test webhook: status %d body %v, want 200", res.Status, res.Body)
	}
	if len(env.exec.calls) != before+1 {
		t.Fatalf("executor calls = %d, want %d", len(env.exec.calls), before+1)
	}
	last := env.exec.calls[len(env.exec.calls)-1]
	if last.Routine.Instruction != hook.Instruction || strings.Contains(last.Routine.Instruction, "external event") {
		t.Fatalf("webhook test instruction = %q, want verbatim %q", last.Routine.Instruction, hook.Instruction)
	}
	if last.Source == nil || *last.Source != "test" || last.Quiet {
		t.Fatalf("webhook test context = %+v, want manual/test/not-quiet", last)
	}

	// Schedule: responde pelo Scheduler.RunNow (mesma rota, outro produtor).
	sched := seedFinishScheduleRoutine(t, env)
	before = len(env.exec.calls)
	body = fmt.Sprintf(`{"id":%q,"owner":{"kind":"agent","id":"a1"}}`, sched.ID)
	res = r.Dispatch(ctx, "POST", "/v1/admin/events/routines/test", json.RawMessage(body))
	if res.Status != 200 {
		t.Fatalf("test schedule: status %d body %v, want 200", res.Status, res.Body)
	}
	if len(env.exec.calls) != before+1 {
		t.Fatalf("executor calls after schedule test = %d, want %d", len(env.exec.calls), before+1)
	}

	// Desconhecida: 404 atravessa os dois produtores.
	res = r.Dispatch(ctx, "POST", "/v1/admin/events/routines/test",
		json.RawMessage(`{"id":"no-such-routine","owner":{"kind":"agent","id":"a1"}}`))
	if res.Status != 404 {
		t.Fatalf("test unknown: status %d body %v, want 404", res.Status, res.Body)
	}
}

func TestFinishWithEventsRoutinesUnannouncedWithoutTester(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, false)

	r := NewRouter(newFakeStore(), "test")
	announced := r.WithEventsRoutines(EventsRoutinesDeps{
		Webhooks:  env.ws,
		Schedules: env.ss,
	})
	if len(announced) != 0 {
		t.Fatalf("WithEventsRoutines without tester = %v, want none announced", announced)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if finishRouterContains(t, r, EventsCapability) {
		t.Fatalf("Capabilities contains events-v1 without tester: %v", r.Capabilities())
	}
	// As outras rotas servem mesmo assim; a de teste não existe.
	res := r.Dispatch(ctx, "POST", "/v1/admin/events/routines/list",
		json.RawMessage(`{"owner":{"kind":"agent","id":"a1"}}`))
	if res.Status != 200 {
		t.Fatalf("list without tester: status %d body %v, want 200 (6 rotas servem)", res.Status, res.Body)
	}
	res = r.Dispatch(ctx, "POST", "/v1/admin/events/routines/test",
		json.RawMessage(`{"id":"x","owner":{"kind":"agent","id":"a1"}}`))
	if res.Status != 404 {
		t.Fatalf("test without tester: status %d, want 404 (rota não registrada)", res.Status)
	}

	// Sem deps, nada é anexado.
	r2 := NewRouter(newFakeStore(), "test")
	if got := r2.WithEventsRoutines(EventsRoutinesDeps{}); len(got) != 0 {
		t.Fatalf("WithEventsRoutines empty deps = %v, want none", got)
	}
	if err := r2.Validate(); err != nil {
		t.Fatalf("Validate empty deps: %v", err)
	}
}

func TestFinishRoutinesEventTesterHonestEdges(t *testing.T) {
	ctx := context.Background()
	env := openEventsTestEnv(t, false)
	scheduler := routines.NewScheduler(env.ss, env.exec)
	owner := routines.Owner{Kind: "agent", ID: "a1"}

	// Nenhum produtor: New devolve nil de verdade (nunca anuncia vazio).
	if got := NewRoutinesEventTester(nil, nil); got != nil {
		t.Fatalf("NewRoutinesEventTester(nil,nil) = %v, want nil", got)
	}

	// Só scheduler: rotina webhook é 404 honesto (sem fallback fingido).
	hook := seedFinishWebhookRoutine(t, env)
	schedOnly := NewRoutinesEventTester(scheduler, nil)
	if err := schedOnly.TestRoutine(ctx, owner, hook.ID); !routines.IsNotFound(err) {
		t.Fatalf("scheduler-only on webhook: err = %v, want not_found", err)
	}

	// Só webhook: rotina schedule é 404 honesto.
	sched := seedFinishScheduleRoutine(t, env)
	webhookOnly := NewRoutinesEventTester(nil, env.ws)
	if err := webhookOnly.TestRoutine(ctx, owner, sched.ID); !routines.IsNotFound(err) {
		t.Fatalf("webhook-only on schedule: err = %v, want not_found", err)
	}

	// Owner channel é 404 antes de qualquer produtor.
	if err := webhookOnly.TestRoutine(ctx, routines.Owner{Kind: "channel", ID: "c1"}, hook.ID); !routines.IsNotFound(err) {
		t.Fatalf("channel owner: err = %v, want not_found", err)
	}

	// Typed-nil receiver: recusa honesta, sem panic.
	var nilTester *RoutinesEventTester
	if err := nilTester.TestRoutine(ctx, owner, hook.ID); !routines.IsInvalid(err) {
		t.Fatalf("nil tester: err = %v, want invalid", err)
	}
	if nilTester.Wired() {
		t.Fatalf("nil tester Wired() = true, want false")
	}
}
