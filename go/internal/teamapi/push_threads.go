package teamapi

import (
	"context"
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// Push threads / voice-call routes (push-notification-threads-v1.ts and
// push-notification-voice-call-v1.ts in the pinned fork). The app tells
// the host whether a session wants replies to thread notifications and
// when it is in a voice call, so pushes stay quiet while the user is
// already talking in the app.
//
// Same mechanism as the registration routes: session/member come from
// the authenticated peer context (Request.Peer), never from the body.
// The Bun gates on the peer declaring the route capability (400
// pushNotificationsUnsupported otherwise) and answers 200 {} on
// success. setThreadReplies no-ops without a registration;
// setVoiceCall clears the call when either list is empty.

// PushThreadsCapabilities are the two capabilities these routes serve.
const (
	PushCapabilityThreads   = "push-notification-threads-v1"
	PushCapabilityVoiceCall = "push-notification-voice-call-v1"
)

// WithPushThreads attaches the push-notification threads and voice-call
// handlers and announces both capabilities. Call it once at startup,
// after NewRouter, with the live push service. Until it is called the
// routes answer an honest 400 and both capabilities stay unannounced.
func (r *Router) WithPushThreads(svc *push.Service) {
	if svc == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/push-notifications/threads":
			r.routes[i].Handler = setThreadReplies(svc)
		case "/v1/push-notifications/voice-call":
			r.routes[i].Handler = setVoiceCall(svc)
		}
	}
	for i := range r.defs {
		if r.defs[i].Name == PushCapabilityThreads || r.defs[i].Name == PushCapabilityVoiceCall {
			r.defs[i].Announced = true
		}
	}
}

// setThreadReplies serves POST /v1/push-notifications/threads
// `{replies: boolean}` -> `{}`. The choice is stored on the peer's
// registration (persisted across restarts); without a registration the
// call is a no-op that still answers 200 (Bun parity).
func setThreadReplies(svc *push.Service) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		peer, err := pushPeer(req)
		if err != nil {
			return Result{}, err
		}
		if err := pushCapabilityGate(peer, PushCapabilityThreads); err != nil {
			return Result{}, err
		}
		raw, err := decodeTurnBody(req.Body, []string{"replies"}, nil)
		if err != nil {
			return Result{}, err
		}
		replies, err := decodeBoolField(raw, "replies")
		if err != nil {
			return Result{}, err
		}
		svc.SetThreadReplies(peer.SessionID, replies)
		return Result{Status: 200, Body: json.RawMessage("{}")}, nil
	}
}

// setVoiceCall serves POST /v1/push-notifications/voice-call
// `{agentIds, threadIds}` -> `{}`. Pushes for the listed agent/thread
// pairs stay quiet for VoiceCallQuiet (3 min, the contract's
// PUSH_NOTIFICATION_VOICE_CALL_QUIET_MS); an empty list on either side
// clears the call.
func setVoiceCall(svc *push.Service) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		peer, err := pushPeer(req)
		if err != nil {
			return Result{}, err
		}
		if err := pushCapabilityGate(peer, PushCapabilityVoiceCall); err != nil {
			return Result{}, err
		}
		raw, err := decodeTurnBody(req.Body, []string{"agentIds", "threadIds"}, nil)
		if err != nil {
			return Result{}, err
		}
		agentIDs, err := decodeVoiceCallIDs(raw, "agentIds", "agentId")
		if err != nil {
			return Result{}, err
		}
		threadIDs, err := decodeVoiceCallIDs(raw, "threadIds", "threadId")
		if err != nil {
			return Result{}, err
		}
		svc.SetVoiceCall(peer.SessionID, agentIDs, threadIDs)
		return Result{Status: 200, Body: json.RawMessage("{}")}, nil
	}
}

// decodeBoolField extracts a required boolean field (the contract
// `boolean` validator: the value must be a JSON boolean — null is not
// a boolean, and json.Unmarshal of null into a bool would silently
// succeed with false, so null is rejected explicitly).
func decodeBoolField(raw map[string]json.RawMessage, key string) (bool, error) {
	if string(raw[key]) == "null" {
		return false, errInvalid(key + " must be a boolean")
	}
	var value bool
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return false, errInvalid(key + " must be a boolean")
	}
	return value, nil
}

// decodeVoiceCallIDs extracts an id list: at most 100 valid identifiers
// (the contract list(identifier, 100) bound, shared by agentIds and
// threadIds in push-notification-voice-call-v1.ts). Null is not a list.
func decodeVoiceCallIDs(raw map[string]json.RawMessage, key, singular string) ([]string, error) {
	if string(raw[key]) == "null" {
		return nil, errInvalid(key + " must be an array of strings")
	}
	var ids []string
	if err := json.Unmarshal(raw[key], &ids); err != nil {
		return nil, errInvalid(key + " must be an array of strings")
	}
	if len(ids) > 100 {
		return nil, errInvalid(key + " must hold at most 100 ids")
	}
	for _, id := range ids {
		if !validIdentifier(id) {
			return nil, errInvalid("invalid " + singular)
		}
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}
