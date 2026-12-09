package teamapi

import "context"

// pageReadStateMap renders the stored read state of one thread for
// the conversation-page answer (issue #33). Bun's
// ConversationReader.readPageFor overwrites the page's readState with
// `readStateForThread(memberId, threadId)` (conversation-reader.ts),
// so the page carries the same stored unread count / cursor as the
// conversation snapshot — not an empty page-local state. The Rust
// host's `empty_read_state` that pages.go mirrored answers unread 0
// through the last message ON THE PAGE, which under-reports unread on
// every partial page and forgets the stored cursor on a full one.
//
// Wiring (coordinator, pages.go — this file only defines the helper):
//   - conversationPage: compute the map once after ThreadMeta
//     (`readState, err := pageReadStateMap(ctx, store, threadID)`) and
//     use it in the emptyPage closure instead of the hardcoded
//     unread-0 map (an empty thread id reads as the empty state, so
//     the helper never touches the store there).
//   - pageResult: replace the `through` computation and the hardcoded
//     map with the same helper call, so every window (latest /
//     before / around, including the unknown-anchor empty page)
//     answers the one stored state.
//
// The task id resolves the way loadConversation does
// (CanonicalTaskID with the thread id as fallback): the store keys
// read state by thread and only echoes the task id back.
func pageReadStateMap(ctx context.Context, store Store, threadID string) (map[string]any, error) {
	if threadID == "" {
		return map[string]any{
			"unreadCount":          0,
			"firstUnreadMessageId": nil,
			"throughMessageId":     nil,
		}, nil
	}
	taskID, err := store.CanonicalTaskID(ctx, threadID, threadID)
	if err != nil {
		return nil, err
	}
	readState, err := store.ReadState(ctx, taskID, threadID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"unreadCount":          readState.UnreadCount,
		"firstUnreadMessageId": untypedStringPtr(readState.FirstUnreadMessageID),
		"throughMessageId":     untypedStringPtr(readState.ThroughMessageID),
	}, nil
}

// untypedStringPtr renders a nullable string for a JSON body map:
// a nil pointer must be an untyped nil so encoders (and tests
// reading the body map) see null instead of a typed nil.
func untypedStringPtr(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}
