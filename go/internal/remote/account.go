package remote

import (
	"context"
	"crypto/ed25519"
)

// Account is the account client the remote glue consumes. The parallel
// account lane (deivinho/go-p2-account, merged in go@20533d2 as
// CentralAuth) implements it; the daemon injects the real client and
// this package never imports the account package, so the glue stays
// testable against a fake. If the account lane renames a method, the
// coordinator reconciles at merge.
//
// The machine token Register returns is never logged or stored by this
// package (the glue ignores the value); tickets are likewise never
// logged.
type Account interface {
	// State reports the sign-in state ("signed_in", "signed_out", ...).
	State() string
	// HostID is the host id the Signal gateway and the phone know.
	HostID() string
	// HostName is the display name of this host.
	HostName() string
	// OwnerID is the account owner's id.
	OwnerID() string
	// DevicePublicKey is the host public key (SPKI PEM) the phone
	// verifies auth-ready against.
	DevicePublicKey() string
	// Register registers the host with the account service and returns
	// the machine token. The glue ignores the returned value.
	Register(ctx context.Context) (string, error)
	// MachineToken returns the stored machine token, registering the
	// host first when there is none. The push relay sends it with every
	// notification (CentralAuth.sendPushNotification); without it the
	// relay answers the honest "credential unavailable" error.
	MachineToken(ctx context.Context) (string, error)
	// IssueTicket takes a Signal ticket for the given home. When the
	// previous home failed, failedSignalURL names it so the service
	// can hand out a different home.
	IssueTicket(ctx context.Context, failedSignalURL string) (signalURL, ticket string, err error)
	// VerifyClientTicket verifies a phone ticket (ES256) and returns
	// its claims (hostId, sessionId, role, clientPublicKey when the
	// issuer includes them).
	VerifyClientTicket(ctx context.Context, ticket string) (map[string]any, error)
	// HostPrivateKey returns the host Ed25519 private key used to sign
	// the auth transcript.
	HostPrivateKey() (ed25519.PrivateKey, error)
	// AuthorizeSlack asks CentralAuth for a Slack connect URL for
	// this host (host nonce + P-256 public key). The URL is opened
	// by the app; the grant completes through the connectors flow.
	AuthorizeSlack(ctx context.Context, hostNonce, hostPublicKey string) (string, error)
	// AuthorizeDiscord is the Discord counterpart of AuthorizeSlack.
	AuthorizeDiscord(ctx context.Context, hostNonce, hostPublicKey string) (string, error)
	// CreateTelegramLink asks CentralAuth for a Telegram link
	// (bot username + code) for this host.
	CreateTelegramLink(ctx context.Context) (botUsername, code string, err error)
}
