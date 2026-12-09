package teamapi

import (
	"context"

	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Conclusão da lane events-v1 (docs/go-parity-inventory.md §6,
// misc: events-v1.ts PARTIAL): o registro no manifest e o produtor
// composto do teste manual que faltavam à superfície de
// events_routines.go (itens 1 e 2 do doc daquele arquivo).
//
//   - WithEventsRoutines é o attach no padrão WithAgentInstructions:
//     anexa as rotas de EventsRoutes(deps) segurando r.mu só para a
//     mutação, garante a def events-v1 via ensureCapabilityDefLocked
//     (nunca duplica defs/refs se o coordenador também adicionar a
//     entrada estática em capabilityDefs) e anuncia SOMENTE quando
//     EventsCapabilities(deps) contém events-v1 — isto é, quando
//     Webhooks, Schedules E Tester estão ligados (as 7 rotas, com a
//     de teste). Sem tester, as 6 rotas servem mesmo assim,
//     não-anunciadas (o comportamento que events_routines.go já
//     documenta), e o retorno é nil.
//   - NewRoutinesEventTester compõe o seam EventsTestRunner sobre
//     os dois produtores reais: Scheduler.RunNow primeiro
//     (schedule/once) e, num 404 dele, WebhookStore.TestRoutine
//     (webhook, em internal/routines/routines_events_finish.go).
//     Sem nenhum dos dois, devolve nil de verdade — um tester
//     não-nulo porém vazio anunciaria a capability sem produtor.
//
// Condição de anúncio (honesta): events-v1 só é anunciada quando
// (a) todos os produtores estão ligados E (b) este attach roda no
// daemon com produtores reais (o teste hermético deste arquivo
// prova o caminho completo com stores temporários; sem a linha do
// coordenador no daemon a capability continua não-anunciada em
// produção, porque WithEventsRoutines nunca é chamado lá). Chamar
// uma única vez na startup, depois de NewRouter (repete o padrão
// dos demais With*: uma segunda chamada duplicaria as rotas).
//
// Wiring (coordenador, arquivos compartilhados desta lane):
//
//  1. daemon.go New, junto aos attaches de rotinas (após
//     WithRoutinesRecurring, usando o executor de turnos que o
//     daemon já monta para o Scheduler):
//
//     webhookStore := routines.NewWebhookStore(d.routines, cipher, nil, <executor>, d.emitRoutinesChanged)
//     tester := teamapi.NewRoutinesEventTester(d.scheduler, webhookStore)
//     d.router.WithEventsRoutines(teamapi.EventsRoutinesDeps{
//         Webhooks: webhookStore, Schedules: d.routines, Tester: tester})
//
//     (o cipher é o mesmo store.EnsureCipher das demais stores
//     seladas; keys=nil até existir produtor de chaves de agente —
//     give-secret continua recusando honestamente).
//
//  2. Revoke dentro das transações existentes (item 3):
//     routines/store.go SaveRoutine: no fallback de load (abaixo) e
//     um revokeRoutineWebhooksTx(ctx, tx, "agent", []string{routineID},
//     false) dentro da tx, antes do Commit; DeleteRoutine: o mesmo
//     com forget=true. Detalhes exatos no relatório da lane.
//     Sem isso, Saves/Delete recorrentes continuam podendo deixar
//     rota webhook órfã (hoje mitigado só no delete da superfície
//     events, que sonda a webhook store primeiro).

// RoutinesEventsScheduler é a metade schedule/once do teste manual:
// *routines.Scheduler. RunNow já devolve o run carregado até quando
// o turno falha (erro nil), então o adapter só cai para a metade
// webhook num 404 genuíno.
type RoutinesEventsScheduler interface {
	RunNow(ctx context.Context, agentID, routineID string) (routines.RoutineRun, error)
}

// RoutinesEventsWebhookTester é a metade webhook do teste manual:
// *routines.WebhookStore (TestRoutine em
// routines_events_finish.go, pacote routines).
type RoutinesEventsWebhookTester interface {
	TestRoutine(ctx context.Context, owner routines.Owner, routineID string) error
}

// RoutinesEventTester compõe os dois produtores do seam
// EventsTestRunner (o teste manual da superfície events-v1).
type RoutinesEventTester struct {
	Scheduler RoutinesEventsScheduler
	Webhooks  RoutinesEventsWebhookTester
}

// NewRoutinesEventTester monta o tester composto. Com os dois
// produtores nil devolve nil (interface vazia de verdade), para o
// gate EventsCapabilities nunca anunciar sem produtor.
func NewRoutinesEventTester(scheduler RoutinesEventsScheduler, webhooks RoutinesEventsWebhookTester) EventsTestRunner {
	if scheduler == nil && webhooks == nil {
		return nil
	}
	return &RoutinesEventTester{Scheduler: scheduler, Webhooks: webhooks}
}

// Wired reports whether at least one real producer is attached.
func (t *RoutinesEventTester) Wired() bool {
	return t != nil && (t.Scheduler != nil || t.Webhooks != nil)
}

// TestRoutine roda UM teste manual da rotina pelo produtor do seu
// tipo: schedule/once via Scheduler.RunNow; num 404 dele, webhook
// via WebhookStore.TestRoutine. Erros não-404 do scheduler são
// devolvidos como estão (não são mascarados pela tentativa
// webhook). Sem produtor ligado, recusa honestamente com
// ErrInvalid antes de qualquer run. Um owner channel é 404 (este
// host não tem store de canais; a superfície events já resolve o
// owner antes de chamar, isto é defesa em profundidade).
func (t *RoutinesEventTester) TestRoutine(ctx context.Context, owner routines.Owner, routineID string) error {
	if !t.Wired() {
		return routines.ErrInvalid("routine test is not available on this host")
	}
	if owner.Kind != "agent" {
		return routines.ErrNotFound("channel not found")
	}
	if t.Scheduler != nil {
		if _, err := t.Scheduler.RunNow(ctx, owner.ID, routineID); err == nil {
			return nil
		} else if routines.IsNotFound(err) {
			if t.Webhooks == nil {
				// The routine exists but this host has no producer
				// for its kind: the honest answer is the scheduler's
				// 404.
				return err
			}
		} else {
			if t.Webhooks == nil && routines.IsInvalid(err) {
				// A webhook routine has no schedule; without the
				// webhook producer the honest answer is 404.
				return routines.ErrNotFound("routine not found")
			}
			return err
		}
	}
	if t.Webhooks != nil {
		return t.Webhooks.TestRoutine(ctx, owner, routineID)
	}
	return routines.ErrInvalid("routine test is not available on this host")
}

// WithEventsRoutines anexa as rotas events-v1 construídas de deps
// e anuncia events-v1 somente com a superfície completa (ver a
// condição de anúncio no doc do arquivo). Retorna os nomes
// anunciados, para o daemon logar. Sem Schedules/Webhooks não
// anexa nada; sem Tester anexa as 6 rotas restantes sem anunciar.
func (r *Router) WithEventsRoutines(deps EventsRoutinesDeps) []string {
	routes := EventsRoutes(deps)
	if len(routes) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(EventsCapability, routeRefsOf(routes))
	for _, name := range EventsCapabilities(deps) {
		if name == EventsCapability {
			r.setAnnouncedLocked(EventsCapability)
			return []string{EventsCapability}
		}
	}
	return nil
}
