package push

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// Platform is a relay platform: "ios" or "android".
type Platform string

const (
	// PlatformIOS is the iOS relay platform.
	PlatformIOS Platform = "ios"
	// PlatformAndroid is the Android relay platform.
	PlatformAndroid Platform = "android"
)

// AndroidRelayPush is the Android relay payload
// (AndroidNotificationRelayPush, notification-relay.ts).
type AndroidRelayPush struct {
	Token     string  `json:"token"`
	SessionID string  `json:"sessionId"`
	Sealed    string  `json:"sealed"`
	Sound     *string `json:"sound"`
	Timestamp int64   `json:"timestamp"`
}

// IOSRelayPush is the iOS relay payload (NotificationRelayPush,
// notification-relay.ts).
type IOSRelayPush struct {
	Token       string  `json:"token"`
	Environment string  `json:"environment"`
	SessionID   string  `json:"sessionId"`
	Sealed      string  `json:"sealed"`
	Sound       *string `json:"sound"`
	Timestamp   int64   `json:"timestamp"`
}

// RelayRequest is one relay send (NotificationRelayRequest).
type RelayRequest struct {
	Platform Platform
	Push     any // AndroidRelayPush or IOSRelayPush
}

// SendResult is a relay send outcome.
type SendResult string

const (
	// SendSent means the relay accepted the push.
	SendSent SendResult = "sent"
	// SendGone means the phone is gone (HTTP 410): the registration is
	// removed.
	SendGone SendResult = "gone"
)

// RelaySender delivers a sealed relay request. It returns SendGone when
// the phone is gone; any other error is a send failure (retried, then
// logged).
type RelaySender interface {
	Send(ctx context.Context, hostID string, req RelayRequest) (SendResult, error)
}

// CentralRelay is the central relay sender
// (CentralAuth.sendPushNotification): POST
// /v2/remote/hosts/{hostId}/android-notification (or /notification) with
// {machineToken, ...push}. The headless host holds no FCM keys; the relay
// owns delivery. HTTP 410 means the phone is gone.
type CentralRelay struct {
	// BaseURL is the CentralAuth API base (e.g. https://auth.openbot...).
	// Required; the daemon supplies it.
	BaseURL string
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
	// MachineToken returns the host machine token for hostID. Required:
	// without it the send fails like the Bun host's "The remote host
	// credential is unavailable."
	MachineToken func(ctx context.Context, hostID string) (string, error)
}

// Send posts the relay request and maps the response to sent/gone.
func (r *CentralRelay) Send(ctx context.Context, hostID string, req RelayRequest) (SendResult, error) {
	if r.BaseURL == "" {
		return "", fmt.Errorf("push: central relay base URL is not configured")
	}
	if r.MachineToken == nil {
		return "", fmt.Errorf("push: the remote host credential is unavailable. Register the host again.")
	}
	machineToken, err := r.MachineToken(ctx, hostID)
	if err != nil {
		return "", fmt.Errorf("push: the remote host credential is unavailable. Register the host again: %w", err)
	}
	route := "notification"
	if req.Platform == PlatformAndroid {
		route = "android-notification"
	}
	endpoint := strings.TrimRight(r.BaseURL, "/") + "/v2/remote/hosts/" + url.PathEscape(hostID) + "/" + route
	body, err := relayBody(machineToken, req.Push)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("push: relay request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	client := r.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("push: relay request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return SendGone, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("push: relay request failed with status %d", resp.StatusCode)
	}
	return SendSent, nil
}

// relayBody merges the machine token with the push payload:
// {machineToken, ...push}.
func relayBody(machineToken string, push any) ([]byte, error) {
	raw, err := json.Marshal(push)
	if err != nil {
		return nil, fmt.Errorf("push: marshal relay push: %w", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("push: marshal relay push: %w", err)
	}
	fields["machineToken"] = machineToken
	merged, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("push: marshal relay push: %w", err)
	}
	return merged, nil
}

// stdLogger is the default failure logger: standard log with a [push]
// prefix, so a failed send is never silent.
type stdLogger struct{}

func (stdLogger) Warn(msg string, args ...any) {
	log.Printf("[push] "+msg, args...)
}

// Ensure CentralRelay implements RelaySender.
var _ RelaySender = (*CentralRelay)(nil)
