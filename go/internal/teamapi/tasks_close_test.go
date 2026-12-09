package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// TestCloseTaskDriverStopsThenAnswers: the driver-attached close
// handler forwards {agentId, taskId} to the driver (which stops the
// turn and archives) and answers 200 {}.
func TestCloseTaskDriverStopsThenAnswers(t *testing.T) {
	var gotAgent, gotTask string
	fake := &fakeTurnDriver{closeTaskFn: func(_ context.Context, agentID, taskID string) error {
		gotAgent, gotTask = agentID, taskID
		return nil
	}}
	handler := closeTaskDriver(fake)
	res, err := handler(context.Background(), Request{Body: json.RawMessage(`{"agentId":"a1","taskId":"t1"}`)})
	if err != nil {
		t.Fatalf("close handler: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("status = %d, want 200", res.Status)
	}
	if gotAgent != "a1" || gotTask != "t1" {
		t.Fatalf("driver got %q/%q, want a1/t1", gotAgent, gotTask)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "close" {
		t.Fatalf("calls = %v, want [close]", fake.calls)
	}
	if got := encodeBody(t, res.Body); got != "{}" {
		t.Fatalf("body = %s, want {}", got)
	}
}

// TestCloseTaskDriverStillRunningRefuses: a driver that reports the
// turn still running after the stop wait refuses the close with 409
// thread_still_running (the task is not archived).
func TestCloseTaskDriverStillRunningRefuses(t *testing.T) {
	fake := &fakeTurnDriver{closeTaskFn: func(_ context.Context, _, _ string) error {
		return ErrThreadStillRunning
	}}
	handler := closeTaskDriver(fake)
	_, err := handler(context.Background(), Request{Body: json.RawMessage(`{"agentId":"a1","taskId":"t1"}`)})
	if !errors.Is(err, ErrThreadStillRunning) {
		t.Fatalf("err = %v, want ErrThreadStillRunning", err)
	}
	rpcErr, ok := err.(*Error)
	if !ok || rpcErr.Code != "thread_still_running" || rpcErr.Status != 409 {
		t.Fatalf("err = %+v, want 409 thread_still_running", err)
	}
}

// TestCloseTaskDriverBodyValidation: the close body must be exactly
// {agentId, taskId} (decodeTaskRef parity with the store handler).
func TestCloseTaskDriverBodyValidation(t *testing.T) {
	handler := closeTaskDriver(&fakeTurnDriver{})
	for _, body := range []string{
		`{}`,
		`{"agentId":"a1"}`,
		`{"agentId":"a1","taskId":"t1","extra":1}`,
		`{"agentId":42,"taskId":"t1"}`,
		`not json`,
	} {
		if _, err := handler(context.Background(), Request{Body: json.RawMessage(body)}); err == nil {
			t.Errorf("body %s: want error, got nil", body)
		}
	}
}
