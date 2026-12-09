package teamapi

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// Workflow portable exporter (workflows-portable-v1): the Go port of
// Bun's encodeWorkflowFile (packages/contracts/src/ipc-workflow-file.ts)
// behind WorkflowFileExporter.source (src/main/workflow-file-export.ts).
// The wf_misc lane declared the /v1/workflows/export route behind the
// WorkflowPortableExporter seam; this file is the real producer that
// seam was waiting for. It rewrites the graph's live ids onto portable
// reference/asset keys (agent-1, channel-1, file-1), collects the
// reference and asset tables, and answers the codec's problem variants
// (secret / asset-missing / asset-too-large / too-large) instead of a
// file when the graph cannot travel. Attach with
// WithWorkflowProducerCapabilities (workflow_producers_caps.go); the
// capability announces only with a producer wired.
//
// Producer seams (all injected, all optional-safe): Agents lists the
// host agents by id (unknown ids rewrite to "" exactly like Bun's map
// miss), ChannelName resolves a channel id to its display name,
// Attachment stats one file id (found=false mirrors Bun's absent asset;
// an error fails the export), Timezone feeds the trigger timezone
// resolution, AppVersion stamps minAppVersion, and HasSecret overrides
// the built-in secret detector. The default detector ports the format
// rules of Bun's redactSecrets (@openbot/logging): credential
// assignments, bearer/auth headers, known token prefixes, webhook
// URLs, JWTs, PEM keys, cookie/query secrets and URL passwords. Bun
// additionally masks values the host registered as secrets; this host
// has no registered-secret registry to consult, so a stricter detector
// is the coordinator's HasSecret seam — the format rules alone err
// toward blocking the export, never toward leaking.

// WorkflowPortableAgentRef is one agent row the exporter can resolve.
type WorkflowPortableAgentRef struct {
	ID    string
	Name  string
	Title string
}

// WorkflowPortableAttachment is the stat answer for one file id.
type WorkflowPortableAttachment struct {
	Name string
	Type string
	Size int64
}

// WorkflowPortableProducer produces portable exports over the injected
// seams. The zero value exports with empty agent/channel/asset tables
// (every reference blanks, every file reports asset-missing) — wire the
// seams the daemon owns (agent list, channel names, attachment stats)
// before announcing.
type WorkflowPortableProducer struct {
	Agents      func(ctx context.Context) ([]WorkflowPortableAgentRef, error)
	ChannelName func(ctx context.Context, channelID string) (string, bool, error)
	Attachment  func(ctx context.Context, fileID string) (WorkflowPortableAttachment, bool, error)
	Timezone    func() string
	AppVersion  string
	HasSecret   func(string) bool
}

// Portable wire constants (ipc-workflow-file.ts): the file format tag,
// version, graph format mirror (WORKFLOW_FORMAT) and BYTE limits
// (INPUT_LIMITS.workflowGraphBytes = 1 MiB, ATTACHMENT_LIMITS:
// file 100 MiB, total 250 MiB).
const (
	workflowPortableFormat     = "openbot.workflow"
	workflowPortableVersion    = 1
	workflowPortableGraphBytes = 1024 * 1024
	workflowPortableFileBytes  = 100 * 1024 * 1024
	workflowPortableTotalBytes = 250 * 1024 * 1024
	workflowPortableStepField  = "stepName" // WORKFLOW_STEP_NAME_FIELD
)

// workflowPortableIDField is one id-bearing node field (WorkflowIdField
// in ipc-workflow-nodes.ts): which field carries which id kind.
type workflowPortableIDField struct {
	name string
	kind string // agent | channel | connection | place | file | account
}

// workflowPortableIDFields mirrors WORKFLOW_NODE_REGISTRY's id specs
// per node kind (the only kinds whose specs carry an id).
var workflowPortableIDFields = map[string][]workflowPortableIDField{
	"trigger": {{"connectionId", "connection"}, {"placeId", "place"}},
	"agent":   {{"agentId", "agent"}},
	"output":  {{"connectionId", "connection"}, {"placeId", "place"}, {"channelId", "channel"}},
	"asset":   {{"fileId", "file"}},
	"image":   {{"account", "account"}},
}

// workflowPortableFollowsTrigger mirrors workflowIdFollowsTrigger: a
// connection/place field holding the literal "trigger" follows the
// trigger node and is never rewritten (nor linked).
func workflowPortableFollowsTrigger(field workflowPortableIDField, value string) bool {
	return value == "trigger" && (field.kind == "connection" || field.kind == "place")
}

func workflowPortableFieldText(fields map[string]any, name string) string {
	if value, ok := fields[name].(string); ok {
		return value
	}
	return ""
}

// workflowPortableStepName mirrors workflowFileStepName: the trimmed
// stepName field, else the node kind.
func workflowPortableStepName(node WorkflowNode) string {
	if name := strings.TrimSpace(workflowPortableFieldText(node.Fields, workflowPortableStepField)); name != "" {
		return name
	}
	return node.Kind
}

// workflowPortableNeeds mirrors workflowFileNeeds: deduped agent,
// channel and file ids in graph encounter order.
func workflowPortableNeeds(graph *WorkflowGraph) (agents, channels, files []string) {
	seen := map[string]bool{}
	add := func(kind, value string) {
		key := kind + "\x00" + value
		if seen[key] {
			return
		}
		seen[key] = true
		switch kind {
		case "agent":
			agents = append(agents, value)
		case "channel":
			channels = append(channels, value)
		case "file":
			files = append(files, value)
		}
	}
	for _, node := range graph.Nodes {
		for _, field := range workflowPortableIDFields[node.Kind] {
			if value := workflowPortableFieldText(node.Fields, field.name); value != "" {
				add(field.kind, value)
			}
		}
	}
	return agents, channels, files
}

// workflowPortableKeyed mirrors the keyed() helper: stable prefixed
// keys (agent-1, channel-1, file-1) in first-encounter order.
type workflowPortableKeyed[T any] struct {
	prefix string
	keys   map[string]string
	values map[string]T
	order  []string // ids in encounter order
}

func newWorkflowPortableKeyed[T any](prefix string) *workflowPortableKeyed[T] {
	return &workflowPortableKeyed[T]{prefix: prefix, keys: map[string]string{}, values: map[string]T{}}
}

func (k *workflowPortableKeyed[T]) key(id string, makeValue func() T) string {
	if known, ok := k.keys[id]; ok {
		return known
	}
	next := k.prefix + workflowPortableItoa(len(k.order)+1)
	k.keys[id] = next
	k.values[next] = makeValue()
	k.order = append(k.order, id)
	return next
}

func workflowPortableItoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// workflowPortableReference is one references-table entry.
type workflowPortableReference struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
}

// workflowPortableFileAsset is one assets-table entry. Data stays empty
// in the host export: the client fills the bytes from the file store
// (Bun fillWorkflowFileText), the host only strips secrets/ids here.
type workflowPortableFileAsset struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Data string `json:"data"`
}

// workflowPortableLink is one connection/place link ({node, app}).
type workflowPortableLink struct {
	Node string `json:"node"`
	App  string `json:"app"`
}

// workflowPortableFile is the exported file body (WorkflowFile).
type workflowPortableFile struct {
	Format        string                               `json:"format"`
	Version       int                                  `json:"version"`
	GraphFormat   int64                                `json:"graphFormat"`
	MinAppVersion string                               `json:"minAppVersion"`
	Title         string                               `json:"title"`
	Graph         WorkflowGraph                        `json:"graph"`
	References    map[string]workflowPortableReference `json:"references"`
	Links         []workflowPortableLink               `json:"links"`
	Assets        map[string]workflowPortableFileAsset `json:"assets"`
}

// workflowPortableSource is the encode input (WorkflowFileSource):
// resolved tables plus the secret detector.
type workflowPortableSource struct {
	title      string
	graph      *WorkflowGraph
	appVersion string
	timezone   string
	agents     map[string]WorkflowPortableAgentRef
	channels   map[string]string
	assets     map[string]WorkflowPortableAttachment
	hasSecret  func(string) bool
}

// encodeWorkflowPortableFile mirrors encodeWorkflowFile: rewrite ids,
// then (in Bun's order) first problem wins, too-large, secret scan.
func encodeWorkflowPortableFile(source workflowPortableSource) (WorkflowPortableExport, error) {
	agentKeys := newWorkflowPortableKeyed[workflowPortableReference]("agent-")
	channelKeys := newWorkflowPortableKeyed[workflowPortableReference]("channel-")
	assetKeys := newWorkflowPortableKeyed[workflowPortableFileAsset]("file-")
	links := []workflowPortableLink{}
	uses := map[string]WorkflowPortableAsset{} // fileId -> first {key-less node/step}
	var problems []WorkflowPortableProblem

	portableField := func(node WorkflowNode, field workflowPortableIDField, value string) string {
		switch field.kind {
		case "agent":
			agent, ok := source.agents[value]
			if !ok {
				return ""
			}
			return agentKeys.key(value, func() workflowPortableReference {
				return workflowPortableReference{Kind: "agent", Name: agent.Name, Title: agent.Title}
			})
		case "channel":
			name, ok := source.channels[value]
			if !ok {
				return ""
			}
			return channelKeys.key(value, func() workflowPortableReference {
				return workflowPortableReference{Kind: "channel", Name: name}
			})
		case "file":
			step := workflowPortableStepName(node)
			asset, ok := source.assets[value]
			if !ok {
				problems = append(problems, WorkflowPortableProblem{Kind: "asset-missing", Node: node.ID, Step: step})
				return ""
			}
			if asset.Size > workflowPortableFileBytes {
				problems = append(problems, WorkflowPortableProblem{Kind: "asset-too-large", Node: node.ID, Step: step})
				return ""
			}
			if _, seen := uses[value]; !seen {
				uses[value] = WorkflowPortableAsset{Node: node.ID, Step: step}
			}
			return assetKeys.key(value, func() workflowPortableFileAsset {
				return workflowPortableFileAsset{Name: asset.Name, Type: asset.Type}
			})
		}
		return ""
	}

	nodes := make([]WorkflowNode, 0, len(source.graph.Nodes))
	for _, node := range source.graph.Nodes {
		fields := make(map[string]any, len(node.Fields)+1)
		for name, value := range node.Fields {
			fields[name] = value
		}
		// resolvedTimezone: a scheduled trigger without a timezone
		// field gains the host timezone.
		if node.Kind == "trigger" && len(node.Schedule) > 0 &&
			workflowPortableFieldText(node.Fields, "timezone") == "" && source.timezone != "" {
			fields["timezone"] = source.timezone
		}
		needsLink := false
		for _, field := range workflowPortableIDFields[node.Kind] {
			value := workflowPortableFieldText(node.Fields, field.name)
			if value == "" || workflowPortableFollowsTrigger(field, value) {
				continue
			}
			if field.kind == "connection" || field.kind == "place" {
				needsLink = true
			}
			fields[field.name] = portableField(node, field, value)
		}
		if needsLink {
			appField := ""
			switch node.Kind {
			case "trigger":
				appField = "trigger"
			case "output":
				appField = "target"
			}
			if appField != "" {
				links = append(links, workflowPortableLink{Node: node.ID, App: workflowPortableFieldText(node.Fields, appField)})
			}
		}
		rewritten := node
		rewritten.Fields = fields
		nodes = append(nodes, rewritten)
	}

	if len(problems) > 0 {
		return WorkflowPortableExport{Assets: []WorkflowPortableAsset{}, Problem: &problems[0]}, nil
	}

	graph := *source.graph
	graph.Nodes = nodes

	var declared int64
	for _, fileID := range assetKeys.order {
		if asset, ok := source.assets[fileID]; ok {
			declared += asset.Size
		}
	}
	graphJSON, err := json.Marshal(&graph)
	if err != nil {
		return WorkflowPortableExport{}, err
	}
	if declared > workflowPortableTotalBytes || len(graphJSON) > workflowPortableGraphBytes {
		problem := WorkflowPortableProblem{Kind: "too-large"}
		return WorkflowPortableExport{Assets: []WorkflowPortableAsset{}, Problem: &problem}, nil
	}

	if secrets := workflowPortableSecretFields(source, source.title, &graph); len(secrets) > 0 {
		problem := WorkflowPortableProblem{Kind: "secret", Fields: secrets}
		return WorkflowPortableExport{Assets: []WorkflowPortableAsset{}, Problem: &problem}, nil
	}

	references := make(map[string]workflowPortableReference, len(agentKeys.values)+len(channelKeys.values))
	for key, ref := range agentKeys.values {
		references[key] = ref
	}
	for key, ref := range channelKeys.values {
		references[key] = ref
	}
	assets := assetKeys.values
	if assets == nil {
		assets = map[string]workflowPortableFileAsset{}
	}
	file := workflowPortableFile{
		Format:        workflowPortableFormat,
		Version:       workflowPortableVersion,
		GraphFormat:   workflowHostFormat,
		MinAppVersion: source.appVersion,
		Title:         source.title,
		Graph:         graph,
		References:    references,
		Links:         links,
		Assets:        assets,
	}
	text, err := json.Marshal(file)
	if err != nil {
		return WorkflowPortableExport{}, err
	}
	out := make([]WorkflowPortableAsset, 0, len(assetKeys.order))
	for _, fileID := range assetKeys.order {
		use := uses[fileID]
		out = append(out, WorkflowPortableAsset{
			Key:    assetKeys.keys[fileID],
			FileID: fileID,
			Node:   use.Node,
			Step:   use.Step,
		})
	}
	return WorkflowPortableExport{Text: workflowStrPtr(string(text)), Assets: out}, nil
}

// workflowPortableSecretFields mirrors secretFields: the title first
// (empty node/step), then every string field the detector flags, in
// graph order.
func workflowPortableSecretFields(source workflowPortableSource, title string, graph *WorkflowGraph) []WorkflowPortableSecretField {
	var fields []WorkflowPortableSecretField
	if source.hasSecret(title) {
		fields = append(fields, WorkflowPortableSecretField{Node: "", Step: "", Field: "title"})
	}
	for _, node := range graph.Nodes {
		step := workflowPortableStepName(node)
		for name, value := range node.Fields {
			text, ok := value.(string)
			if !ok || text == "" {
				continue
			}
			if source.hasSecret(text) {
				fields = append(fields, WorkflowPortableSecretField{Node: node.ID, Step: step, Field: name})
			}
		}
	}
	return fields
}

// ExportWorkflow implements WorkflowPortableExporter (Bun
// WorkflowFileExporter.source): resolve the needs tables through the
// seams, then encode. Seam failures fail the export; absent agents,
// channels and files degrade exactly like Bun's map misses.
func (p *WorkflowPortableProducer) ExportWorkflow(ctx context.Context, detail *WorkflowDetail) (WorkflowPortableExport, error) {
	if p == nil || detail == nil {
		return WorkflowPortableExport{}, errInvalid("workflow detail required")
	}
	agentIDs, channelIDs, fileIDs := workflowPortableNeeds(&detail.Graph)

	agents := map[string]WorkflowPortableAgentRef{}
	if p.Agents != nil {
		rows, err := p.Agents(ctx)
		if err != nil {
			return WorkflowPortableExport{}, err
		}
		wanted := map[string]bool{}
		for _, id := range agentIDs {
			wanted[id] = true
		}
		for _, row := range rows {
			if wanted[row.ID] {
				agents[row.ID] = row
			}
		}
	}
	channels := map[string]string{}
	if p.ChannelName != nil {
		for _, id := range channelIDs {
			name, found, err := p.ChannelName(ctx, id)
			if err != nil {
				return WorkflowPortableExport{}, err
			}
			if found && name != "" {
				channels[id] = name
			}
		}
	}
	assets := map[string]WorkflowPortableAttachment{}
	if p.Attachment != nil {
		for _, id := range fileIDs {
			asset, found, err := p.Attachment(ctx, id)
			if err != nil {
				return WorkflowPortableExport{}, err
			}
			if found {
				assets[id] = asset
			}
		}
	}
	timezone := ""
	if p.Timezone != nil {
		timezone = p.Timezone()
	}
	hasSecret := p.HasSecret
	if hasSecret == nil {
		hasSecret = workflowProducerContainsSecret
	}
	return encodeWorkflowPortableFile(workflowPortableSource{
		title:      detail.Summary.Title,
		graph:      &detail.Graph,
		appVersion: p.AppVersion,
		timezone:   timezone,
		agents:     agents,
		channels:   channels,
		assets:     assets,
		hasSecret:  hasSecret,
	})
}

// --- default secret detector (Bun redactSecrets format rules) --------

// The patterns below port the format-rule regexes of
// @openbot/logging redactSecrets (index.ts at the pin). RE2 has no
// lookahead/lookbehind, so boundary assertions become consumed prefix
// classes — detection only needs a match, not a span.
var (
	workflowProducerBearerPattern = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	workflowProducerAuthPattern   = regexp.MustCompile(`(?i)authorization["']?\s*[=:]+\s*[A-Za-z][A-Za-z0-9_-]{0,31}\s+[A-Za-z0-9._~+/=-]{8,}`)
	workflowProducerAssignPattern = regexp.MustCompile(`(?i)["']?[A-Za-z0-9_.-]{0,64}(?:password|passwd|passphrase|secret|token|credential|authorization|cookie|api[_-]?key|private[_-]?key|signing[_-]?key)[A-Za-z0-9_.-]{0,64}["']?\s*[=:]+\s*("[^"]*"|'[^']*'|[^\s,;)}\]]+)`)
	workflowProducerBareKeyPat    = regexp.MustCompile(`(?i)"keys?"\s*:\s*("[^"]*"|'[^']*'|[^\s,;)}\]]+)`)
	workflowProducerPrefixPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(?:(?:sk-ant|sk-|sk_|xai-|ghp_|gho_|ghu_|ghr_|ghs_|github_pat_|AKIA|xox[abeoprs]-|xapp-|glpat-|rk_live_|rk_test_)[A-Za-z0-9._-]{8,}|whsec_[A-Za-z0-9+/=._-]{8,}|AIza[A-Za-z0-9_-]{30,}|(?:npm|hf|gsk)_[A-Za-z0-9]{30,}|ASIA[A-Z0-9]{16}|ya29\.[A-Za-z0-9_-]{20,}|oba1\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}|1//0[A-Za-z0-9_-]{20,}|GOCSPX-[A-Za-z0-9_-]{20,}|(?:bot)?[0-9]{6,12}:[A-Za-z0-9_-]{35})`)
	workflowProducerWebhookPat    = regexp.MustCompile(`(?i)https://(?:hooks\.slack\.com/(?:services|workflows|triggers)/|(?:(?:canary|ptb)\.)?discord(?:app)?\.com/api/(?:v[0-9]+/)?webhooks/)[^\s"'<>?#)\]]+`)
	workflowProducerJWTPattern    = regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`)
	workflowProducerPEMPattern    = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]{0,40}PRIVATE KEY-----`)
	workflowProducerCookiePattern = regexp.MustCompile(`(?i)\bcookie["']?\s*:\s*["']?[^\s=;,"'\\]{1,256}=`)
	workflowProducerQueryPattern  = regexp.MustCompile(`[?&](?:key|code|ticket|sig)=([^&#\s"'<>)\]]{8,})`)
	workflowProducerURLPassPat    = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]{0,31}://[^\s:/?#@[\]"'<>]{0,256}:[^\s/?#@"'<>]{1,256}@`)
)

func workflowProducerSecretValue(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		value = value[1 : len(value)-1]
	}
	return value != "" && value != "[redacted]"
}

// workflowProducerContainsSecret reports whether text carries a secret
// under the format rules (the target of Bun's hasSecret, which is
// redactSecrets(text) !== text without the email rule).
func workflowProducerContainsSecret(text string) bool {
	if workflowProducerBearerPattern.MatchString(text) ||
		workflowProducerAuthPattern.MatchString(text) ||
		workflowProducerPrefixPattern.MatchString(text) ||
		workflowProducerWebhookPat.MatchString(text) ||
		workflowProducerJWTPattern.MatchString(text) ||
		workflowProducerPEMPattern.MatchString(text) ||
		workflowProducerCookiePattern.MatchString(text) ||
		workflowProducerURLPassPat.MatchString(text) {
		return true
	}
	for _, pattern := range []*regexp.Regexp{workflowProducerAssignPattern, workflowProducerBareKeyPat} {
		if match := pattern.FindStringSubmatch(text); match != nil && workflowProducerSecretValue(match[1]) {
			return true
		}
	}
	if match := workflowProducerQueryPattern.FindStringSubmatch(text); match != nil {
		for _, ch := range match[1] {
			if ch >= '0' && ch <= '9' {
				return true
			}
		}
	}
	return false
}
