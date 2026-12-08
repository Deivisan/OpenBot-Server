package extrascheck

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

const barChartSource = "```chart-bar\nlabel, value\nA, 1\nB, 2\n```"

func intPtr(n int) *int { return &n }

func statDraft(id string) extras.DashboardCardDraft {
	return extras.DashboardCardDraft{
		ID:      id,
		AgentID: "agent-1",
		Title:   "Things",
		Body:    extras.DashboardCardBody{Kind: "stat", Value: "42", Caption: "things"},
	}
}

func TestCheckDashboardEmpty(t *testing.T) {
	// A fresh service: the dashboard is an honest empty snapshot.
	svc := newTestService(t)
	snap := asBody[extras.DashboardSnapshot](t, dispatchJSON(t, svc, "GET", "/v1/dashboard", nil))
	if snap.Revision != 0 {
		t.Errorf("revision = %d, want 0", snap.Revision)
	}
	if snap.Cards == nil || len(snap.Cards) != 0 {
		t.Errorf("cards = %#v, want an empty list", snap.Cards)
	}
}

func TestCheckDashboardAddUpdateMoveResizeRemove(t *testing.T) {
	svc := newTestService(t)
	now := "2026-12-08T10:00:00Z"

	// Add two cards through the store (the wire actions are only
	// move/resize/remove; add/update are internal changes).
	snap, err := svc.Dashboard.Mutate(extras.DashboardChange{Type: "add", Card: statDraft("card-1")}, now)
	if err != nil {
		t.Fatalf("add card-1: %v", err)
	}
	if snap.Revision != 1 || len(snap.Cards) != 1 || snap.Cards[0].Cols != 1 || snap.Cards[0].Rows != 1 {
		t.Errorf("after add = %+v, want revision 1 with the stat card at 1x1", snap)
	}
	snap, err = svc.Dashboard.Mutate(extras.DashboardChange{Type: "add", Card: extras.DashboardCardDraft{
		ID: "card-2", AgentID: "agent-1", Title: "Chart",
		Body: extras.DashboardCardBody{Kind: "chart", Source: barChartSource},
	}}, now)
	if err != nil {
		t.Fatalf("add card-2: %v", err)
	}
	if snap.Revision != 2 || len(snap.Cards) != 2 || snap.Cards[1].Cols != 2 || snap.Cards[1].Rows != 2 {
		t.Errorf("after chart add = %+v, want revision 2 with the chart at 2x2", snap)
	}

	// The route sees the same snapshot.
	routed := asBody[extras.DashboardSnapshot](t, dispatchJSON(t, svc, "GET", "/v1/dashboard", nil))
	if routed.Revision != 2 || len(routed.Cards) != 2 {
		t.Errorf("GET dashboard = %+v, want revision 2 with 2 cards", routed)
	}

	// Update the title.
	title := "Renamed"
	snap, err = svc.Dashboard.Mutate(extras.DashboardChange{
		Type: "update", CardID: "card-1",
		Patch: extras.DashboardCardPatch{Title: &title},
	}, now)
	if err != nil || snap.Cards[0].Title != "Renamed" || snap.Revision != 3 {
		t.Errorf("update = (%+v, %v), want title Renamed at revision 3", snap, err)
	}

	// Move card-2 before card-1 via the route.
	moved := asBody[extras.DashboardSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/dashboard/actions",
		extras.DashboardAction{Type: "move", CardID: "card-2", BeforeCardID: strPtr("card-1")}))
	if moved.Revision != 4 || moved.Cards[0].ID != "card-2" || moved.Cards[1].ID != "card-1" {
		t.Errorf("move = %+v, want card-2 first at revision 4", moved)
	}

	// Resize the chart via the route (2x2 -> 3x2 is in grid and fits).
	resized := asBody[extras.DashboardSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/dashboard/actions",
		extras.DashboardAction{Type: "resize", CardID: "card-2", Cols: 3, Rows: 2}))
	if resized.Cards[0].Cols != 3 || resized.Cards[0].Rows != 2 {
		t.Errorf("resize = %+v, want the chart at 3x2", resized)
	}

	// Remove card-1 via the route.
	removed := asBody[extras.DashboardSnapshot](t, dispatchJSON(t, svc, "POST", "/v1/dashboard/actions",
		extras.DashboardAction{Type: "remove", CardID: "card-1"}))
	if len(removed.Cards) != 1 || removed.Cards[0].ID != "card-2" {
		t.Errorf("remove = %+v, want only card-2 left", removed)
	}
}

func TestCheckDashboardStorePersistence(t *testing.T) {
	// The store writes atomically: a reload from the same directory
	// sees the cards.
	dir := t.TempDir()
	svc, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("LoadService warnings: %v", warnings)
	}
	if _, err := svc.Dashboard.Mutate(extras.DashboardChange{Type: "add", Card: statDraft("card-1")}, "2026-12-08T10:00:00Z"); err != nil {
		t.Fatalf("add: %v", err)
	}
	svc2, warnings := extras.LoadService(dir)
	if len(warnings) != 0 {
		t.Fatalf("reload warnings: %v", warnings)
	}
	if got := svc2.Dashboard.Snapshot(); len(got.Cards) != 1 || got.Cards[0].ID != "card-1" {
		t.Errorf("reloaded dashboard = %+v, want card-1", got)
	}
}

func TestCheckDashboardRefusals(t *testing.T) {
	now := "2026-12-08T10:00:00Z"
	current := extras.EmptyDashboard

	// taken-id: the same card id twice.
	snap, err := extras.ApplyDashboardChange(current, extras.DashboardChange{Type: "add", Card: statDraft("card-1")}, now)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := extras.ApplyDashboardChange(snap, extras.DashboardChange{Type: "add", Card: statDraft("card-1")}, now); err == nil {
		t.Errorf("add with a taken id succeeded, want a refusal")
	} else if refusalReason(t, err) != "taken-id" {
		t.Errorf("refusal = %q, want taken-id", refusalReason(t, err))
	}

	// unknown-card: update/move/resize/remove of a missing card.
	for _, change := range []extras.DashboardChange{
		{Type: "update", CardID: "nope", Patch: extras.DashboardCardPatch{Title: strPtr("x")}},
		{Type: "move", Action: extras.DashboardAction{Type: "move", CardID: "nope"}},
		{Type: "resize", Action: extras.DashboardAction{Type: "resize", CardID: "nope", Cols: 2, Rows: 2}},
		{Type: "remove", Action: extras.DashboardAction{Type: "remove", CardID: "nope"}},
	} {
		if _, err := extras.ApplyDashboardChange(snap, change, now); err == nil {
			t.Errorf("change %+v on a missing card succeeded, want unknown-card", change)
		} else if refusalReason(t, err) != "unknown-card" {
			t.Errorf("change %+v refusal = %q, want unknown-card", change, refusalReason(t, err))
		}
	}

	// card-limit: 60 cards is the cap.
	full := extras.EmptyDashboard
	for i := 0; i < extras.DashboardMaxCards; i++ {
		var err error
		full, err = extras.ApplyDashboardChange(full, extras.DashboardChange{Type: "add", Card: statDraft("card-" + strconv.Itoa(i))}, now)
		if err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	if _, err := extras.ApplyDashboardChange(full, extras.DashboardChange{Type: "add", Card: statDraft("card-61")}, now); err == nil {
		t.Errorf("61st card succeeded, want card-limit")
	} else if refusalReason(t, err) != "card-limit" {
		t.Errorf("61st card refusal = %q, want card-limit", refusalReason(t, err))
	}

	// size: a chart at 1x1 does not fit (bar needs 2 rows).
	if _, err := extras.ApplyDashboardChange(current, extras.DashboardChange{Type: "add", Card: extras.DashboardCardDraft{
		ID: "c", AgentID: "a", Title: "Chart",
		Body: extras.DashboardCardBody{Kind: "chart", Source: barChartSource},
		Cols: intPtr(1), Rows: intPtr(1),
	}}, now); err == nil {
		t.Errorf("1x1 chart succeeded, want size")
	} else if refusalReason(t, err) != "size" {
		t.Errorf("1x1 chart refusal = %q, want size", refusalReason(t, err))
	}

	// chart: a chart card with an unparseable source.
	if _, err := extras.ApplyDashboardChange(current, extras.DashboardChange{Type: "add", Card: extras.DashboardCardDraft{
		ID: "c", AgentID: "a", Title: "Chart",
		Body: extras.DashboardCardBody{Kind: "chart", Source: "not a chart at all"},
	}}, now); err == nil {
		t.Errorf("bad chart source succeeded, want chart")
	} else if refusalReason(t, err) != "chart" {
		t.Errorf("bad chart source refusal = %q, want chart", refusalReason(t, err))
	}

	// content: an empty title, and a title over the limit.
	if _, err := extras.ApplyDashboardChange(current, extras.DashboardChange{Type: "add", Card: extras.DashboardCardDraft{
		ID: "c", AgentID: "a", Title: "   ",
		Body: extras.DashboardCardBody{Kind: "stat", Value: "1"},
	}}, now); err == nil {
		t.Errorf("empty title succeeded, want content")
	} else if refusalReason(t, err) != "content" {
		t.Errorf("empty title refusal = %q, want content", refusalReason(t, err))
	}
	if _, err := extras.ApplyDashboardChange(current, extras.DashboardChange{Type: "add", Card: extras.DashboardCardDraft{
		ID: "c", AgentID: "a", Title: strings.Repeat("x", extras.DashboardMaxTitle+1),
		Body: extras.DashboardCardBody{Kind: "stat", Value: "1"},
	}}, now); err == nil {
		t.Errorf("over-long title succeeded, want content")
	} else if refusalReason(t, err) != "content" {
		t.Errorf("over-long title refusal = %q, want content", refusalReason(t, err))
	}

	// refresh: a refresh plan with too short an interval.
	if _, err := extras.ApplyDashboardChange(current, extras.DashboardChange{Type: "add", Card: extras.DashboardCardDraft{
		ID: "c", AgentID: "a", Title: "R",
		Body:    extras.DashboardCardBody{Kind: "stat", Value: "1"},
		Refresh: &extras.DashboardRefreshPlan{Command: "echo hi", EverySeconds: 5},
	}}, now); err == nil {
		t.Errorf("5s refresh succeeded, want refresh")
	} else if refusalReason(t, err) != "refresh" {
		t.Errorf("5s refresh refusal = %q, want refresh", refusalReason(t, err))
	}
}

func strPtr(s string) *string { return &s }

func TestCheckDashboardChartValidation(t *testing.T) {
	if !extras.ValidChartSource(barChartSource) {
		t.Errorf("ValidChartSource(bar) = false, want true")
	}
	// A fenced chart with a type option line.
	if !extras.ValidChartSource("```chart\ntype: pie\nlabel, value\nA, 1\nB, 2\n```") {
		t.Errorf("ValidChartSource(pie) = false, want true")
	}
	// Radar needs 3 data rows.
	if extras.ValidChartSource("```chart-radar\nlabel, value\nA, 1\nB, 2\n```") {
		t.Errorf("ValidChartSource(radar, 2 rows) = true, want false (needs 3)")
	}
	if !extras.ValidChartSource("```chart-radar\nlabel, value\nA, 1\nB, 2\nC, 3\n```") {
		t.Errorf("ValidChartSource(radar, 3 rows) = false, want true")
	}
	if extras.ValidChartSource("no type at all") {
		t.Errorf("ValidChartSource(plain text) = true, want false")
	}
	if extras.ValidChartSource("```chart-nope\nlabel, value\nA, 1\n```") {
		t.Errorf("ValidChartSource(unknown type) = true, want false")
	}
	if extras.ValidChartSource("type: bar\nlabel, value\nA, not-a-number\n") {
		t.Errorf("ValidChartSource(bad cell) = true, want false")
	}

	for _, tc := range []struct{ source, want string }{
		{barChartSource, "bar"},
		{"```chart-pie\nlabel, value\nA, 1\n```", "pie"},
		{"type: line\nlabel, value\nA, 1\n", "line"},
		{"plain text", ""},
	} {
		got, ok := extras.ChartType(tc.source)
		if tc.want == "" {
			if ok {
				t.Errorf("ChartType(%q) = (%q, true), want (\"\", false)", tc.source, got)
			}
		} else if !ok || got != tc.want {
			t.Errorf("ChartType(%q) = (%q, %v), want (%q, true)", tc.source, got, ok, tc.want)
		}
	}
}

func TestCheckDashboardSnapshotViewStripsCommand(t *testing.T) {
	// The refresh command is stored but never sent to the app: the
	// view strips it, keeping the interval and the failure.
	now := "2026-12-08T10:00:00Z"
	snap, err := extras.ApplyDashboardChange(extras.EmptyDashboard, extras.DashboardChange{Type: "add", Card: extras.DashboardCardDraft{
		ID: "c", AgentID: "a", Title: "R",
		Body:    extras.DashboardCardBody{Kind: "stat", Value: "1"},
		Refresh: &extras.DashboardRefreshPlan{Command: "secret-command", EverySeconds: 60},
	}}, now)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	view := extras.SnapshotView(snap)
	if view.Cards[0].Refresh == nil || view.Cards[0].Refresh.Command != "" {
		t.Errorf("view refresh = %+v, want the command stripped", view.Cards[0].Refresh)
	}
	if view.Cards[0].Refresh.EverySeconds != 60 {
		t.Errorf("view everySeconds = %d, want 60", view.Cards[0].Refresh.EverySeconds)
	}
	// The stored snapshot still has the command (the store keeps it).
	if snap.Cards[0].Refresh.Command != "secret-command" {
		t.Errorf("stored refresh command = %q, want secret-command", snap.Cards[0].Refresh.Command)
	}
}

func TestCheckDashboardWithoutAgents(t *testing.T) {
	snap := extras.DashboardSnapshot{Revision: 3, Cards: []extras.DashboardCard{
		{ID: "a", AgentID: "keep-me", Title: "A", Body: extras.DashboardCardBody{Kind: "stat", Value: "1"}},
		{ID: "b", AgentID: "drop-me", Title: "B", Body: extras.DashboardCardBody{Kind: "stat", Value: "2"}},
	}}
	filtered := extras.WithoutAgents(snap, func(agentID string) bool { return agentID == "keep-me" })
	if len(filtered.Cards) != 1 || filtered.Cards[0].ID != "a" || filtered.Revision != 3 {
		t.Errorf("WithoutAgents = %+v, want only card a at revision 3", filtered)
	}
}

func TestCheckDashboardDecode(t *testing.T) {
	good := extras.DashboardSnapshot{Revision: 1, Cards: []extras.DashboardCard{
		{ID: "c", AgentID: "a", Title: "T", Body: extras.DashboardCardBody{Kind: "stat", Value: "1"}, Cols: 1, Rows: 1, UpdatedAt: "2026-12-08T10:00:00Z"},
	}}
	if err := extras.DecodeDashboardSnapshot(good); err != nil {
		t.Errorf("DecodeDashboardSnapshot(good) = %v, want nil", err)
	}
	bad := []extras.DashboardSnapshot{
		{Revision: -1, Cards: []extras.DashboardCard{}},
		{Revision: 0, Cards: []extras.DashboardCard{
			{ID: "c", AgentID: "a", Title: "T", Body: extras.DashboardCardBody{Kind: "stat", Value: "1"}, Cols: 1, Rows: 1, UpdatedAt: "2026-12-08T10:00:00Z"},
			{ID: "c", AgentID: "a", Title: "T", Body: extras.DashboardCardBody{Kind: "stat", Value: "1"}, Cols: 1, Rows: 1, UpdatedAt: "2026-12-08T10:00:00Z"},
		}},
		{Revision: 0, Cards: []extras.DashboardCard{
			{ID: "c", AgentID: "", Title: "T", Body: extras.DashboardCardBody{Kind: "stat", Value: "1"}, Cols: 1, Rows: 1, UpdatedAt: "2026-12-08T10:00:00Z"},
		}},
		{Revision: 0, Cards: []extras.DashboardCard{
			{ID: "c", AgentID: "a", Title: "T", Body: extras.DashboardCardBody{Kind: "stat", Value: "1"}, Cols: 0, Rows: 1, UpdatedAt: "2026-12-08T10:00:00Z"},
		}},
		{Revision: 0, Cards: []extras.DashboardCard{
			{ID: "c", AgentID: "a", Title: "T", Body: extras.DashboardCardBody{Kind: "stat", Value: "1"}, Cols: 1, Rows: 1, UpdatedAt: "not-a-date"},
		}},
	}
	for i, snap := range bad {
		if err := extras.DecodeDashboardSnapshot(snap); err == nil {
			t.Errorf("DecodeDashboardSnapshot(bad[%d]) = nil, want an error", i)
		}
	}

	// Actions: only move/resize/remove with a card id (resize in grid).
	if err := extras.DecodeDashboardAction(extras.DashboardAction{Type: "move", CardID: "c"}); err != nil {
		t.Errorf("DecodeDashboardAction(move) = %v, want nil", err)
	}
	if err := extras.DecodeDashboardAction(extras.DashboardAction{Type: "add", CardID: "c"}); err == nil {
		t.Errorf("DecodeDashboardAction(add) = nil, want an error")
	}
	if err := extras.DecodeDashboardAction(extras.DashboardAction{Type: "resize", CardID: "c", Cols: 5, Rows: 1}); err == nil {
		t.Errorf("DecodeDashboardAction(resize 5x1) = nil, want an error")
	}
	if err := extras.DecodeDashboardAction(extras.DashboardAction{Type: "remove"}); err == nil {
		t.Errorf("DecodeDashboardAction(remove, no id) = nil, want an error")
	}
}
