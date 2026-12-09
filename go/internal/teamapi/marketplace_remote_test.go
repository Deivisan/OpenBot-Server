package teamapi

// Lane marketplace_remote hermetic tests: a fake CentralAuth
// (httptest loopback only) serving the exact Bun marketplace shapes,
// the shared sqlStoreFixture SQLite store, and fake token/skill/avatar
// seams. Zero external network, zero real userData, zero real tokens
// (the bearer below is a canned string asserted to never appear in
// any error).

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

const marketplaceRemoteTestToken = "test-token-do-not-log"
const marketplaceRemoteTestTemplateID = "0123456789abcdefghijkl" // 22 chars

// --- fakes ------------------------------------------------------------

type marketplaceRemoteFakeTokens struct {
	token  string
	state  string
	apiURL string
	err    error
}

func (f marketplaceRemoteFakeTokens) BearerToken(context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.token, nil
}

func (f marketplaceRemoteFakeTokens) APIURL() string { return f.apiURL }
func (f marketplaceRemoteFakeTokens) State() string  { return f.state }

func marketplaceRemoteSignedIn(apiURL string) marketplaceRemoteFakeTokens {
	return marketplaceRemoteFakeTokens{token: marketplaceRemoteTestToken, state: "signed_in", apiURL: apiURL}
}

type marketplaceRemoteFakeSkills struct {
	versions []string // skillId@versionId
	embedded []MarketplaceRemoteEmbeddedSkill
}

func (f *marketplaceRemoteFakeSkills) InstallMarketplaceSkillVersion(_ context.Context, agentID, skillID, versionID string) error {
	f.versions = append(f.versions, agentID+"|"+skillID+"@"+versionID)
	return nil
}

func (f *marketplaceRemoteFakeSkills) InstallEmbeddedSkill(_ context.Context, agentID string, skill MarketplaceRemoteEmbeddedSkill) error {
	f.embedded = append(f.embedded, skill)
	return nil
}

type marketplaceRemoteFakeAvatar struct {
	calls int
	mime  string
	data  []byte
}

func (f *marketplaceRemoteFakeAvatar) SetAgentAvatarImage(_ context.Context, _ string, mimeType string, data []byte) error {
	f.calls++
	f.mime = mimeType
	f.data = data
	return nil
}

// marketplaceRemoteAvatarPNG is the 8-byte PNG signature plus filler:
// enough for the Bun-parity magic sniff (png/jpeg/webp).
var marketplaceRemoteAvatarPNG = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3, 4}

func marketplaceRemoteCardPNG() []byte {
	out := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}
	out = append(out, []byte("IHDR")...)
	var dims [8]byte
	binary.BigEndian.PutUint32(dims[0:4], 1200)
	binary.BigEndian.PutUint32(dims[4:8], 630)
	out = append(out, dims[:]...)
	return append(out, make([]byte, 20)...)
}

// --- fake CentralAuth ---------------------------------------------------

type marketplaceRemoteFakeCentralAuth struct {
	mu sync.Mutex

	requestCount    int
	authHeaders     []string
	publishCount    int
	publishSnapshot string
	publishSource   string
	publishAvatar   []byte
	publishCard     []byte
	receiptPaths    []string
	receiptBodies   []string
	deleteCount     int

	// behavior knobs
	detailJSON    string
	listingJSON   string
	rejectStatus  int // when >0, every request answers this status
	detailStatus  int // when >0, detail/listing answer this status
	receiptStatus int // when >0, the receipt POST answers this status
}

func (f *marketplaceRemoteFakeCentralAuth) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requestCount++
		f.authHeaders = append(f.authHeaders, r.Header.Get("Authorization"))
		reject := f.rejectStatus
		f.mu.Unlock()
		if reject > 0 {
			w.WriteHeader(reject)
			_, _ = w.Write([]byte(`{"error":"nope"}`))
			return
		}
		path := r.URL.Path
		switch {
		case r.Method == http.MethodPost && path == "/v1/agent-templates/":
			f.handlePublish(w, r)
		case r.Method == http.MethodGet && path == "/v1/agent-templates/mine":
			_, _ = w.Write([]byte(`[{"id":"` + marketplaceRemoteTestTemplateID + `","sourceAgentId":"a1","updatedAt":"2026-12-01T00:00:00Z"}]`))
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/v1/agent-templates/"):
			f.mu.Lock()
			f.deleteCount++
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"deleted":true}`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/listing"):
			f.mu.Lock()
			status, body := f.detailStatus, f.listingJSON
			f.mu.Unlock()
			if status > 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"gone"}`))
				return
			}
			_, _ = w.Write([]byte(body))
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/install"):
			raw, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.receiptPaths = append(f.receiptPaths, path)
			f.receiptBodies = append(f.receiptBodies, string(raw))
			status := f.receiptStatus
			f.mu.Unlock()
			if status > 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"receipt failed"}`))
				return
			}
			_, _ = w.Write([]byte(`{"installed":true}`))
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/avatar"):
			_, _ = w.Write(marketplaceRemoteAvatarPNG)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/agent-templates/"):
			f.mu.Lock()
			status, body := f.detailStatus, f.detailJSON
			f.mu.Unlock()
			if status > 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"gone"}`))
				return
			}
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown fake route"}`))
		}
	})
	return mux
}

func (f *marketplaceRemoteFakeCentralAuth) handlePublish(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.publishCount++
	f.mu.Unlock()
	reader, err := r.MultipartReader()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(part)
		f.mu.Lock()
		switch part.FormName() {
		case "snapshot":
			f.publishSnapshot = string(data)
		case "sourceAgentId":
			f.publishSource = string(data)
		case "avatar":
			f.publishAvatar = data
		case "card":
			f.publishCard = data
		}
		f.mu.Unlock()
	}
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(`{"id":"` + marketplaceRemoteTestTemplateID + `","sourceAgentId":"a1","updatedAt":"2026-12-09T00:00:00Z"}`))
}

func (f *marketplaceRemoteFakeCentralAuth) counts() (requests, publishes, deletes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requestCount, f.publishCount, f.deleteCount
}

const marketplaceRemoteDetailJSON = `{
  "id": "0123456789abcdefghijkl",
  "name": "Helper Bot", "title": "Helper", "description": "Does things.",
  "avatarSeed": "helper-seed", "avatarHue": 30,
  "skills": [
    {"kind": "marketplace", "skillId": "skill-1", "versionId": "ver-1", "slug": "helper-skill", "name": "Helper Skill", "version": 2},
    {"kind": "embedded", "slug": "local-one", "name": "Local One", "markdown": "# Local\n"}
  ],
  "routines": [{"name": "Daily", "instruction": "Do daily", "active": true, "schedule": {"kind": "daily", "time": "09:00"}}],
  "avatarUrl": "/v1/agent-templates/0123456789abcdefghijkl/avatar",
  "creatorName": "Deivi", "updatedAt": "2026-12-01T00:00:00Z"
}`

const marketplaceRemoteListingJSON = `{
  "id": "listing-1",
  "name": "Renamed Helper", "title": "Helper", "description": "Does renamed things.",
  "creatorName": "Deivi", "version": 3, "versionId": "lver-9",
  "avatarSeed": "helper-seed", "avatarHue": 30,
  "avatarUrl": "/v1/agent-templates/0123456789abcdefghijkl/avatar",
  "skills": [
    {"skillId": "skill-1", "versionId": "ver-1", "slug": "helper-skill", "name": "Helper Skill", "version": 2}
  ],
  "routines": [{"name": "Daily", "instruction": "Do daily", "active": true, "schedule": {"kind": "daily", "time": "09:00"}}],
  "updatedAt": "2026-12-02T00:00:00Z"
}`

// marketplaceRemoteFixtureDeps builds bound remote deps over the
// shared marketplace fixture (real SQLite + temp workspace root).
func marketplaceRemoteFixtureDeps(t *testing.T, server *httptest.Server, fake *marketplaceRemoteFakeCentralAuth) (AgentMarketplaceDeps, *marketplaceRemoteFakeSkills, *marketplaceRemoteFakeAvatar, *SQLStore, *routines.Store) {
	t.Helper()
	local, sqlStore, db, _ := agentMarketplaceFixture(t)
	skills := &marketplaceRemoteFakeSkills{}
	avatar := &marketplaceRemoteFakeAvatar{}
	hue := 30
	source := func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{
			ID: agentID, Name: " Helper Bot ", Title: "Helper",
			Description: "Does things.", AvatarSeed: "helper-seed", AvatarHue: &hue,
			AvatarImage: &extras.TemplateAvatarImage{
				MimeType: "image/png",
				Data:     base64.StdEncoding.EncodeToString(marketplaceRemoteAvatarPNG),
			},
			Skills: []extras.TemplateSkill{
				{Kind: "marketplace", SkillID: "skill-1", VersionID: "ver-1", Slug: "helper-skill", Name: "Helper Skill", Version: 2},
			},
			Routines: []extras.TemplateRoutine{
				{Name: "Daily", Instruction: "Do daily", Active: true, Schedule: extras.TemplateSchedule{Kind: "daily", Time: "09:00"}},
			},
		}, true
	}
	routinesStore := routines.NewStore(db, func(ctx context.Context, id string) (bool, error) {
		_, found, err := sqlStore.Agent(ctx, id)
		return found, err
	})
	remote := MarketplaceRemoteDeps{
		Account:     marketplaceRemoteSignedIn(server.URL),
		HTTPClient:  server.Client(),
		Local:       local,
		AgentSource: source,
		Skills:      skills,
		Avatar:      avatar,
		Routines:    routinesStore,
	}
	deps, ok := remote.RemoteFuncs()
	if !ok {
		t.Fatal("RemoteFuncs did not bind with a signed-in account + store + source")
	}
	// Local creation deps travel with the fixture deps the caller merges.
	deps.Store = local.Store
	deps.TailStore = local.TailStore
	deps.Channels = local.Channels
	deps.AgentsRoot = local.AgentsRoot
	deps.HermesLinksPath = local.HermesLinksPath
	deps.ImportSpoolDir = local.ImportSpoolDir
	return deps, skills, avatar, sqlStore, routinesStore
}

func marketplaceRemoteNewServer(t *testing.T, fake *marketplaceRemoteFakeCentralAuth) *httptest.Server {
	t.Helper()
	if fake.detailJSON == "" {
		fake.detailJSON = marketplaceRemoteDetailJSON
	}
	if fake.listingJSON == "" {
		fake.listingJSON = marketplaceRemoteListingJSON
	}
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)
	return server
}

// --- publish ---------------------------------------------------------------

func TestMarketplaceRemotePublishEndToEnd(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	deps, _, _, _, _ := marketplaceRemoteFixtureDeps(t, server, fake)

	card := marketplaceRemoteCardPNG()
	publication, err := deps.RemotePublish("a1", base64.StdEncoding.EncodeToString(card))
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if publication.TemplateID != marketplaceRemoteTestTemplateID {
		t.Fatalf("templateId = %q, want %q", publication.TemplateID, marketplaceRemoteTestTemplateID)
	}
	// Loopback API origin passes through (Bun share-origin rule).
	wantShare := server.URL + "/agents/" + marketplaceRemoteTestTemplateID
	if publication.ShareURL != wantShare {
		t.Fatalf("shareUrl = %q, want %q", publication.ShareURL, wantShare)
	}
	if publication.PublishedAt != "2026-12-09T00:00:00Z" {
		t.Fatalf("publishedAt = %q", publication.PublishedAt)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.authHeaders) != 1 || fake.authHeaders[0] != "Bearer "+marketplaceRemoteTestToken {
		t.Fatalf("auth headers = %v, want one Bearer", fake.authHeaders)
	}
	if fake.publishSource != "a1" {
		t.Fatalf("sourceAgentId = %q", fake.publishSource)
	}
	var snapshot struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		AvatarSeed  string `json:"avatarSeed"`
	}
	if err := json.Unmarshal([]byte(fake.publishSnapshot), &snapshot); err != nil {
		t.Fatalf("snapshot is not JSON: %v (%q)", err, fake.publishSnapshot)
	}
	if snapshot.Name != "Helper Bot" {
		t.Fatalf("snapshot name = %q, want trimmed %q", snapshot.Name, "Helper Bot")
	}
	if string(fake.publishAvatar) != string(marketplaceRemoteAvatarPNG) {
		t.Fatalf("avatar part = %d bytes, want the PNG bytes", len(fake.publishAvatar))
	}
	if string(fake.publishCard) != string(card) {
		t.Fatalf("card part = %d bytes, want the card PNG", len(fake.publishCard))
	}
}

func TestMarketplaceRemotePublishBlocksSecretsAndBadCard(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	local, _, _, _ := agentMarketplaceFixture(t)
	source := func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{
			ID: agentID, Name: "Helper", Description: "Use api_key = sk-live-12345678token",
			AvatarSeed: "helper-seed",
		}, true
	}
	deps, ok := MarketplaceRemoteDeps{
		Account: marketplaceRemoteSignedIn(server.URL), HTTPClient: server.Client(),
		Local: local, AgentSource: source,
	}.RemoteFuncs()
	if !ok {
		t.Fatal("RemoteFuncs did not bind")
	}
	_, err := deps.RemotePublish("a1", base64.StdEncoding.EncodeToString(marketplaceRemoteCardPNG()))
	if err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("secret publish err = %v, want secret refusal", err)
	}
	if strings.Contains(err.Error(), "sk-live") {
		t.Fatalf("error echoes secret material: %v", err)
	}
	if _, publishes, _ := fake.counts(); publishes != 0 {
		t.Fatalf("secret snapshot reached CentralAuth (%d publishes)", publishes)
	}

	// A non-1200x630 card is refused by the producer-side PNG gate.
	badSource := func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper", Description: "Fine.", AvatarSeed: "helper-seed"}, true
	}
	depsBad, ok := MarketplaceRemoteDeps{
		Account: marketplaceRemoteSignedIn(server.URL), HTTPClient: server.Client(),
		Local: local, AgentSource: badSource,
	}.RemoteFuncs()
	if !ok {
		t.Fatal("RemoteFuncs did not bind for bad-card case")
	}
	smallPNG := append([]byte{}, marketplaceRemoteAvatarPNG...)
	if _, err := depsBad.RemotePublish("a1", base64.StdEncoding.EncodeToString(smallPNG)); err == nil {
		t.Fatal("small card accepted, want refusal")
	}
	if _, publishes, _ := fake.counts(); publishes != 0 {
		t.Fatalf("bad card reached CentralAuth (%d publishes)", publishes)
	}
}

// --- gating / errors --------------------------------------------------------

func TestMarketplaceRemoteGatingAndSignedOutErrors(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	local, _, _, _ := agentMarketplaceFixture(t)
	source := func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}

	cases := []struct {
		name  string
		deps  MarketplaceRemoteDeps
		bound bool
	}{
		{"nil account", MarketplaceRemoteDeps{Local: local, AgentSource: source}, false},
		{"signed out", MarketplaceRemoteDeps{
			Account: marketplaceRemoteFakeTokens{token: "", state: "signed_out", apiURL: server.URL},
			Local:   local, AgentSource: source,
		}, false},
		{"no store", MarketplaceRemoteDeps{
			Account: marketplaceRemoteSignedIn(server.URL), AgentSource: source,
		}, false},
		{"no source", MarketplaceRemoteDeps{
			Account: marketplaceRemoteSignedIn(server.URL), Local: local,
		}, false},
		{"enabled", MarketplaceRemoteDeps{
			Account: marketplaceRemoteSignedIn(server.URL), HTTPClient: server.Client(),
			Local: local, AgentSource: source,
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, ok := tc.deps.RemoteFuncs()
			if ok != tc.bound {
				t.Fatalf("bound = %v, want %v", ok, tc.bound)
			}
			if !tc.bound {
				if deps.RemotePublish != nil || deps.RemoteInstallTemplate != nil || deps.RemoteUpdateMarketplace != nil {
					t.Fatal("unbound RemoteFuncs returned non-nil funcs")
				}
				return
			}
			client, err := tc.deps.Client()
			if err != nil || !client.Enabled() {
				t.Fatalf("client err=%v enabled=%v", err, err == nil && client.Enabled())
			}
		})
	}

	// Signed-in gate but the bearer exchange reports signed out:
	// honest sentinel, zero requests. (A local sentinel stands in for
	// account.ErrSignedOut: internal/account imports this package, so
	// the test cannot import it back without a cycle.)
	signedOutBearer := MarketplaceRemoteDeps{
		Account: marketplaceRemoteFakeTokens{
			token: "", state: "signed_in", apiURL: server.URL,
			err: errors.New("account: not signed in"),
		},
		HTTPClient: server.Client(), Local: local, AgentSource: source,
	}
	client, err := signedOutBearer.Client()
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	_, err = client.GetTemplateDetail(context.Background(), marketplaceRemoteTestTemplateID)
	if !errors.Is(err, ErrMarketplaceRemoteSignedOut) {
		t.Fatalf("err = %v, want ErrMarketplaceRemoteSignedOut", err)
	}
	if requests, _, _ := fake.counts(); requests != 0 {
		t.Fatalf("signed-out call sent %d requests", requests)
	}

	// Empty token is signed out too.
	emptyBearer := MarketplaceRemoteDeps{
		Account:    marketplaceRemoteFakeTokens{token: "", state: "signed_in", apiURL: server.URL},
		HTTPClient: server.Client(), Local: local, AgentSource: source,
	}
	client, err = emptyBearer.Client()
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	_, err = client.GetTemplateDetail(context.Background(), marketplaceRemoteTestTemplateID)
	if !errors.Is(err, ErrMarketplaceRemoteSignedOut) {
		t.Fatalf("empty-token err = %v, want signed out", err)
	}
	if requests, _, _ := fake.counts(); requests != 0 {
		t.Fatalf("empty-token call sent %d requests", requests)
	}
}

func TestMarketplaceRemoteUnauthorizedNotFoundAndTokenHygiene(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{rejectStatus: http.StatusUnauthorized}
	server := marketplaceRemoteNewServer(t, fake)
	client, err := NewMarketplaceRemoteClient(MarketplaceRemoteConfig{
		Token: marketplaceRemoteSignedIn(server.URL), HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	_, err = client.GetTemplateDetail(context.Background(), marketplaceRemoteTestTemplateID)
	if !errors.Is(err, ErrMarketplaceRemoteUnauthorized) {
		t.Fatalf("401 err = %v, want unauthorized sentinel", err)
	}
	if strings.Contains(err.Error(), marketplaceRemoteTestToken) {
		t.Fatalf("error leaks the bearer: %v", err)
	}

	fake.mu.Lock()
	fake.rejectStatus = 0
	fake.detailStatus = http.StatusNotFound
	fake.mu.Unlock()
	_, err = client.GetTemplateDetail(context.Background(), marketplaceRemoteTestTemplateID)
	if !errors.Is(err, ErrMarketplaceRemoteNotFound) {
		t.Fatalf("404 err = %v, want not-found sentinel", err)
	}
	_, err = client.GetMarketplaceListing(context.Background(), "listing-1")
	if !errors.Is(err, ErrMarketplaceRemoteNotFound) {
		t.Fatalf("listing 404 err = %v, want not-found sentinel", err)
	}
}

func TestMarketplaceRemoteInvalidDetailAndID(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{detailJSON: `{"id":"0123456789abcdefghijkl"}`}
	server := marketplaceRemoteNewServer(t, fake)
	client, err := NewMarketplaceRemoteClient(MarketplaceRemoteConfig{
		Token: marketplaceRemoteSignedIn(server.URL), HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if _, err := client.GetTemplateDetail(context.Background(), marketplaceRemoteTestTemplateID); err == nil ||
		!strings.Contains(err.Error(), "invalid response") {
		t.Fatalf("truncated detail err = %v, want invalid response", err)
	}
	before, _, _ := fake.counts()
	if _, err := client.GetTemplateDetail(context.Background(), "short"); err == nil {
		t.Fatal("short template id accepted")
	}
	if requests, _, _ := fake.counts(); requests != before {
		t.Fatalf("invalid id sent a request (before=%d now=%d)", before, requests)
	}
	if _, err := client.TemplateShareURL("short"); err == nil {
		t.Fatal("share URL minted for an invalid id")
	}
}

// --- install -----------------------------------------------------------------

func TestMarketplaceRemoteInstallTemplateEndToEnd(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	deps, skills, avatar, sqlStore, routinesStore := marketplaceRemoteFixtureDeps(t, server, fake)

	before, err := sqlStore.ListAgents(context.Background())
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	installed, err := deps.RemoteInstallTemplate(extras.InstallTemplateInput{
		TemplateID: marketplaceRemoteTestTemplateID, Timezone: "Europe/Berlin",
		ExpectedUpdatedAt: "2026-12-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("install template: %v", err)
	}
	if installed.AgentID == "" || installed.Name != "Helper Bot" {
		t.Fatalf("installed = %+v", installed)
	}
	if got := agentMarketplaceAgentName(t, sqlStore, installed.AgentID); got != "Helper Bot" {
		t.Fatalf("stored name = %q", got)
	}
	if len(skills.versions) != 1 || !strings.HasSuffix(skills.versions[0], "skill-1@ver-1") {
		t.Fatalf("skill versions = %v", skills.versions)
	}
	if len(skills.embedded) != 1 || skills.embedded[0].Slug != "local-one" {
		t.Fatalf("embedded skills = %+v", skills.embedded)
	}
	if avatar.calls != 1 || avatar.mime != "image/png" || string(avatar.data) != string(marketplaceRemoteAvatarPNG) {
		t.Fatalf("avatar = calls=%d mime=%q", avatar.calls, avatar.mime)
	}
	// Routines landed in the real routines store, in the install timezone.
	saved, err := routinesStore.ListRoutines(context.Background(), installed.AgentID)
	if err != nil || len(saved) != 1 || saved[0].Timezone != "Europe/Berlin" || saved[0].Name != "Daily" {
		t.Fatalf("routines = %+v err=%v, want one Daily in Europe/Berlin", saved, err)
	}
	after, err := sqlStore.ListAgents(context.Background())
	if err != nil || len(after) != len(before)+1 {
		t.Fatalf("agent count before=%d after=%d err=%v", len(before), len(after), err)
	}
	fake.mu.Lock()
	receipts := len(fake.receiptPaths)
	fake.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("template install posted %d marketplace receipts, want 0", receipts)
	}

	// Stale expectedUpdatedAt refuses before creating anything.
	_, err = deps.RemoteInstallTemplate(extras.InstallTemplateInput{
		TemplateID: marketplaceRemoteTestTemplateID, Timezone: "UTC",
		ExpectedUpdatedAt: "1999-01-01T00:00:00Z",
	})
	if err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("stale install err = %v, want changed refusal", err)
	}
	afterStale, _ := sqlStore.ListAgents(context.Background())
	if len(afterStale) != len(after) {
		t.Fatalf("stale install created an agent (count %d -> %d)", len(after), len(afterStale))
	}
}

func TestMarketplaceRemoteInstallMarketplaceReceiptSwallowed(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{receiptStatus: http.StatusInternalServerError}
	server := marketplaceRemoteNewServer(t, fake)
	deps, skills, _, _, _ := marketplaceRemoteFixtureDeps(t, server, fake)

	installed, err := deps.RemoteInstallMarketplace(extras.InstallMarketplaceInput{
		ListingID: "listing-1", Timezone: "UTC", ReceiptID: "receipt-1",
	})
	if err != nil {
		t.Fatalf("install marketplace (receipt 500 must swallow): %v", err)
	}
	if installed.Name != "Renamed Helper" {
		t.Fatalf("installed name = %q", installed.Name)
	}
	if len(skills.versions) != 1 {
		t.Fatalf("skill versions = %v", skills.versions)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.receiptPaths) != 1 || fake.receiptPaths[0] != "/v1/marketplace/agents/listing-1/install" {
		t.Fatalf("receipt paths = %v", fake.receiptPaths)
	}
	if !strings.Contains(fake.receiptBodies[0], `"receiptId":"receipt-1"`) {
		t.Fatalf("receipt body = %q", fake.receiptBodies[0])
	}
}

// --- unpublish -----------------------------------------------------------------

func TestMarketplaceRemoteUnpublish(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	deps, _, _, _, _ := marketplaceRemoteFixtureDeps(t, server, fake)

	if err := deps.RemoteUnpublish("a1"); err != nil {
		t.Fatalf("unpublish a1: %v", err)
	}
	if _, _, deletes := fake.counts(); deletes != 1 {
		t.Fatalf("deletes = %d, want 1", deletes)
	}
	if err := deps.RemoteUnpublish("someone-else"); err != nil {
		t.Fatalf("unpublish unknown: %v", err)
	}
	if _, _, deletes := fake.counts(); deletes != 1 {
		t.Fatalf("deletes after unknown = %d, want still 1 (no-op)", deletes)
	}
}

// --- update ---------------------------------------------------------------------

func TestMarketplaceRemoteUpdateMarketplace(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	deps, skills, _, sqlStore, _ := marketplaceRemoteFixtureDeps(t, server, fake)

	name, err := deps.RemoteUpdateMarketplace(context.Background(), AgentMarketplaceUpdateRequest{
		AgentID: "a1", ListingID: "listing-1", Timezone: "UTC",
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if name != "Renamed Helper" {
		t.Fatalf("update name = %q", name)
	}
	if got := agentMarketplaceAgentName(t, sqlStore, "a1"); got != "Renamed Helper" {
		t.Fatalf("stored name after update = %q", got)
	}
	if len(skills.versions) != 1 {
		t.Fatalf("skill versions = %v", skills.versions)
	}

	_, err = deps.RemoteUpdateMarketplace(context.Background(), AgentMarketplaceUpdateRequest{
		AgentID: "missing-agent", ListingID: "listing-1", Timezone: "UTC",
	})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("update missing agent err = %v, want not found", err)
	}
}

// --- wiring announcement ---------------------------------------------------------

func TestMarketplaceRemoteWiringAnnouncesThreeCaps(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	deps, _, _, sqlStore, _ := marketplaceRemoteFixtureDeps(t, server, fake)

	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})

	announced := NewAgentMarketplaceWiring(deps).Attach(router, svc)
	for _, want := range []string{"agent-publish-v1", "agent-install-v1", AgentUpdateCapability} {
		if !capabilityAnnounced(router, want) {
			t.Fatalf("%s not announced with remote client: %v", want, announced)
		}
	}
	if !svc.Gate.Open() {
		t.Fatal("Gate closed with complete remote installer")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// End-to-end through the routes with the fake CentralAuth.
	res := dispatchJSON(t, router, "POST", "/v1/admin/agents/update-marketplace", `{"agentId":"a1","listingId":"listing-1","timezone":"UTC"}`)
	if res.Status != 200 || !strings.Contains(agentExtBodyJSON(t, res), "Renamed Helper") {
		t.Fatalf("update route = %d %s", res.Status, agentExtBodyJSON(t, res))
	}
	res = dispatchJSON(t, router, "POST", "/v1/admin/agents/install-template", `{"templateId":"`+marketplaceRemoteTestTemplateID+`","timezone":"UTC","expectedUpdatedAt":"2026-12-01T00:00:00Z"}`)
	if res.Status != 200 {
		t.Fatalf("install route = %d %s", res.Status, agentExtBodyJSON(t, res))
	}
}

func TestMarketplaceRemoteWiringSignedOutStaysGated(t *testing.T) {
	fake := &marketplaceRemoteFakeCentralAuth{}
	server := marketplaceRemoteNewServer(t, fake)
	local, sqlStore, _, _ := agentMarketplaceFixture(t)
	source := func(agentID string) (extras.TemplateAgent, bool) {
		return extras.TemplateAgent{ID: agentID, Name: "Helper"}, true
	}
	remote, ok := MarketplaceRemoteDeps{
		Account: marketplaceRemoteFakeTokens{token: "", state: "signed_out", apiURL: server.URL},
		Local:   local, AgentSource: source,
	}.RemoteFuncs()
	if ok {
		t.Fatal("signed-out RemoteFuncs bound")
	}
	if remote.RemotePublish != nil || remote.RemoteInstallTemplate != nil || remote.RemoteUpdateMarketplace != nil {
		t.Fatal("signed-out RemoteFuncs returned funcs")
	}
	svc, _ := extras.LoadService(t.TempDir())
	svc.AgentSource = source
	router := NewRouter(sqlStore, "test")
	router.AddAdminRoutes(AdminDeps{Extras: svc})
	// Merge the same local deps (no remote funcs): publish/install/update stay off.
	local.RemotePublish = remote.RemotePublish
	NewAgentMarketplaceWiring(local).Attach(router, svc)
	for _, name := range []string{"agent-publish-v1", "agent-install-v1", AgentUpdateCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced while signed out", name)
		}
	}
	if svc.Gate.Open() {
		t.Fatal("Gate open while signed out")
	}
}

func TestMarketplaceRemoteShareURLCanonicalOrigin(t *testing.T) {
	client, err := NewMarketplaceRemoteClient(MarketplaceRemoteConfig{
		Token: marketplaceRemoteFakeTokens{token: "t", state: "signed_in", apiURL: "https://api.openbot.run"},
	})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	got, err := client.TemplateShareURL(marketplaceRemoteTestTemplateID)
	if err != nil {
		t.Fatalf("share url: %v", err)
	}
	if got != "https://openbot.run/agents/"+marketplaceRemoteTestTemplateID {
		t.Fatalf("share url = %q", got)
	}
}
