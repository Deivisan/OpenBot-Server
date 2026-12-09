package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/voice"
)

// LiveVoiceService is the live-voice surface the routes need.
// *voice.LiveVoice satisfies it.
type LiveVoiceService interface {
	Start(ctx context.Context, req voice.StartRequest) (*voice.Session, error)
	AppendSpeech(ctx context.Context, sessionID, text string) error
	Stop(ctx context.Context, sessionID string) error
	Account(ctx context.Context) (*voice.Account, error)
}

var _ LiveVoiceService = (*voice.LiveVoice)(nil)

// liveVoiceAccountPath is the stored account-choice file. The host
// has a single Codex account (the CLI's signed-in ChatGPT account),
// so the choice is null by default; a non-null choice is refused
// honestly (there is no second account to choose headless).
func liveVoiceAccountPath(dir string) string {
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	return filepath.Join(dir, "live-voice-account.json")
}

func loadLiveVoiceAccountChoice(dir string) *string {
	var raw struct {
		AccountID *string `json:"accountId"`
	}
	if err := store.ReadJSON(liveVoiceAccountPath(dir), &raw); err != nil {
		return nil
	}
	return raw.AccountID
}

func saveLiveVoiceAccountChoice(dir string, choice *string) error {
	return store.WriteJSONAtomic(liveVoiceAccountPath(dir), map[string]any{"accountId": choice}, 0o600)
}

// liveVoiceErr maps a service error to the router error: a named
// *voice.Error keeps its code/message/status (Dispatch only maps
// *teamapi.Error, anything else becomes 500 host_error), mirroring
// the speech route's conversion.
func liveVoiceErr(err error) error {
	var verr *voice.Error
	if errors.As(err, &verr) {
		return &Error{Code: verr.Code, Message: verr.Message, Status: verr.Status}
	}
	return err
}

// startLiveVoice serves POST /v1/live-voice/start: the phone's SDP
// offer in, the Codex answer SDP out
// (decodeLiveVoiceStartRequest / decodeLiveVoiceSessionResponse in
// live-voice-v1.ts). Validation failures are 400 invalid_request;
// an unknown agent is 404 agent_not_found (the desktop resolves the
// agent first, hooks.agent); a missing account/quota are the named
// errors from the relay.
func startLiveVoice(lv LiveVoiceService, store Store) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		var body voice.StartRequest
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return Result{}, errInvalid("invalid live voice start")
		}
		if _, found, err := store.Agent(ctx, body.AgentID); err != nil {
			return Result{}, err
		} else if !found {
			return Result{}, errAgentNotFound()
		}
		if body.AgentName == "" {
			body.AgentName = liveVoiceName(store, ctx, body.AgentID)
		}
		session, err := lv.Start(ctx, body)
		if err != nil {
			return Result{}, liveVoiceErr(err)
		}
		return Result{Status: http.StatusOK, Body: session}, nil
	}
}

// stopLiveVoice serves POST /v1/live-voice/stop
// (decodeLiveVoiceStopRequest). Unknown session is 404.
func stopLiveVoice(lv LiveVoiceService) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		var body struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return Result{}, errInvalid("invalid live voice stop")
		}
		if body.SessionID == "" {
			return Result{}, errInvalid("invalid live voice stop: sessionId")
		}
		if err := lv.Stop(ctx, body.SessionID); err != nil {
			return Result{}, liveVoiceErr(err)
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// liveVoiceAccount serves GET /v1/admin/providers/accounts/live-voice:
// the stored account choice plus the signed-in Codex account type.
// The accountId is the stored choice (null by default); the live
// account type comes from `account/read` so the app can show the
// sign-in state without starting a session.
func liveVoiceAccount(lv LiveVoiceService, dir string) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		choice := loadLiveVoiceAccountChoice(dir)
		account, err := lv.Account(ctx)
		if err != nil {
			// The account probe failing must not fail the settings
			// read: report the stored choice and no live account.
			return Result{Status: http.StatusOK, Body: map[string]any{
				"accountId":   choice,
				"accountType": nil,
			}}, nil
		}
		var accountType *string
		if account != nil {
			t := string(account.Type)
			accountType = &t
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"accountId":   choice,
			"accountType": accountType,
		}}, nil
	}
}

// updateLiveVoiceAccount serves POST
// /v1/admin/providers/accounts/live-voice/update: stores the chosen
// account id. Only null is accepted — the host has a single Codex
// account (the CLI's signed-in ChatGPT account), so choosing another
// id is an honest 400. Null clears the choice (back to the signed-in
// account).
func updateLiveVoiceAccount(lv LiveVoiceService, dir string) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		var body struct {
			AccountID *string `json:"accountId"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return Result{}, errInvalid("invalid live voice account")
		}
		if body.AccountID != nil {
			return Result{}, &Error{
				Code:    "unsupported",
				Message: "live voice has a single account: the ChatGPT account signed in to Codex",
				Status:  400,
			}
		}
		if err := saveLiveVoiceAccountChoice(dir, nil); err != nil {
			return Result{}, &Error{Code: "host_error", Message: "live voice account unavailable", Status: 500}
		}
		return Result{Status: http.StatusOK, Body: map[string]any{}}, nil
	}
}

// WithLiveVoice attaches the live-voice producer to the router and
// announces live-voice-v1. The daemon must call it ONLY after
// LiveVoice.Ready succeeds (signed-in ChatGPT account): announcing
// without an account shows the app a voice button that always fails.
// live-voice-account-v1 stays unannounced: the account choice is
// single-account headless (see updateLiveVoiceAccount), so the
// capability overpromises until the orchestrator settles what
// accountId means for the CLI-owned account (PERGUNTA).
//
// Until WithLiveVoice runs, the four routes stay honest-400 and
// both capabilities unannounced, like session-settings before
// wiring.
func (r *Router) WithLiveVoice(lv LiveVoiceService, store Store, userData string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.routes {
		switch r.routes[i].Pattern {
		case "/v1/live-voice/start":
			r.routes[i].Handler = startLiveVoice(lv, store)
		case "/v1/live-voice/stop":
			r.routes[i].Handler = stopLiveVoice(lv)
		case "/v1/admin/providers/accounts/live-voice":
			r.routes[i].Handler = liveVoiceAccount(lv, userData)
		case "/v1/admin/providers/accounts/live-voice/update":
			r.routes[i].Handler = updateLiveVoiceAccount(lv, userData)
		}
	}
	for i := range r.defs {
		if r.defs[i].Name == voice.LiveVoiceCapability {
			r.defs[i].Announced = true
		}
	}
}

// liveVoiceName resolves an agent's display name for the relay's
// developer instruction. The store holds the agent JSON; the name
// field is best-effort — an empty name is fine (the relay says
// "the voice of OpenBot").
func liveVoiceName(store Store, ctx context.Context, agentID string) string {
	bot, found, err := store.Agent(ctx, agentID)
	if err != nil || !found {
		return ""
	}
	var parsed struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(bot, &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Name)
}
