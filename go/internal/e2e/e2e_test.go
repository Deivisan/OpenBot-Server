package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// TestMain gates the stub ACP server: when the test binary is re-executed
// with GO_E2E_ACP_STUB=1 it runs the stub on stdio and never reaches the
// tests (the acp package's TestMain pattern).
func TestMain(m *testing.M) {
	if os.Getenv(stubEnv) == "1" {
		runStubACP()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Seed (the Bun projection schema the Go store reads, from
// internal/teamapi/sqlstore_test.go, with the Rust remote-e2e seed data:
// agent "agent-sim", thread "openbot-thread-agent-sim", two seed messages).
// ---------------------------------------------------------------------------

const e2eSeedSchema = `
CREATE TABLE projection_agents (
	agent_id TEXT PRIMARY KEY, thread_id TEXT, model TEXT,
	updated_at TEXT, agent_json TEXT, sort_order INTEGER
);
CREATE TABLE projection_agent_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, legacy_task_id TEXT,
	origin TEXT, title TEXT, title_source TEXT, outcome TEXT, error TEXT,
	created_at TEXT, updated_at TEXT, archived_at TEXT
);
CREATE TABLE projection_threads (
	thread_id TEXT PRIMARY KEY, agent_id TEXT, title TEXT,
	active_turn_id TEXT, created_at TEXT, updated_at TEXT,
	last_event_sequence INTEGER
);
CREATE TABLE projection_thread_messages (
	message_id TEXT, thread_id TEXT, turn_id TEXT, author TEXT,
	status TEXT, created_at TEXT, ordinal INTEGER, group_start TEXT,
	group_first INTEGER, group_id TEXT, turn_rank INTEGER,
	message_json TEXT, item_type TEXT, last_event_sequence INTEGER,
	PRIMARY KEY (thread_id, message_id)
);
CREATE TABLE projection_thread_reads (
	thread_id TEXT, member_id TEXT, through_message_id TEXT,
	updated_at TEXT, PRIMARY KEY (thread_id, member_id)
);
CREATE TABLE projection_pinned_thread_messages (
	thread_id TEXT, message_id TEXT, pinned_at TEXT,
	pinned_by_kind TEXT, pinned_by_id TEXT, pinned_by_name TEXT,
	PRIMARY KEY (thread_id, message_id)
);
`

func seedE2E(t *testing.T, db *store.DB) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range strings.Split(e2eSeedSchema, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed schema: %v", err)
		}
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed exec %q: %v", query, err)
		}
	}
	exec(`INSERT INTO projection_agents (agent_id, thread_id, model, updated_at, agent_json, sort_order)
		VALUES ('agent-sim', 'openbot-thread-agent-sim', 'fake/model', '2026-12-07T00:00:00.000Z',
			'{"id":"agent-sim","name":"Sim Agent","provider":"fake","model":"fake/model","reasoningEffort":"medium","threadId":"openbot-thread-agent-sim","workspacePath":"","updatedAt":"2026-12-07T00:00:00.000Z","avatarSeed":"agent-sim","avatarHue":null,"avatarUrl":null}', 0)`)
	exec(`INSERT INTO projection_agent_threads
		(thread_id, agent_id, legacy_task_id, origin, title, title_source, outcome, error, created_at, updated_at, archived_at)
		VALUES ('openbot-thread-agent-sim', 'agent-sim', NULL, 'user', 'Sim Agent', 'auto', NULL, NULL, '2026-12-07T00:00:00.000Z', '2026-12-07T00:00:00.000Z', NULL)`)
	exec(`INSERT INTO projection_threads
		(thread_id, agent_id, title, active_turn_id, created_at, updated_at, last_event_sequence)
		VALUES ('openbot-thread-agent-sim', 'agent-sim', 'Sim Agent', NULL, '2026-12-07T00:00:00.000Z', '2026-12-07T00:00:00.000Z', 2)`)
	exec(`INSERT INTO projection_thread_messages
		(message_id, thread_id, turn_id, author, status, created_at, ordinal, group_start, group_first, group_id, turn_rank, message_json, item_type)
		VALUES ('seed-user-1', 'openbot-thread-agent-sim', 'seed-turn-1', 'user', 'completed', '2026-12-07T00:00:01.000Z', 1,
			'2026-12-07T00:00:01.000Z', 1, 'turn:seed-turn-1', 0,
			'{"id":"seed-user-1","author":"user","source":"user","text":"hello seed","attachments":[],"replyToMessageId":null,"delivery":{"id":"seed-delivery-1","status":"completed","position":null},"createdAt":"2026-12-07T00:00:01.000Z","status":"completed","reactions":[],"reaction":null,"turnId":"seed-turn-1"}', NULL)`)
	exec(`INSERT INTO projection_thread_messages
		(message_id, thread_id, turn_id, author, status, created_at, ordinal, group_start, group_first, group_id, turn_rank, message_json, item_type)
		VALUES ('seed-turn-1:assistant', 'openbot-thread-agent-sim', 'seed-turn-1', 'assistant', 'completed', '2026-12-07T00:00:02.000Z', 2,
			'2026-12-07T00:00:01.000Z', 1, 'turn:seed-turn-1', 3,
			'{"id":"seed-turn-1:assistant","turnId":"seed-turn-1","author":"assistant","text":"seed reply","createdAt":"2026-12-07T00:00:02.000Z","status":"completed","itemType":"final_answer","reactions":[],"reaction":null}', 'final_answer')`)
}

// ---------------------------------------------------------------------------
// Live test (P2 gate). Skips in the sandbox (UDP sendto blocked; pion has
// no ICE over TCP) and runs in CI, where UDP works.
// ---------------------------------------------------------------------------

// TestRemoteE2E is the offline remote end-to-end gate, mirroring
// rust/openbot-headlessd/tests/remote-e2e.sh: fake account + Signal,
// host under test, phone simulator — pair -> auth -> rpc -> streaming
// chat -> attachment -> interrupt.
func TestRemoteE2E(t *testing.T) {
	skipIfNoUDP(t)

	// --- fake account + Signal -------------------------------------------
	hostID := "host-" + randHex(8)
	fake, err := NewFakeSignal(hostID)
	if err != nil {
		t.Fatalf("fake signal: %v", err)
	}
	fake.Start()
	defer fake.Close()

	hostTicket, err := fake.HostTicket()
	if err != nil {
		t.Fatalf("host ticket: %v", err)
	}
	clientTicket, err := fake.ClientTicket()
	if err != nil {
		t.Fatalf("client ticket: %v", err)
	}

	// --- userData + seed --------------------------------------------------
	userData := t.TempDir()
	db, err := store.Open(userData)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	seedE2E(t, db)
	_ = db.Close() // the Host opens its own handle

	// --- host under test --------------------------------------------------
	host, err := NewHost(HostConfig{
		HostID:    hostID,
		HostName:  "SimHost",
		UserData:  userData,
		ACPBin:    os.Args[0],
		WorkDir:   t.TempDir(),
		SignalURL: fake.WSURL(),
		Token:     hostTicket,
		Version:   "0.0.0-e2e",
		JWKSURL:   fake.HTTPURL() + "/.well-known/jwks.json",
		Logf:      t.Logf,
	})
	if err != nil {
		t.Fatalf("new host: %v", err)
	}
	defer host.Stop()
	if err := host.Start(); err != nil {
		t.Fatalf("host start: %v", err)
	}

	// --- phone ------------------------------------------------------------
	phone := NewPhone(t, PhoneConfig{
		HostID:     hostID,
		HostName:   "SimHost",
		HostPubPEM: host.HostPubPEM(),
		SessionID:  fake.SessionID(),
		Ticket:     clientTicket,
		SignalURL:  fake.WSURL(),
		Seed:       fake.ClientSeed(),
	})
	defer phone.Close()
	if err := phone.ConnectSignal(); err != nil {
		t.Fatalf("phone signal: %v", err)
	}
	if err := phone.Offer(); err != nil {
		t.Fatalf("phone offer: %v", err)
	}
	if err := phone.WaitChannelsOpen(); err != nil {
		t.Fatalf("phone channels: %v", err)
	}
	if err := phone.Auth(); err != nil {
		t.Fatalf("phone auth: %v", err)
	}
	t.Log("pair + auth: PASS")

	// --- step: compatibility ----------------------------------------------
	compatBody, err := phone.RPCBody("sim-compat", "GET", "/v1/compatibility", map[string]any{})
	if err != nil {
		t.Fatalf("compatibility: %v", err)
	}
	var compat struct {
		AppVersion string `json:"appVersion"`
	}
	if err := json.Unmarshal(compatBody, &compat); err != nil || compat.AppVersion == "" {
		t.Fatalf("compatibility: bad body %s", compatBody)
	}
	t.Log("compatibility: PASS")

	// --- step: agents ------------------------------------------------------
	agentsBody, err := phone.RPCBody("sim-agents", "GET", "/v1/agents", map[string]any{})
	if err != nil {
		t.Fatalf("agents: %v", err)
	}
	if !strings.Contains(string(agentsBody), "agent-sim") {
		t.Fatalf("agents: agent-sim not in %s", agentsBody)
	}
	t.Log("agents: PASS")

	// --- step: conversation-page -------------------------------------------
	// The real route (contracts v1 `GET conversation-page`, Rust
	// blueprint, app_sim): GET /v1/agents/{id}/conversation-page.
	pageBody, err := phone.RPCBody("sim-page", "GET", "/v1/agents/agent-sim/conversation-page?limit=10", nil)
	if err != nil {
		t.Fatalf("conversation-page: %v", err)
	}
	if !strings.Contains(string(pageBody), "hello seed") {
		t.Fatalf("conversation-page: seed message not in %s", pageBody)
	}
	t.Log("conversation-page: PASS")

	// --- step: chat-reply (streaming) ---------------------------------------
	if _, err := phone.SendMessage("agent-sim", "REPLY-OK", "REPLY-OK"); err != nil {
		t.Fatalf("chat-reply: %v", err)
	}
	if err := phone.WaitTurnCompleted("completed", 60*time.Second); err != nil {
		t.Fatalf("chat-reply turn-completed: %v", err)
	}
	// The assistant reply must now show on the conversation page.
	pageBody, err = phone.RPCBody("sim-page-2", "GET", "/v1/agents/agent-sim/conversation-page?limit=10", nil)
	if err != nil {
		t.Fatalf("conversation-page after chat: %v", err)
	}
	if !strings.Contains(string(pageBody), "REPLY-OK") {
		t.Fatalf("conversation-page after chat: reply not in %s", pageBody)
	}
	t.Log("chat-reply: PASS")

	// --- step: attachment upload + download ---------------------------------
	attachData := []byte("e2e attachment payload: hello from the phone")
	attachID, err := phone.UploadAttachment("e2e-note.txt", "text/plain", attachData)
	if err != nil {
		t.Fatalf("attachment-upload: %v", err)
	}
	downloaded, err := phone.DownloadAttachment(attachID)
	if err != nil {
		t.Fatalf("attachment-download: %v", err)
	}
	if string(downloaded) != string(attachData) {
		t.Fatalf("attachment-download: bytes differ (%d vs %d)", len(downloaded), len(attachData))
	}
	t.Log("attachment-upload + download: PASS")

	// --- step: interrupt -----------------------------------------------------
	// The stub in "hang" mode never answers, so the turn only ends on
	// interrupt. Send the message async, let the turn start, interrupt.
	host.SetACPMode("hang")
	if _, err := phone.SendMessageAsync("agent-sim", "HANG-MARKER"); err != nil {
		t.Fatalf("interrupt send: %v", err)
	}
	time.Sleep(2 * time.Second) // let the turn start
	cancelled, err := phone.Interrupt("agent-sim")
	if err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if !cancelled {
		t.Fatalf("interrupt: cancelled=false, want true")
	}
	if err := phone.WaitTurnCompleted("interrupted", 30*time.Second); err != nil {
		t.Fatalf("interrupt turn-completed: %v", err)
	}
	t.Log("interrupt: PASS")
}

// ---------------------------------------------------------------------------
// Hermetic tests (no UDP): the Signal/state logic the live test exercises.
// ---------------------------------------------------------------------------

// TestFakeSignalRelay covers the fake account + Signal relay over TCP/WebSocket
// only: HTTP endpoints, ticket issuance, and offer/answer relay.
func TestFakeSignalRelay(t *testing.T) {
	fake, err := NewFakeSignal("host-relay")
	if err != nil {
		t.Fatalf("fake signal: %v", err)
	}
	fake.Start()
	defer fake.Close()

	// Health + JWKS over HTTP.
	resp, err := http.Get(fake.HTTPURL() + "/health/ready")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health: status %d", resp.StatusCode)
	}
	resp, err = http.Get(fake.HTTPURL() + "/.well-known/jwks.json")
	if err != nil {
		t.Fatalf("jwks: %v", err)
	}
	var jwks map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		t.Fatalf("jwks decode: %v", err)
	}
	_ = resp.Body.Close()
	if _, ok := jwks["keys"]; !ok {
		t.Fatalf("jwks: no keys in %v", jwks)
	}

	// The client ticket verifies against the JWKS.
	ticket, err := fake.ClientTicket()
	if err != nil {
		t.Fatalf("client ticket: %v", err)
	}
	pub, err := jwksPublicKey(jwks, fakeSignalKID)
	if err != nil {
		t.Fatalf("jwks key: %v", err)
	}
	claims, err := verifyES256(ticket, pub)
	if err != nil {
		t.Fatalf("verify ticket: %v", err)
	}
	if claims["role"] != "owner" || claims["hostId"] != "host-relay" {
		t.Fatalf("ticket claims: %v", claims)
	}
}

// TestES256Ticket covers ES256 sign/verify and JWKS round-trip (stdlib only).
func TestES256Ticket(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	claims := map[string]any{"aud": "openbot-remote", "sub": "test", "exp": time.Now().Unix() + 3600}
	token, err := signES256(key, "test-kid", claims)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	got, err := verifyES256(token, &key.PublicKey)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got["sub"] != "test" {
		t.Fatalf("claims: %v", got)
	}
	// A tampered payload must not verify.
	parts := strings.Split(token, ".")
	tampered := parts[0] + "." + b64url([]byte(`{"aud":"openbot-remote","sub":"mallory","exp":9999999999}`)) + "." + parts[2]
	if _, err := verifyES256(tampered, &key.PublicKey); err == nil {
		t.Fatalf("tampered token verified")
	}
	// JWKS round-trip.
	jwks := jwksDocument("test-kid", &key.PublicKey)
	pub, err := jwksPublicKey(jwks, "test-kid")
	if err != nil {
		t.Fatalf("jwks key: %v", err)
	}
	if _, err := verifyES256(token, pub); err != nil {
		t.Fatalf("verify with jwks key: %v", err)
	}
}

// TestAuthTranscript covers the auth transcript + Ed25519 signature.
func TestAuthTranscript(t *testing.T) {
	seed := randBytes(32)
	privKey := ed25519.NewKeyFromSeed(seed)
	pubPEM := webrtc.SPKIPEM(privKey.Public().(ed25519.PublicKey))
	transcript := webrtc.AuthTranscript("host-1", "sess-1", "ticket-1", pubPEM, "nonce-c", "nonce-h", "fp-c", "fp-h")
	sig := webrtc.SignTranscript(privKey, transcript)
	if !webrtc.VerifyTranscript(pubPEM, transcript, sig) {
		t.Fatalf("signature did not verify")
	}
	if webrtc.VerifyTranscript(pubPEM, transcript+"x", sig) {
		t.Fatalf("tampered transcript verified")
	}
	// The transcript is exact JSON with no spaces (serde_json::to_string).
	if strings.Contains(transcript, `", "`) {
		t.Fatalf("transcript has spaces: %s", transcript)
	}
}

// TestSDPFingerprint covers the DTLS fingerprint extraction from CRLF SDP
// (the `$` anchor never matches before `\r`; the pattern anchors on
// whitespace instead).
func TestSDPFingerprint(t *testing.T) {
	sdp := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\na=fingerprint:sha-256 AA:BB:CC:DD:EE:FF\r\n"
	if got := webrtc.SDPFingerprint(sdp); got != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("fingerprint: got %q", got)
	}
	if got := webrtc.SDPFingerprint("v=0\r\n"); got != "" {
		t.Fatalf("fingerprint without SDP: got %q", got)
	}
}

// TestFileChunkCodec covers the file-chunk codec round-trip.
func TestFileChunkCodec(t *testing.T) {
	data := []byte("hello chunk world")
	chunk := webrtc.EncodeFileChunk("t-1", 42, data)
	id, off, payload, err := webrtc.DecodeFileChunk(chunk)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if id != "t-1" || off != 42 || string(payload) != string(data) {
		t.Fatalf("round-trip: id=%q off=%d payload=%q", id, off, payload)
	}
	if _, _, _, err := webrtc.DecodeFileChunk([]byte{0x01, 0x02}); err == nil {
		t.Fatalf("bad first byte accepted")
	}
}

// TestRPCDispatch covers the Router dispatch path the host glue uses for
// the served routes (no transport): GET /v1/agents and POST
// /v1/agent-tasks/read against a seeded store.
func TestRPCDispatch(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	seedE2E(t, db)
	router := teamapi.NewRouter(teamapi.NewSQLStore(db), "0.0.0-e2e")
	ctx := context.Background()

	res := router.Dispatch(ctx, "GET", "/v1/agents", nil)
	if res.Status != 200 {
		t.Fatalf("agents: status %d (%v)", res.Status, res.Body)
	}
	raw, _ := json.Marshal(res.Body)
	if !strings.Contains(string(raw), "agent-sim") {
		t.Fatalf("agents: agent-sim not in %s", raw)
	}

	body, _ := json.Marshal(map[string]any{"agentId": "agent-sim", "taskId": "openbot-thread-agent-sim"})
	res = router.Dispatch(ctx, "POST", "/v1/agent-tasks/read", body)
	if res.Status != 200 {
		t.Fatalf("read: status %d (%v)", res.Status, res.Body)
	}
	raw, _ = json.Marshal(res.Body)
	if !strings.Contains(string(raw), "hello seed") {
		t.Fatalf("read: seed message not in %s", raw)
	}

	// An unknown route is a 404, not a 200.
	res = router.Dispatch(ctx, "GET", "/v1/nope", nil)
	if res.Status != 404 {
		t.Fatalf("unknown route: status %d, want 404", res.Status)
	}
}
