package connectors

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fmt"
	"github.com/Deivisan/OpenBot-Server/go/internal/account"
	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// fakeAuthorizer is a scripted Authorizer: it records the authorize
// inputs and answers with fixed URLs, or with a scripted error.
type fakeAuthorizer struct {
	slackURL      string
	discordURL    string
	tgUsername    string
	tgCode        string
	err           error
	slackNonce    string
	slackPubKey   string
	discordPubKey string
	calls         int
}

func (f *fakeAuthorizer) AuthorizeSlack(_ context.Context, hostNonce, hostPublicKey string) (string, error) {
	f.calls++
	f.slackNonce = hostNonce
	f.slackPubKey = hostPublicKey
	if f.err != nil {
		return "", f.err
	}
	return f.slackURL, nil
}

func (f *fakeAuthorizer) AuthorizeDiscord(_ context.Context, hostNonce, hostPublicKey string) (string, error) {
	f.calls++
	f.discordPubKey = hostPublicKey
	if f.err != nil {
		return "", f.err
	}
	return f.discordURL, nil
}

func (f *fakeAuthorizer) CreateTelegramLink(_ context.Context) (string, string, error) {
	f.calls++
	if f.err != nil {
		return "", "", f.err
	}
	return f.tgUsername, f.tgCode, nil
}

func TestConnectCentralAuthSlack(t *testing.T) {
	r := NewRegistry()
	auth := &fakeAuthorizer{slackURL: "https://auth.example.invalid/slack?x=1"}
	r.Authorizer = auth
	ctx := context.Background()

	page, err := r.Connect(ctx, PlatformSlack, "group")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if page.URL == nil || *page.URL != auth.slackURL {
		t.Fatalf("page url = %+v, want %q", page.URL, auth.slackURL)
	}
	if page.Nonce == nil || *page.Nonce == "" {
		t.Fatalf("page nonce = %+v, want a nonce", page.Nonce)
	}
	if auth.slackNonce != *page.Nonce {
		t.Fatalf("authorize nonce = %q, want %q", auth.slackNonce, *page.Nonce)
	}
	if auth.slackPubKey == "" {
		t.Fatal("authorize got no host public key")
	}

	// Complete with a sealed grant opens the workspace and creates
	// the connection.
	grant := SlackGrant{BotToken: "xoxb-9", BotUserID: "U9", AppID: "A9", WorkspaceID: "T9", WorkspaceName: "Acme"}
	sealed := sealGrant(t, slackGrantKind, auth.slackPubKey, *page.Nonce, grant)
	accepted, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, sealed)
	if err != nil || !accepted {
		t.Fatalf("Complete = %v, %v", accepted, err)
	}
	conns := r.Overview(PlatformSlack)
	if len(conns) != 1 || conns[0].WorkspaceID != "T9" || conns[0].State != "connected" || !conns[0].Enabled {
		t.Fatalf("overview = %+v, want the connected workspace", conns)
	}
	if conns[0].BotUserID == nil || *conns[0].BotUserID != "U9" || conns[0].Credentials != "bot" {
		t.Fatalf("connection = %+v, want bot user + bot credentials", conns[0])
	}
	if tok := r.tokens[PlatformSlack]["T9"]; tok != "xoxb-9" {
		t.Fatalf("stored token = %q, want the opened bot token", tok)
	}
	// The nonce is spent: a second complete is not accepted, but it
	// is not an error either (Bun: 200 {accepted:false}).
	if ok, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, sealed); err != nil || ok {
		t.Fatalf("second complete with a spent nonce = (%v, %v), want (false, nil)", ok, err)
	}
	// Reconnect issues a fresh page for the linked workspace.
	if _, err := r.Reconnect(ctx, PlatformSlack, "T9"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if auth.calls < 2 {
		t.Fatalf("authorizer calls = %d, want at least 2 (connect + reconnect)", auth.calls)
	}
}

func TestConnectCentralAuthDiscord(t *testing.T) {
	r := NewRegistry()
	auth := &fakeAuthorizer{discordURL: "https://auth.example.invalid/discord?x=1"}
	r.Authorizer = auth

	page, err := r.Connect(context.Background(), PlatformDiscord, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	grant := DiscordGrant{GuildID: "G7", GuildName: "Guild", AppID: "A7"}
	sealed := sealGrant(t, discordGrantKind, auth.discordPubKey, *page.Nonce, grant)
	accepted, err := r.Complete(context.Background(), PlatformDiscord, *page.Nonce, sealed)
	if err != nil || !accepted {
		t.Fatalf("Complete = %v, %v", accepted, err)
	}
	conns := r.Overview(PlatformDiscord)
	if len(conns) != 1 || conns[0].WorkspaceID != "G7" || conns[0].WorkspaceName != "Guild" || conns[0].Credentials != "grant" {
		t.Fatalf("overview = %+v, want the connected guild", conns)
	}
}

func TestConnectCentralAuthTelegram(t *testing.T) {
	r := NewRegistry()
	auth := &fakeAuthorizer{tgUsername: "openbot_link_bot", tgCode: strings.Repeat("c", 40)}
	r.Authorizer = auth
	// The telegram ingress is ready in this test (the daemon wires
	// the live check; this host has no ingress yet, so nil means
	// never ready — see TestConnectCentralAuthTelegramNotReady).
	r.TelegramReady = func() bool { return true }
	ctx := context.Background()

	// No place means a group link (Bun default).
	page, err := r.Connect(ctx, PlatformTelegram, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if page.URL == nil || *page.URL != "https://t.me/openbot_link_bot?startgroup="+strings.Repeat("c", 40) {
		t.Fatalf("page url = %+v, want the group t.me link", page.URL)
	}
	if page.Nonce != nil {
		t.Fatalf("page nonce = %+v, want nil (Telegram has no complete step)", page.Nonce)
	}
	page, err = r.Connect(ctx, PlatformTelegram, "direct")
	if err != nil {
		t.Fatalf("Connect direct: %v", err)
	}
	if page.URL == nil || !strings.Contains(*page.URL, "?start="+strings.Repeat("c", 40)) {
		t.Fatalf("page url = %+v, want the direct t.me link", page.URL)
	}
}

func TestConnectCentralAuthTelegramNotReady(t *testing.T) {
	// Bun parity: the link is only issued when the telegram ingress
	// is ready (Signal online + telegram capability); otherwise the
	// connect fails with the telegramServiceUnavailable text and no
	// page. This host has no telegram ingress yet, so the default
	// (nil predicate) never issues the link.
	for _, ready := range []struct {
		name string
		fn   func() bool
	}{
		{"nil predicate (no ingress)", nil},
		{"predicate false", func() bool { return false }},
	} {
		t.Run(ready.name, func(t *testing.T) {
			r := NewRegistry()
			r.Authorizer = &fakeAuthorizer{tgUsername: "openbot_link_bot", tgCode: strings.Repeat("c", 40)}
			r.TelegramReady = ready.fn
			page, err := r.Connect(context.Background(), PlatformTelegram, "")
			if err == nil {
				t.Fatalf("Connect = page %+v, want the not-ready error", page)
			}
			te, ok := err.(*teamapi.Error)
			if !ok || te.Code != "host_error" || te.Status != 500 {
				t.Fatalf("err = %v, want 500 host_error", err)
			}
			if te.Message != telegramServiceUnavailableText {
				t.Fatalf("message = %q, want the Bun telegramServiceUnavailable text", te.Message)
			}
			if page.URL != nil {
				t.Fatalf("page url = %v, want no page when the ingress is not ready", page.URL)
			}
		})
	}
}

// The signed-out 400 survives the gate: the link is created (and
// discarded) before the readiness check, so a signed-out account
// still answers relayUnavailable instead of the not-ready 500.
func TestConnectCentralAuthTelegramNotReadySignedOut(t *testing.T) {
	r := NewRegistry()
	r.Authorizer = &fakeAuthorizer{err: account.ErrSignedOut}
	_, err := r.Connect(context.Background(), PlatformTelegram, "")
	te, ok := err.(*teamapi.Error)
	if !ok || te.Code != "unsupported" || te.Status != 400 {
		t.Fatalf("err = %v, want 400 unsupported", err)
	}
	if te.Message != relayUnavailableText[PlatformTelegram] {
		t.Fatalf("message = %q, want the Telegram relayUnavailable text", te.Message)
	}
}

func TestConnectSignedOut(t *testing.T) {
	r := NewRegistry()
	r.Authorizer = &fakeAuthorizer{err: account.ErrSignedOut}

	_, err := r.Connect(context.Background(), PlatformSlack, "")
	te, ok := err.(*teamapi.Error)
	if !ok || te.Code != "unsupported" || te.Status != 400 {
		t.Fatalf("err = %v, want 400 unsupported", err)
	}
	if te.Message != relayUnavailableText[PlatformSlack] {
		t.Fatalf("message = %q, want the Bun relayUnavailable text", te.Message)
	}
	_, err = r.Connect(context.Background(), PlatformTelegram, "")
	if te, ok := err.(*teamapi.Error); !ok || te.Message != relayUnavailableText[PlatformTelegram] {
		t.Fatalf("telegram err = %v, want the Telegram relayUnavailable text", err)
	}
}

func TestConnectAuthorizeFailure(t *testing.T) {
	r := NewRegistry()
	r.Authorizer = &fakeAuthorizer{err: errors.New("account: slack authorize failed: account: HTTP 401")}

	_, err := r.Connect(context.Background(), PlatformSlack, "")
	te, ok := err.(*teamapi.Error)
	if !ok || te.Code != "host_error" || te.Status != 500 {
		t.Fatalf("err = %v, want 500 host_error", err)
	}
}

func TestConnectAuthorizerBeatsRelay(t *testing.T) {
	r := NewRegistry()
	r.RelayBaseURL = "https://relay.example.invalid"
	r.Authorizer = &fakeAuthorizer{slackURL: "https://auth.example.invalid/slack"}

	page, err := r.Connect(context.Background(), PlatformSlack, "group")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if page.URL == nil || !strings.HasPrefix(*page.URL, "https://auth.example.invalid") {
		t.Fatalf("page url = %+v, want the CentralAuth URL, not the relay", page.URL)
	}
}

func TestCompleteGrantRejects(t *testing.T) {
	r := NewRegistry()
	auth := &fakeAuthorizer{slackURL: "https://auth.example.invalid/slack"}
	r.Authorizer = auth
	ctx := context.Background()

	good := SlackGrant{BotToken: "xoxb-1", BotUserID: "U1", AppID: "A1", WorkspaceID: "T1", WorkspaceName: "Acme"}

	// A grant sealed for another nonce does not open — and the failed
	// open spends the nonce, Bun parity (SlackConnect deletes the
	// pending entry before opening the grant). The retry with the
	// same nonce then answers accepted=false, not an error.
	page, err := r.Connect(ctx, PlatformSlack, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	other := sealGrant(t, slackGrantKind, auth.slackPubKey, "some-other-nonce", good)
	if _, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, other); err == nil {
		t.Fatal("grant for another nonce accepted")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "host_error" || te.Status != 500 {
		t.Fatalf("grant for another nonce err = %v, want 500 host_error", err)
	}
	if accepted, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, sealGrant(t, slackGrantKind, auth.slackPubKey, *page.Nonce, good)); err != nil || accepted {
		t.Fatalf("spent nonce after a failed open = %v, %v; want accepted=false, nil error", accepted, err)
	}
	// A grant sealed for the wrong platform does not open.
	page, err = r.Connect(ctx, PlatformSlack, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	discordSealed := sealGrant(t, discordGrantKind, auth.slackPubKey, *page.Nonce, DiscordGrant{GuildID: "G", GuildName: "G", AppID: "A"})
	if _, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, discordSealed); err == nil {
		t.Fatal("discord grant accepted as slack")
	} else if te, ok := err.(*teamapi.Error); !ok || te.Code != "host_error" || te.Status != 500 {
		t.Fatalf("discord grant as slack err = %v, want 500 host_error", err)
	}
	// An unknown nonce answers accepted=false with no error (Bun
	// parity: the pending map has no such entry, so complete returns
	// null and the route stays 200 {accepted:false}).
	if accepted, err := r.Complete(context.Background(), PlatformSlack, "nope", "grant"); err != nil || accepted {
		t.Fatalf("unknown nonce = %v, %v; want accepted=false, nil error", accepted, err)
	}
	// A nonce issued for another platform is unknown to this
	// platform's pending map (Bun: one pending map per connect
	// instance) — same accepted=false.
	page, err = r.Connect(ctx, PlatformSlack, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if accepted, err := r.Complete(context.Background(), PlatformDiscord, *page.Nonce, sealGrant(t, discordGrantKind, auth.slackPubKey, *page.Nonce, DiscordGrant{GuildID: "G", GuildName: "G", AppID: "A"})); err != nil || accepted {
		t.Fatalf("slack nonce completed as discord = %v, %v; want accepted=false, nil error", accepted, err)
	}
	// A fresh page completes fine.
	page, err = r.Connect(ctx, PlatformSlack, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if accepted, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, sealGrant(t, slackGrantKind, auth.slackPubKey, *page.Nonce, good)); err != nil || !accepted {
		t.Fatalf("Complete = %v, %v", accepted, err)
	}
}

func TestCompleteGrantExpiry(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.Now = func() time.Time { return now }
	auth := &fakeAuthorizer{slackURL: "https://auth.example.invalid/slack"}
	r.Authorizer = auth

	page, err := r.Connect(context.Background(), PlatformSlack, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// 16 minutes later the pending grant is gone (15-minute TTL):
	// the complete answers accepted=false, not an error.
	now = now.Add(16 * time.Minute)
	grant := SlackGrant{BotToken: "x", BotUserID: "U", AppID: "A", WorkspaceID: "T", WorkspaceName: "W"}
	sealed := sealGrant(t, slackGrantKind, auth.slackPubKey, *page.Nonce, grant)
	if accepted, err := r.Complete(context.Background(), PlatformSlack, *page.Nonce, sealed); err != nil || accepted {
		t.Fatalf("expired pending grant = %v, %v; want accepted=false, nil error", accepted, err)
	}
}

func TestNoteTelegramDelivery(t *testing.T) {
	r := NewRegistry()
	var logged []string
	r.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	now := time.Now()
	r.Now = func() time.Time { return now }

	r.NoteTelegramDelivery(ingress.Delivery{
		ChatID: "-100123", BotID: "123456", Body: []byte(`{"update_id":1}`),
		Linked: true, LinkCode: "secret-code-12345678901234567890", Title: "DeiviTech",
	})
	got := r.TelegramDeliveries()
	if len(got) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(got))
	}
	rec := got[0]
	if rec.ChatID != "-100123" || rec.BotID != "123456" || !rec.Linked || !rec.HasLinkCode || rec.Title != "DeiviTech" || !rec.ReceivedAt.Equal(now) {
		t.Fatalf("record = %+v, want the delivery summary", rec)
	}
	// The log line and the record never carry the code or the body.
	for _, line := range logged {
		if strings.Contains(line, "secret-code") {
			t.Fatalf("log line leaks the link code: %q", line)
		}
	}

	// The record is bounded to the last 10.
	for i := 0; i < 11; i++ {
		r.NoteTelegramDelivery(ingress.Delivery{ChatID: fmt.Sprint(i), BotID: "1"})
	}
	if got := r.TelegramDeliveries(); len(got) != 10 || got[0].ChatID != "1" || got[9].ChatID != "10" {
		t.Fatalf("bounded deliveries = %v, want chats 1..10", got)
	}
}
