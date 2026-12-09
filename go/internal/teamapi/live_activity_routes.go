package teamapi

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// Live-activity registration routes (live-activity-push-v1.ts and
// live-activity-push-android-v1.ts in the pinned fork) plus the
// push-notification-workflows-v1 announcement flag. The routes are
// the exact counterpart of the push-notification registration
// routes (push_registration.go): session/member come from the
// authenticated peer (Request.Peer), never from the body, the peer
// must declare the route capability, the body must carry exactly
// the codec's fields, and success answers 200 {} (remove is
// idempotent, empty body).
//
// Announcement policy, mirroring the Bun gates: the desktop host
// announces live-activity-push-v1 only when a LiveActivityPushService
// is wired and the Android twin only when it can send Android live
// updates (team-api-server.ts:3833-3835); it announces
// push-notification-workflows-v1 only when push notifications and
// workflows both exist (:3881). The headless Bun host wires neither
// producer, so all three stay gated off there. This host has the
// registration store and the workflow notice producer
// (push.Service.NotifyWorkflowFinished) but no Dynamic Island
// producer or live-activity relay sender yet, so the coordinator
// leaves the Announce* flags false until those producers land;
// the routes then serve and persist registrations without the
// capabilities being advertised (an app that declares a capability
// the host did not announce is still gated per-route, Bun parity).

// Live-activity capabilities served by these routes.
const (
	LiveActivityPushCapabilityIOS     = "live-activity-push-v1"
	LiveActivityPushCapabilityAndroid = "live-activity-push-android-v1"
	// PushNotificationWorkflowsCapability has no routes of its own
	// (push-notification-workflows-v1.ts is only the marker); it
	// gates workflow push delivery in the push service.
	PushNotificationWorkflowsCapability = "push-notification-workflows-v1"
)

// LiveActivityDeps is the attach surface for
// WithLiveActivityCapabilities. Store is required (nil disables the
// attach entirely). Each Announce* flag mirrors its Bun gate and
// must stay false until the matching producer is wired in the
// daemon: the iOS/Android live-update producer (Dynamic Island
// coordinator + relay sender) for the live-activity pair, and the
// workflow-finish call into push.Service.NotifyWorkflowFinished
// for the workflows marker.
type LiveActivityDeps struct {
	Store                       *push.LiveActivityStore
	AnnounceLiveActivityIOS     bool
	AnnounceLiveActivityAndroid bool
	AnnounceWorkflows           bool
}

// WithLiveActivityCapabilities attaches the live-activity
// registration handlers (iOS + Android) to the router and flips the
// capability announcements the deps allow. Call it once at startup,
// after NewRouter and after the coordinator adds the route/manifest
// entries (see the lane report); routes absent from the table are
// simply not attached. Until it is called the routes answer an
// honest 400 and the capabilities stay unannounced.
func (r *Router) WithLiveActivityCapabilities(deps LiveActivityDeps) {
	if deps.Store == nil {
		return
	}
	store := deps.Store
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/live-activity/registration":
			r.routes[i].Handler = registerLiveActivity(store, false)
		case "/v1/live-activity/registration/remove":
			r.routes[i].Handler = removeLiveActivity(store, LiveActivityPushCapabilityIOS)
		case "/v1/live-activity/android-registration":
			r.routes[i].Handler = registerLiveActivity(store, true)
		case "/v1/live-activity/android-registration/remove":
			r.routes[i].Handler = removeLiveActivity(store, LiveActivityPushCapabilityAndroid)
		}
	}
	for i := range r.defs {
		switch r.defs[i].Name {
		case LiveActivityPushCapabilityIOS:
			if deps.AnnounceLiveActivityIOS {
				r.defs[i].Announced = true
			}
		case LiveActivityPushCapabilityAndroid:
			if deps.AnnounceLiveActivityAndroid {
				r.defs[i].Announced = true
			}
		case PushNotificationWorkflowsCapability:
			if deps.AnnounceWorkflows {
				r.defs[i].Announced = true
			}
		}
	}
}

var liveActivityFieldsIOS = []string{
	"serverId", "token", "environment", "secret", "locale", "away", "photos",
}

var liveActivityFieldsAndroid = []string{
	"serverId", "token", "secret", "locale", "away", "photos",
}

// registerLiveActivity serves POST /v1/live-activity/registration
// and POST /v1/live-activity/android-registration. The body keys are
// the codec's exact field set (all required); values are validated
// by the store (token pattern, secret, environment, photo list) and
// persisted under the peer's session.
func registerLiveActivity(store *push.LiveActivityStore, android bool) Handler {
	capability := LiveActivityPushCapabilityIOS
	fields := liveActivityFieldsIOS
	if android {
		capability = LiveActivityPushCapabilityAndroid
		fields = liveActivityFieldsAndroid
	}
	return func(ctx context.Context, req Request) (Result, error) {
		peer, err := pushPeer(req)
		if err != nil {
			return Result{}, err
		}
		if err := pushCapabilityGate(peer, capability); err != nil {
			return Result{}, err
		}
		raw, err := decodeTurnBody(req.Body, fields, nil)
		if err != nil {
			return Result{}, err
		}
		serverID, err := liveActivityStringField(raw, "serverId")
		if err != nil {
			return Result{}, err
		}
		token, err := liveActivityStringField(raw, "token")
		if err != nil {
			return Result{}, err
		}
		secret, err := liveActivityStringField(raw, "secret")
		if err != nil {
			return Result{}, err
		}
		locale, err := liveActivityStringField(raw, "locale")
		if err != nil {
			return Result{}, err
		}
		away, err := decodeBoolField(raw, "away")
		if err != nil {
			return Result{}, err
		}
		photos, err := liveActivityPhotosField(raw)
		if err != nil {
			return Result{}, err
		}
		if android {
			value := push.AndroidLiveActivityRegistration{
				ServerID: serverID, Token: token, Secret: secret,
				Locale: locale, Away: away, Photos: photos,
			}
			err = store.RegisterAndroid(peer.SessionID, peer.MemberID, peer.Protocol, peer.Capabilities, value)
		} else {
			environment, ferr := liveActivityStringField(raw, "environment")
			if ferr != nil {
				return Result{}, ferr
			}
			value := push.LiveActivityRegistration{
				ServerID: serverID, Token: token, Environment: environment,
				Secret: secret, Locale: locale, Away: away, Photos: photos,
			}
			err = store.RegisterIOS(peer.SessionID, peer.MemberID, peer.Protocol, peer.Capabilities, value)
		}
		if err != nil {
			if errors.Is(err, push.ErrLiveActivityStorePersist) {
				return Result{}, &Error{Code: "host_error", Message: "internal error", Status: 500}
			}
			return Result{}, errInvalid(err.Error())
		}
		return Result{Status: 200, Body: json.RawMessage("{}")}, nil
	}
}

// removeLiveActivity serves POST /v1/live-activity/registration/remove
// and POST /v1/live-activity/android-registration/remove. The body
// is empty (the codec is `adminRoute(empty, empty)`); the peer
// session's registration is dropped idempotently. One registration
// is kept per session, so either remove route clears it (desktop
// parity).
func removeLiveActivity(store *push.LiveActivityStore, capability string) Handler {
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
		if err := store.Remove(peer.SessionID); err != nil {
			return Result{}, &Error{Code: "host_error", Message: "internal error", Status: 500}
		}
		return Result{Status: 200, Body: json.RawMessage("{}")}, nil
	}
}

// liveActivityStringField extracts a required string field: the
// codec `string`/`identifier` decoders reject null and non-strings,
// and json.Unmarshal of null into a string would silently yield "",
// so null is rejected explicitly.
func liveActivityStringField(raw map[string]json.RawMessage, key string) (string, error) {
	if string(raw[key]) == "null" {
		return "", errInvalid(key + " must be a string")
	}
	var value string
	if err := json.Unmarshal(raw[key], &value); err != nil {
		return "", errInvalid(key + " must be a string")
	}
	return value, nil
}

// liveActivityPhotosField extracts the photos list: at most 500
// objects with exactly {agentId, file} string fields (the codec
// list(fields({agentId, file}), 500)). Null is not a list.
func liveActivityPhotosField(raw map[string]json.RawMessage) ([]push.LiveActivityPhoto, error) {
	if string(raw["photos"]) == "null" {
		return nil, errInvalid("photos must be an array")
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw["photos"], &items); err != nil {
		return nil, errInvalid("photos must be an array of objects")
	}
	if len(items) > 500 {
		return nil, errInvalid("photos must hold at most 500 entries")
	}
	photos := make([]push.LiveActivityPhoto, 0, len(items))
	for _, item := range items {
		if len(item) != 2 {
			return nil, errInvalid("photo must carry exactly agentId and file")
		}
		agentID, err := liveActivityStringField(item, "agentId")
		if err != nil {
			return nil, err
		}
		file, err := liveActivityStringField(item, "file")
		if err != nil {
			return nil, err
		}
		photos = append(photos, push.LiveActivityPhoto{AgentID: agentID, File: file})
	}
	return photos, nil
}
