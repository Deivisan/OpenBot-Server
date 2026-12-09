package extras

import (
	"crypto/rand"
	"fmt"
	"strings"
)

// Sidebar layout limits, mirroring sidebar-folders-v1.ts and
// INPUT_LIMITS (sidebarSections 100, sidebarSectionName 40) and
// SIDEBAR_FOLDER_LEVELS (3) in ipc-sidebar-layout.ts.
const (
	SidebarMaxSections  = 100
	SidebarMaxName      = 40
	SidebarFolderLevels = 3
)

// Built-in sidebar sections, mirroring ipc-sidebar-layout.ts.
const (
	SidebarPeopleSectionID     = "people"
	SidebarUnassignedSectionID = "unassigned"
)

// SidebarSection is one sidebar section (a folder). ParentID is empty
// for a top-level section.
type SidebarSection struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parentId,omitempty"`
}

// SidebarLayout is the sidebar layout snapshot.
type SidebarLayout struct {
	Revision         int               `json:"revision"`
	Sections         []SidebarSection  `json:"sections"`
	Order            []string          `json:"order"`
	AgentAssignments map[string]string `json:"agentAssignments"`
	AgentOrder       []string          `json:"agentOrder"`
}

// EmptySidebarLayout is the empty layout (built-in sections only in
// order, no custom sections).
var EmptySidebarLayout = SidebarLayout{
	Revision:         0,
	Sections:         []SidebarSection{},
	Order:            []string{SidebarPeopleSectionID, SidebarUnassignedSectionID},
	AgentAssignments: map[string]string{},
	AgentOrder:       []string{},
}

// SidebarLayoutAction is one layout mutation.
type SidebarLayoutAction struct {
	Type            string  `json:"type"` // create|rename|delete|move|assign|move-agent|nest
	Name            string  `json:"name,omitempty"`
	AgentID         string  `json:"agentId,omitempty"`
	ParentID        *string `json:"parentId,omitempty"`
	SectionID       string  `json:"sectionId,omitempty"`
	Direction       string  `json:"direction,omitempty"` // up|down
	Steps           *int    `json:"steps,omitempty"`
	BeforeAgentID   *string `json:"beforeAgentId,omitempty"`
	BeforeSectionID *string `json:"beforeSectionId,omitempty"`
}

// newUUID returns a random RFC 4122 v4 UUID, mirroring the Bun
// randomUUID used for section ids.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is fatal for id generation; fall back to a
		// zero UUID rather than a duplicate.
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// sidebarParents computes the effective parent of every section,
// mirroring sidebarFolderParents in ipc-sidebar-layout.ts: a parent
// is kept only when it is known, is not the section itself, and does
// not create a cycle; chains longer than SIDEBAR_FOLDER_LEVELS are
// capped by re-parenting to the ancestor at depth 2.
func sidebarParents(layout SidebarLayout) map[string]string {
	known := make(map[string]SidebarSection, len(layout.Sections))
	for _, s := range layout.Sections {
		known[s.ID] = s
	}
	rank := make(map[string]int, len(layout.Order))
	for i, id := range layout.Order {
		rank[id] = i
	}
	ordered := make([]SidebarSection, len(layout.Sections))
	copy(ordered, layout.Sections)
	// Sections missing from order sort last, keeping relative order.
	sortByRank(ordered, rank)
	parents := make(map[string]string)
	for _, section := range ordered {
		parentID := section.ParentID
		if parentID == "" || parentID == section.ID {
			continue
		}
		if _, ok := known[parentID]; !ok {
			continue
		}
		ancestor := parentID
		for ancestor != "" && ancestor != section.ID {
			ancestor = parents[ancestor]
		}
		if ancestor == "" {
			parents[section.ID] = parentID
		}
	}
	for _, sectionID := range sidebarTreeOrder(layout.Order, parents) {
		chain := sidebarAncestors(parents, sectionID)
		if len(chain) >= SidebarFolderLevels {
			if parentID := chain[SidebarFolderLevels-2]; parentID != "" {
				parents[sectionID] = parentID
			}
		}
	}
	return parents
}

// sortByRank sorts sections by their position in order; sections
// missing from order go last, keeping their relative order.
func sortByRank(sections []SidebarSection, rank map[string]int) {
	maxRank := len(rank) + len(sections) + 1
	key := func(id string) int {
		if r, ok := rank[id]; ok {
			return r
		}
		return maxRank
	}
	for i := 1; i < len(sections); i++ {
		for j := i; j > 0 && key(sections[j].ID) < key(sections[j-1].ID); j-- {
			sections[j], sections[j-1] = sections[j-1], sections[j]
		}
	}
}

// sidebarAncestors returns the ancestor chain of a section, root first,
// mirroring sidebarFolderAncestors.
func sidebarAncestors(parents map[string]string, sectionID string) []string {
	chain := []string{}
	for parentID := parents[sectionID]; parentID != ""; parentID = parents[parentID] {
		for _, seen := range chain {
			if seen == parentID {
				return chain
			}
		}
		chain = append([]string{parentID}, chain...)
	}
	return chain
}

// sidebarHeight returns the height of the subtree below a section,
// mirroring sidebarFolderHeight.
func sidebarHeight(parents map[string]string, sectionID string) int {
	height := 0
	for childID, parentID := range parents {
		if parentID == sectionID {
			if h := 1 + sidebarHeight(parents, childID); h > height {
				height = h
			}
		}
	}
	return height
}

// sidebarTreeOrder returns the order with children placed right after
// their parent, mirroring sidebarFolderTreeOrder.
func sidebarTreeOrder(order []string, parents map[string]string) []string {
	present := make(map[string]bool, len(order))
	for _, id := range order {
		present[id] = true
	}
	children := make(map[string][]string)
	for _, sectionID := range order {
		parentID := parents[sectionID]
		key := parentID
		if parentID == "" || !present[parentID] {
			key = ""
		}
		children[key] = append(children[key], sectionID)
	}
	result := []string{}
	visited := make(map[string]bool)
	var visit func(id string)
	visit = func(id string) {
		if visited[id] {
			return
		}
		visited[id] = true
		result = append(result, id)
		for _, childID := range children[id] {
			visit(childID)
		}
	}
	for _, id := range children[""] {
		visit(id)
	}
	for _, id := range order {
		visit(id)
	}
	return result
}

// withFolderTree normalizes a layout: parent links recomputed from the
// parents map (cycle/depth safe) and the order re-sorted into tree
// order, mirroring withFolderTree in the Bun store.
func withFolderTree(layout SidebarLayout) SidebarLayout {
	parents := sidebarParents(layout)
	sections := make([]SidebarSection, len(layout.Sections))
	for i, s := range layout.Sections {
		sections[i] = SidebarSection{ID: s.ID, Name: s.Name}
		if parentID, ok := parents[s.ID]; ok {
			sections[i].ParentID = parentID
		}
	}
	return SidebarLayout{
		Revision:         layout.Revision,
		Sections:         sections,
		Order:            sidebarTreeOrder(layout.Order, parents),
		AgentAssignments: layout.AgentAssignments,
		AgentOrder:       layout.AgentOrder,
	}
}

// validSectionName trims and validates a section name: non-empty, at
// most 40 chars, unique (case-insensitive) among existing sections.
func validSectionName(name string, existing []SidebarSection) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errInvalid("sidebar section name is required")
	}
	if utf16Len(trimmed) > SidebarMaxName {
		return "", errInvalid("sidebar section name is too long")
	}
	for _, s := range existing {
		if strings.EqualFold(s.Name, trimmed) {
			return "", errInvalid("sidebar section name is a duplicate")
		}
	}
	return trimmed, nil
}

// requireCustomSection returns the section or an error when it does not
// exist. Built-in sections (people/unassigned) are not in the sections
// list, so they fail here too — exactly like the Bun store.
func requireCustomSection(layout SidebarLayout, sectionID string) (SidebarSection, error) {
	for _, s := range layout.Sections {
		if s.ID == sectionID {
			return s, nil
		}
	}
	return SidebarSection{}, errInvalid("unknown sidebar section")
}

// folderDepth returns the depth of a section (ancestors count).
func folderDepth(layout SidebarLayout, sectionID string) int {
	return len(sidebarAncestors(sidebarParents(layout), sectionID))
}

// VisibleLayout returns a copy of a layout with hidden agents removed
// from the agent assignments and the agent order. Sections, the
// section order and the revision are untouched, and the stored layout
// is never mutated: unhiding an agent restores it in the next
// snapshot. A nil hidden predicate hides nothing.
//
// Bun parity note: the Bun route returns the raw stored snapshot
// (route-sidebar-folders.ts: the read answers
// sidebarLayout.getSnapshot() unfiltered) and relies on the app
// rendering chats from the filtered agents list, which only uses the
// layout for order and assignment. Filtering here is defense in
// depth: the snapshot is self-consistent for any consumer that reads
// it directly, and it changes nothing the app renders (relative
// order of visible agents is preserved).
func VisibleLayout(layout SidebarLayout, hidden func(string) bool) SidebarLayout {
	next := cloneLayout(layout)
	if hidden == nil {
		return next
	}
	assignments := make(map[string]string, len(next.AgentAssignments))
	for agentID, sectionID := range next.AgentAssignments {
		if !hidden(agentID) {
			assignments[agentID] = sectionID
		}
	}
	next.AgentAssignments = assignments
	order := make([]string, 0, len(next.AgentOrder))
	for _, agentID := range next.AgentOrder {
		if !hidden(agentID) {
			order = append(order, agentID)
		}
	}
	next.AgentOrder = order
	return next
}

// cloneLayout deep-copies a layout.
func cloneLayout(layout SidebarLayout) SidebarLayout {
	sections := make([]SidebarSection, len(layout.Sections))
	copy(sections, layout.Sections)
	order := make([]string, len(layout.Order))
	copy(order, layout.Order)
	assignments := make(map[string]string, len(layout.AgentAssignments))
	for k, v := range layout.AgentAssignments {
		assignments[k] = v
	}
	agentOrder := make([]string, len(layout.AgentOrder))
	copy(agentOrder, layout.AgentOrder)
	return SidebarLayout{
		Revision:         layout.Revision,
		Sections:         sections,
		Order:            order,
		AgentAssignments: assignments,
		AgentOrder:       agentOrder,
	}
}

// sameStrings reports whether two string lists are equal in order.
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// normalizedAgentOrder returns the agent order restricted to known
// agents, in order, deduplicated — mirroring normalizedAgentOrder.
func normalizedAgentOrder(order []string, agentExists func(string) bool) []string {
	seen := make(map[string]bool)
	out := []string{}
	// The Bun version appends the known agent ids after the stored
	// order, so agents missing from the stored order are appended.
	// The caller passes the full known set through agentExists by
	// iterating a second list; here the caller supplies order already
	// containing the known ids (see ApplySidebarLayoutAction).
	for _, id := range order {
		if !agentExists(id) || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// ApplySidebarLayoutAction applies one layout action, mirroring
// applySidebarLayoutAction + applyFlatSidebarLayoutAction in the Bun
// store. agentExists reports whether an agent id is known (the roster).
// A no-op returns the input layout unchanged. Errors are plain
// *Error (invalid_request) for unknown ids/names and bad moves.
func ApplySidebarLayoutAction(current SidebarLayout, action SidebarLayoutAction, agentExists func(string) bool, knownAgentIDs []string) (SidebarLayout, error) {
	next, changed, err := applyFlatSidebarLayoutAction(current, action, agentExists, knownAgentIDs)
	if err != nil {
		return SidebarLayout{}, err
	}
	if !changed {
		return current, nil
	}
	normalized := withFolderTree(next)
	if action.Type == "move" && sameStrings(normalized.Order, current.Order) {
		return current, nil
	}
	return normalized, nil
}

func applyFlatSidebarLayoutAction(current SidebarLayout, action SidebarLayoutAction, agentExists func(string) bool, knownAgentIDs []string) (SidebarLayout, bool, error) {
	switch action.Type {
	case "create":
		if len(current.Sections) >= SidebarMaxSections {
			return SidebarLayout{}, false, errInvalid("sidebar section limit reached")
		}
		name, err := validSectionName(action.Name, current.Sections)
		if err != nil {
			return SidebarLayout{}, false, err
		}
		if action.AgentID != "" && !agentExists(action.AgentID) {
			return SidebarLayout{}, false, errInvalid("unknown agent")
		}
		if action.ParentID != nil {
			if _, err := requireCustomSection(current, *action.ParentID); err != nil {
				return SidebarLayout{}, false, err
			}
			if folderDepth(current, *action.ParentID)+1 >= SidebarFolderLevels {
				return SidebarLayout{}, false, errInvalid("sidebar folder is too deep")
			}
		}
		section := SidebarSection{ID: newUUID(), Name: name}
		if action.ParentID != nil {
			section.ParentID = *action.ParentID
		}
		next := cloneLayout(current)
		next.Revision++
		next.Sections = append(next.Sections, section)
		next.Order = append(next.Order, section.ID)
		if action.AgentID != "" {
			next.AgentAssignments[action.AgentID] = section.ID
		}
		return next, true, nil
	case "rename":
		section, err := requireCustomSection(current, action.SectionID)
		if err != nil {
			return SidebarLayout{}, false, err
		}
		others := make([]SidebarSection, 0, len(current.Sections))
		for _, s := range current.Sections {
			if s.ID != section.ID {
				others = append(others, s)
			}
		}
		name, err := validSectionName(action.Name, others)
		if err != nil {
			return SidebarLayout{}, false, err
		}
		if name == section.Name {
			return current, false, nil
		}
		next := cloneLayout(current)
		next.Revision++
		for i := range next.Sections {
			if next.Sections[i].ID == section.ID {
				next.Sections[i].Name = name
			}
		}
		return next, true, nil
	case "delete":
		if _, err := requireCustomSection(current, action.SectionID); err != nil {
			return SidebarLayout{}, false, err
		}
		parents := sidebarParents(current)
		parentID, hasParent := parents[action.SectionID]
		next := cloneLayout(current)
		next.Revision++
		sections := make([]SidebarSection, 0, len(next.Sections))
		for _, s := range next.Sections {
			if s.ID == action.SectionID {
				continue
			}
			if s.ParentID == action.SectionID {
				if hasParent {
					s.ParentID = parentID
				} else {
					s.ParentID = ""
				}
			}
			sections = append(sections, s)
		}
		next.Sections = sections
		order := make([]string, 0, len(next.Order))
		for _, id := range next.Order {
			if id != action.SectionID {
				order = append(order, id)
			}
		}
		next.Order = order
		assignments := make(map[string]string, len(next.AgentAssignments))
		for agentID, sectionID := range next.AgentAssignments {
			if sectionID == action.SectionID {
				if hasParent {
					assignments[agentID] = parentID
				}
				continue
			}
			assignments[agentID] = sectionID
		}
		next.AgentAssignments = assignments
		return next, true, nil
	case "nest":
		if action.SectionID == SidebarPeopleSectionID || action.SectionID == SidebarUnassignedSectionID {
			if action.ParentID != nil {
				return SidebarLayout{}, false, errInvalid("sidebar folder move is invalid")
			}
		} else if _, err := requireCustomSection(current, action.SectionID); err != nil {
			return SidebarLayout{}, false, err
		}
		parents := sidebarParents(current)
		if action.ParentID != nil {
			if _, err := requireCustomSection(current, *action.ParentID); err != nil {
				return SidebarLayout{}, false, err
			}
			if *action.ParentID == action.SectionID {
				return SidebarLayout{}, false, errInvalid("sidebar folder move is invalid")
			}
			for _, ancestor := range sidebarAncestors(parents, *action.ParentID) {
				if ancestor == action.SectionID {
					return SidebarLayout{}, false, errInvalid("sidebar folder move is invalid")
				}
			}
		}
		depth := 0
		if action.ParentID != nil {
			depth = folderDepth(current, *action.ParentID) + 1
		}
		if depth+sidebarHeight(parents, action.SectionID) >= SidebarFolderLevels {
			return SidebarLayout{}, false, errInvalid("sidebar folder is too deep")
		}
		if action.BeforeSectionID != nil {
			if *action.BeforeSectionID == action.SectionID {
				return SidebarLayout{}, false, errInvalid("unknown sidebar section order target")
			}
			found := false
			for _, id := range current.Order {
				if id == *action.BeforeSectionID {
					found = true
				}
			}
			if !found {
				return SidebarLayout{}, false, errInvalid("unknown sidebar section order target")
			}
			beforeParent := parents[*action.BeforeSectionID]
			var wantParent string
			if action.ParentID != nil {
				wantParent = *action.ParentID
			}
			if beforeParent != wantParent {
				return SidebarLayout{}, false, errInvalid("sidebar folder move is invalid")
			}
		}
		order := make([]string, 0, len(current.Order))
		for _, id := range current.Order {
			if id != action.SectionID {
				order = append(order, id)
			}
		}
		insertAt := len(order)
		if action.BeforeSectionID != nil {
			for i, id := range order {
				if id == *action.BeforeSectionID {
					insertAt = i
					break
				}
			}
		}
		order = append(order[:insertAt], append([]string{action.SectionID}, order[insertAt:]...)...)
		next := cloneLayout(current)
		for i := range next.Sections {
			if next.Sections[i].ID == action.SectionID {
				if action.ParentID != nil {
					next.Sections[i].ParentID = *action.ParentID
				} else {
					next.Sections[i].ParentID = ""
				}
			}
		}
		next.Order = order
		withTree := withFolderTree(next)
		if sameStrings(withTree.Order, current.Order) {
			var oldParent string
			if p, ok := parents[action.SectionID]; ok {
				oldParent = p
			}
			var newParent string
			if action.ParentID != nil {
				newParent = *action.ParentID
			}
			if oldParent == newParent {
				return current, false, nil
			}
		}
		withTree.Revision = current.Revision + 1
		return withTree, true, nil
	case "move":
		index := -1
		for i, id := range current.Order {
			if id == action.SectionID {
				index = i
				break
			}
		}
		if index < 0 {
			return SidebarLayout{}, false, errInvalid("unknown sidebar section")
		}
		steps := 1
		if action.Steps != nil {
			steps = *action.Steps
		}
		delta := steps
		if action.Direction == "up" {
			delta = -steps
		}
		target := index + delta
		if target < 0 || target >= len(current.Order) {
			return current, false, nil
		}
		order := append([]string{}, current.Order...)
		moved := order[index]
		order = append(order[:index], order[index+1:]...)
		order = append(order[:target], append([]string{moved}, order[target:]...)...)
		next := cloneLayout(current)
		next.Revision++
		next.Order = order
		return next, true, nil
	case "assign":
		if !agentExists(action.AgentID) {
			return SidebarLayout{}, false, errInvalid("unknown agent")
		}
		if action.SectionID != "" {
			if _, err := requireCustomSection(current, action.SectionID); err != nil {
				return SidebarLayout{}, false, err
			}
		}
		next := cloneLayout(current)
		if action.SectionID == "" {
			delete(next.AgentAssignments, action.AgentID)
		} else {
			next.AgentAssignments[action.AgentID] = action.SectionID
		}
		old, hadOld := current.AgentAssignments[action.AgentID]
		newVal, hasNew := next.AgentAssignments[action.AgentID]
		if hadOld == hasNew && old == newVal {
			return current, false, nil
		}
		next.Revision++
		return next, true, nil
	case "move-agent":
		if !agentExists(action.AgentID) {
			return SidebarLayout{}, false, errInvalid("unknown agent")
		}
		if action.SectionID != "" {
			if _, err := requireCustomSection(current, action.SectionID); err != nil {
				return SidebarLayout{}, false, err
			}
		}
		if action.BeforeAgentID != nil {
			if !agentExists(*action.BeforeAgentID) || *action.BeforeAgentID == action.AgentID {
				return SidebarLayout{}, false, errInvalid("unknown agent order target")
			}
			targetSection := current.AgentAssignments[*action.BeforeAgentID]
			var wantSection string
			if action.SectionID != "" {
				wantSection = action.SectionID
			}
			if targetSection != wantSection {
				return SidebarLayout{}, false, errInvalid("agent order target belongs to another section")
			}
		}
		// normalizedAgentOrder: stored order first, then the known
		// agent ids appended (so agents missing from the stored order
		// are appended, in roster order).
		fullOrder := append(append([]string{}, current.AgentOrder...), knownAgentIDs...)
		agentOrder := normalizedAgentOrder(fullOrder, agentExists)
		rest := make([]string, 0, len(agentOrder))
		for _, id := range agentOrder {
			if id != action.AgentID {
				rest = append(rest, id)
			}
		}
		insertAt := len(rest)
		if action.BeforeAgentID != nil {
			for i, id := range rest {
				if id == *action.BeforeAgentID {
					insertAt = i
					break
				}
			}
		} else {
			for i, id := range rest {
				if current.AgentAssignments[id] == action.SectionID {
					insertAt = i + 1
				}
			}
		}
		rest = append(rest[:insertAt], append([]string{action.AgentID}, rest[insertAt:]...)...)
		assignments := make(map[string]string, len(current.AgentAssignments))
		for k, v := range current.AgentAssignments {
			assignments[k] = v
		}
		if action.SectionID == "" {
			delete(assignments, action.AgentID)
		} else {
			assignments[action.AgentID] = action.SectionID
		}
		oldVal, hadOld := current.AgentAssignments[action.AgentID]
		newVal, hasNew := assignments[action.AgentID]
		if sameStrings(rest, current.AgentOrder) && hadOld == hasNew && oldVal == newVal {
			return current, false, nil
		}
		next := cloneLayout(current)
		next.Revision++
		next.AgentAssignments = assignments
		next.AgentOrder = rest
		return next, true, nil
	default:
		return SidebarLayout{}, false, errInvalid("invalid sidebar folder action")
	}
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// DecodeSidebarLayout validates a wire layout snapshot.
func DecodeSidebarLayout(layout SidebarLayout) error {
	if layout.Revision < 0 {
		return errInvalid("invalid sidebar layout revision")
	}
	if len(layout.Sections) > SidebarMaxSections {
		return errInvalid("invalid sidebar sections")
	}
	ids := make(map[string]bool, len(layout.Sections))
	names := make(map[string]bool, len(layout.Sections))
	for _, s := range layout.Sections {
		if s.ID == "" || s.Name == "" || utf16Len(s.Name) > SidebarMaxName {
			return errInvalid("invalid sidebar section")
		}
		if ids[s.ID] || names[strings.ToLower(s.Name)] {
			return errInvalid("invalid sidebar section")
		}
		ids[s.ID] = true
		names[strings.ToLower(s.Name)] = true
	}
	expected := map[string]bool{SidebarPeopleSectionID: true, SidebarUnassignedSectionID: true}
	for id := range ids {
		expected[id] = true
	}
	if len(layout.Order) != len(expected) {
		return errInvalid("invalid sidebar section order")
	}
	seen := make(map[string]bool, len(layout.Order))
	for _, id := range layout.Order {
		if !expected[id] || seen[id] {
			return errInvalid("invalid sidebar section order")
		}
		seen[id] = true
	}
	for agentID, sectionID := range layout.AgentAssignments {
		if agentID == "" || !ids[sectionID] {
			return errInvalid("invalid sidebar assignment")
		}
	}
	seenOrder := make(map[string]bool, len(layout.AgentOrder))
	for _, id := range layout.AgentOrder {
		if id == "" || seenOrder[id] {
			return errInvalid("invalid sidebar agent order")
		}
		seenOrder[id] = true
	}
	return nil
}

// ---------------------------------------------------------------------------
// Library folders
// ---------------------------------------------------------------------------

// Library folder limits, mirroring LIBRARY_FOLDER_LIMITS in
// ipc-library-folders.ts.
const (
	LibraryMaxFolders    = 500
	LibraryMaxName       = 80
	LibraryMaxLevels     = 5
	LibraryMaxPlacements = 20000
	LibraryMaxFiles      = 2000
)

// LibraryFolder is one library folder.
type LibraryFolder struct {
	ID       string `json:"id"`
	AgentID  string `json:"agentId"`
	Name     string `json:"name"`
	ParentID string `json:"parentId,omitempty"`
}

// LibraryFoldersSnapshot is the library folders snapshot.
type LibraryFoldersSnapshot struct {
	Revision  int               `json:"revision"`
	Folders   []LibraryFolder   `json:"folders"`
	Placement map[string]string `json:"placement"`
}

// EmptyLibraryFolders is the empty snapshot.
var EmptyLibraryFolders = LibraryFoldersSnapshot{Revision: 0, Folders: []LibraryFolder{}, Placement: map[string]string{}}

// LibraryFolderAction is one library-folder mutation.
type LibraryFolderAction struct {
	Type           string                 `json:"type"` // create|rename|delete|move|place|restore
	ID             string                 `json:"id,omitempty"`
	AgentID        string                 `json:"agentId,omitempty"`
	Name           string                 `json:"name,omitempty"`
	ParentID       *string                `json:"parentId,omitempty"`
	FolderID       string                 `json:"folderId,omitempty"`
	BeforeFolderID *string                `json:"beforeFolderId,omitempty"`
	FileIDs        []string               `json:"fileIds,omitempty"`
	Folders        []RemovedLibraryFolder `json:"folders,omitempty"`
	Placement      map[string]string      `json:"placement,omitempty"`
}

// RemovedLibraryFolder is a folder to restore, with its old index.
type RemovedLibraryFolder struct {
	Index  int           `json:"index"`
	Folder LibraryFolder `json:"folder"`
}

// LibraryFolderContext is what the apply needs from the host: the known
// agents and the owner of a file id (nil when the file is unknown).
type LibraryFolderContext struct {
	AgentExists func(agentID string) bool
	FileAgent   func(fileID string) (string, bool) // agent id, known?
}

// LibraryFolderRefusalReason is why a library folder change was refused.
type LibraryFolderRefusalReason string

const (
	LibraryRefusalName          LibraryFolderRefusalReason = "name"
	LibraryRefusalFolderLimit   LibraryFolderRefusalReason = "folder-limit"
	LibraryRefusalFileLimit     LibraryFolderRefusalReason = "file-limit"
	LibraryRefusalTooDeep       LibraryFolderRefusalReason = "too-deep"
	LibraryRefusalUnknownAgent  LibraryFolderRefusalReason = "unknown-agent"
	LibraryRefusalUnknownFolder LibraryFolderRefusalReason = "unknown-folder"
	LibraryRefusalUnknownFile   LibraryFolderRefusalReason = "unknown-file"
	LibraryRefusalOtherAgent    LibraryFolderRefusalReason = "other-agent"
	LibraryRefusalTakenID       LibraryFolderRefusalReason = "taken-id"
	LibraryRefusalIntoItself    LibraryFolderRefusalReason = "into-itself"
)

// LibraryFolderRefusal is a refused library folder change.
type LibraryFolderRefusal struct {
	Reason LibraryFolderRefusalReason
}

func (e *LibraryFolderRefusal) Error() string {
	return fmt.Sprintf("library folder change refused: %s", e.Reason)
}

func libraryRefuse(reason LibraryFolderRefusalReason) error {
	return &LibraryFolderRefusal{Reason: reason}
}

// libraryFolderName trims and validates a folder name.
func libraryFolderName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || utf16Len(trimmed) > LibraryMaxName {
		return "", libraryRefuse(LibraryRefusalName)
	}
	return trimmed, nil
}

// libraryFolderBranch returns the folder and all its descendants.
func libraryFolderBranch(folders []LibraryFolder, folderID string) map[string]bool {
	ids := map[string]bool{folderID: true}
	for grew := true; grew; {
		grew = false
		for _, folder := range folders {
			if folder.ParentID == "" || !ids[folder.ParentID] || ids[folder.ID] {
				continue
			}
			ids[folder.ID] = true
			grew = true
		}
	}
	return ids
}

// libraryFolderPath returns the path from the root to a folder.
func libraryFolderPath(folders []LibraryFolder, folderID string) []LibraryFolder {
	byID := make(map[string]LibraryFolder, len(folders))
	for _, f := range folders {
		byID[f.ID] = f
	}
	path := []LibraryFolder{}
	for folder, ok := byID[folderID]; ok; {
		for _, seen := range path {
			if seen.ID == folder.ID {
				return path
			}
		}
		path = append([]LibraryFolder{folder}, path...)
		if folder.ParentID == "" {
			break
		}
		folder, ok = byID[folder.ParentID]
	}
	return path
}

// libraryFolderHeight returns the height of the subtree below a folder.
func libraryFolderHeight(folders []LibraryFolder, folderID string) int {
	return libraryFolderHeightSeen(folders, folderID, map[string]bool{})
}

func libraryFolderHeightSeen(folders []LibraryFolder, folderID string, seen map[string]bool) int {
	if seen[folderID] {
		return 0
	}
	seen[folderID] = true
	height := 0
	for _, folder := range folders {
		if folder.ParentID == folderID {
			if h := 1 + libraryFolderHeightSeen(folders, folder.ID, seen); h > height {
				height = h
			}
		}
	}
	return height
}

// normalizeLibraryFolders deduplicates folders by id, rebuilds parent
// links (capped at LIBRARY_FOLDER_LIMITS.levels, same agent only) and
// drops placements pointing at unknown folders, mirroring
// normalizeLibraryFolders in the contracts.
func normalizeLibraryFolders(snapshot LibraryFoldersSnapshot) LibraryFoldersSnapshot {
	byID := make(map[string]LibraryFolder)
	for _, folder := range snapshot.Folders {
		if _, ok := byID[folder.ID]; !ok {
			byID[folder.ID] = folder
		}
	}
	children := make(map[string][]LibraryFolder)
	tops := []string{}
	// Iterate the folders in input order so the result is
	// deterministic (map iteration order is random).
	for _, folder := range snapshot.Folders {
		if _, ok := byID[folder.ID]; !ok {
			continue
		}
		already := false
		for _, id := range tops {
			if id == folder.ID {
				already = true
				break
			}
		}
		if already {
			continue
		}
		parent, ok := byID[folder.ParentID]
		if folder.ParentID == "" || !ok || parent.ID == folder.ID || parent.AgentID != folder.AgentID {
			tops = append(tops, folder.ID)
		} else {
			children[parent.ID] = append(children[parent.ID], folder)
		}
	}
	levels := make(map[string]int)
	parents := make(map[string]string)
	descend := func(top string) {
		levels[top] = 1
		queue := []string{top}
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			level := levels[id]
			if level >= LibraryMaxLevels {
				continue
			}
			for _, child := range children[id] {
				if _, ok := levels[child.ID]; ok {
					continue
				}
				levels[child.ID] = level + 1
				parents[child.ID] = id
				queue = append(queue, child.ID)
			}
		}
	}
	for _, top := range tops {
		descend(top)
	}
	for id := range byID {
		if _, ok := levels[id]; !ok {
			descend(id)
		}
	}
	folders := make([]LibraryFolder, 0, len(byID))
	// Preserve the input order for stability.
	for _, folder := range snapshot.Folders {
		if _, ok := byID[folder.ID]; !ok {
			continue
		}
		// Emit each folder once, in first-seen order.
		already := false
		for _, f := range folders {
			if f.ID == folder.ID {
				already = true
				break
			}
		}
		if already {
			continue
		}
		out := LibraryFolder{ID: folder.ID, AgentID: folder.AgentID, Name: folder.Name}
		if parentID, ok := parents[folder.ID]; ok {
			out.ParentID = parentID
		}
		folders = append(folders, out)
	}
	placement := make(map[string]string, len(snapshot.Placement))
	for fileID, folderID := range snapshot.Placement {
		if _, ok := byID[folderID]; ok {
			placement[fileID] = folderID
		}
	}
	return LibraryFoldersSnapshot{Revision: snapshot.Revision, Folders: folders, Placement: placement}
}

func requireLibraryFolder(snapshot LibraryFoldersSnapshot, folderID string) (LibraryFolder, error) {
	for _, folder := range snapshot.Folders {
		if folder.ID == folderID {
			return folder, nil
		}
	}
	return LibraryFolder{}, libraryRefuse(LibraryRefusalUnknownFolder)
}

func libraryFolderLevel(snapshot LibraryFoldersSnapshot, folderID string) int {
	return len(libraryFolderPath(snapshot.Folders, folderID))
}

func fitsFolder(agentID string, hasAgent bool, folder LibraryFolder) bool {
	return !hasAgent || agentID == folder.AgentID
}

// libraryPlaced applies a placement of file ids into a folder.
func libraryPlaced(snapshot LibraryFoldersSnapshot, fileIDs []string, folder LibraryFolder, ctx LibraryFolderContext) (map[string]string, error) {
	placement := make(map[string]string, len(snapshot.Placement))
	for k, v := range snapshot.Placement {
		placement[k] = v
	}
	seen := make(map[string]bool)
	for _, fileID := range fileIDs {
		if seen[fileID] {
			continue
		}
		seen[fileID] = true
		agentID, known := ctx.FileAgent(fileID)
		if !known {
			return nil, libraryRefuse(LibraryRefusalUnknownFile)
		}
		if !fitsFolder(agentID, known, folder) {
			return nil, libraryRefuse(LibraryRefusalOtherAgent)
		}
		placement[fileID] = folder.ID
	}
	if len(placement) > LibraryMaxPlacements {
		return nil, libraryRefuse(LibraryRefusalFileLimit)
	}
	return placement, nil
}

func samePlacement(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// ApplyLibraryFolderAction applies one library-folder action, mirroring
// applyLibraryFolderAction in ipc-library-folders.ts. A no-op returns
// the input snapshot unchanged. Refusals are *LibraryFolderRefusal.
func ApplyLibraryFolderAction(current LibraryFoldersSnapshot, action LibraryFolderAction, ctx LibraryFolderContext) (LibraryFoldersSnapshot, error) {
	revision := current.Revision + 1
	switch action.Type {
	case "create":
		if len(current.Folders) >= LibraryMaxFolders {
			return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalFolderLimit)
		}
		if !ctx.AgentExists(action.AgentID) {
			return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalUnknownAgent)
		}
		for _, folder := range current.Folders {
			if folder.ID == action.ID {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalTakenID)
			}
		}
		name, err := libraryFolderName(action.Name)
		if err != nil {
			return LibraryFoldersSnapshot{}, err
		}
		if action.ParentID != nil {
			parent, err := requireLibraryFolder(current, *action.ParentID)
			if err != nil {
				return LibraryFoldersSnapshot{}, err
			}
			if parent.AgentID != action.AgentID {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalOtherAgent)
			}
			if libraryFolderLevel(current, *action.ParentID) >= LibraryMaxLevels {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalTooDeep)
			}
		}
		folder := LibraryFolder{ID: action.ID, AgentID: action.AgentID, Name: name}
		if action.ParentID != nil {
			folder.ParentID = *action.ParentID
		}
		next := LibraryFoldersSnapshot{Revision: revision, Folders: append(append([]LibraryFolder{}, current.Folders...), folder), Placement: current.Placement}
		if action.FileIDs != nil {
			placement, err := libraryPlaced(current, action.FileIDs, folder, ctx)
			if err != nil {
				return LibraryFoldersSnapshot{}, err
			}
			next.Placement = placement
		}
		return next, nil
	case "rename":
		folder, err := requireLibraryFolder(current, action.FolderID)
		if err != nil {
			return LibraryFoldersSnapshot{}, err
		}
		name, err := libraryFolderName(action.Name)
		if err != nil {
			return LibraryFoldersSnapshot{}, err
		}
		if name == folder.Name {
			return current, nil
		}
		next := cloneLibrarySnapshot(current)
		next.Revision = revision
		for i := range next.Folders {
			if next.Folders[i].ID == folder.ID {
				next.Folders[i].Name = name
			}
		}
		return next, nil
	case "delete":
		if _, err := requireLibraryFolder(current, action.FolderID); err != nil {
			return LibraryFoldersSnapshot{}, err
		}
		gone := libraryFolderBranch(current.Folders, action.FolderID)
		folders := make([]LibraryFolder, 0, len(current.Folders))
		for _, folder := range current.Folders {
			if !gone[folder.ID] {
				folders = append(folders, folder)
			}
		}
		placement := make(map[string]string, len(current.Placement))
		for fileID, folderID := range current.Placement {
			if !gone[folderID] {
				placement[fileID] = folderID
			}
		}
		return LibraryFoldersSnapshot{Revision: revision, Folders: folders, Placement: placement}, nil
	case "move":
		moved, err := requireLibraryFolder(current, action.FolderID)
		if err != nil {
			return LibraryFoldersSnapshot{}, err
		}
		branch := libraryFolderBranch(current.Folders, moved.ID)
		if action.ParentID != nil {
			if branch[*action.ParentID] {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalIntoItself)
			}
			parent, err := requireLibraryFolder(current, *action.ParentID)
			if err != nil {
				return LibraryFoldersSnapshot{}, err
			}
			if parent.AgentID != moved.AgentID {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalOtherAgent)
			}
			levels := libraryFolderLevel(current, *action.ParentID) + 1 + libraryFolderHeight(current.Folders, moved.ID)
			if levels > LibraryMaxLevels {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalTooDeep)
			}
		}
		if action.BeforeFolderID != nil && *action.BeforeFolderID != moved.ID {
			before, err := requireLibraryFolder(current, *action.BeforeFolderID)
			if err != nil {
				return LibraryFoldersSnapshot{}, err
			}
			var beforeParent string
			if before.ParentID != "" {
				beforeParent = before.ParentID
			}
			var wantParent string
			if action.ParentID != nil {
				wantParent = *action.ParentID
			}
			if before.AgentID != moved.AgentID || beforeParent != wantParent {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalUnknownFolder)
			}
		}
		next := LibraryFolder{ID: moved.ID, AgentID: moved.AgentID, Name: moved.Name}
		if action.ParentID != nil {
			next.ParentID = *action.ParentID
		}
		rest := make([]LibraryFolder, 0, len(current.Folders))
		for _, folder := range current.Folders {
			if folder.ID != moved.ID {
				rest = append(rest, folder)
			}
		}
		at := -1
		if action.BeforeFolderID != nil {
			for i, folder := range rest {
				if folder.ID == *action.BeforeFolderID {
					at = i
					break
				}
			}
		}
		var folders []LibraryFolder
		if at < 0 {
			folders = append(rest, next)
		} else {
			folders = append(append([]LibraryFolder{}, rest[:at]...), append([]LibraryFolder{next}, rest[at:]...)...)
		}
		var movedParent string
		if moved.ParentID != "" {
			movedParent = moved.ParentID
		}
		var wantParent string
		if action.ParentID != nil {
			wantParent = *action.ParentID
		}
		same := movedParent == wantParent
		if same {
			for i, folder := range folders {
				if current.Folders[i].ID != folder.ID {
					same = false
					break
				}
			}
		}
		if same {
			return current, nil
		}
		return LibraryFoldersSnapshot{Revision: revision, Folders: folders, Placement: current.Placement}, nil
	case "place":
		if len(action.FileIDs) > LibraryMaxFiles {
			return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalFileLimit)
		}
		var placement map[string]string
		if action.FolderID == "" {
			placement = make(map[string]string, len(current.Placement))
			for fileID, folderID := range current.Placement {
				placement[fileID] = folderID
			}
			for _, fileID := range action.FileIDs {
				delete(placement, fileID)
			}
		} else {
			folder, err := requireLibraryFolder(current, action.FolderID)
			if err != nil {
				return LibraryFoldersSnapshot{}, err
			}
			placement, err = libraryPlaced(current, action.FileIDs, folder, ctx)
			if err != nil {
				return LibraryFoldersSnapshot{}, err
			}
		}
		if samePlacement(placement, current.Placement) {
			return current, nil
		}
		next := cloneLibrarySnapshot(current)
		next.Revision = revision
		next.Placement = placement
		return next, nil
	case "restore":
		folders := append([]LibraryFolder{}, current.Folders...)
		entries := append([]RemovedLibraryFolder{}, action.Folders...)
		// Sort by index (insertion sort, stable).
		for i := 1; i < len(entries); i++ {
			for j := i; j > 0 && entries[j].Index < entries[j-1].Index; j-- {
				entries[j], entries[j-1] = entries[j-1], entries[j]
			}
		}
		for _, entry := range entries {
			found := false
			for _, folder := range folders {
				if folder.ID == entry.Folder.ID {
					found = true
					break
				}
			}
			if found {
				continue
			}
			if len(folders) >= LibraryMaxFolders {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalFolderLimit)
			}
			if !ctx.AgentExists(entry.Folder.AgentID) {
				return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalUnknownAgent)
			}
			name, err := libraryFolderName(entry.Folder.Name)
			if err != nil {
				return LibraryFoldersSnapshot{}, err
			}
			folder := entry.Folder
			folder.Name = name
			at := entry.Index
			if at > len(folders) {
				at = len(folders)
			}
			folders = append(folders[:at], append([]LibraryFolder{folder}, folders[at:]...)...)
		}
		restored := normalizeLibraryFolders(LibraryFoldersSnapshot{Revision: revision, Folders: folders, Placement: map[string]string{}}).Folders
		byID := make(map[string]LibraryFolder, len(restored))
		for _, folder := range restored {
			byID[folder.ID] = folder
		}
		placement := make(map[string]string, len(current.Placement))
		for fileID, folderID := range current.Placement {
			placement[fileID] = folderID
		}
		for fileID, folderID := range action.Placement {
			folder, ok := byID[folderID]
			if !ok {
				continue
			}
			if _, exists := placement[fileID]; exists {
				continue
			}
			agentID, known := ctx.FileAgent(fileID)
			if !known || !fitsFolder(agentID, known, folder) {
				continue
			}
			placement[fileID] = folderID
		}
		if len(placement) > LibraryMaxPlacements {
			return LibraryFoldersSnapshot{}, libraryRefuse(LibraryRefusalFileLimit)
		}
		same := len(restored) == len(current.Folders)
		if same {
			for i, folder := range restored {
				if current.Folders[i].ID != folder.ID {
					same = false
					break
				}
			}
		}
		if same && samePlacement(placement, current.Placement) {
			return current, nil
		}
		return LibraryFoldersSnapshot{Revision: revision, Folders: restored, Placement: placement}, nil
	default:
		return LibraryFoldersSnapshot{}, errInvalid("invalid library folder action")
	}
}

func cloneLibrarySnapshot(snapshot LibraryFoldersSnapshot) LibraryFoldersSnapshot {
	folders := make([]LibraryFolder, len(snapshot.Folders))
	copy(folders, snapshot.Folders)
	placement := make(map[string]string, len(snapshot.Placement))
	for k, v := range snapshot.Placement {
		placement[k] = v
	}
	return LibraryFoldersSnapshot{Revision: snapshot.Revision, Folders: folders, Placement: placement}
}

// DecodeLibraryFoldersSnapshot validates a wire snapshot.
func DecodeLibraryFoldersSnapshot(snapshot LibraryFoldersSnapshot) error {
	if snapshot.Revision < 0 {
		return errInvalid("invalid library folders revision")
	}
	if len(snapshot.Folders) > LibraryMaxFolders {
		return errInvalid("invalid library folders")
	}
	if len(snapshot.Placement) > LibraryMaxPlacements {
		return errInvalid("invalid library folder files")
	}
	for _, folder := range snapshot.Folders {
		if folder.ID == "" || folder.AgentID == "" || folder.Name == "" || utf16Len(folder.Name) > LibraryMaxName {
			return errInvalid("invalid library folder")
		}
	}
	return nil
}

// VisibleLibraryFolders returns a copy of a library snapshot with the
// folders of hidden agents removed, plus the placements pointing at
// them. The revision is untouched and the stored snapshot is never
// mutated: unhiding an agent restores its folders in the next
// snapshot. A nil hidden predicate hides nothing.
//
// Bun parity: route-library-folders.ts filters the same way
// (visibleLibraryFolders drops folders whose agentId is hidden and
// placements pointing at them); the change path answers the visible
// snapshot too.
func VisibleLibraryFolders(snapshot LibraryFoldersSnapshot, hidden func(string) bool) LibraryFoldersSnapshot {
	next := cloneLibrarySnapshot(snapshot)
	if hidden == nil {
		return next
	}
	gone := make(map[string]bool)
	folders := make([]LibraryFolder, 0, len(next.Folders))
	for _, folder := range next.Folders {
		if hidden(folder.AgentID) {
			gone[folder.ID] = true
			continue
		}
		folders = append(folders, folder)
	}
	next.Folders = folders
	placement := make(map[string]string, len(next.Placement))
	for fileID, folderID := range next.Placement {
		if !gone[folderID] {
			placement[fileID] = folderID
		}
	}
	next.Placement = placement
	return next
}

// libraryActionAgentIDs returns the agent ids a library-folder action
// names, mirroring actionTargets + actionAgents in
// library-folders-service.ts: the create/restore agent ids, the owners
// of the folders the action touches (target, parent, before, placement
// folders and the folders the placed files currently sit in), and the
// owners of the files it places. Unknown folder and file ids
// contribute nothing — the store refuses them with
// unknown-folder/unknown-file. The result is deduplicated.
func libraryActionAgentIDs(snapshot LibraryFoldersSnapshot, action LibraryFolderAction, ctx LibraryFolderContext) []string {
	owner := make(map[string]string, len(snapshot.Folders))
	for _, folder := range snapshot.Folders {
		owner[folder.ID] = folder.AgentID
	}
	seen := make(map[string]bool)
	var ids []string
	add := func(agentID string) {
		if agentID == "" || seen[agentID] {
			return
		}
		seen[agentID] = true
		ids = append(ids, agentID)
	}
	addFolder := func(folderID string) {
		if folderID == "" {
			return
		}
		add(owner[folderID])
	}
	addFile := func(fileID string) {
		if ctx.FileAgent == nil {
			return
		}
		if agentID, known := ctx.FileAgent(fileID); known {
			add(agentID)
		}
	}
	switch action.Type {
	case "create":
		add(action.AgentID)
		if action.ParentID != nil {
			addFolder(*action.ParentID)
		}
		for _, fileID := range action.FileIDs {
			addFile(fileID)
		}
	case "rename", "delete":
		addFolder(action.FolderID)
	case "move":
		addFolder(action.FolderID)
		if action.ParentID != nil {
			addFolder(*action.ParentID)
		}
		if action.BeforeFolderID != nil {
			addFolder(*action.BeforeFolderID)
		}
	case "place":
		if action.FolderID == "" {
			// Unfile: the action names the folders the files
			// currently sit in.
			for _, fileID := range action.FileIDs {
				addFolder(snapshot.Placement[fileID])
			}
		} else {
			addFolder(action.FolderID)
			for _, fileID := range action.FileIDs {
				addFile(fileID)
				addFolder(snapshot.Placement[fileID])
			}
		}
	case "restore":
		for _, entry := range action.Folders {
			add(entry.Folder.AgentID)
			if entry.Folder.ParentID != "" {
				addFolder(entry.Folder.ParentID)
			}
		}
		for fileID, folderID := range action.Placement {
			addFolder(folderID)
			addFile(fileID)
		}
	}
	return ids
}

// RemoveAgentFolders drops every folder of an agent (and their
// placements), mirroring the Bun store's removeAgent/reconcileAgents.
func RemoveAgentFolders(snapshot LibraryFoldersSnapshot, agentID string) LibraryFoldersSnapshot {
	gone := make(map[string]bool)
	for _, folder := range snapshot.Folders {
		if folder.AgentID == agentID {
			gone[folder.ID] = true
		}
	}
	if len(gone) == 0 {
		return snapshot
	}
	folders := make([]LibraryFolder, 0, len(snapshot.Folders))
	for _, folder := range snapshot.Folders {
		if !gone[folder.ID] {
			folders = append(folders, folder)
		}
	}
	placement := make(map[string]string, len(snapshot.Placement))
	for fileID, folderID := range snapshot.Placement {
		if !gone[folderID] {
			placement[fileID] = folderID
		}
	}
	return LibraryFoldersSnapshot{Revision: snapshot.Revision + 1, Folders: folders, Placement: placement}
}
