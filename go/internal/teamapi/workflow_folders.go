package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Workflow folders (inventory §6 workflows, §11 L5): the
// `workflow-folders-v1` surface — POST /v1/workflow-folders (read)
// and POST /v1/workflow-folders/actions — over the versioned JSON
// file the Bun host keeps at `<userData>/openbot-workflow-folders-v1.json`
// (src/backend/workflow-folders-store.ts at fork pin 5221b9a222):
// `{version:1, revision, folders:[{id,name}], placement}` where
// placement maps workflowId -> folderId. The file shape is the Bun
// shape, so a Bun-written file loads here and vice versa.
//
// Announced capability (route + producer + test): workflow-folders-v1
// — both routes are served by WithWorkflowFolders over this store
// and the WorkflowStore's id list. OnChanged fires after a mutating
// action actually changes the snapshot (the daemon emits the
// `workflow-folders-changed` bridge event from it; Bun parity: the
// store notifies listeners only on commit).
//
// Visibility mirrors the Bun route simplified to this host's hidden
// set (see workflows.go): placements pointing at deleted workflows
// prune out of every answer; a folder whose placements are all
// hidden drops out of the shown folders; an action touching a
// hidden or unknown workflow answers 404 workflow not found.

const (
	workflowFolderLimit      = 200
	workflowFolderNameLimit  = 80
	workflowPlacementLimit   = 10000
	workflowActionIDLimit    = 1000
	workflowFoldersStoredVer = 1
)

// WorkflowFoldersFileName is the store file inside userData (the Bun
// WORKFLOW_FOLDERS_FILE).
const WorkflowFoldersFileName = "openbot-workflow-folders-v1.json"

// WorkflowFoldersReadRoute is POST /v1/workflow-folders (read the
// snapshot).
const WorkflowFoldersReadRoute = "/v1/workflow-folders"

// WorkflowFoldersActionsRoute is POST /v1/workflow-folders/actions
// (apply one folder action, answer the new snapshot).
const WorkflowFoldersActionsRoute = "/v1/workflow-folders/actions"

// WorkflowFoldersCapability is the workflow-folders-v1 capability name.
const WorkflowFoldersCapability = "workflow-folders-v1"

// WorkflowFolder is one folder (`{id, name}`).
type WorkflowFolder struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// WorkflowFoldersSnapshot is the wire snapshot: revision, folders and
// the workflowId -> folderId placement map.
type WorkflowFoldersSnapshot struct {
	Revision  int64             `json:"revision"`
	Folders   []WorkflowFolder  `json:"folders"`
	Placement map[string]string `json:"placement"`
}

// workflowFolderAction is one decoded folder action (the codec's
// create/rename/delete/place union). FolderIDNull distinguishes an
// explicit null folderId (unplace) from an absent one; WorkflowIDsSet
// distinguishes an absent workflowIds from an empty list.
type workflowFolderAction struct {
	Type           string
	ID             string
	Name           string
	FolderID       string
	FolderIDNull   bool
	WorkflowIDs    []string
	WorkflowIDsSet bool
}

// workflowFolderRefusal is a refused folder change, mirroring
// WorkflowFolderRefusal reasons. Handlers map unknown-folder and
// unknown-workflow to 404 and the rest to 400 (the Bun route's
// NOT_FOUND set).
type workflowFolderRefusal struct{ reason string }

func (e *workflowFolderRefusal) Error() string {
	switch e.reason {
	case "name":
		return "invalid workflow folder name"
	case "folder-limit":
		return "workflow folder limit reached"
	case "placement-limit":
		return "workflow folder placement limit reached"
	case "unknown-folder":
		return "workflow folder not found"
	case "unknown-workflow":
		return "workflow not found"
	case "taken-id":
		return "invalid workflow folder"
	default:
		return "invalid workflow folder"
	}
}

func workflowFolderRefuse(reason string) error {
	return &workflowFolderRefusal{reason: reason}
}

// WorkflowFoldersStore is the persisted workflow-folders snapshot:
// an in-memory copy over the versioned JSON file, serialized by a
// mutex (the Bun store's operation semaphore).
type WorkflowFoldersStore struct {
	path     string
	mu       sync.Mutex
	snapshot WorkflowFoldersSnapshot
}

// LoadWorkflowFolders loads the store from userData. A missing file
// yields the empty snapshot (revision 0, no folders, no placement)
// with a nil error; a corrupt or wrong-version file yields an empty
// store plus the error (the daemon logs it and serves empty, exactly
// like the Bun host and the extras stores).
func LoadWorkflowFolders(userData string) (*WorkflowFoldersStore, error) {
	path := filepath.Join(userData, WorkflowFoldersFileName)
	s := &WorkflowFoldersStore{path: path, snapshot: emptyWorkflowFoldersSnapshot()}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	snapshot, err := decodeWorkflowFoldersFile(data)
	if err != nil {
		return s, err
	}
	s.snapshot = snapshot
	return s, nil
}

func emptyWorkflowFoldersSnapshot() WorkflowFoldersSnapshot {
	return WorkflowFoldersSnapshot{
		Revision:  0,
		Folders:   []WorkflowFolder{},
		Placement: map[string]string{},
	}
}

// decodeWorkflowFoldersFile parses and validates the stored file
// (the Bun decodeWorkflowFoldersSnapshot): revision a non-negative
// safe integer, at most 200 folders with identifier ids and names of
// 1..80 UTF-16 units (first id wins on duplicates), and a placement
// of at most 10_000 identifier pairs filtered to known folders.
func decodeWorkflowFoldersFile(data []byte) (WorkflowFoldersSnapshot, error) {
	var envelope struct {
		Version   *int64            `json:"version"`
		Revision  *int64            `json:"revision"`
		Folders   []map[string]any  `json:"folders"`
		Placement map[string]string `json:"placement"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return emptyWorkflowFoldersSnapshot(), fmt.Errorf("workflow folders: parse: %w", err)
	}
	if envelope.Version == nil || *envelope.Version != workflowFoldersStoredVer {
		return emptyWorkflowFoldersSnapshot(), fmt.Errorf("workflow folders: unsupported version")
	}
	if envelope.Revision == nil || *envelope.Revision < 0 {
		return emptyWorkflowFoldersSnapshot(), fmt.Errorf("workflow folders: invalid revision")
	}
	if len(envelope.Folders) > workflowFolderLimit {
		return emptyWorkflowFoldersSnapshot(), fmt.Errorf("workflow folders: too many folders")
	}
	folders := []WorkflowFolder{}
	known := map[string]bool{}
	for _, raw := range envelope.Folders {
		id, idOK := raw["id"].(string)
		name, nameOK := raw["name"].(string)
		if !idOK || !nameOK || !validWorkflowFolderIdentifier(id) ||
			name == "" || utf16Len(name) > workflowFolderNameLimit {
			return emptyWorkflowFoldersSnapshot(), fmt.Errorf("workflow folders: invalid folder")
		}
		if known[id] {
			continue
		}
		known[id] = true
		folders = append(folders, WorkflowFolder{ID: id, Name: name})
	}
	if len(envelope.Placement) > workflowPlacementLimit {
		return emptyWorkflowFoldersSnapshot(), fmt.Errorf("workflow folders: too many placements")
	}
	placement := map[string]string{}
	for workflowID, folderID := range envelope.Placement {
		if !validWorkflowFolderIdentifier(workflowID) || !validWorkflowFolderIdentifier(folderID) {
			return emptyWorkflowFoldersSnapshot(), fmt.Errorf("workflow folders: invalid placement")
		}
		if known[folderID] {
			placement[workflowID] = folderID
		}
	}
	return WorkflowFoldersSnapshot{
		Revision: *envelope.Revision, Folders: folders, Placement: placement,
	}, nil
}

func validWorkflowFolderIdentifier(id string) bool {
	return id != "" && utf16Len(id) <= 128
}

// Snapshot returns the pruned snapshot: placement entries whose
// workflow is not known drop out (the stored snapshot is never
// modified by a read, so resurrecting the id restores the entry).
func (s *WorkflowFoldersStore) Snapshot(known map[string]bool) WorkflowFoldersSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return prunedWorkflowFolders(s.snapshot, known)
}

func prunedWorkflowFolders(snapshot WorkflowFoldersSnapshot, known map[string]bool) WorkflowFoldersSnapshot {
	out := WorkflowFoldersSnapshot{
		Revision:  snapshot.Revision,
		Folders:   append([]WorkflowFolder{}, snapshot.Folders...),
		Placement: map[string]string{},
	}
	if out.Folders == nil {
		out.Folders = []WorkflowFolder{}
	}
	for workflowID, folderID := range snapshot.Placement {
		if known[workflowID] {
			out.Placement[workflowID] = folderID
		}
	}
	return out
}

// Mutate applies one action against the pruned snapshot and
// persists the result. It reports whether the snapshot changed
// (a no-op action — rename to the same name, place to the same
// placement — writes nothing and answers changed=false, the Bun
// commit rule). Refusals answer *workflowFolderRefusal.
func (s *WorkflowFoldersStore) Mutate(action workflowFolderAction, known map[string]bool) (WorkflowFoldersSnapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := prunedWorkflowFolders(s.snapshot, known)
	next, changed, err := applyWorkflowFolderAction(current, action, known)
	if err != nil {
		return WorkflowFoldersSnapshot{}, false, err
	}
	if !changed {
		return prunedWorkflowFolders(s.snapshot, known), false, nil
	}
	if err := s.persistLocked(next); err != nil {
		return WorkflowFoldersSnapshot{}, false, err
	}
	s.snapshot = next
	return prunedWorkflowFolders(s.snapshot, known), true, nil
}

func (s *WorkflowFoldersStore) persistLocked(snapshot WorkflowFoldersSnapshot) error {
	body := struct {
		Version   int64             `json:"version"`
		Revision  int64             `json:"revision"`
		Folders   []WorkflowFolder  `json:"folders"`
		Placement map[string]string `json:"placement"`
	}{
		Version:   workflowFoldersStoredVer,
		Revision:  snapshot.Revision,
		Folders:   snapshot.Folders,
		Placement: snapshot.Placement,
	}
	return store.WriteJSONAtomic(s.path, body, 0o644)
}

// applyWorkflowFolderAction mirrors applyWorkflowFolderAction
// (ipc-workflow-folders.ts) exactly, including its no-op identity
// returns (reported here as changed=false).
func applyWorkflowFolderAction(current WorkflowFoldersSnapshot, action workflowFolderAction, known map[string]bool) (WorkflowFoldersSnapshot, bool, error) {
	revision := current.Revision + 1
	switch action.Type {
	case "create":
		if len(current.Folders) >= workflowFolderLimit {
			return current, false, workflowFolderRefuse("folder-limit")
		}
		for _, folder := range current.Folders {
			if folder.ID == action.ID {
				return current, false, workflowFolderRefuse("taken-id")
			}
		}
		name, err := workflowFolderName(action.Name)
		if err != nil {
			return current, false, err
		}
		placement := current.Placement
		if action.WorkflowIDsSet {
			placed, err := workflowFolderPlaced(current.Placement, action.WorkflowIDs, action.ID, known)
			if err != nil {
				return current, false, err
			}
			placement = placed
		}
		return WorkflowFoldersSnapshot{
			Revision:  revision,
			Folders:   append(append([]WorkflowFolder{}, current.Folders...), WorkflowFolder{ID: action.ID, Name: name}),
			Placement: placement,
		}, true, nil
	case "rename":
		index := workflowFolderIndex(current, action.FolderID)
		if index < 0 {
			return current, false, workflowFolderRefuse("unknown-folder")
		}
		name, err := workflowFolderName(action.Name)
		if err != nil {
			return current, false, err
		}
		if name == current.Folders[index].Name {
			return current, false, nil
		}
		folders := append([]WorkflowFolder{}, current.Folders...)
		folders[index].Name = name
		return WorkflowFoldersSnapshot{
			Revision: revision, Folders: folders, Placement: current.Placement,
		}, true, nil
	case "delete":
		index := workflowFolderIndex(current, action.FolderID)
		if index < 0 {
			return current, false, workflowFolderRefuse("unknown-folder")
		}
		folders := append([]WorkflowFolder{}, current.Folders[:index]...)
		folders = append(folders, current.Folders[index+1:]...)
		placement := map[string]string{}
		for workflowID, folderID := range current.Placement {
			if folderID != action.FolderID {
				placement[workflowID] = folderID
			}
		}
		return WorkflowFoldersSnapshot{
			Revision: revision, Folders: folders, Placement: placement,
		}, true, nil
	case "place":
		var placement map[string]string
		if action.FolderIDNull {
			if len(action.WorkflowIDs) > workflowActionIDLimit {
				return current, false, workflowFolderRefuse("placement-limit")
			}
			placement = cloneWorkflowPlacement(current.Placement)
			for _, workflowID := range action.WorkflowIDs {
				delete(placement, workflowID)
			}
		} else {
			if workflowFolderIndex(current, action.FolderID) < 0 {
				return current, false, workflowFolderRefuse("unknown-folder")
			}
			placed, err := workflowFolderPlaced(current.Placement, action.WorkflowIDs, action.FolderID, known)
			if err != nil {
				return current, false, err
			}
			placement = placed
		}
		if workflowSamePlacement(placement, current.Placement) {
			return current, false, nil
		}
		return WorkflowFoldersSnapshot{
			Revision: revision, Folders: current.Folders, Placement: placement,
		}, true, nil
	default:
		return current, false, workflowFolderRefuse("unknown-folder")
	}
}

func workflowFolderIndex(snapshot WorkflowFoldersSnapshot, folderID string) int {
	for i, folder := range snapshot.Folders {
		if folder.ID == folderID {
			return i
		}
	}
	return -1
}

func workflowFolderName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || utf16Len(trimmed) > workflowFolderNameLimit {
		return "", workflowFolderRefuse("name")
	}
	return trimmed, nil
}

func workflowFolderPlaced(placement map[string]string, workflowIDs []string, folderID string, known map[string]bool) (map[string]string, error) {
	if len(workflowIDs) > workflowActionIDLimit {
		return nil, workflowFolderRefuse("placement-limit")
	}
	next := cloneWorkflowPlacement(placement)
	seen := map[string]bool{}
	for _, workflowID := range workflowIDs {
		if seen[workflowID] {
			continue
		}
		seen[workflowID] = true
		if !known[workflowID] {
			return nil, workflowFolderRefuse("unknown-workflow")
		}
		next[workflowID] = folderID
	}
	if len(next) > workflowPlacementLimit {
		return nil, workflowFolderRefuse("placement-limit")
	}
	return next, nil
}

func cloneWorkflowPlacement(placement map[string]string) map[string]string {
	out := make(map[string]string, len(placement))
	for workflowID, folderID := range placement {
		out[workflowID] = folderID
	}
	return out
}

func workflowSamePlacement(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for workflowID, folderID := range left {
		if right[workflowID] != folderID {
			return false
		}
	}
	return true
}

// WorkflowFoldersDeps is the attach surface for WithWorkflowFolders.
// Workflows supplies the known/visible workflow id sets. OnChanged,
// when set, fires after a mutating action changed the snapshot (the
// daemon emits `workflow-folders-changed` from it).
type WorkflowFoldersDeps struct {
	Store     *WorkflowFoldersStore
	Workflows *WorkflowStore
	OnChanged func()
}

// WithWorkflowFolders attaches the read/actions routes and announces
// workflow-folders-v1. Call it once at startup, after NewRouter and
// alongside WithWorkflows. Until it is called the routes do not
// exist (404) and the capability stays unannounced.
func (r *Router) WithWorkflowFolders(deps WorkflowFoldersDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range r.defs {
		if def.Name == WorkflowFoldersCapability {
			return []string{WorkflowFoldersCapability}
		}
	}
	r.routes = append(r.routes,
		Route{Method: "POST", Pattern: WorkflowFoldersReadRoute, Capability: WorkflowFoldersCapability, Handler: readWorkflowFolders(deps)},
		Route{Method: "POST", Pattern: WorkflowFoldersActionsRoute, Capability: WorkflowFoldersCapability, Handler: workflowFolderActions(deps)},
	)
	r.defs = append(r.defs, CapabilityDef{
		Name: WorkflowFoldersCapability,
		Routes: []RouteRef{
			{Method: "POST", Path: WorkflowFoldersReadRoute},
			{Method: "POST", Path: WorkflowFoldersActionsRoute},
		},
		Announced: true,
	})
	return []string{WorkflowFoldersCapability}
}

// workflowFolderSets resolves the known (all stored) and visible
// (not hidden-agent) workflow id sets for one request.
func workflowFolderSets(ctx context.Context, deps WorkflowFoldersDeps, req Request) (known, visible map[string]bool, err error) {
	summaries, err := deps.Workflows.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	known = make(map[string]bool, len(summaries))
	for _, summary := range summaries {
		known[summary.ID] = true
	}
	visible = known
	if len(req.HiddenAgents) > 0 {
		byWorkflow, err := deps.Workflows.AgentIDsByWorkflow(ctx)
		if err != nil {
			return nil, nil, err
		}
		visible = make(map[string]bool, len(known))
		for id := range known {
			if !workflowHidden(req, byWorkflow[id]) {
				visible[id] = true
			}
		}
	}
	return known, visible, nil
}

// shownWorkflowFolders mirrors shownFolders (route-workflow-folders.ts):
// placement filtered to the shown workflows; a folder drops out
// when it held placements and none of them remain shown (empty
// folders stay shown).
func shownWorkflowFolders(snapshot WorkflowFoldersSnapshot, shown map[string]bool) WorkflowFoldersSnapshot {
	placement := map[string]string{}
	filled := map[string]bool{}
	for workflowID, folderID := range snapshot.Placement {
		filled[folderID] = true
		if shown[workflowID] {
			placement[workflowID] = folderID
		}
	}
	kept := map[string]bool{}
	for _, folderID := range placement {
		kept[folderID] = true
	}
	folders := []WorkflowFolder{}
	for _, folder := range snapshot.Folders {
		if !filled[folder.ID] || kept[folder.ID] {
			folders = append(folders, folder)
		}
	}
	return WorkflowFoldersSnapshot{
		Revision: snapshot.Revision, Folders: folders, Placement: placement,
	}
}

func workflowFoldersDepsErr(deps WorkflowFoldersDeps) error {
	if deps.Store == nil || deps.Workflows == nil {
		return errUnsupported("Workflow folders are not supported by this connection.")
	}
	return nil
}

// readWorkflowFolders serves POST /v1/workflow-folders {} -> the
// shown snapshot.
func readWorkflowFolders(deps WorkflowFoldersDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := workflowFoldersDepsErr(deps); err != nil {
			return Result{}, err
		}
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		known, visible, err := workflowFolderSets(ctx, deps, req)
		if err != nil {
			return Result{}, err
		}
		snapshot := deps.Store.Snapshot(known)
		return Result{Status: http.StatusOK, Body: shownWorkflowFolders(snapshot, visible)}, nil
	}
}

// workflowFolderActions serves POST /v1/workflow-folders/actions
// with one exact-keyed action -> the shown new snapshot. Touched
// workflows must be visible (Bun requireUsable at manage level; this
// host enforces the hidden half only — see the file header).
func workflowFolderActions(deps WorkflowFoldersDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := workflowFoldersDepsErr(deps); err != nil {
			return Result{}, err
		}
		action, err := decodeWorkflowFolderAction(req.Body)
		if err != nil {
			return Result{}, err
		}
		known, visible, err := workflowFolderSets(ctx, deps, req)
		if err != nil {
			return Result{}, err
		}
		current := deps.Store.Snapshot(known)
		touched := workflowFolderTouchedIDs(action, current)
		for _, workflowID := range touched {
			if !visible[workflowID] {
				return Result{}, ErrWorkflowNotFound
			}
		}
		next, changed, err := deps.Store.Mutate(action, known)
		if err != nil {
			var refusal *workflowFolderRefusal
			if errors.As(err, &refusal) {
				if refusal.reason == "unknown-folder" || refusal.reason == "unknown-workflow" {
					return Result{}, &Error{Code: "not_found", Message: refusal.Error(), Status: 404}
				}
				return Result{}, errInvalid(refusal.Error())
			}
			return Result{}, err
		}
		if changed && deps.OnChanged != nil {
			deps.OnChanged()
		}
		return Result{Status: http.StatusOK, Body: shownWorkflowFolders(next, visible)}, nil
	}
}

// workflowFolderTouchedIDs mirrors folderWorkflowIds plus the
// action's own workflow ids (the Bun route's touched set).
func workflowFolderTouchedIDs(action workflowFolderAction, current WorkflowFoldersSnapshot) []string {
	touched := []string{}
	switch action.Type {
	case "create", "place":
		touched = append(touched, action.WorkflowIDs...)
	case "rename", "delete":
		for workflowID, folderID := range current.Placement {
			if folderID == action.FolderID {
				touched = append(touched, workflowID)
			}
		}
	}
	return touched
}

// decodeWorkflowFolderAction decodes one action with the codec's
// exact-key rule per type (workflow-folders-v1.ts /
// parseWorkflowFolderAction): unknown types and unexpected keys are
// 400 invalid, ids are identifiers and names are 1..80 UTF-16 units.
func decodeWorkflowFolderAction(body json.RawMessage) (workflowFolderAction, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil || probe == nil {
		return workflowFolderAction{}, errInvalid("invalid workflow folder action")
	}
	var actionType string
	if encoded, ok := probe["type"]; !ok || json.Unmarshal(encoded, &actionType) != nil {
		return workflowFolderAction{}, errInvalid("invalid workflow folder action")
	}
	switch actionType {
	case "create":
		raw, err := decodeTurnBody(body, []string{"type", "id", "name"}, []string{"workflowIds"})
		if err != nil {
			return workflowFolderAction{}, err
		}
		id, err := decodeWorkflowIdentifier(raw["id"], "id")
		if err != nil {
			return workflowFolderAction{}, err
		}
		name, err := decodeWorkflowFolderName(raw["name"])
		if err != nil {
			return workflowFolderAction{}, err
		}
		action := workflowFolderAction{Type: "create", ID: id, Name: name}
		if encoded, ok := raw["workflowIds"]; ok {
			ids, err := decodeWorkflowFolderWorkflowIDs(encoded)
			if err != nil {
				return workflowFolderAction{}, err
			}
			action.WorkflowIDs = ids
			action.WorkflowIDsSet = true
		}
		return action, nil
	case "rename":
		raw, err := decodeTurnBody(body, []string{"type", "folderId", "name"}, nil)
		if err != nil {
			return workflowFolderAction{}, err
		}
		folderID, err := decodeWorkflowIdentifier(raw["folderId"], "folderId")
		if err != nil {
			return workflowFolderAction{}, err
		}
		name, err := decodeWorkflowFolderName(raw["name"])
		if err != nil {
			return workflowFolderAction{}, err
		}
		return workflowFolderAction{Type: "rename", FolderID: folderID, Name: name}, nil
	case "delete":
		raw, err := decodeTurnBody(body, []string{"type", "folderId"}, nil)
		if err != nil {
			return workflowFolderAction{}, err
		}
		folderID, err := decodeWorkflowIdentifier(raw["folderId"], "folderId")
		if err != nil {
			return workflowFolderAction{}, err
		}
		return workflowFolderAction{Type: "delete", FolderID: folderID}, nil
	case "place":
		raw, err := decodeTurnBody(body, []string{"type", "workflowIds", "folderId"}, nil)
		if err != nil {
			return workflowFolderAction{}, err
		}
		ids, err := decodeWorkflowFolderWorkflowIDs(raw["workflowIds"])
		if err != nil {
			return workflowFolderAction{}, err
		}
		action := workflowFolderAction{Type: "place", WorkflowIDs: ids, WorkflowIDsSet: true}
		if string(raw["folderId"]) == "null" {
			action.FolderIDNull = true
			return action, nil
		}
		folderID, err := decodeWorkflowIdentifier(raw["folderId"], "folderId")
		if err != nil {
			return workflowFolderAction{}, err
		}
		action.FolderID = folderID
		return action, nil
	default:
		return workflowFolderAction{}, errInvalid("invalid workflow folder action")
	}
}

func decodeWorkflowFolderName(raw json.RawMessage) (string, error) {
	var name string
	if err := json.Unmarshal(raw, &name); err != nil || name == "" || utf16Len(name) > workflowFolderNameLimit {
		return "", errInvalid("invalid workflow folder name")
	}
	return name, nil
}

func decodeWorkflowFolderWorkflowIDs(raw json.RawMessage) ([]string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) > workflowActionIDLimit {
		return nil, errInvalid("invalid workflow folder workflows")
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		id, err := decodeWorkflowIdentifier(item, "workflowId")
		if err != nil {
			return nil, errInvalid("invalid workflow folder workflows")
		}
		ids = append(ids, id)
	}
	return ids, nil
}
