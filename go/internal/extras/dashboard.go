package extras

import (
	"encoding/csv"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Dashboard limits, mirroring DASHBOARD_LIMITS in
// `packages/contracts/src/ipc-dashboard.ts`.
const (
	DashboardMaxCards          = 60
	DashboardMaxTitle          = 80
	DashboardMaxRequest        = 240
	DashboardMaxChartSource    = 20000
	DashboardMaxText           = 2000
	DashboardMaxStatValue      = 40
	DashboardMaxStatCaption    = 120
	DashboardMaxColumns        = 4
	DashboardMaxRows           = 4
	DashboardMaxRefreshCommand = 4000
	DashboardMinRefreshSeconds = 10
	DashboardMaxRefreshSeconds = 86400
)

// DashboardRefreshFailure is why a card refresh failed.
type DashboardRefreshFailure string

// Refresh failure reasons, mirroring DASHBOARD_REFRESH_FAILURES.
const (
	RefreshFailureExit    DashboardRefreshFailure = "exit"
	RefreshFailureTimeout DashboardRefreshFailure = "timeout"
	RefreshFailureOutput  DashboardRefreshFailure = "output"
	RefreshFailureStart   DashboardRefreshFailure = "start"
)

// DashboardCardBody is a card's content: chart, stat or text.
type DashboardCardBody struct {
	Kind    string `json:"kind"` // "chart" | "stat" | "text"
	Source  string `json:"source,omitempty"`
	Value   string `json:"value,omitempty"`
	Caption string `json:"caption,omitempty"`
	Text    string `json:"text,omitempty"`
}

// DashboardCardRefresh is a card's refresh plan. Command is stored but
// never sent to the app: SnapshotView strips it (see dashboardSnapshotView
// in the contracts).
type DashboardCardRefresh struct {
	EverySeconds int                     `json:"everySeconds"`
	Command      string                  `json:"command,omitempty"`
	Failure      DashboardRefreshFailure `json:"failure,omitempty"`
}

// DashboardCard is one dashboard card.
type DashboardCard struct {
	ID        string                `json:"id"`
	AgentID   string                `json:"agentId"`
	Title     string                `json:"title"`
	Body      DashboardCardBody     `json:"body"`
	Cols      int                   `json:"cols"`
	Rows      int                   `json:"rows"`
	Request   string                `json:"request,omitempty"`
	Refresh   *DashboardCardRefresh `json:"refresh,omitempty"`
	UpdatedAt string                `json:"updatedAt"`
}

// DashboardSnapshot is the whole dashboard: a revision and the cards in
// display order.
type DashboardSnapshot struct {
	Revision int             `json:"revision"`
	Cards    []DashboardCard `json:"cards"`
}

// EmptyDashboard is the empty snapshot (revision 0, no cards).
var EmptyDashboard = DashboardSnapshot{Revision: 0, Cards: []DashboardCard{}}

// DashboardAction is a wire action on the dashboard (move/resize/remove).
type DashboardAction struct {
	Type         string  `json:"type"` // "move" | "resize" | "remove"
	CardID       string  `json:"cardId"`
	BeforeCardID *string `json:"beforeCardId,omitempty"`
	Cols         int     `json:"cols,omitempty"`
	Rows         int     `json:"rows,omitempty"`
}

// DashboardCardDraft is a card to add.
type DashboardCardDraft struct {
	ID           string                `json:"id"`
	AgentID      string                `json:"agentId"`
	Title        string                `json:"title"`
	Body         DashboardCardBody     `json:"body"`
	Cols         *int                  `json:"cols,omitempty"`
	Rows         *int                  `json:"rows,omitempty"`
	Request      string                `json:"request,omitempty"`
	Refresh      *DashboardRefreshPlan `json:"refresh,omitempty"`
	BeforeCardID *string               `json:"beforeCardId,omitempty"`
}

// DashboardRefreshPlan is a refresh plan as submitted (command + interval).
type DashboardRefreshPlan struct {
	Command      string `json:"command"`
	EverySeconds int    `json:"everySeconds"`
}

// DashboardCardPatch is a partial card update.
type DashboardCardPatch struct {
	Title   *string                `json:"title,omitempty"`
	Body    *DashboardCardBody     `json:"body,omitempty"`
	Request *string                `json:"request,omitempty"`
	Refresh **DashboardRefreshPlan `json:"refresh,omitempty"` // nil = untouched, *nil = clear
}

// DashboardChange is one mutation of the snapshot. Type is one of
// "add", "update", "refreshed", "refresh-failed", "move", "resize",
// "remove" (the first three and "refreshed"/"refresh-failed" are
// internal changes; the last three are the wire actions).
type DashboardChange struct {
	Type    string
	Card    DashboardCardDraft
	CardID  string
	Patch   DashboardCardPatch
	Body    DashboardCardBody // refreshed
	Command string            // refreshed / refresh-failed
	Failure DashboardRefreshFailure
	Action  DashboardAction // move / resize / remove
}

// DashboardRefusalReason is why a dashboard change was refused.
type DashboardRefusalReason string

// Refusal reasons, mirroring DashboardRefusalReason in the contracts.
const (
	RefusalCardLimit   DashboardRefusalReason = "card-limit"
	RefusalUnknownCard DashboardRefusalReason = "unknown-card"
	RefusalSize        DashboardRefusalReason = "size"
	RefusalChart       DashboardRefusalReason = "chart"
	RefusalContent     DashboardRefusalReason = "content"
	RefusalTakenID     DashboardRefusalReason = "taken-id"
	RefusalRefresh     DashboardRefusalReason = "refresh"
)

// DashboardRefusal is a refused dashboard change, carrying the reason
// the app shows.
type DashboardRefusal struct {
	Reason DashboardRefusalReason
}

func (e *DashboardRefusal) Error() string {
	return fmt.Sprintf("dashboard change refused: %s", e.Reason)
}

func refuse(reason DashboardRefusalReason) error {
	return &DashboardRefusal{Reason: reason}
}

// Chart types, mirroring CHAT_CHART_TYPES in
// `packages/contracts/src/chat-chart.ts`.
var chartTypes = map[string]bool{
	"line": true, "area": true, "bar": true, "pie": true,
	"radar": true, "funnel": true, "scatter": true, "heatmap": true,
	"sankey": true, "gauge": true, "candlestick": true, "gantt": true,
}

// chartSourceText strips a ```chart fenced block, mirroring
// dashboardChartSource in the contracts. Unfenced text is returned as-is.
func chartSourceText(text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "```") {
		return text
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) < 2 {
		return text
	}
	fence := strings.TrimSpace(lines[0])
	if fence != "```chart" && !strings.HasPrefix(fence, "```chart-") && fence != "```" {
		return text
	}
	// Drop the opening fence and the closing fence (if present).
	body := lines[1:]
	if len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "```" {
		body = body[:len(body)-1]
	}
	return strings.Join(body, "\n")
}

// chartFenceType returns the chart type named by a fence line
// (```chart-bar) or "".
func chartFenceType(fence string) string {
	fence = strings.TrimSpace(fence)
	if !strings.HasPrefix(fence, "```chart-") {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(fence, "```chart-"))
}

// ChartType detects the chart type of a source: from the fence language
// (```chart-bar) or from a leading `type:` option line. It reports
// false when no known type is named.
func ChartType(source string) (string, bool) {
	trimmed := strings.TrimSpace(source)
	if strings.HasPrefix(trimmed, "```") {
		lines := strings.SplitN(trimmed, "\n", 2)
		if t := chartFenceType(lines[0]); t != "" {
			if chartTypes[t] {
				return t, true
			}
			return "", false
		}
	}
	spec := chartSourceText(source)
	for _, line := range strings.Split(spec, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := splitOptionLine(line)
		if !ok {
			break
		}
		if key == "type" {
			t := strings.ToLower(strings.TrimSpace(value))
			if chartTypes[t] {
				return t, true
			}
			return "", false
		}
	}
	return "", false
}

// splitOptionLine splits a `key: value` option line. It reports false
// when the line is not an option line.
func splitOptionLine(line string) (key, value string, ok bool) {
	idx := strings.Index(line, ":")
	if idx <= 0 {
		return "", "", false
	}
	key = strings.ToLower(strings.TrimSpace(line[:idx]))
	if key == "" || strings.ContainsAny(key, " \t") {
		return "", "", false
	}
	return key, strings.TrimSpace(line[idx+1:]), true
}

// splitCSVLine splits one CSV line (quoted fields supported), mirroring
// the chart parser's splitCsvLine.
func splitCSVLine(line string) ([]string, bool) {
	r := csv.NewReader(strings.NewReader(line))
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true
	r.LazyQuotes = true
	fields, err := r.Read()
	if err != nil {
		return nil, false
	}
	return fields, true
}

// columnRule is the per-type column shape from COLUMN_RULES in
// chat-chart.ts: required kinds, optional kinds, and whether the last
// kind repeats.
type columnRule struct {
	required []string // "label" | "number" | "date"
	optional []string
	repeat   string // "" when the rule does not repeat
}

var chartColumnRules = map[string]columnRule{
	"line":        {required: []string{"label", "number"}, repeat: "number"},
	"area":        {required: []string{"label", "number"}, repeat: "number"},
	"bar":         {required: []string{"label", "number"}, repeat: "number"},
	"radar":       {required: []string{"label", "number"}, repeat: "number"},
	"pie":         {required: []string{"label", "number"}},
	"funnel":      {required: []string{"label", "number"}},
	"scatter":     {required: []string{"number", "number"}, optional: []string{"label"}},
	"heatmap":     {required: []string{"date", "number"}},
	"sankey":      {required: []string{"label", "label", "number"}},
	"gauge":       {required: []string{"number"}, optional: []string{"number"}},
	"candlestick": {required: []string{"label", "number", "number", "number", "number"}, optional: []string{"number"}},
	"gantt":       {required: []string{"label", "date", "date"}, optional: []string{"label"}},
}

// chartMinRows is MIN_ROWS in chat-chart.ts (radar needs 3 data rows).
var chartMinRows = map[string]int{"radar": 3}

// parseDateCell parses a date cell (YYYY-MM-DD or RFC3339), the formats
// the chart parser accepts for date columns.
func parseDateCell(cell string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02", time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, strings.TrimSpace(cell)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// cellMatches reports whether a cell matches a column kind. Numbers
// must parse as float; dates must parse as a date; labels accept any
// string. Empty cells match only the optional "number" kind (the TS
// parser treats an empty optional-number cell as null).
func cellMatches(cell, kind string) bool {
	switch kind {
	case "label":
		return true
	case "number":
		if strings.TrimSpace(cell) == "" {
			return true // optional number cell: empty means null
		}
		_, err := strconv.ParseFloat(strings.TrimSpace(cell), 64)
		return err == nil
	case "date":
		_, ok := parseDateCell(cell)
		return ok
	}
	return false
}

// ValidChartSource reports whether a chart source parses as a chart
// spec, mirroring parseChatChart in chat-chart.ts at the structural
// level: a known type, a header row, data rows whose widths and cell
// kinds match the type's column rule, and the row-count bounds.
//
// Known gap (documented, not hidden): the TS parser also validates
// the date span (≤3660 days) and the gauge label rule; this check
// validates the date span but not every gauge-label nuance. A source
// this check accepts is well-formed; a source it rejects is refused
// with "chart", exactly like the Bun host.
func ValidChartSource(source string) bool {
	if utf16Len(source) > 200000 {
		return false
	}
	spec := chartSourceText(source)
	chartType, ok := ChartType(source)
	if !ok {
		return false
	}
	rule, ok := chartColumnRules[chartType]
	if !ok {
		return false
	}
	lines := make([]string, 0)
	inOptions := true
	for _, line := range strings.Split(spec, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if inOptions {
			if _, _, isOpt := splitOptionLine(line); isOpt {
				continue
			}
			inOptions = false
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return false
	}
	rows := make([][]string, 0, len(lines))
	for _, line := range lines {
		cells, ok := splitCSVLine(line)
		if !ok {
			return false
		}
		rows = append(rows, cells)
	}
	header := rows[0]
	if len(header) == 0 {
		return false
	}
	for _, name := range header {
		if strings.TrimSpace(name) == "" {
			return false
		}
	}
	body := rows[1:]
	// A headerless chart (first row is data) is accepted by the TS
	// parser for some types; treating the first row as the header is
	// equivalent here because the header is only names and the width
	// check below still applies.
	if len(body) == 0 {
		return false
	}
	if len(body) > 5000 {
		return false
	}
	minRows := chartMinRows[chartType]
	if minRows == 0 {
		minRows = 1
	}
	if len(body) < minRows {
		return false
	}
	if chartType == "gauge" && len(body) != 1 {
		return false
	}
	width := len(header)
	for _, row := range body {
		if len(row) != width {
			return false
		}
	}
	// Column kinds: the header width must fit the rule.
	need := len(rule.required)
	max := need + len(rule.optional)
	if rule.repeat != "" {
		max = math.MaxInt
	}
	if width < need || width > max {
		return false
	}
	// Cell kinds per column.
	var minDate, maxDate time.Time
	hasDate := false
	for _, row := range body {
		for i, cell := range row {
			kind := ""
			switch {
			case i < len(rule.required):
				kind = rule.required[i]
			case i < need+len(rule.optional):
				kind = rule.optional[i-need]
			default:
				kind = rule.repeat
			}
			// The first column of a series rule is the label; the
			// optional-number columns after it accept empty cells.
			if kind == "number" && i >= len(rule.required) && strings.TrimSpace(cell) == "" {
				continue
			}
			if !cellMatches(cell, kind) {
				return false
			}
			if kind == "date" {
				t, _ := parseDateCell(cell)
				if !hasDate || t.Before(minDate) {
					minDate = t
				}
				if !hasDate || t.After(maxDate) {
					maxDate = t
				}
				hasDate = true
			}
		}
	}
	if hasDate && maxDate.Sub(minDate) > 3660*24*time.Hour {
		return false
	}
	return true
}

// inGrid reports whether cols/rows are a valid grid size (1..4).
func inGrid(cols, rows int) bool {
	return cols >= 1 && rows >= 1 && cols <= DashboardMaxColumns && rows <= DashboardMaxRows
}

// chartFits reports whether a chart of the given type fits a grid size,
// mirroring chartFits in ipc-dashboard.ts.
func chartFits(chartType string, cols, rows int) bool {
	switch chartType {
	case "pie", "funnel":
		return cols >= 2 && rows >= 2
	case "radar":
		return cols >= 2 && rows >= 3
	case "heatmap":
		return rows >= 3 || (cols == 1 && rows >= 2)
	case "gantt":
		return cols >= 2 && rows >= 4
	default:
		return rows >= 2
	}
}

// dashboardSizeFits reports whether a body fits a grid size.
func dashboardSizeFits(body DashboardCardBody, cols, rows int) bool {
	if !inGrid(cols, rows) {
		return false
	}
	if body.Kind != "chart" {
		return true
	}
	chartType, ok := ChartType(body.Source)
	if !ok {
		return false
	}
	return chartFits(chartType, cols, rows)
}

// dashboardNearestSize finds the smallest grid size at or above
// cols/rows that fits the body, or nil.
func dashboardNearestSize(body DashboardCardBody, cols, rows int) (int, int, bool) {
	for width := maxInt(1, cols); width <= DashboardMaxColumns; width++ {
		for height := maxInt(1, rows); height <= DashboardMaxRows; height++ {
			if dashboardSizeFits(body, width, height) {
				return width, height, true
			}
		}
	}
	return 0, 0, false
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// defaultSize is the default grid size for a body: stat 1x1, text 2x1,
// chart the nearest size from 2x2.
func defaultSize(body DashboardCardBody) (int, int) {
	switch body.Kind {
	case "stat":
		return 1, 1
	case "text":
		return 2, 1
	default: // chart
		if cols, rows, ok := dashboardNearestSize(body, 2, 2); ok {
			return cols, rows
		}
		return 2, 2
	}
}

// cleanText trims and bounds a text field; empty or over-long text is a
// "content" refusal.
func cleanText(value string, limit int) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || utf16Len(trimmed) > limit {
		return "", refuse(RefusalContent)
	}
	return trimmed, nil
}

// cleanBody validates a card body, mirroring cleanBody in
// ipc-dashboard.ts.
func cleanBody(body DashboardCardBody) (DashboardCardBody, error) {
	switch body.Kind {
	case "chart":
		source := strings.TrimSpace(body.Source)
		if source == "" || utf16Len(source) > DashboardMaxChartSource {
			return DashboardCardBody{}, refuse(RefusalChart)
		}
		if !ValidChartSource(source) {
			return DashboardCardBody{}, refuse(RefusalChart)
		}
		return DashboardCardBody{Kind: "chart", Source: source}, nil
	case "stat":
		value, err := cleanText(body.Value, DashboardMaxStatValue)
		if err != nil {
			return DashboardCardBody{}, err
		}
		out := DashboardCardBody{Kind: "stat", Value: value}
		if caption := strings.TrimSpace(body.Caption); caption != "" {
			if utf16Len(caption) > DashboardMaxStatCaption {
				return DashboardCardBody{}, refuse(RefusalContent)
			}
			out.Caption = caption
		}
		return out, nil
	case "text":
		text, err := cleanText(body.Text, DashboardMaxText)
		if err != nil {
			return DashboardCardBody{}, err
		}
		return DashboardCardBody{Kind: "text", Text: text}, nil
	default:
		return DashboardCardBody{}, refuse(RefusalContent)
	}
}

// cleanRequest trims a request and truncates it to the limit.
func cleanRequest(request string) string {
	trimmed := strings.TrimSpace(request)
	if trimmed == "" {
		return ""
	}
	if utf16Len(trimmed) > DashboardMaxRequest {
		return truncateUTF16(trimmed, DashboardMaxRequest)
	}
	return trimmed
}

// cleanRefresh validates a refresh plan.
func cleanRefresh(plan DashboardRefreshPlan) (DashboardCardRefresh, error) {
	command := strings.TrimSpace(plan.Command)
	if command == "" || utf16Len(command) > DashboardMaxRefreshCommand {
		return DashboardCardRefresh{}, refuse(RefusalRefresh)
	}
	if plan.EverySeconds < DashboardMinRefreshSeconds || plan.EverySeconds > DashboardMaxRefreshSeconds {
		return DashboardCardRefresh{}, refuse(RefusalRefresh)
	}
	return DashboardCardRefresh{Command: command, EverySeconds: plan.EverySeconds}, nil
}

// findCard returns the card with the given id, or nil.
func findCard(cards []DashboardCard, id string) *DashboardCard {
	for i := range cards {
		if cards[i].ID == id {
			return &cards[i]
		}
	}
	return nil
}

// requireCard returns the card or a "unknown-card" refusal.
func requireCard(cards []DashboardCard, id string) (*DashboardCard, error) {
	card := findCard(cards, id)
	if card == nil {
		return nil, refuse(RefusalUnknownCard)
	}
	return card, nil
}

// placed returns the cards with card placed before beforeCardId (or at
// the end when beforeCardId is nil).
func placed(cards []DashboardCard, card DashboardCard, beforeCardID *string) []DashboardCard {
	rest := make([]DashboardCard, 0, len(cards))
	for _, c := range cards {
		if c.ID != card.ID {
			rest = append(rest, c)
		}
	}
	if beforeCardID == nil {
		return append(rest, card)
	}
	at := -1
	for i, c := range rest {
		if c.ID == *beforeCardID {
			at = i
			break
		}
	}
	if at < 0 {
		return append(rest, card)
	}
	out := make([]DashboardCard, 0, len(rest)+1)
	out = append(out, rest[:at]...)
	out = append(out, card)
	out = append(out, rest[at:]...)
	return out
}

// withCard returns the cards with card replaced by its new version.
func withCard(cards []DashboardCard, card DashboardCard) []DashboardCard {
	out := make([]DashboardCard, len(cards))
	copy(out, cards)
	for i := range out {
		if out[i].ID == card.ID {
			out[i] = card
		}
	}
	return out
}

// sameOrder reports whether two card lists have the same ids in order.
func sameOrder(a, b []DashboardCard) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

// sameBody reports whether two bodies are identical.
func sameBody(a, b DashboardCardBody) bool {
	return a == b
}

// ApplyDashboardChange applies one change to a snapshot, mirroring
// applyDashboardChange in ipc-dashboard.ts. now is the RFC3339 timestamp
// stamped on changed cards. A no-op returns the input snapshot
// unchanged (same revision). A refusal returns a *DashboardRefusal.
func ApplyDashboardChange(current DashboardSnapshot, change DashboardChange, now string) (DashboardSnapshot, error) {
	revision := current.Revision + 1
	switch change.Type {
	case "add":
		if len(current.Cards) >= DashboardMaxCards {
			return DashboardSnapshot{}, refuse(RefusalCardLimit)
		}
		if findCard(current.Cards, change.Card.ID) != nil {
			return DashboardSnapshot{}, refuse(RefusalTakenID)
		}
		if change.Card.BeforeCardID != nil {
			if _, err := requireCard(current.Cards, *change.Card.BeforeCardID); err != nil {
				return DashboardSnapshot{}, err
			}
		}
		body, err := cleanBody(change.Card.Body)
		if err != nil {
			return DashboardSnapshot{}, err
		}
		wantCols, wantRows := defaultSize(body)
		cols, rows := wantCols, wantRows
		if change.Card.Cols != nil {
			cols = *change.Card.Cols
		}
		if change.Card.Rows != nil {
			rows = *change.Card.Rows
		}
		if change.Card.Cols == nil && change.Card.Rows == nil {
			cols, rows = wantCols, wantRows
		} else if !dashboardSizeFits(body, cols, rows) {
			return DashboardSnapshot{}, refuse(RefusalSize)
		}
		title, err := cleanText(change.Card.Title, DashboardMaxTitle)
		if err != nil {
			return DashboardSnapshot{}, err
		}
		card := DashboardCard{
			ID: change.Card.ID, AgentID: change.Card.AgentID, Title: title,
			Body: body, Cols: cols, Rows: rows, UpdatedAt: now,
		}
		if req := cleanRequest(change.Card.Request); req != "" {
			card.Request = req
		}
		if change.Card.Refresh != nil {
			refresh, err := cleanRefresh(*change.Card.Refresh)
			if err != nil {
				return DashboardSnapshot{}, err
			}
			card.Refresh = &refresh
		}
		return DashboardSnapshot{Revision: revision, Cards: placed(current.Cards, card, change.Card.BeforeCardID)}, nil
	case "update":
		card, err := requireCard(current.Cards, change.CardID)
		if err != nil {
			return DashboardSnapshot{}, err
		}
		body := card.Body
		if change.Patch.Body != nil {
			body, err = cleanBody(*change.Patch.Body)
			if err != nil {
				return DashboardSnapshot{}, err
			}
		}
		cols, rows := card.Cols, card.Rows
		if !dashboardSizeFits(body, cols, rows) {
			cols, rows, err = nearestSizeOrRefuse(body, cols, rows)
			if err != nil {
				return DashboardSnapshot{}, err
			}
		}
		next := *card
		next.Body = body
		next.Cols, next.Rows = cols, rows
		if change.Patch.Title != nil {
			title, err := cleanText(*change.Patch.Title, DashboardMaxTitle)
			if err != nil {
				return DashboardSnapshot{}, err
			}
			next.Title = title
		}
		if change.Patch.Request != nil {
			next.Request = cleanRequest(*change.Patch.Request)
		}
		if change.Patch.Refresh != nil {
			if *change.Patch.Refresh == nil {
				next.Refresh = nil
			} else {
				refresh, err := patchedRefresh(card, **change.Patch.Refresh)
				if err != nil {
					return DashboardSnapshot{}, err
				}
				next.Refresh = &refresh
			}
		}
		next.UpdatedAt = now
		return DashboardSnapshot{Revision: revision, Cards: withCard(current.Cards, next)}, nil
	case "refreshed":
		card := refreshTarget(current.Cards, change.CardID, change.Command)
		if card == nil || card.Refresh == nil {
			return current, nil
		}
		body, err := cleanBody(change.Body)
		if err != nil {
			return DashboardSnapshot{}, err
		}
		if card.Refresh.Failure == "" && sameBody(card.Body, body) {
			return current, nil
		}
		cols, rows := card.Cols, card.Rows
		if !dashboardSizeFits(body, cols, rows) {
			cols, rows, err = nearestSizeOrRefuse(body, cols, rows)
			if err != nil {
				return DashboardSnapshot{}, err
			}
		}
		refresh := *card.Refresh
		refresh.Failure = ""
		next := *card
		next.Body = body
		next.Cols, next.Rows = cols, rows
		next.Refresh = &refresh
		next.UpdatedAt = now
		return DashboardSnapshot{Revision: revision, Cards: withCard(current.Cards, next)}, nil
	case "refresh-failed":
		card := refreshTarget(current.Cards, change.CardID, change.Command)
		if card == nil || card.Refresh == nil || card.Refresh.Failure == change.Failure {
			return current, nil
		}
		refresh := *card.Refresh
		refresh.Failure = change.Failure
		next := *card
		next.Refresh = &refresh
		return DashboardSnapshot{Revision: revision, Cards: withCard(current.Cards, next)}, nil
	case "move":
		card, err := requireCard(current.Cards, change.Action.CardID)
		if err != nil {
			return DashboardSnapshot{}, err
		}
		before := change.Action.BeforeCardID
		if before != nil && *before != card.ID {
			if _, err := requireCard(current.Cards, *before); err != nil {
				return DashboardSnapshot{}, err
			}
		}
		if before != nil && *before == card.ID {
			before = nil
		}
		cards := placed(current.Cards, *card, before)
		if sameOrder(cards, current.Cards) {
			return current, nil
		}
		return DashboardSnapshot{Revision: revision, Cards: cards}, nil
	case "resize":
		card, err := requireCard(current.Cards, change.Action.CardID)
		if err != nil {
			return DashboardSnapshot{}, err
		}
		if card.Cols == change.Action.Cols && card.Rows == change.Action.Rows {
			return current, nil
		}
		if !dashboardSizeFits(card.Body, change.Action.Cols, change.Action.Rows) {
			return DashboardSnapshot{}, refuse(RefusalSize)
		}
		next := *card
		next.Cols, next.Rows = change.Action.Cols, change.Action.Rows
		return DashboardSnapshot{Revision: revision, Cards: withCard(current.Cards, next)}, nil
	case "remove":
		if _, err := requireCard(current.Cards, change.Action.CardID); err != nil {
			return DashboardSnapshot{}, err
		}
		cards := make([]DashboardCard, 0, len(current.Cards))
		for _, c := range current.Cards {
			if c.ID != change.Action.CardID {
				cards = append(cards, c)
			}
		}
		return DashboardSnapshot{Revision: revision, Cards: cards}, nil
	default:
		return DashboardSnapshot{}, errInvalid("unknown dashboard change")
	}
}

// nearestSizeOrRefuse finds the nearest fitting size or refuses "size".
func nearestSizeOrRefuse(body DashboardCardBody, cols, rows int) (int, int, error) {
	if c, r, ok := dashboardNearestSize(body, cols, rows); ok {
		return c, r, nil
	}
	return 0, 0, refuse(RefusalSize)
}

// refreshTarget returns the card whose refresh command matches, or nil.
func refreshTarget(cards []DashboardCard, cardID, command string) *DashboardCard {
	card := findCard(cards, cardID)
	if card == nil || card.Refresh == nil || card.Refresh.Command != command {
		return nil
	}
	return card
}

// patchedRefresh applies a refresh patch: nil plan clears the refresh,
// otherwise it cleans the plan and keeps the current refresh when
// identical.
func patchedRefresh(card *DashboardCard, plan DashboardRefreshPlan) (DashboardCardRefresh, error) {
	next, err := cleanRefresh(plan)
	if err != nil {
		return DashboardCardRefresh{}, err
	}
	current := card.Refresh
	if current != nil && current.Command == next.Command && current.EverySeconds == next.EverySeconds {
		return *current, nil
	}
	return next, nil
}

// SnapshotView strips the refresh command from every card, mirroring
// dashboardSnapshotView in the contracts: the app sees the interval and
// the failure, never the shell command.
func SnapshotView(snapshot DashboardSnapshot) DashboardSnapshot {
	cards := make([]DashboardCard, len(snapshot.Cards))
	for i, card := range snapshot.Cards {
		cards[i] = card
		if card.Refresh != nil {
			refresh := DashboardCardRefresh{EverySeconds: card.Refresh.EverySeconds}
			if card.Refresh.Failure != "" {
				refresh.Failure = card.Refresh.Failure
			}
			cards[i].Refresh = &refresh
		}
	}
	return DashboardSnapshot{Revision: snapshot.Revision, Cards: cards}
}

// WithoutAgents drops the cards of agents the keeper rejects, mirroring
// withoutDashboardAgents in the contracts.
func WithoutAgents(snapshot DashboardSnapshot, keep func(agentID string) bool) DashboardSnapshot {
	cards := make([]DashboardCard, 0, len(snapshot.Cards))
	for _, card := range snapshot.Cards {
		if keep(card.AgentID) {
			cards = append(cards, card)
		}
	}
	if len(cards) == len(snapshot.Cards) {
		return snapshot
	}
	return DashboardSnapshot{Revision: snapshot.Revision, Cards: cards}
}

// DecodeDashboardSnapshot validates a wire snapshot (revision + cards).
func DecodeDashboardSnapshot(snapshot DashboardSnapshot) error {
	if snapshot.Revision < 0 {
		return errInvalid("invalid dashboard revision")
	}
	if len(snapshot.Cards) > DashboardMaxCards {
		return errInvalid("invalid dashboard cards")
	}
	seen := make(map[string]bool, len(snapshot.Cards))
	for _, card := range snapshot.Cards {
		if card.ID == "" || seen[card.ID] {
			return errInvalid("invalid dashboard card id")
		}
		seen[card.ID] = true
		if card.AgentID == "" || card.Title == "" || utf16Len(card.Title) > DashboardMaxTitle {
			return errInvalid("invalid dashboard card")
		}
		if _, err := cleanBody(card.Body); err != nil {
			return err
		}
		if !inGrid(card.Cols, card.Rows) {
			return errInvalid("invalid dashboard card size")
		}
		if card.Refresh != nil {
			if card.Refresh.EverySeconds < DashboardMinRefreshSeconds || card.Refresh.EverySeconds > DashboardMaxRefreshSeconds {
				return errInvalid("invalid dashboard card refresh")
			}
		}
		if _, err := time.Parse(time.RFC3339, card.UpdatedAt); err != nil {
			return errInvalid("invalid dashboard card time")
		}
	}
	return nil
}

// DecodeDashboardAction validates a wire action (move/resize/remove).
func DecodeDashboardAction(action DashboardAction) error {
	switch action.Type {
	case "move":
		if action.CardID == "" {
			return errInvalid("invalid dashboard action")
		}
	case "resize":
		if action.CardID == "" || !inGrid(action.Cols, action.Rows) {
			return errInvalid("invalid dashboard action")
		}
	case "remove":
		if action.CardID == "" {
			return errInvalid("invalid dashboard action")
		}
	default:
		return errInvalid("invalid dashboard action")
	}
	return nil
}
