package teamapi

import (
	"context"
	"encoding/json"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// Push registration routes (push-notifications-v1.ts and
// push-notifications-android-v1.ts in the pinned fork). The app calls
// register on every burst, so these must answer 200 for a well-formed
// registration from an authenticated peer — a 400 here breaks the
// sidebar burst (docs/device-bugs-2026-12-08.md).
//
// The member/session always come from the authenticated peer context
// (Request.Peer), never from the body: the body carries only the device
// registration (serverId, token, secret, ...). The Bun serves the same
// shape: `register(sessionId, {memberId, protocol, capabilities},
// target)` with the session id from the peer, and answers 400
// pushNotificationsUnsupported when the peer did not declare the route
// capability, 400 on an invalid body, and `{}` on success. Remove is
// idempotent and takes an empty body.

// PushRegistrationCapabilities are the two capabilities the registration
// routes serve.
const (
	PushCapabilityIOS     = "push-notifications-v1"
	PushCapabilityAndroid = "push-notifications-android-v1"
)

// WithPushRegistration attaches the push-notification registration
// handlers (iOS + Android) and announces both capabilities. Call it
// once at startup, after NewRouter, with the live push service. Until
// it is called the routes answer an honest 400 and both capabilities
// stay unannounced.
func (r *Router) WithPushRegistration(svc *push.Service) {
	if svc == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/push-notifications/registration":
			r.routes[i].Handler = registerPush(svc, false)
		case "/v1/push-notifications/registration/remove":
			r.routes[i].Handler = removePush(svc, PushCapabilityIOS)
		case "/v1/push-notifications/android-registration":
			r.routes[i].Handler = registerPush(svc, true)
		case "/v1/push-notifications/android-registration/remove":
			r.routes[i].Handler = removePush(svc, PushCapabilityAndroid)
		}
	}
	for i := range r.defs {
		if r.defs[i].Name == PushCapabilityIOS || r.defs[i].Name == PushCapabilityAndroid {
			r.defs[i].Announced = true
		}
	}
}

// pushPeer extracts the authenticated peer from the request: a push
// registration is never served for an unauthenticated peer (the Bun
// register path is only reachable from a peer session). The error is
// 401 unauthenticated, mirroring the glue's pre-auth RPC rejection.
func pushPeer(req Request) (PeerContext, error) {
	if req.Peer.SessionID == "" || req.Peer.MemberID == "" {
		return PeerContext{}, &Error{Code: "unauthenticated", Message: "peer is not authenticated", Status: 401}
	}
	return req.Peer, nil
}

// pushCapabilityGate mirrors the Bun gate: the peer must have declared
// the route capability in its per-request claimed capabilities, else
// 400 with the route's Bun text (error.team.pushNotificationsUnsupported
// for the registration routes, error.team.liveActivityUnsupported for
// the live-activity routes that reuse this gate). The phone claims the
// current capability list for the negotiated protocol on every request
// (teamCapabilitiesForProtocol), so a peer that can call the route
// declares it.
func pushCapabilityGate(peer PeerContext, capability string) error {
	for _, c := range peer.Capabilities {
		if c == capability {
			return nil
		}
	}
	if capability == LiveActivityPushCapabilityIOS || capability == LiveActivityPushCapabilityAndroid {
		return errUnsupported("This host cannot update the Live Activity of a phone.")
	}
	return errUnsupported("This host cannot send notifications to a phone.")
}

var pushRegistrationFieldsIOS = []string{
	"serverId", "token", "environment", "secret", "locale", "away",
	"level", "mutedUntil", "preview", "sound", "liveActivityStartedAt",
}

var pushRegistrationFieldsAndroid = []string{
	"serverId", "token", "secret", "locale", "away",
	"level", "mutedUntil", "preview", "sound",
}

// registerPush serves POST /v1/push-notifications/registration and
// POST /v1/push-notifications/android-registration. The body is
// decoded with the contract's exact keys (all fields required — the
// codecs' `fields({...})` lists every key); the push service then
// validates the values (token pattern, secret, environment, level,
// sound) and stores the registration under the peer's session id.
func registerPush(svc *push.Service, android bool) Handler {
	capability := PushCapabilityIOS
	fields := pushRegistrationFieldsIOS
	platform := ""
	if android {
		capability = PushCapabilityAndroid
		fields = pushRegistrationFieldsAndroid
		platform = "android"
	}
	return func(ctx context.Context, req Request) (Result, error) {
		peer, err := pushPeer(req)
		if err != nil {
			return Result{}, err
		}
		if err := pushCapabilityGate(peer, capability); err != nil {
			return Result{}, err
		}
		if _, err := decodeTurnBody(req.Body, fields, nil); err != nil {
			return Result{}, err
		}
		viewer := push.Viewer{
			MemberID:     peer.MemberID,
			Protocol:     peer.Protocol,
			Capabilities: capabilitySet(peer.Capabilities),
		}
		stored := push.StoredRegistration{
			SessionID: peer.SessionID,
			Platform:  platform,
			Value:     req.Body,
		}
		if err := svc.Register(peer.SessionID, viewer, stored); err != nil {
			return Result{}, errInvalid(err.Error())
		}
		return Result{Status: 200, Body: json.RawMessage("{}")}, nil
	}
}

// removePush serves POST /v1/push-notifications/registration/remove and
// POST /v1/push-notifications/android-registration/remove. The body is
// empty (the codec is `adminRoute(empty, empty)`); the registration for
// the peer's session is dropped, idempotently. The same capability gate
// as register applies: the peer must declare the route capability.
func removePush(svc *push.Service, capability string) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		peer, err := pushPeer(req)
		if err != nil {
			return Result{}, err
		}
		if err := pushCapabilityGate(peer, capability); err != nil {
			return Result{}, err
		}
		if _, err := decodeAdminBody(req.Body, nil, nil); err != nil {
			return Result{}, err
		}
		svc.Remove(peer.SessionID)
		return Result{Status: 200, Body: json.RawMessage("{}")}, nil
	}
}

// capabilitySet converts the peer's claimed capability list to the
// push viewer's set.
func capabilitySet(list []string) map[string]bool {
	set := make(map[string]bool, len(list))
	for _, c := range list {
		set[c] = true
	}
	return set
}
