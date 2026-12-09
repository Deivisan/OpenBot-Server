package store

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Migration v13 (lane analytics_schema): faithful port of
// 0013-generated-agent-ids.ts @ 5221b9a22217. Every persisted
// `bot-<uuid>` agent id becomes `agent-<uuid>` — in id columns, in
// derived thread/command ids, and inside stored JSON and message
// text — with four ordered substitution phases: mask avatar seeds
// out of reach, rewrite workspace roots OpenBot/Bots ->
// OpenBot/Agents, rewrite the ids, restore the seeds (masking, not
// substituting back, so a seed that already read agent-<uuid> is
// left alone). Read-side guards preserved exactly:
//
//   - Only application-minted ids (bot-/agent- prefix + UUIDv4
//     suffix) rename; a rename whose target id is already taken,
//     or whose old id is contained in another id, is skipped.
//   - Free text a user/model wrote (projection_agent_memories
//     text/normalized_text) is never rewritten — its row's
//     identifiers still are.
//   - Substitutions run in batches of 16 nested replace() calls
//     (SUBSTITUTION_BATCH) with UPDATE OR REPLACE, per table, in
//     one statement per table rewriting every TEXT column of a row
//     together; parameter order (assignments, then LIKE matches)
//     mirrors the pin.
//
// The UUIDv4 pattern and isGeneratedAgentId are the pin's frozen
// copies of the contracts validators, kept identical so the
// migration means the same thing when the live checks drift.

// analyticsSchemaAgentIDRename is AgentIdRename in the pin.
type analyticsSchemaAgentIDRename struct {
	oldID         string
	newID         string
	workspacePath *string
}

// analyticsSchemaTextTable is TextColumnTable in the pin.
type analyticsSchemaTextTable struct {
	name    string
	columns []string
}

// analyticsSchemaSubstitution is Substitution in the pin.
type analyticsSchemaSubstitution struct {
	from string
	to   string
}

// analyticsSchemaSubstitutionBatch mirrors SUBSTITUTION_BATCH.
const analyticsSchemaSubstitutionBatch = 16

// analyticsSchemaUUIDv4Pattern is the pin's frozen UUID_V4_PATTERN.
var analyticsSchemaUUIDv4Pattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// analyticsSchemaIsUUIDv4 mirrors isUuidV4.
func analyticsSchemaIsUUIDv4(value string) bool {
	return analyticsSchemaUUIDv4Pattern.MatchString(value)
}

// analyticsSchemaIsGeneratedAgentID mirrors isGeneratedAgentId.
func analyticsSchemaIsGeneratedAgentID(agentID string) bool {
	var prefix string
	switch {
	case strings.HasPrefix(agentID, "agent-"):
		prefix = "agent-"
	case strings.HasPrefix(agentID, "bot-"):
		prefix = "bot-"
	default:
		return false
	}
	return analyticsSchemaIsUUIDv4(agentID[len(prefix):])
}

// analyticsSchemaUpGeneratedAgentIDs is rewriteGeneratedAgentIds:
// renames, then the four phases in pin order. No renames -> no-op.
func analyticsSchemaUpGeneratedAgentIDs(ctx context.Context, ex analyticsSchemaExec, _ string) error {
	renames, err := analyticsSchemaReadAgentIDRenames(ctx, ex)
	if err != nil {
		return err
	}
	if len(renames) == 0 {
		return nil
	}
	tables, err := analyticsSchemaTextColumnTables(ctx, ex)
	if err != nil {
		return err
	}
	masks := make([]analyticsSchemaSubstitution, len(renames))
	for i, rename := range renames {
		masks[i] = analyticsSchemaSubstitution{
			from: analyticsSchemaSeedLiteral(rename.oldID),
			to:   analyticsSchemaSeedSentinel(i),
		}
	}
	if err := analyticsSchemaSubstituteAll(ctx, ex, tables, masks); err != nil {
		return err
	}
	if err := analyticsSchemaSubstituteAll(ctx, ex, tables, analyticsSchemaLegacyWorkspaceRoots(renames)); err != nil {
		return err
	}
	idSubs := make([]analyticsSchemaSubstitution, len(renames))
	for i, rename := range renames {
		idSubs[i] = analyticsSchemaSubstitution{from: rename.oldID, to: rename.newID}
	}
	if err := analyticsSchemaSubstituteAll(ctx, ex, tables, idSubs); err != nil {
		return err
	}
	restore := make([]analyticsSchemaSubstitution, len(masks))
	for i, mask := range masks {
		restore[i] = analyticsSchemaSubstitution{from: mask.to, to: mask.from}
	}
	return analyticsSchemaSubstituteAll(ctx, ex, tables, restore)
}

// analyticsSchemaSeedLiteral mirrors seedLiteral.
func analyticsSchemaSeedLiteral(seed string) string {
	return `"avatarSeed":"` + seed + `"`
}

// analyticsSchemaSeedSentinel mirrors seedSentinel: the literal
// six-character escape \u0000 (String.raw in the pin), which is
// valid JSON and something no serializer emits for an identifier.
func analyticsSchemaSeedSentinel(index int) string {
	return `"avatarSeed":"\u0000openbot-avatar-seed-` + strconv.Itoa(index) + `\u0000"`
}

// analyticsSchemaReadAgentIDRenames mirrors readAgentIdRenames,
// including its shipped v13 blind spots (documented in the pin):
// taken ids come only from projection_agents, and both collision
// guards (target taken, old id contained in another id) skip.
func analyticsSchemaReadAgentIDRenames(ctx context.Context, ex analyticsSchemaExec) ([]analyticsSchemaAgentIDRename, error) {
	type candidate struct {
		oldID         string
		workspacePath *string
	}
	candidates, err := func() ([]candidate, error) {
		rows, err := ex.QueryContext(ctx,
			`SELECT agent_id, json_extract(agent_json, '$.workspacePath') AS workspace_path
			 FROM projection_agents
			 WHERE agent_id LIKE 'bot-%'`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		out := make([]candidate, 0)
		for rows.Next() {
			var agentID, workspacePath any
			if err := rows.Scan(&agentID, &workspacePath); err != nil {
				return nil, err
			}
			id, ok := analyticsSchemaStringValue(agentID)
			if !ok {
				continue
			}
			var ws *string
			if text, isText := analyticsSchemaStringValue(workspacePath); isText {
				ws = &text
			}
			out = append(out, candidate{oldID: id, workspacePath: ws})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}()
	if err != nil {
		return nil, err
	}
	taken, err := func() (map[string]bool, error) {
		rows, err := ex.QueryContext(ctx, "SELECT agent_id FROM projection_agents")
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		set := make(map[string]bool)
		for rows.Next() {
			var agentID any
			if err := rows.Scan(&agentID); err != nil {
				return nil, err
			}
			if id, ok := analyticsSchemaStringValue(agentID); ok {
				set[id] = true
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return set, nil
	}()
	if err != nil {
		return nil, err
	}
	renames := make([]analyticsSchemaAgentIDRename, 0, len(candidates))
	for _, row := range candidates {
		if !analyticsSchemaIsGeneratedAgentID(row.oldID) {
			continue
		}
		newID := "agent-" + row.oldID[len("bot-"):]
		if taken[newID] {
			continue
		}
		if analyticsSchemaContainedInAnotherID(row.oldID, taken) {
			continue
		}
		renames = append(renames, analyticsSchemaAgentIDRename{
			oldID: row.oldID, newID: newID, workspacePath: row.workspacePath,
		})
	}
	return renames, nil
}

// analyticsSchemaContainedInAnotherID mirrors containedInAnotherId.
func analyticsSchemaContainedInAnotherID(agentID string, taken map[string]bool) bool {
	for candidate := range taken {
		if candidate != agentID && strings.Contains(candidate, agentID) {
			return true
		}
	}
	return false
}

// analyticsSchemaLegacyWorkspaceRoots mirrors legacyWorkspaceRoots:
// full absolute prefixes only, POSIX and Windows separators, both
// the raw and the JSON-escaped spellings.
func analyticsSchemaLegacyWorkspaceRoots(renames []analyticsSchemaAgentIDRename) []analyticsSchemaSubstitution {
	roots := make(map[string]analyticsSchemaSubstitution)
	for _, rename := range renames {
		if rename.workspacePath == nil {
			continue
		}
		workspacePath := *rename.workspacePath
		for _, separator := range []string{"/", "\\"} {
			root := strings.Join([]string{"OpenBot", "Bots", ""}, separator)
			suffix := separator + root + rename.oldID
			if !strings.HasSuffix(workspacePath, suffix) {
				continue
			}
			from := workspacePath[:len(workspacePath)-len(suffix)] + separator + root
			to := from[:len(from)-len("Bots"+separator)] + "Agents" + separator
			for _, pair := range [][2]string{
				{from, to},
				{analyticsSchemaJSONEscape(from), analyticsSchemaJSONEscape(to)},
			} {
				roots[pair[0]] = analyticsSchemaSubstitution{from: pair[0], to: pair[1]}
			}
		}
	}
	out := make([]analyticsSchemaSubstitution, 0, len(roots))
	for _, root := range roots {
		out = append(out, root)
	}
	return out
}

// analyticsSchemaJSONEscape mirrors jsonEscape
// (JSON.stringify(value).slice(1, -1)), without Go's HTML escaping.
func analyticsSchemaJSONEscape(value string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return value
	}
	encoded := strings.TrimSuffix(buf.String(), "\n")
	if len(encoded) >= 2 {
		return encoded[1 : len(encoded)-1]
	}
	return encoded
}

// analyticsSchemaIsPreservedText mirrors isPreservedText: memory
// sentences stay exactly as written.
func analyticsSchemaIsPreservedText(table, column string) bool {
	return table == "projection_agent_memories" && (column == "text" || column == "normalized_text")
}

// analyticsSchemaTextColumnTables mirrors textColumnTables: every
// table but schema_migrations, its TEXT-typed columns minus the
// preserved memory text.
func analyticsSchemaTextColumnTables(ctx context.Context, ex analyticsSchemaExec) ([]analyticsSchemaTextTable, error) {
	names, err := func() ([]string, error) {
		rows, err := ex.QueryContext(ctx,
			`SELECT name FROM sqlite_master
			 WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_migrations'`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		out := make([]string, 0)
		for rows.Next() {
			var name any
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			if text, ok := analyticsSchemaStringValue(name); ok {
				out = append(out, text)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}()
	if err != nil {
		return nil, err
	}
	tables := make([]analyticsSchemaTextTable, 0, len(names))
	for _, name := range names {
		cols, err := analyticsSchemaTableColumns(ctx, ex, name)
		if err != nil {
			return nil, err
		}
		columns := make([]string, 0)
		for _, col := range cols {
			if !strings.EqualFold(col.typ, "TEXT") {
				continue
			}
			if analyticsSchemaIsPreservedText(name, col.name) {
				continue
			}
			columns = append(columns, col.name)
		}
		if len(columns) > 0 {
			tables = append(tables, analyticsSchemaTextTable{name: name, columns: columns})
		}
	}
	return tables, nil
}

// analyticsSchemaSubstituteAll mirrors substituteAll: batches of
// 16, one UPDATE OR REPLACE per table, every TEXT column rewritten
// together, LIKE-guarded by the same batch's from-values.
func analyticsSchemaSubstituteAll(ctx context.Context, ex analyticsSchemaExec, tables []analyticsSchemaTextTable, substitutions []analyticsSchemaSubstitution) error {
	for offset := 0; offset < len(substitutions); offset += analyticsSchemaSubstitutionBatch {
		end := offset + analyticsSchemaSubstitutionBatch
		if end > len(substitutions) {
			end = len(substitutions)
		}
		batch := substitutions[offset:end]
		for _, table := range tables {
			parameters := make([]any, 0)
			assignments := make([]string, 0, len(table.columns))
			for _, column := range table.columns {
				expression := analyticsSchemaQuoteIdentifier(column)
				for _, sub := range batch {
					expression = "replace(" + expression + ", ?, ?)"
					parameters = append(parameters, sub.from, sub.to)
				}
				assignments = append(assignments, analyticsSchemaQuoteIdentifier(column)+" = "+expression)
			}
			matches := make([]string, 0)
			for _, column := range table.columns {
				for _, sub := range batch {
					matches = append(matches, analyticsSchemaQuoteIdentifier(column)+` LIKE ? ESCAPE '\'`)
					parameters = append(parameters, analyticsSchemaLikePattern(sub.from))
				}
			}
			query := "UPDATE OR REPLACE " + analyticsSchemaQuoteIdentifier(table.name) +
				" SET " + strings.Join(assignments, ", ") +
				" WHERE " + strings.Join(matches, " OR ")
			if _, err := ex.ExecContext(ctx, query, parameters...); err != nil {
				return err
			}
		}
	}
	return nil
}

// analyticsSchemaLikePattern mirrors likePattern (escape order:
// backslash, then %, then _).
func analyticsSchemaLikePattern(search string) string {
	escaped := strings.ReplaceAll(search, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, "%", `\%`)
	escaped = strings.ReplaceAll(escaped, "_", `\_`)
	return "%" + escaped + "%"
}
