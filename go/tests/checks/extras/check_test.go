package extrascheck

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
)

// ctx is the background context for dispatched checks.
func ctx() context.Context { return context.Background() }

// mustJSON marshals v, failing the test on error.
func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %v: %v", v, err)
	}
	return raw
}

// checkExtrasError asserts an error is an *extras.Error with the given
// code + status.
func checkExtrasError(t *testing.T, err error, code string, status int) {
	t.Helper()
	rpcErr, ok := err.(*extras.Error)
	if !ok {
		t.Fatalf("expected *extras.Error, got %T (%v)", err, err)
	}
	if rpcErr.Code != code || rpcErr.Status != status {
		t.Errorf("error = %v (code %q status %d), want code %q status %d", err, rpcErr.Code, rpcErr.Status, code, status)
	}
}

// newTestService loads a fresh extras Service on a scratch userData
// directory. A store that fails to load serves the empty snapshot and
// a warning; the check fails on warnings so a broken store is visible.
func newTestService(t *testing.T) *extras.Service {
	t.Helper()
	svc, warnings := extras.LoadService(t.TempDir())
	if len(warnings) != 0 {
		t.Fatalf("LoadService warnings: %v", warnings)
	}
	return svc
}

// dispatchJSON marshals body as JSON and dispatches it.
func dispatchJSON(t *testing.T, svc *extras.Service, method, path string, body any) extras.Result {
	t.Helper()
	var raw json.RawMessage
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	return svc.Dispatch(context.Background(), method, path, raw)
}

// errorCode extracts the error code from a dispatched Result body.
// It fails the test when the body is not an error frame.
func errorCode(t *testing.T, res extras.Result) string {
	t.Helper()
	body, ok := res.Body.(map[string]any)
	if !ok {
		t.Fatalf("result body = %#v, want an error frame", res.Body)
	}
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("result body = %#v, want an error frame", res.Body)
	}
	code, _ := errObj["code"].(string)
	if code == "" {
		t.Fatalf("error frame = %#v, want a code", errObj)
	}
	return code
}

// checkError asserts a Result is an error with the given code+status.
func checkError(t *testing.T, res extras.Result, code string, status int) {
	t.Helper()
	if res.Status != status {
		t.Errorf("result status = %d, want %d (body %#v)", res.Status, status, res.Body)
	}
	if got := errorCode(t, res); got != code {
		t.Errorf("error code = %q, want %q", got, code)
	}
}

// asBody casts a successful Result body to the expected type.
func asBody[T any](t *testing.T, res extras.Result) T {
	t.Helper()
	if res.Status != 200 {
		t.Fatalf("result status = %d, want 200 (body %#v)", res.Status, res.Body)
	}
	body, ok := res.Body.(T)
	if !ok {
		t.Fatalf("result body = %#v, want %T", res.Body, *new(T))
	}
	return body
}

// refusalReason extracts the Reason of a *extras.DashboardRefusal or
// *extras.LibraryFolderRefusal error, failing the test otherwise.
func refusalReason(t *testing.T, err error) string {
	t.Helper()
	switch r := err.(type) {
	case *extras.DashboardRefusal:
		return string(r.Reason)
	case *extras.LibraryFolderRefusal:
		return string(r.Reason)
	default:
		t.Fatalf("expected a refusal error, got %T (%v)", err, err)
		return ""
	}
}
