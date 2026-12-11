package ingress

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Deivisan/OpenBot-Server/go/internal/account"
)

func testConfig() Config {
	return Config{
		BackoffBase:  10 * time.Millisecond,
		BackoffMax:   50 * time.Millisecond,
		ReadyTimeout: 2 * time.Second,
		CallTimeout:  2 * time.Second,
		ReadyWait:    2 * time.Second,
		PingInterval: time.Hour,        // no pings in tests unless set
		CloseSpread:  time.Millisecond, // reconnects stay fast
	}
}

// fakeAccount is a hermetic account client: no CentralAuth, no
// network. routeErr makes IssueTelegramRoute fail; slackRouteErr
// / discordRouteErr make the Slack / Discord route fail (a
// required route, so the socket never opens); ticketErr makes
// IssueTicket fail.
type fakeAccount struct {
	mu              sync.Mutex
	state           string
	hostID          string
	tickets         int
	routes          int
	slackRoutes     int
	discordRoutes   int
	routeErr        error
	slackRouteErr   error
	discordRouteErr error
	ticketErr       error
	signalURL       string
}

func (f *fakeAccount) State() string { return f.state }
func (f *fakeAccount) HostID() string {
	if f.hostID == "" {
		return "host-1"
	}
	return f.hostID
}
func (f *fakeAccount) IssueTicket(ctx context.Context, failed string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ticketErr != nil {
		return "", "", f.ticketErr
	}
	f.tickets++
	return f.signalURL, "ticket-1", nil
}
func (f *fakeAccount) IssueTelegramRoute(ctx context.Context) (account.LinkedRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.routeErr != nil {
		return account.LinkedRoute{}, f.routeErr
	}
	f.routes++
	return account.LinkedRoute{Ticket: "route-ticket-1", IDs: []string{"-100123"}}, nil
}
func (f *fakeAccount) IssueSlackRoute(ctx context.Context) (account.LinkedRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.slackRouteErr != nil {
		return account.LinkedRoute{}, f.slackRouteErr
	}
	f.slackRoutes++
	return account.LinkedRoute{Ticket: "slack-route-ticket-1", IDs: []string{"T123"}}, nil
}
func (f *fakeAccount) IssueDiscordRoute(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.discordRouteErr != nil {
		return "", f.discordRouteErr
	}
	f.discordRoutes++
	return "discord-route-ticket-1", nil
}

// fakeSignal is a hermetic Signal server for the ingress socket. It
// records every hello, answers ready with the configured
// capabilities, and can push deliveries, answer calls and handle
// ingress-routes.
type fakeSignal struct {
	t      *testing.T
	server *httptest.Server
	url    string

	mu            sync.Mutex
	hellos        []map[string]any
	conns         int
	readyCaps     []string
	sendMalformed bool
	// swallowPings drops client pings without ponging back, to
	// exercise the pong deadline on the read side.
	swallowPings  bool
	callReplies   map[string]func() map[string]any
	routesReplies []string
	// fileBytes serves the Telegram file relay path
	// /v1/telegram/files/<token> (Bun downloadTelegramFile): the
	// token maps to the file bytes. fileStatus overrides the
	// status for every file request (0 = 200 / 404 for unknown
	// tokens). "tok-chunked" streams 20 bytes with no
	// Content-Length (chunked) so the streaming byte cap is
	// exercised; "tok-redir" redirects to tok-1.
	fileBytes  map[string][]byte
	fileStatus int
	// slackResults records every slack-delivery-result the client
	// sends back, in order. discordCalls records every POST to
	// the Discord relay API path, with the Authorization header
	// value and the raw body. discordStatus overrides the
	// Discord API status (0 = 200).
	slackResults  []map[string]any
	discordCalls  []discordCallRecord
	discordStatus int
	// discordBody overrides the Discord API error body ("" =
	// none): the error shape the relay returns on non-2xx.
	discordBody string
	// uploadRecords records every POST to the Telegram relay
	// upload path /v1/telegram/uploads/<token> (Bun
	// uploadTelegramFile), with the token, the content type
	// and the raw bytes. uploadStatus overrides the upload
	// status (0 = 200); uploadBody overrides the upload answer
	// ("" = {"ok":true,"messageId":42} on 200, none otherwise).
	uploadRecords []telegramUploadRecord
	uploadStatus  int
	uploadBody    string
}

type discordCallRecord struct {
	auth        string
	contentType string
	body        []byte
}

// telegramUploadRecord is one POST the fake Signal origin saw on
// the Telegram relay upload path.
type telegramUploadRecord struct {
	token       string
	contentType string
	body        []byte
}

func newFakeSignal(t *testing.T) *fakeSignal {
	f := &fakeSignal{
		t:           t,
		readyCaps:   []string{telegramCapability, ingressRoutesCapability},
		callReplies: map[string]func() map[string]any{},
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The Discord relay API shares this origin (Bun
		// discordApiUrl): POST /v1/discord/api with the session
		// token as Bearer.
		if r.URL.Path == discordAPIPath {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.discordCalls = append(f.discordCalls, discordCallRecord{auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type"), body: body})
			status := f.discordStatus
			f.mu.Unlock()
			if status == 0 {
				status = http.StatusOK
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if status == http.StatusOK {
				_, _ = w.Write([]byte(`{"ok":true}`))
			} else if f.discordBody != "" {
				_, _ = w.Write([]byte(f.discordBody))
			}
			return
		}
		// The Telegram file relay shares this origin (Bun
		// signalHttpOrigin): file requests are plain HTTP, the
		// Signal socket is the websocket upgrade.
		if strings.HasPrefix(r.URL.Path, telegramUploadsPath+"/") {
			token := strings.TrimPrefix(r.URL.Path, telegramUploadsPath+"/")
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.uploadRecords = append(f.uploadRecords, telegramUploadRecord{token: token, contentType: r.Header.Get("Content-Type"), body: body})
			status := f.uploadStatus
			uploadBody := f.uploadBody
			f.mu.Unlock()
			if status == 0 {
				status = http.StatusOK
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if status == http.StatusOK {
				if uploadBody != "" {
					_, _ = w.Write([]byte(uploadBody))
				} else {
					_, _ = w.Write([]byte(`{"ok":true,"messageId":42}`))
				}
			} else if uploadBody != "" {
				_, _ = w.Write([]byte(uploadBody))
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, telegramFilesPath+"/") {
			token := strings.TrimPrefix(r.URL.Path, telegramFilesPath+"/")
			if token == "tok-redir" {
				http.Redirect(w, r, telegramFilesPath+"/tok-1", http.StatusFound)
				return
			}
			if token == "tok-chunked" {
				// No Content-Length: chunked body, so only the
				// streaming byte cap can stop the download.
				flusher, _ := w.(http.Flusher)
				_, _ = w.Write([]byte("0123456789"))
				if flusher != nil {
					flusher.Flush()
				}
				_, _ = w.Write([]byte("0123456789"))
				return
			}
			f.mu.Lock()
			body, ok := f.fileBytes[token]
			status := f.fileStatus
			f.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		f.mu.Lock()
		f.conns++
		swallowPings := f.swallowPings
		f.mu.Unlock()
		if swallowPings {
			// Swallow pings: the client's pong deadline
			// must eventually drop this socket.
			conn.SetPingHandler(func(string) error { return nil })
		}
		_, helloBytes, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var hello map[string]any
		if err := json.Unmarshal(helloBytes, &hello); err != nil {
			return
		}
		f.mu.Lock()
		f.hellos = append(f.hellos, hello)
		sendMalformed := f.sendMalformed
		f.mu.Unlock()
		_ = conn.WriteJSON(map[string]any{
			"type": "ready", "version": 1, "resumeToken": "resume-1",
			"capabilities": f.readyCaps,
		})
		if sendMalformed {
			// A malformed known message: the client must close
			// the socket with 1002 and reconnect.
			_ = conn.WriteJSON(map[string]any{
				"type": "telegram-delivery", "version": 1, "botId": "not-a-bot-id",
			})
		}
		for {
			typ, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if typ != websocket.TextMessage {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			switch msg["type"] {
			case "telegram-call":
				reqID, _ := msg["requestId"].(string)
				method, _ := msg["method"].(string)
				f.mu.Lock()
				reply := f.callReplies[method]
				f.mu.Unlock()
				if reply != nil {
					resp := reply()
					resp["type"] = "telegram-call-result"
					resp["version"] = 1
					resp["requestId"] = reqID
					_ = conn.WriteJSON(resp)
				} else {
					_ = conn.WriteJSON(map[string]any{
						"type": "telegram-call-result", "version": 1,
						"requestId": reqID, "ok": true, "result": map[string]any{"ok": true},
					})
				}
			case "ingress-routes":
				reqID, _ := msg["requestId"].(string)
				f.mu.Lock()
				f.routesReplies = append(f.routesReplies, reqID)
				f.mu.Unlock()
				_ = conn.WriteJSON(map[string]any{
					"type": "ingress-routes-result", "version": 1,
					"requestId": reqID, "status": "accepted",
				})
			case "slack-delivery-result":
				f.mu.Lock()
				f.slackResults = append(f.slackResults, msg)
				f.mu.Unlock()
			}
		}
	}))
	f.url = "ws" + strings.TrimPrefix(f.server.URL, "http")
	return f
}

func (f *fakeSignal) close() { f.server.Close() }

func (f *fakeSignal) hellosCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hellos)
}

func (f *fakeSignal) lastHello() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hellos) == 0 {
		return nil
	}
	return f.hellos[len(f.hellos)-1]
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestIngressOpenReadyAvailable(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	if !ing.Available() {
		t.Fatal("expected Available() true after ready with telegram capability")
	}
	waitFor(t, 2*time.Second, "hello recorded", func() bool { return fake.hellosCount() == 1 })
	hello := fake.lastHello()
	if hello["peer"] != "ingress" {
		t.Fatalf("hello peer = %v, want ingress", hello["peer"])
	}
	if hello["token"] != "ticket-1" {
		t.Fatalf("hello token = %v, want ticket-1", hello["token"])
	}
	if hello["telegramRoute"] != "route-ticket-1" {
		t.Fatalf("hello telegramRoute = %v, want route-ticket-1", hello["telegramRoute"])
	}
	// One socket serves all three platforms: the hello carries
	// the slack and discord route tickets too (Bun #issueOpening).
	if hello["slackRoute"] != "slack-route-ticket-1" {
		t.Fatalf("hello slackRoute = %v, want slack-route-ticket-1", hello["slackRoute"])
	}
	if hello["discordRoute"] != "discord-route-ticket-1" {
		t.Fatalf("hello discordRoute = %v, want discord-route-ticket-1", hello["discordRoute"])
	}
	if !ing.SlackAvailable() {
		t.Fatal("expected SlackAvailable() true after ready with a slack route")
	}
	// Discord also needs a session: no discord-session arrived
	// yet, so DiscordAvailable stays false.
	if ing.DiscordAvailable() {
		t.Fatal("expected DiscordAvailable() false before any discord-session")
	}
	if got := ing.LinkedTeams(); len(got) != 1 || got[0] != "T123" {
		t.Fatalf("LinkedTeams = %v, want [T123]", got)
	}
	acct.mu.Lock()
	routes := acct.routes
	acct.mu.Unlock()
	if routes != 1 {
		t.Fatalf("IssueTelegramRoute called %d times, want 1", routes)
	}
	if got := ing.LinkedChats(); len(got) != 1 || got[0] != "-100123" {
		t.Fatalf("LinkedChats = %v, want [-100123]", got)
	}
}

func TestIngressSignedOutNeverDials(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_out", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	time.Sleep(100 * time.Millisecond)
	if ing.State() != StateSignedOut {
		t.Fatalf("state = %s, want signed_out", ing.State())
	}
	if ing.Available() {
		t.Fatal("Available() must be false when signed out")
	}
	fake.mu.Lock()
	conns := fake.conns
	fake.mu.Unlock()
	if conns != 0 {
		t.Fatalf("fake signal accepted %d connections, want 0", conns)
	}
}

func TestIngressDeliveryLinkParsed(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct

	deliveries := make(chan Delivery, 4)
	ing.OnDelivery = func(d Delivery) { deliveries <- d }
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })

	// The fake server only handles reads in its loop; push a delivery
	// through a second connection is not possible, so drive the
	// handler directly with a decoded telegram-delivery frame.
	update := map[string]any{
		"message": map[string]any{
			"text": "/start " + strings.Repeat("a", 40),
			"chat": map[string]any{"id": -100123, "title": "DeiviTech"},
		},
	}
	body, _ := json.Marshal(update)
	frame, _ := json.Marshal(map[string]any{
		"type": "telegram-delivery", "version": 1,
		"botId": "123456", "chatId": "-100123",
		"bodyBase64": base64.StdEncoding.EncodeToString(body),
		"linked":     true,
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	select {
	case d := <-deliveries:
		if d.ChatID != "-100123" || d.BotID != "123456" {
			t.Fatalf("delivery chat/bot = %s/%s, want -100123/123456", d.ChatID, d.BotID)
		}
		if d.LinkCode != strings.Repeat("a", 40) {
			t.Fatalf("LinkCode = %q, want 40 a's", d.LinkCode)
		}
		if d.Title != "DeiviTech" {
			t.Fatalf("Title = %q, want DeiviTech", d.Title)
		}
		if !d.Linked {
			t.Fatal("Linked must be true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no delivery received")
	}

	// A normal message carries no link code.
	update["message"].(map[string]any)["text"] = "hello"
	body, _ = json.Marshal(update)
	frame, _ = json.Marshal(map[string]any{
		"type": "telegram-delivery", "version": 1,
		"botId": "123456", "chatId": "-100123",
		"bodyBase64": base64.StdEncoding.EncodeToString(body),
	})
	if err := ing.handleMessage(frame); err != nil {
		t.Fatalf("handleMessage: %v", err)
	}
	select {
	case d := <-deliveries:
		if d.LinkCode != "" {
			t.Fatalf("LinkCode = %q, want empty", d.LinkCode)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no delivery received for normal message")
	}
}

func TestIngressCallRoundTrip(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })

	res, err := ing.Call(context.Background(), "123456", "getMe", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Call getMe: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(res, &got); err != nil || got["ok"] != true {
		t.Fatalf("Call result = %s, want {ok:true}", res)
	}

	// Unknown method is rejected locally, without touching the socket.
	if _, err := ing.Call(context.Background(), "123456", "banChatMember", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected error for unknown telegram call method")
	}
}

// TestIngressCallErrorCarriesCodeAndRetryAfter makes the relay
// answer a failed telegram-call and checks Call surfaces the
// failure as a *CallError with the numeric code, the description
// and the retry-after (Bun TelegramCallError), not a plain error.
func TestIngressCallErrorCarriesCodeAndRetryAfter(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	fake.callReplies["sendMessage"] = func() map[string]any {
		return map[string]any{
			"ok": false, "errorCode": 429,
			"description": "Too Many Requests: retry after 3", "retryAfter": 3,
		}
	}
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })

	_, err := ing.Call(context.Background(), "123456", "sendMessage", json.RawMessage(`{"chat_id":1,"text":"hi"}`))
	if err == nil {
		t.Fatal("expected error for failed sendMessage")
	}
	var ce *CallError
	if !errors.As(err, &ce) {
		t.Fatalf("error = %T %v, want *CallError", err, err)
	}
	if ce.Code != 429 || ce.RetryAfter != 3 || ce.Description != "Too Many Requests: retry after 3" {
		t.Fatalf("CallError = %+v, want code 429 retryAfter 3", ce)
	}
	if !strings.Contains(err.Error(), "telegram_429") {
		t.Fatalf("error string = %q, want the telegram_<code> in it", err.Error())
	}
}

func TestIngressCallWhileOfflineWaitsThenFails(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_out", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	start := time.Now()
	_, err := ing.Call(context.Background(), "123456", "getMe", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("expected error calling while signed out")
	}
	if time.Since(start) < 1500*time.Millisecond {
		t.Fatalf("Call returned after %s, want it to wait ~ReadyWait (2s)", time.Since(start))
	}
}

func TestIngressRouteMissingRetriesOnLiveSocket(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url, routeErr: errors.New("no route yet")}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	// Ready carried the telegram capability, so Available is true
	// even while the route is missing (server-side capability).
	if !ing.Available() {
		t.Fatal("expected Available() true: capability comes from ready, not the route")
	}
	// The route retry must fire on the live socket and be accepted.
	acct.mu.Lock()
	acct.routeErr = nil
	acct.mu.Unlock()
	waitFor(t, 2*time.Second, "ingress-routes sent", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.routesReplies) >= 1
	})
	acct.mu.Lock()
	routes := acct.routes
	acct.mu.Unlock()
	if routes < 1 {
		t.Fatalf("IssueTelegramRoute called %d times, want >= 1 after retry", routes)
	}
}

func TestIngressReadyWithoutTelegramCapability(t *testing.T) {
	fake := newFakeSignal(t)
	fake.readyCaps = []string{ingressRoutesCapability} // server has no Telegram
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	if ing.Available() {
		t.Fatal("Available() must be false when ready lacks the telegram capability")
	}
}

func TestIngressMalformedMessageClosesSocket(t *testing.T) {
	fake := newFakeSignal(t)
	fake.sendMalformed = true
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()
	// The fake answers ready and immediately sends the malformed
	// frame, so the online window is shorter than any poll: wait
	// for the first hello (the socket opened) instead of online.
	waitFor(t, 2*time.Second, "first hello", func() bool { return fake.hellosCount() >= 1 })

	// The malformed frame must close the socket (1002) and the run
	// loop must redial with a fresh ticket.
	waitFor(t, 2*time.Second, "second ticket issued", func() bool {
		acct.mu.Lock()
		defer acct.mu.Unlock()
		return acct.tickets >= 2
	})
	waitFor(t, 2*time.Second, "second hello", func() bool { return fake.hellosCount() >= 2 })
}

func TestIngressStopClosesAndStopsAvailable(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	ing := New(testConfig())
	ing.cfg.Account = acct
	release := ing.Acquire()
	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	release() // last hold: socket closes, loop stops
	waitFor(t, 2*time.Second, "unavailable", func() bool { return ing.State() == StateUnavailable })
	if ing.Available() {
		t.Fatal("Available() must be false after release")
	}
	// No redial after stop.
	before := func() int {
		acct.mu.Lock()
		defer acct.mu.Unlock()
		return acct.tickets
	}()
	time.Sleep(150 * time.Millisecond)
	after := func() int {
		acct.mu.Lock()
		defer acct.mu.Unlock()
		return acct.tickets
	}()
	if before != after {
		t.Fatalf("tickets grew after stop: %d -> %d", before, after)
	}
}

func TestDecodeServerMessage(t *testing.T) {
	// ready without capabilities is valid.
	if _, err := decodeServerMessage([]byte(`{"type":"ready","version":1}`)); err != nil {
		t.Fatalf("ready: %v", err)
	}
	// Wrong version is invalid.
	if _, err := decodeServerMessage([]byte(`{"type":"ready","version":2}`)); err == nil {
		t.Fatal("expected error for version 2")
	}
	// Unknown type is ignored, not an error.
	if msg, err := decodeServerMessage([]byte(`{"type":"peer-ready","version":1}`)); err != nil || msg != nil {
		t.Fatalf("unknown type: msg=%v err=%v, want nil,nil", msg, err)
	}
	// telegram-delivery with a bad bot id is invalid.
	bad := base64.StdEncoding.EncodeToString([]byte(`{}`))
	if _, err := decodeServerMessage([]byte(`{"type":"telegram-delivery","version":1,"botId":"abc","chatId":"1","bodyBase64":"` + bad + `"}`)); err == nil {
		t.Fatal("expected error for bad botId")
	}
	// linked: false is invalid (Bun: linked only ever true).
	if _, err := decodeServerMessage([]byte(`{"type":"telegram-delivery","version":1,"botId":"1","chatId":"1","bodyBase64":"` + bad + `","linked":false}`)); err == nil {
		t.Fatal("expected error for linked=false")
	}
	// ingress-routes-result refuses unknown status.
	if _, err := decodeServerMessage([]byte(`{"type":"ingress-routes-result","version":1,"requestId":"x","status":"maybe"}`)); err == nil {
		t.Fatal("expected error for unknown routes status")
	}
	// telegram-call-result failure carries code, description and
	// the optional retryAfter (Bun TelegramCallAnswer).
	msg, err := decodeServerMessage([]byte(`{"type":"telegram-call-result","version":1,"requestId":"x","ok":false,"errorCode":429,"description":"Too Many Requests: retry after 3","retryAfter":3}`))
	if err != nil {
		t.Fatalf("call-result 429: %v", err)
	}
	if msg.ErrorCode != 429 || msg.RetryAfter != 3 || msg.Description != "Too Many Requests: retry after 3" {
		t.Fatalf("call-result = %+v, want code 429 retryAfter 3", msg)
	}
	// retryAfter absent means none (zero).
	msg, err = decodeServerMessage([]byte(`{"type":"telegram-call-result","version":1,"requestId":"x","ok":false,"errorCode":400,"description":"Bad Request: chat not found"}`))
	if err != nil {
		t.Fatalf("call-result 400: %v", err)
	}
	if msg.ErrorCode != 400 || msg.RetryAfter != 0 {
		t.Fatalf("call-result = %+v, want code 400 retryAfter 0", msg)
	}
	// A fractional retryAfter truncates instead of poisoning the
	// message.
	msg, err = decodeServerMessage([]byte(`{"type":"telegram-call-result","version":1,"requestId":"x","ok":false,"errorCode":429,"description":"retry","retryAfter":2.5}`))
	if err != nil || msg.RetryAfter != 2 {
		t.Fatalf("call-result fractional retryAfter: msg=%+v err=%v, want retryAfter 2", msg, err)
	}
	// A non-numeric retryAfter is invalid.
	if _, err := decodeServerMessage([]byte(`{"type":"telegram-call-result","version":1,"requestId":"x","ok":false,"errorCode":429,"description":"retry","retryAfter":"3"}`)); err == nil {
		t.Fatal("expected error for string retryAfter")
	}
}

func TestTelegramLink(t *testing.T) {
	update := map[string]any{
		"message": map[string]any{
			"text": "/start " + strings.Repeat("b", 32),
			"chat": map[string]any{"id": -100999, "type": "group"},
		},
	}
	code, title, ok := telegramLink(update)
	if !ok || code != strings.Repeat("b", 32) {
		t.Fatalf("link = %q/%v, want code", code, ok)
	}
	if title != "-100999" {
		t.Fatalf("title = %q, want chat id string", title)
	}
	// /start without a code is not a link.
	update["message"].(map[string]any)["text"] = "/start"
	if _, _, ok := telegramLink(update); ok {
		t.Fatal("expected no link for bare /start")
	}
	// A short code is not a link code.
	update["message"].(map[string]any)["text"] = "/start abc"
	if _, _, ok := telegramLink(update); ok {
		t.Fatal("expected no link for a short code")
	}
	// Not a JSON object at all.
	if _, ok := ParseTelegramUpdate([]byte(`[1,2]`)); ok {
		t.Fatal("expected parseTelegramUpdate to reject a JSON array")
	}
}

// TestIngressPingPongKeepsIdleSocketAlive is the regression test
// for the production reconnect loop (2026-12-10): the read
// deadline used to be armed with PongTimeout at connect while
// the first ping only went out one PingInterval later, so every
// idle socket died PongTimeout after connecting (device log:
// 3152 "ingress: socket ended" lines in ~25h). With Bun parity
// (deadline per ping, pong re-arms a full cycle) an idle socket
// that answers pings stays up across many cycles on ONE
// connection.
func TestIngressPingPongKeepsIdleSocketAlive(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	cfg := testConfig()
	cfg.PingInterval = 40 * time.Millisecond
	cfg.PongTimeout = 40 * time.Millisecond
	ing := New(cfg)
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 2*time.Second, "online", func() bool { return ing.State() == StateOnline })
	// ~12 ping cycles with no app traffic at all.
	time.Sleep(500 * time.Millisecond)
	if ing.State() != StateOnline {
		t.Fatalf("state = %s after idle ping cycles, want online", ing.State())
	}
	if got := fake.hellosCount(); got != 1 {
		t.Fatalf("hellos = %d, want 1 (no reconnects)", got)
	}
}

// TestIngressMissingPongDropsSocket covers the other half of
// the Bun rule: a ping that goes unanswered for PongTimeout
// terminates the socket, and the run loop reconnects (a fresh
// hello on a fresh connection).
func TestIngressMissingPongDropsSocket(t *testing.T) {
	fake := newFakeSignal(t)
	defer fake.close()
	fake.mu.Lock()
	fake.swallowPings = true
	fake.mu.Unlock()
	acct := &fakeAccount{state: "signed_in", signalURL: fake.url}
	cfg := testConfig()
	cfg.PingInterval = 40 * time.Millisecond
	cfg.PongTimeout = 40 * time.Millisecond
	ing := New(cfg)
	ing.cfg.Account = acct
	release := ing.Acquire()
	defer ing.Stop()
	defer release()

	waitFor(t, 3*time.Second, "reconnect after missing pong", func() bool {
		return fake.hellosCount() >= 2
	})
}
