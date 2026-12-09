package pushcheck

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
)

// recordedRequest is one HTTP request the fake relay saw.
type recordedRequest struct {
	method string
	path   string
	body   map[string]any
}

// fakeRelayServer records requests and answers with a scripted status.
type fakeRelayServer struct {
	t        *testing.T
	mu       sync.Mutex
	requests []recordedRequest
	status   int
}

func (f *fakeRelayServer) handler(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read relay body: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		f.t.Errorf("relay body is not JSON: %v", err)
	}
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{method: r.Method, path: r.URL.Path, body: fields})
	f.mu.Unlock()
	w.WriteHeader(f.status)
	_, _ = w.Write([]byte(`{}`))
}

func (f *fakeRelayServer) last() recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return recordedRequest{}
	}
	return f.requests[len(f.requests)-1]
}

func TestCheckCentralRelaySend(t *testing.T) {
	server := &fakeRelayServer{t: t, status: 200}
	srv := httptest.NewServer(http.HandlerFunc(server.handler))
	defer srv.Close()

	relay := &push.CentralRelay{
		BaseURL: srv.URL,
		MachineToken: func(ctx context.Context, hostID string) (string, error) {
			if hostID != "host-1" {
				return "", errors.New("unknown host")
			}
			return "machine-token-1", nil
		},
	}

	// Android posts to the android-notification route with the machine
	// token merged into the push body.
	sound := "default"
	result, err := relay.Send(context.Background(), "host-1", push.RelayRequest{
		Platform: push.PlatformAndroid,
		Push: push.AndroidRelayPush{
			Token: "tok", SessionID: "sess-1", Sealed: "sealed-payload",
			Sound: &sound, Timestamp: 1_700_000_000,
		},
	})
	if err != nil {
		t.Fatalf("Send android: %v", err)
	}
	if result != push.SendSent {
		t.Fatalf("Send android result = %q, want sent", result)
	}
	req := server.last()
	if req.method != "POST" || req.path != "/v2/remote/hosts/host-1/android-notification" {
		t.Fatalf("android request = %s %s", req.method, req.path)
	}
	if req.body["machineToken"] != "machine-token-1" || req.body["token"] != "tok" ||
		req.body["sealed"] != "sealed-payload" || req.body["sessionId"] != "sess-1" {
		t.Fatalf("android request body = %v", req.body)
	}

	// iOS posts to the notification route.
	result, err = relay.Send(context.Background(), "host-1", push.RelayRequest{
		Platform: push.PlatformIOS,
		Push: push.IOSRelayPush{
			Token: "ios-tok", Environment: "production", SessionID: "sess-ios",
			Sealed: "sealed-payload", Sound: nil, Timestamp: 1_700_000_000,
		},
	})
	if err != nil {
		t.Fatalf("Send ios: %v", err)
	}
	if result != push.SendSent {
		t.Fatalf("Send ios result = %q, want sent", result)
	}
	req = server.last()
	if req.path != "/v2/remote/hosts/host-1/notification" {
		t.Fatalf("ios request path = %s, want /v2/remote/hosts/host-1/notification", req.path)
	}
	if req.body["environment"] != "production" {
		t.Fatalf("ios request body = %v", req.body)
	}
	// A nil sound is sent as JSON null (silent).
	if soundVal, ok := req.body["sound"]; !ok || soundVal != nil {
		t.Fatalf("ios sound field = %v (present %v), want JSON null", soundVal, ok)
	}
}

func TestCheckCentralRelayOutcomes(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		server := &fakeRelayServer{t: t, status: 410}
		srv := httptest.NewServer(http.HandlerFunc(server.handler))
		defer srv.Close()
		relay := &push.CentralRelay{
			BaseURL:      srv.URL,
			MachineToken: func(ctx context.Context, hostID string) (string, error) { return "mt", nil },
		}
		result, err := relay.Send(context.Background(), "host-1", push.RelayRequest{
			Platform: push.PlatformAndroid,
			Push:     push.AndroidRelayPush{Token: "tok", SessionID: "s", Sealed: "x"},
		})
		if err != nil {
			t.Fatalf("Send 410: %v", err)
		}
		if result != push.SendGone {
			t.Fatalf("Send 410 result = %q, want gone", result)
		}
	})

	t.Run("server error", func(t *testing.T) {
		server := &fakeRelayServer{t: t, status: 500}
		srv := httptest.NewServer(http.HandlerFunc(server.handler))
		defer srv.Close()
		relay := &push.CentralRelay{
			BaseURL:      srv.URL,
			MachineToken: func(ctx context.Context, hostID string) (string, error) { return "mt", nil },
		}
		if _, err := relay.Send(context.Background(), "host-1", push.RelayRequest{
			Platform: push.PlatformAndroid,
			Push:     push.AndroidRelayPush{Token: "tok", SessionID: "s", Sealed: "x"},
		}); err == nil {
			t.Fatalf("Send 500: no error")
		}
	})

	t.Run("transport failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close() // the listener is gone: dial fails.
		relay := &push.CentralRelay{
			BaseURL:      url,
			MachineToken: func(ctx context.Context, hostID string) (string, error) { return "mt", nil },
		}
		if _, err := relay.Send(context.Background(), "host-1", push.RelayRequest{
			Platform: push.PlatformAndroid,
			Push:     push.AndroidRelayPush{Token: "tok", SessionID: "s", Sealed: "x"},
		}); err == nil {
			t.Fatalf("Send unreachable: no error")
		}
	})

	t.Run("unconfigured", func(t *testing.T) {
		relay := &push.CentralRelay{
			MachineToken: func(ctx context.Context, hostID string) (string, error) { return "mt", nil },
		}
		if _, err := relay.Send(context.Background(), "host-1", push.RelayRequest{
			Platform: push.PlatformAndroid,
			Push:     push.AndroidRelayPush{Token: "tok", SessionID: "s", Sealed: "x"},
		}); err == nil {
			t.Fatalf("Send without BaseURL: no error")
		}
		relay = &push.CentralRelay{BaseURL: "https://example.invalid"}
		if _, err := relay.Send(context.Background(), "host-1", push.RelayRequest{
			Platform: push.PlatformAndroid,
			Push:     push.AndroidRelayPush{Token: "tok", SessionID: "s", Sealed: "x"},
		}); err == nil {
			t.Fatalf("Send without MachineToken: no error")
		} else if !strings.Contains(err.Error(), "credential is unavailable") {
			t.Fatalf("Send without MachineToken error = %v, want credential-unavailable", err)
		}
		relay = &push.CentralRelay{
			BaseURL:      "https://example.invalid",
			MachineToken: func(ctx context.Context, hostID string) (string, error) { return "", errors.New("no token") },
		}
		if _, err := relay.Send(context.Background(), "host-1", push.RelayRequest{
			Platform: push.PlatformAndroid,
			Push:     push.AndroidRelayPush{Token: "tok", SessionID: "s", Sealed: "x"},
		}); err == nil {
			t.Fatalf("Send with failing MachineToken: no error")
		}
	})
}
