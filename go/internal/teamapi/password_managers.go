// Password managers (password-managers-v1, lane pm_store): four admin
// routes over a registry of manager drivers. The registry/proton-pass
// driver live in internal/vault (pm_store*.go); this file is the
// Team API surface and the announcement gate.
//
// Contract (fork pin, packages/contracts/src/team-protocol/
// password-managers-v1.ts): capability "password-managers-v1"; list is
// POST .../list (empty -> {managers: status[]}, max 32), connect is
// POST .../connect ({manager, method} -> status), cancel/disconnect are
// POST .../{cancel,disconnect} ({manager} -> status). Admin only, like
// the Bun route-password-managers.ts.
//
// Announcement: WithPasswordManagers announces only when a real
// registry is attached (the daemon builds it with the Proton Pass
// driver, mirroring the Bun headless which registers ProtonPassDriver
// only). A missing CLI is an honest per-manager status error, not a
// missing producer.
package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// PasswordManagersRoutes returns the four routes over svc. A nil
// service still declares the table (honest empty/unsupported answers),
// but WithPasswordManagers refuses to announce without one.
func PasswordManagersRoutes(svc *vault.PasswordManagersService) []Route {
	return []Route{
		{Method: "POST", Pattern: vault.PMRouteList, Capability: vault.PMCapability, Handler: passwordManagersList(svc), Admin: true},
		{Method: "POST", Pattern: vault.PMRouteConnect, Capability: vault.PMCapability, Handler: passwordManagersConnect(svc), Admin: true},
		{Method: "POST", Pattern: vault.PMRouteCancel, Capability: vault.PMCapability, Handler: passwordManagersCancel(svc), Admin: true},
		{Method: "POST", Pattern: vault.PMRouteDisconnect, Capability: vault.PMCapability, Handler: passwordManagersDisconnect(svc), Admin: true},
	}
}

// WithPasswordManagers appends the routes and announces the capability.
// It is a no-op (nil) without a real service.
func (r *Router) WithPasswordManagers(svc *vault.PasswordManagersService) []string {
	if svc == nil {
		return nil
	}
	routes := PasswordManagersRoutes(svc)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(vault.PMCapability, routeRefsOf(routes))
	r.setAnnouncedLocked(vault.PMCapability)
	return []string{vault.PMCapability}
}

func passwordManagersList(svc *vault.PasswordManagersService) Handler {
	return func(_ context.Context, req Request) (Result, error) {
		if len(req.Body) != 0 {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(req.Body, &obj); err != nil {
				return Result{}, errInvalid("body must be an object")
			}
			if len(obj) != 0 {
				return Result{}, errInvalid("list takes an empty body")
			}
		}
		if svc == nil {
			return Result{Status: http.StatusOK, Body: map[string]any{"managers": []any{}}}, nil
		}
		list := svc.List()
		if len(list) > vault.PasswordManagersLimit {
			list = list[:vault.PasswordManagersLimit]
		}
		managers := make([]any, 0, len(list))
		for _, st := range list {
			managers = append(managers, vault.WireStatus(st))
		}
		return Result{Status: http.StatusOK, Body: map[string]any{"managers": managers}}, nil
	}
}

func passwordManagersConnect(svc *vault.PasswordManagersService) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "manager", "method")
		if err != nil {
			return Result{}, err
		}
		var manager string
		if err := json.Unmarshal(raw["manager"], &manager); err != nil {
			return Result{}, errInvalid("manager must be a string")
		}
		if manager == "" || len(manager) > vault.PasswordManagersIDLimit {
			return Result{}, errInvalid("invalid manager")
		}
		method, err := vault.DecodeConnectMethod(raw["method"])
		if err != nil {
			return Result{}, pmError(err)
		}
		if svc == nil {
			return Result{}, errUnsupported("password managers are not available on this host")
		}
		st, err := svc.Connect(ctx, manager, method)
		if err != nil {
			return Result{}, pmError(err)
		}
		return Result{Status: http.StatusOK, Body: vault.WireStatus(st)}, nil
	}
}

func passwordManagersCancel(svc *vault.PasswordManagersService) Handler {
	return passwordManagersManagerAction(svc, func(ctx context.Context, svc *vault.PasswordManagersService, manager string) (vault.PasswordManagerStatus, error) {
		return svc.Cancel(ctx, manager)
	})
}

func passwordManagersDisconnect(svc *vault.PasswordManagersService) Handler {
	return passwordManagersManagerAction(svc, func(ctx context.Context, svc *vault.PasswordManagersService, manager string) (vault.PasswordManagerStatus, error) {
		return svc.Disconnect(ctx, manager)
	})
}

func passwordManagersManagerAction(svc *vault.PasswordManagersService, action func(context.Context, *vault.PasswordManagersService, string) (vault.PasswordManagerStatus, error)) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		raw, err := decodeExactBody(req.Body, "manager")
		if err != nil {
			return Result{}, err
		}
		var manager string
		if err := json.Unmarshal(raw["manager"], &manager); err != nil {
			return Result{}, errInvalid("manager must be a string")
		}
		if manager == "" || len(manager) > vault.PasswordManagersIDLimit {
			return Result{}, errInvalid("invalid manager")
		}
		if svc == nil {
			return Result{}, errUnsupported("password managers are not available on this host")
		}
		st, err := action(ctx, svc, manager)
		if err != nil {
			return Result{}, pmError(err)
		}
		return Result{Status: http.StatusOK, Body: vault.WireStatus(st)}, nil
	}
}

// pmError maps the registry's refusal/validation sentinels to the 400
// text the Bun route returns. Secrets never ride these errors.
func pmError(err error) error {
	if errors.Is(err, vault.ErrPMRefused) || errors.Is(err, vault.ErrPMInvalidMethod) ||
		errors.Is(err, vault.ErrPMUnknownManager) || errors.Is(err, vault.ErrPMMethodUnsupported) {
		return errInvalid(err.Error())
	}
	return err
}
