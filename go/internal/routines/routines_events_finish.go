package routines

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Rotina de conclusão da lane events-v1 (routines-webhook): o produtor
// de teste manual das rotinas webhook (TestRoutine), o verbo de
// revogação de rotas webhook (RevokeRoutineWebhooks, espelho do
// revokeRoutineWebhooks do Bun em webhook-route-store.ts:188-208) e a
// leitura das revogações pendentes que um futuro relay drena
// (pendingRevocations/clearRevocation do Bun).
//
// Semântica Bun conferida no fork (openbot-0850):
//
//   - revokeRoutineWebhooks(db, ownerKind, ids, {forget}): grava a
//     route_id em projection_webhook_route_revocations (INSERT OR
//     IGNORE ... SELECT), apaga a linha da tabela webhook e, só com
//     forget, apaga os receipts (routine-store.ts:594 no delete:
//     forget:true; :467 na conversão webhook->schedule:
//     forget:false, receipts preservados). Desativar (active=false)
//     NÃO revoga: a rota fica e a reativação preserva route_id/segredo;
//     o inactive só é avaliado na entrega (ignored/inactive). Por
//     isso este arquivo NÃO revoga no disable — revogar ali
//     quebraria a reativação silenciosamente.
//   - routines.test (host-events-service.ts:343-348 ->
//     agent/routine-scheduler.ts:587-600): um run manual com source
//     "test", payload vazio, instrução da rotina VERBATIM (sem
//     envelope, sem receipt) e nenhum gate de active. O gate
//     mayDrain ("wait for the agent") do Bun não tem produtor neste
//     host (lacuna aceita, igual à rota baseline /test já entregue).
//
// Concorrência/contexto: nada aqui spawna goroutine. TestRoutine é
// síncrono como Scheduler.RunNow/ReceiveWebhook (a entrega roda no
// contexto do chamador, que pode cancelar via ctx — todos os Execs
// do store respeitam o ctx); o verbo de revogação é uma sequência
// de writes idempotentes/rerodáveis, e o caminho transacional
// (revokeRoutineWebhooksTx) existe para o coordenador embutir o
// revoke dentro da transação de SaveRoutine/DeleteRoutine.
const routinesEventsFinishRevokeTableDDL = `CREATE TABLE IF NOT EXISTS projection_webhook_route_revocations (
	route_id TEXT PRIMARY KEY,
	created_at TEXT NOT NULL
)`

// routineWebhookTable mapeia o ownerKind para a tabela de rotas
// webhook (o map fixo é a única interpolação SQL deste arquivo).
func routineWebhookTable(ownerKind string) (string, error) {
	switch ownerKind {
	case "agent":
		return "projection_routine_webhooks", nil
	case "channel":
		return "projection_channel_routine_webhooks", nil
	default:
		return "", ErrInvalid("owner.kind is invalid")
	}
}

func validateRevokeRoutineIDs(routineIDs []string) error {
	for _, id := range routineIDs {
		if strings.TrimSpace(id) == "" {
			return ErrInvalid("routineId is invalid")
		}
	}
	return nil
}

// ensureWebhookRevocationSchema cria a tabela de revogações quando
// falta (o shape do Bun 0030: route_id PK, created_at). Fora de
// transação: barato quando já existe, como os ensures existentes.
func (s *Store) ensureWebhookRevocationSchema(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, routinesEventsFinishRevokeTableDDL); err != nil {
		return fmt.Errorf("routines: ensure webhook revocations: %w", err)
	}
	return nil
}

// RevokeRoutineWebhooks revoga as rotas webhook das rotinas dadas
// (espelho de revokeRoutineWebhooks): registra cada route_id em
// projection_webhook_route_revocations (INSERT OR IGNORE ... SELECT,
// para um relay futuro revogar a rota central — pendingRevocations),
// apaga a linha da tabela webhook e, quando forget é true, apaga os
// receipts da rotina. A linha da rotina NÃO é tocada (quem apaga é o
// delete; quem converte insere o trigger schedule).
//
// Idempotente e rerodável: id desconhecido (ou sem tabela webhook
// ainda) é no-op de sucesso, como o delete idempotente do Store.
// Sequential por Execs (cada um autocommit): um crash no meio deixa
// um estado recuperável por uma nova chamada (o INSERT OR IGNORE e
// os DELETEs convergem). Para atomicidade com o save/delete da
// rotina, o coordenador usa revokeRoutineWebhooksTx na transação
// existente (ver âncoras no relatório da lane e em teamapi).
func (s *Store) RevokeRoutineWebhooks(ctx context.Context, ownerKind string, routineIDs []string, forget bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	table, err := routineWebhookTable(ownerKind)
	if err != nil {
		return err
	}
	if err := validateRevokeRoutineIDs(routineIDs); err != nil {
		return err
	}
	if len(routineIDs) == 0 {
		return nil
	}
	if err := s.EnsureSchema(ctx); err != nil {
		return err
	}
	if err := s.ensureWebhookRevocationSchema(ctx); err != nil {
		return err
	}
	now := nowRFC3339Millis()
	for _, routineID := range routineIDs {
		if _, err := s.db.Exec(ctx,
			fmt.Sprintf(`INSERT OR IGNORE INTO projection_webhook_route_revocations (route_id, created_at)
			 SELECT route_id, ? FROM %s WHERE routine_id = ?`, table),
			now, routineID); err != nil {
			if isNoSuchTable(err) {
				return nil
			}
			return fmt.Errorf("routines: record webhook revocation: %w", err)
		}
		if _, err := s.db.Exec(ctx,
			"DELETE FROM "+table+" WHERE routine_id = ?", routineID); err != nil {
			if isNoSuchTable(err) {
				return nil
			}
			return fmt.Errorf("routines: revoke webhook route: %w", err)
		}
		if forget {
			if _, err := s.db.Exec(ctx,
				"DELETE FROM projection_webhook_receipts WHERE owner_kind = ? AND routine_id = ?",
				ownerKind, routineID); err != nil {
				if isNoSuchTable(err) {
					continue
				}
				return fmt.Errorf("routines: forget webhook receipts: %w", err)
			}
		}
	}
	return nil
}

// revokeRoutineWebhooksTx é o mesmo verbo dentro de uma transação
// do chamador (o caminho do coordenador em SaveRoutine/DeleteRoutine
// em store.go). A tabela de revogações é criada dentro da própria
// transação (DDL transacional no SQLite); a ausência das tabelas
// webhook/receipts vira no-op (banco que nunca teve webhook). O
// chamador deve resolver a existência de tabelas ANTES do BeginTx
// para qualquer Query fora da transação (pool de 1 conexão) — este
// helper só usa o tx.
func revokeRoutineWebhooksTx(ctx context.Context, tx *sql.Tx, ownerKind string, routineIDs []string, forget bool) error {
	table, err := routineWebhookTable(ownerKind)
	if err != nil {
		return err
	}
	if err := validateRevokeRoutineIDs(routineIDs); err != nil {
		return err
	}
	if len(routineIDs) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, routinesEventsFinishRevokeTableDDL); err != nil {
		return fmt.Errorf("routines: ensure webhook revocations: %w", err)
	}
	now := nowRFC3339Millis()
	for _, routineID := range routineIDs {
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`INSERT OR IGNORE INTO projection_webhook_route_revocations (route_id, created_at)
			 SELECT route_id, ? FROM %s WHERE routine_id = ?`, table),
			now, routineID); err != nil {
			if isNoSuchTable(err) {
				return nil
			}
			return fmt.Errorf("routines: record webhook revocation: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM "+table+" WHERE routine_id = ?", routineID); err != nil {
			if isNoSuchTable(err) {
				return nil
			}
			return fmt.Errorf("routines: revoke webhook route: %w", err)
		}
		if forget {
			if _, err := tx.ExecContext(ctx,
				"DELETE FROM projection_webhook_receipts WHERE owner_kind = ? AND routine_id = ?",
				ownerKind, routineID); err != nil {
				if isNoSuchTable(err) {
					continue
				}
				return fmt.Errorf("routines: forget webhook receipts: %w", err)
			}
		}
	}
	return nil
}

// PendingWebhookRevocations lista as route_ids com revogação
// pendente, na ordem do Bun (created_at, route_id). É a fila que o
// relay (quando existir) drena chamando ClearWebhookRevocation
// após revogar a rota central.
func (s *Store) PendingWebhookRevocations(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.ensureWebhookRevocationSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT route_id FROM projection_webhook_route_revocations ORDER BY created_at, route_id`)
	if err != nil {
		if isNoSuchTable(err) {
			return []string{}, nil
		}
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if routeID := rowString(row, "route_id"); routeID != "" {
			out = append(out, routeID)
		}
	}
	return out, nil
}

// ClearWebhookRevocation remove uma revogação pendente já drenada
// pelo relay (o clearRevocation do Bun). Idempotente: route_id
// desconhecida é sucesso.
func (s *Store) ClearWebhookRevocation(ctx context.Context, routeID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(routeID) == "" {
		return ErrInvalid("routeId is invalid")
	}
	if err := s.ensureWebhookRevocationSchema(ctx); err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx,
		"DELETE FROM projection_webhook_route_revocations WHERE route_id = ?", routeID); err != nil {
		return fmt.Errorf("routines: clear webhook revocation: %w", err)
	}
	return nil
}

// RevokeRoutineWebhooks revoga as rotas webhook das rotinas do
// agente e descarta a chave de agente de cada uma (best effort,
// igual a dropAgentKey no delete). Não dispara o hook de changed:
// quem chama (save/delete da rotina) já emite routines-changed uma
// única vez — emitir aqui duplicaria o evento.
func (w *WebhookStore) RevokeRoutineWebhooks(ctx context.Context, agentID string, routineIDs []string, forget bool) error {
	if w == nil || w.store == nil {
		return ErrInvalid("webhook store is not available")
	}
	if strings.TrimSpace(agentID) == "" {
		return ErrInvalid("agentId is invalid")
	}
	if err := w.EnsureWebhookSchema(ctx); err != nil {
		return err
	}
	if err := w.store.RevokeRoutineWebhooks(ctx, "agent", routineIDs, forget); err != nil {
		return err
	}
	for _, routineID := range routineIDs {
		w.dropAgentKey(ctx, agentID, routineID)
	}
	return nil
}

// DropRoutineAgentKey descarta a chave WEBHOOK_SECRET_<id> da
// rotina do agente, quando existe (best effort, sem erro). É a
// âncora para o delete via Store recorrente (que não conhece o
// WebhookStore): o handler/daemon chama depois do DeleteRoutine.
func (w *WebhookStore) DropRoutineAgentKey(ctx context.Context, agentID, routineID string) {
	if w == nil {
		return
	}
	w.dropAgentKey(ctx, agentID, routineID)
}

// loadRoutineBare carrega a linha crua da rotina sem exigir trigger
// (o fallback que falta ao SaveRoutine para converter uma rotina
// webhook — sem trigger — num save schedule: os campos guardados
// carregam, como o current do saveRecord do Bun). Retorna ok=false
// para id desconhecido/de outro agente. O Trigger volta sem
// schedule e com id novo: é o id que o INSERT do trigger usa na
// conversão (uma rotina schedule de verdade mantém o seu).
func (s *Store) loadRoutineBare(ctx context.Context, agentID, routineID string) (Routine, bool, error) {
	if err := s.EnsureSchema(ctx); err != nil {
		return Routine{}, false, err
	}
	rows, err := s.db.Query(ctx,
		`SELECT routine_id, agent_id, name, instruction, active, timezone,
		 created_at, updated_at, limit_policy, missed_policy, run_in
		 FROM projection_agent_routines
		 WHERE routine_id = ? AND agent_id = ? LIMIT 1`, routineID, agentID)
	if err != nil {
		if isNoSuchTable(err) {
			return Routine{}, false, nil
		}
		return Routine{}, false, err
	}
	if len(rows) == 0 {
		return Routine{}, false, nil
	}
	row := rows[0]
	id := rowString(row, "routine_id")
	ownerID := rowString(row, "agent_id")
	name := rowString(row, "name")
	instruction := rowString(row, "instruction")
	timezone := rowString(row, "timezone")
	if id == "" || ownerID == "" || name == "" || instruction == "" || timezone == "" {
		return Routine{}, false, nil
	}
	routine := Routine{
		ID:          id,
		AgentID:     &ownerID,
		BotID:       &ownerID,
		Name:        name,
		Instruction: instruction,
		Active:      rowInt(row, "active") != 0,
		Timezone:    timezone,
		Trigger: Trigger{
			ID:        newUUID(),
			RoutineID: id,
		},
		CreatedAt: rowStringPtr(row, "created_at"),
		UpdatedAt: rowStringPtr(row, "updated_at"),
	}
	if value := rowString(row, "limit_policy"); value != "" {
		routine.LimitPolicy = &value
	}
	if value := rowString(row, "missed_policy"); value != "" {
		routine.MissedPolicy = &value
	}
	if value := rowString(row, "run_in"); value != "" {
		routine.RunIn = &value
	}
	return routine, true, nil
}

// TestRoutine é o produtor do teste manual de UMA rotina webhook
// (a metade que falta ao seam EventsTestRunner de teamapi: o
// Scheduler.RunNow cobre schedule/once porque carrega via
// LoadRoutine, que não enxerga linhas webhook sem trigger).
//
// Semântica (host-events-service testRoutine -> routines.test do
// Bun): carrega a rotina webhook (404 quando desconhecida, de outro
// agente ou não-webhook); sem executor configurado recusa com
// ErrInvalid ANTES de qualquer linha de run (nada fingido); senão
// insere um run manual com source "test" e scheduledFor agora, com
// a instrução VERBATIM (sem envelope — envelope é só do
// ReceiveWebhook — e sem receipt), marca running, executa
// (Quiet=false) e fecha succeeded/failed. Falha do turno ainda
// responde sucesso: a linha do run existe e reflete a falha, igual
// ao RunNow. Uma rotina pausada (active=false) também testa: o
// teste manual do Bun não tem gate de active (diferente do
// SendWebhookTest, que responde ignored/inactive pela entrega).
// Ao fim, changed(owner) dispara o routines-changed.
//
// Falha ao marcar running responde o erro sem executar (o run fica
// queued, honesto, em vez de um sucesso fingido). O ctx do chamador
// propaga para store e executor; nada aqui roda com Background.
func (w *WebhookStore) TestRoutine(ctx context.Context, owner Owner, routineID string) error {
	if w == nil || w.store == nil {
		return ErrInvalid("routine test is not available on this host")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if owner.Kind != "agent" {
		return ErrNotFound("channel not found")
	}
	routine, err := w.LoadWebhookRoutine(ctx, owner.ID, routineID)
	if err != nil {
		return err
	}
	if w.exec == nil {
		return ErrInvalid("routine test is not available on this host")
	}
	agentID := routine.AgentID
	runRoutine := Routine{
		ID:           routine.ID,
		AgentID:      &agentID,
		BotID:        &agentID,
		Name:         routine.Name,
		Instruction:  routine.Instruction,
		Active:       routine.Active,
		Timezone:     routine.Timezone,
		LimitPolicy:  routine.LimitPolicy,
		MissedPolicy: routine.MissedPolicy,
		RunIn:        routine.RunIn,
	}
	source := "test"
	scheduledFor := nowRFC3339Millis()
	runID, err := w.store.InsertRun(ctx, runRoutine, "manual", &source, scheduledFor)
	if err != nil {
		return err
	}
	if err := w.store.FinishRun(ctx, runID, "running", nil); err != nil {
		return err
	}
	// Manual schedule tests (source "test") stay loud: Bun's
	// quietRoutineRun only quiets scheduled/script/webhook runs.
	if err := w.exec.Execute(ctx, RunContext{
		Routine:      runRoutine,
		RunID:        runID,
		Kind:         "manual",
		Source:       &source,
		Quiet:        false,
		ScheduledFor: scheduledFor,
	}); err != nil {
		msg := err.Error()
		_ = w.store.FinishRun(ctx, runID, "failed", &msg)
	} else {
		_ = w.store.FinishRun(ctx, runID, "succeeded", nil)
	}
	w.changed(owner.ID)
	return nil
}
