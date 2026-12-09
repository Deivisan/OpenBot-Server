package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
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

// fakeTelegramCall records Telegram Bot API calls made through the
// ingress relay and answers getMe with a fixed username.
type fakeTelegramCall struct {
	calls        []telegramCallRecord
	getMe        json.RawMessage
	getMeErr     error
	leaveChatErr error
	// getFile answers the getFile call (default: a token for the
	// file, size 11); getFileErr fails it instead.
	getFile    json.RawMessage
	getFileErr error
	// sendDocument answers the sendDocument call (default: a
	// ticket for the file); sendDocumentErr fails it instead.
	sendDocument    json.RawMessage
	sendDocumentErr error
	// sendMessageErrs fails the next sendMessage calls in order
	// (one error per call); empty means sendMessage succeeds.
	sendMessageErrs []error
	// editErrs fails the next editMessageText calls in order (one
	// error per call); empty means editMessageText succeeds.
	editErrs      []error
	nextMessageID int
}

type telegramCallRecord struct {
	botID  string
	method string
	params json.RawMessage
}

func (f *fakeTelegramCall) call(_ context.Context, botID, method string, params json.RawMessage) (json.RawMessage, error) {
	f.calls = append(f.calls, telegramCallRecord{botID: botID, method: method, params: params})
	switch method {
	case "getMe":
		if f.getMeErr != nil {
			return nil, f.getMeErr
		}
		if f.getMe != nil {
			return f.getMe, nil
		}
		return json.RawMessage(`{"username":"testbot"}`), nil
	case "leaveChat":
		return json.RawMessage(`{"ok":true}`), f.leaveChatErr
	case "getFile":
		if f.getFileErr != nil {
			return nil, f.getFileErr
		}
		if f.getFile != nil {
			return f.getFile, nil
		}
		return json.RawMessage(`{"fileToken":"tok-1","fileSize":11}`), nil
	case "sendDocument":
		if f.sendDocumentErr != nil {
			return nil, f.sendDocumentErr
		}
		if f.sendDocument != nil {
			return f.sendDocument, nil
		}
		return json.RawMessage(`{"fileToken":"tok-1"}`), nil
	case "sendMessage":
		if len(f.sendMessageErrs) > 0 {
			err := f.sendMessageErrs[0]
			f.sendMessageErrs = f.sendMessageErrs[1:]
			return nil, err
		}
		f.nextMessageID++
		return json.RawMessage(`{"messageId":` + strconv.Itoa(f.nextMessageID) + `}`), nil
	case "answerCallbackQuery", "setMessageReaction", "deleteMessage":
		return json.RawMessage(`{"ok":true}`), nil
	case "editMessageText":
		if len(f.editErrs) > 0 {
			err := f.editErrs[0]
			f.editErrs = f.editErrs[1:]
			return nil, err
		}
		return json.RawMessage(`{"ok":true,"result":{"message_id":1}}`), nil
	default:
		return nil, errors.New("unexpected telegram call method " + method)
	}
}

// callsFor returns the fake's calls with the given method, in order.
func (f *fakeTelegramCall) callsFor(method string) []telegramCallRecord {
	var out []telegramCallRecord
	for _, call := range f.calls {
		if call.method == method {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeTelegramCall) methods() []string {
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.method
	}
	return out
}

func TestLinkTelegramChat(t *testing.T) {
	r := NewRegistry()
	store := &MemoryMessagingCredentialStore{}
	r.CredentialStore = store
	calls := &fakeTelegramCall{}
	r.TelegramCall = calls.call
	now := time.Now()
	r.Now = func() time.Time { return now }
	ctx := context.Background()

	// The link is minted by connect first: the lease is pending.
	code := strings.Repeat("c", 40)
	r.mintTelegramLinkLease(code)
	r.HandleTelegramDelivery(ctx, ingress.Delivery{
		ChatID: "-100123", BotID: "123456", Linked: true, LinkCode: code, Title: "DeiviTech",
	})

	conns := r.Overview(PlatformTelegram)
	if len(conns) != 1 {
		t.Fatalf("overview = %+v, want 1 telegram connection", conns)
	}
	conn := conns[0]
	if conn.WorkspaceID != "-100123" || conn.WorkspaceName != "DeiviTech" || !conn.Enabled || conn.State != "connected" {
		t.Fatalf("connection = %+v, want the enabled connected chat", conn)
	}
	if conn.BotUserID == nil || *conn.BotUserID != "123456" || conn.Credentials != "saved" {
		t.Fatalf("connection = %+v, want bot user + saved credentials", conn)
	}
	if got := calls.methods(); len(got) != 1 || got[0] != "getMe" {
		t.Fatalf("telegram calls = %v, want exactly one getMe", got)
	}
	if calls.calls[0].botID != "123456" {
		t.Fatalf("getMe bot = %q, want 123456", calls.calls[0].botID)
	}
	// The credential record is sealed with the Bun value keys, and
	// the link ends the pending lease for its code.
	stored, err := store.LoadCredentials(ctx)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	values, ok := stored["telegram:-100123"]
	if !ok || values["botId"] != "123456" || values["chatId"] != "-100123" || values["chatTitle"] != "DeiviTech" || values["botUsername"] != "testbot" {
		t.Fatalf("stored credentials = %+v, want the sealed telegram record", stored)
	}
	if _, _, ok := r.TelegramLinkLease(); ok {
		t.Fatal("lease still pending after the link, want it ended")
	}
	// The delivery is recorded too.
	if got := r.TelegramDeliveries(); len(got) != 1 || !got[0].Linked || !got[0].HasLinkCode {
		t.Fatalf("deliveries = %+v, want the recorded link delivery", got)
	}
	// A re-link of the same chat updates the title and keeps a
	// single connection.
	r.HandleTelegramDelivery(ctx, ingress.Delivery{
		ChatID: "-100123", BotID: "123456", Linked: true, LinkCode: strings.Repeat("d", 40), Title: "DeiviTech 2",
	})
	if conns := r.Overview(PlatformTelegram); len(conns) != 1 || conns[0].WorkspaceName != "DeiviTech 2" {
		t.Fatalf("overview after re-link = %+v, want one connection with the new title", conns)
	}
}

func TestLinkTelegramChatGetMeFailed(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	calls := &fakeTelegramCall{getMeErr: errors.New("relay down")}
	r.TelegramCall = calls.call

	// Bun swallows the getMe failure: the link still succeeds, with
	// no bot username in the credential record.
	if err := r.LinkTelegramChat(context.Background(), "123456", "-100123", "DeiviTech"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	stored, _ := r.CredentialStore.LoadCredentials(context.Background())
	if _, ok := stored["telegram:-100123"]["botUsername"]; ok {
		t.Fatalf("stored credentials = %+v, want no botUsername after a failed getMe", stored)
	}
	if conns := r.Overview(PlatformTelegram); len(conns) != 1 || !conns[0].Enabled {
		t.Fatalf("overview = %+v, want the linked chat", conns)
	}
}

func TestLinkTelegramChatNoCall(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	// Nil TelegramCall (no ingress wired) behaves like a failed
	// getMe: the link proceeds with no bot username.
	if err := r.LinkTelegramChat(context.Background(), "123456", "-100123", "DeiviTech"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	stored, _ := r.CredentialStore.LoadCredentials(context.Background())
	if _, ok := stored["telegram:-100123"]["botUsername"]; ok {
		t.Fatalf("stored credentials = %+v, want no botUsername without a TelegramCall", stored)
	}
}

func TestLinkTelegramChatStoreFailure(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = failingMessagingCredentialStore{err: errors.New("disk full")}
	// The credentials seal first: a store failure leaves no
	// half-created connection behind.
	err := r.LinkTelegramChat(context.Background(), "123456", "-100123", "DeiviTech")
	te, ok := err.(*teamapi.Error)
	if !ok || te.Code != "host_error" || te.Status != 500 {
		t.Fatalf("err = %v, want 500 host_error", err)
	}
	if conns := r.Overview(PlatformTelegram); len(conns) != 0 {
		t.Fatalf("overview = %+v, want no connection after a store failure", conns)
	}
}

func TestHandleTelegramDeliveryIgnoresNonLink(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	calls := &fakeTelegramCall{}
	r.TelegramCall = calls.call
	ctx := context.Background()

	// Not a linked delivery: only recorded, no connection, no call.
	r.HandleTelegramDelivery(ctx, ingress.Delivery{ChatID: "-100123", BotID: "123456", Linked: false, Title: "DeiviTech"})
	// Linked but no valid code: same — Bun's telegramLink returned
	// null and the update falls through to the (absent) transport.
	r.HandleTelegramDelivery(ctx, ingress.Delivery{ChatID: "-100123", BotID: "123456", Linked: true, Title: "DeiviTech"})
	if conns := r.Overview(PlatformTelegram); len(conns) != 0 {
		t.Fatalf("overview = %+v, want no connection from a non-link delivery", conns)
	}
	if len(calls.calls) != 0 {
		t.Fatalf("telegram calls = %v, want none", calls.methods())
	}
	if got := r.TelegramDeliveries(); len(got) != 2 {
		t.Fatalf("deliveries = %d, want both recorded", len(got))
	}
}

func TestTelegramLinkLeaseTTL(t *testing.T) {
	r := NewRegistry()
	now := time.Now()
	r.Now = func() time.Time { return now }
	code := strings.Repeat("c", 40)
	r.mintTelegramLinkLease(code)
	if got, expires, ok := r.TelegramLinkLease(); !ok || got != code || !expires.Equal(now.Add(telegramLinkCodeTTL)) {
		t.Fatalf("lease = (%q, %v, %v), want the code expiring in %v", got, expires, ok, telegramLinkCodeTTL)
	}
	// A new connect ends the previous lease first (single slot,
	// like Bun's #telegramLinkLease).
	other := strings.Repeat("d", 40)
	r.mintTelegramLinkLease(other)
	if got, _, ok := r.TelegramLinkLease(); !ok || got != other {
		t.Fatalf("lease = (%q, %v), want the second code", got, ok)
	}
	// Past the TTL the lease is gone.
	now = now.Add(telegramLinkCodeTTL + time.Second)
	if _, _, ok := r.TelegramLinkLease(); ok {
		t.Fatal("lease still pending past its TTL, want it expired")
	}
}

func TestTelegramLinkForeignCodeStillLinks(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	r.TelegramCall = (&fakeTelegramCall{}).call
	// The pending lease is for a code minted by this host; the
	// delivery carries another valid code (e.g. minted by the Bun
	// host on the same userData). Bun does not match the code
	// against the lease, so the chat still links — and the pending
	// lease for the other code is left alone.
	r.mintTelegramLinkLease(strings.Repeat("c", 40))
	r.HandleTelegramDelivery(context.Background(), ingress.Delivery{
		ChatID: "-100123", BotID: "123456", Linked: true, LinkCode: strings.Repeat("e", 40), Title: "DeiviTech",
	})
	if conns := r.Overview(PlatformTelegram); len(conns) != 1 {
		t.Fatalf("overview = %+v, want the linked chat", conns)
	}
	if _, _, ok := r.TelegramLinkLease(); !ok {
		t.Fatal("pending lease was ended by a foreign code, want it untouched")
	}
}

func TestConnectMintsTelegramLinkLease(t *testing.T) {
	r := NewRegistry()
	code := strings.Repeat("c", 40)
	r.Authorizer = &fakeAuthorizer{tgUsername: "openbot_link_bot", tgCode: code}
	r.TelegramReady = func() bool { return true }
	now := time.Now()
	r.Now = func() time.Time { return now }
	if _, err := r.Connect(context.Background(), PlatformTelegram, ""); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if got, expires, ok := r.TelegramLinkLease(); !ok || got != code || !expires.Equal(now.Add(telegramLinkCodeTTL)) {
		t.Fatalf("lease = (%q, %v, %v), want the minted code expiring in %v", got, expires, ok, telegramLinkCodeTTL)
	}
	// A readiness failure ends the lease again (Bun onError end).
	r.TelegramReady = func() bool { return false }
	if _, err := r.Connect(context.Background(), PlatformTelegram, ""); err == nil {
		t.Fatal("Connect with no ingress ready, want the not-ready error")
	}
	if _, _, ok := r.TelegramLinkLease(); ok {
		t.Fatal("lease still pending after a failed connect, want it ended")
	}
}

func TestDisconnectTelegramLeavesChat(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	calls := &fakeTelegramCall{}
	r.TelegramCall = calls.call
	ctx := context.Background()
	if err := r.LinkTelegramChat(ctx, "123456", "-100123", "DeiviTech"); err != nil {
		t.Fatalf("LinkTelegramChat: %v", err)
	}
	calls.calls = nil

	if err := r.Disconnect(ctx, PlatformTelegram, "-100123"); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if len(calls.calls) != 1 || calls.calls[0].method != "leaveChat" || calls.calls[0].botID != "123456" {
		t.Fatalf("telegram calls = %+v, want one leaveChat", calls.calls)
	}
	var params map[string]any
	if err := json.Unmarshal(calls.calls[0].params, &params); err != nil || params["chat_id"] != float64(-100123) {
		t.Fatalf("leaveChat params = %s, want {\"chat_id\":-100123}", calls.calls[0].params)
	}
	if conns := r.Overview(PlatformTelegram); len(conns) != 0 {
		t.Fatalf("overview = %+v, want no connection after disconnect", conns)
	}
	stored, _ := r.CredentialStore.LoadCredentials(ctx)
	if len(stored) != 0 {
		t.Fatalf("stored credentials = %+v, want none after disconnect", stored)
	}

	// A leaveChat failure only warns: the disconnect still succeeds.
	if err := r.LinkTelegramChat(ctx, "123456", "-100123", "DeiviTech"); err != nil {
		t.Fatalf("re-link: %v", err)
	}
	calls.leaveChatErr = errors.New("relay down")
	var logged []string
	r.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	if err := r.Disconnect(ctx, PlatformTelegram, "-100123"); err != nil {
		t.Fatalf("Disconnect with a failed leaveChat: %v", err)
	}
	if len(logged) == 0 {
		t.Fatal("no warning logged for the failed leaveChat")
	}
}

func TestLinkTelegramChatReusesOrchestrator(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = &MemoryMessagingCredentialStore{}
	r.TelegramCall = (&fakeTelegramCall{}).call
	ctx := context.Background()
	if err := r.LinkTelegramChat(ctx, "111", "-100111", "Chat A"); err != nil {
		t.Fatalf("first link: %v", err)
	}
	if err := r.SetOrchestrator(PlatformTelegram, "-100111", "agent-1"); err != nil {
		t.Fatalf("SetOrchestrator: %v", err)
	}
	// The second chat inherits the platform's shared orchestrator
	// (Bun #platformOrchestrator).
	if err := r.LinkTelegramChat(ctx, "222", "-100222", "Chat B"); err != nil {
		t.Fatalf("second link: %v", err)
	}
	conns := r.Overview(PlatformTelegram)
	for _, conn := range conns {
		if conn.WorkspaceID == "-100222" {
			if conn.OrchestratorAgentID == nil || *conn.OrchestratorAgentID != "agent-1" {
				t.Fatalf("connection = %+v, want the shared orchestrator agent-1", conn)
			}
			return
		}
	}
	t.Fatalf("overview = %+v, want the second chat", conns)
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
