package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

func TestFileMessagingCredentialStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fs := NewFileMessagingCredentialStore(cipher, dir)
	ctx := context.Background()
	if got, err := fs.LoadCredentials(ctx); err != nil || len(got) != 0 {
		t.Fatalf("load empty = %+v, %v", got, err)
	}
	want := map[string]string{
		"botToken":      "xoxb-test-token-1",
		"botUserId":     "U1",
		"appId":         "A1",
		"workspaceId":   "T1",
		"workspaceName": "Acme",
	}
	if err := fs.SaveCredentials(ctx, "slack:T1", want); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	// The sealed file must not carry the token in plaintext.
	raw, err := os.ReadFile(filepath.Join(dir, messagingCredentialFile))
	if err != nil {
		t.Fatalf("read credential file: %v", err)
	}
	if strings.Contains(string(raw), "xoxb-test-token-1") {
		t.Fatalf("credential file contains the token in plaintext")
	}
	got, err := fs.LoadCredentials(ctx)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if len(got) != 1 || got["slack:T1"]["botToken"] != "xoxb-test-token-1" || got["slack:T1"]["workspaceName"] != "Acme" {
		t.Fatalf("round trip = %+v", got)
	}
	// A second workspace shares the file.
	if err := fs.SaveCredentials(ctx, "slack:T2", map[string]string{"botToken": "xoxb-test-token-2", "workspaceId": "T2"}); err != nil {
		t.Fatalf("SaveCredentials T2: %v", err)
	}
	if got, err := fs.LoadCredentials(ctx); err != nil || len(got) != 2 {
		t.Fatalf("load two = %+v, %v", got, err)
	}
	// Deleting one keeps the other; deleting the last removes the file.
	if err := fs.DeleteCredentials(ctx, "slack:T1"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if got, err := fs.LoadCredentials(ctx); err != nil || len(got) != 1 || got["slack:T2"] == nil {
		t.Fatalf("load after delete = %+v, %v", got, err)
	}
	if err := fs.DeleteCredentials(ctx, "slack:T2"); err != nil {
		t.Fatalf("DeleteCredentials T2: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, messagingCredentialFile)); !os.IsNotExist(err) {
		t.Fatalf("credential file still exists after the last delete (err %v)", err)
	}
	if got, err := fs.LoadCredentials(ctx); err != nil || len(got) != 0 {
		t.Fatalf("load after last delete = %+v, %v", got, err)
	}
}

// writeBunMessagingFile writes a Bun-format messaging credential file
// (openbot-messaging-credentials-v1.json) into dir:
// {"version": 1, "connections": {"<id>": "<base64 of the obk1
// envelope over the JSON values>"}}, sealed with cipher — the exact
// shape messaging-credential-store.ts writes (fork pin e65d5921e7).
func writeBunMessagingFile(t *testing.T, cipher *store.Cipher, dir string, connections map[string]map[string]string) {
	t.Helper()
	sealed := make(map[string]string, len(connections))
	for id, values := range connections {
		plain, err := json.Marshal(values)
		if err != nil {
			t.Fatalf("marshal values: %v", err)
		}
		s, err := cipher.Seal(string(plain))
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		sealed[id] = s
	}
	envelope, err := json.Marshal(map[string]any{"version": 1, "connections": sealed})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, messagingCredentialFile), envelope, 0600); err != nil {
		t.Fatalf("write Bun file: %v", err)
	}
}

func TestFileMessagingCredentialStoreReadsBunFile(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	// Bun keys by its opaque "messaging-<uuid>" connection id; the
	// values carry the workspace id.
	writeBunMessagingFile(t, cipher, dir, map[string]map[string]string{
		"messaging-11111111-2222-3333-4444-555555555555": {
			"botToken": "xoxb-bun-written", "botUserId": "UB", "appId": "AB", "workspaceId": "TB",
		},
	})
	fs := NewFileMessagingCredentialStore(cipher, dir)
	got, err := fs.LoadCredentials(context.Background())
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	values := got["messaging-11111111-2222-3333-4444-555555555555"]
	if values["botToken"] != "xoxb-bun-written" || values["workspaceId"] != "TB" {
		t.Fatalf("Bun file values = %+v", got)
	}
}

func TestFileMessagingCredentialStoreUnreadableEntry(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	good := map[string]string{"botToken": "xoxb-good", "workspaceId": "TG"}
	writeBunMessagingFile(t, cipher, dir, map[string]map[string]string{"slack:TG": good})
	// Corrupt the envelope by hand: one good entry, one sealed blob
	// that is not valid base64.
	envelope, err := json.Marshal(map[string]any{
		"version": 1,
		"connections": map[string]string{
			"slack:TG": mustSeal(t, cipher, good),
			"slack:TB": "!!!not-base64!!!",
		},
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, messagingCredentialFile), envelope, 0600); err != nil {
		t.Fatalf("write envelope: %v", err)
	}
	fs := NewFileMessagingCredentialStore(cipher, dir)
	got, err := fs.LoadCredentials(context.Background())
	if err == nil {
		t.Fatal("load with an unreadable entry succeeded without an error")
	}
	if got["slack:TG"]["botToken"] != "xoxb-good" || got["slack:TB"] != nil {
		t.Fatalf("load = %+v, want only the readable entry", got)
	}
}

func mustSeal(t *testing.T, cipher *store.Cipher, values map[string]string) string {
	t.Helper()
	plain, err := json.Marshal(values)
	if err != nil {
		t.Fatalf("marshal values: %v", err)
	}
	sealed, err := cipher.Seal(string(plain))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return sealed
}

func TestFileMessagingCredentialStoreEmptyAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	fs := NewFileMessagingCredentialStore(cipher, dir)
	if got, err := fs.LoadCredentials(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("load missing = %+v, %v", got, err)
	}
	path := filepath.Join(dir, messagingCredentialFile)
	if err := os.WriteFile(path, []byte("{not json"), 0600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := fs.LoadCredentials(context.Background()); err == nil {
		t.Fatal("load of corrupt JSON succeeded")
	}
	if err := os.WriteFile(path, []byte(`{"version": 2, "connections": {}}`), 0600); err != nil {
		t.Fatalf("write version file: %v", err)
	}
	if _, err := fs.LoadCredentials(context.Background()); err == nil {
		t.Fatal("load of version 2 succeeded")
	}
	// A save over a corrupt file fails instead of clobbering it.
	if err := fs.SaveCredentials(context.Background(), "slack:T1", map[string]string{"botToken": "x"}); err == nil {
		t.Fatal("save over a corrupt file succeeded")
	}
}

func TestMemoryMessagingCredentialStore(t *testing.T) {
	ctx := context.Background()
	s := &MemoryMessagingCredentialStore{}
	if got, err := s.LoadCredentials(ctx); err != nil || len(got) != 0 {
		t.Fatalf("load empty = %+v, %v", got, err)
	}
	values := map[string]string{"botToken": "xoxb-mem", "workspaceId": "TM"}
	if err := s.SaveCredentials(ctx, "slack:TM", values); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	// Mutating the caller's map must not change the stored copy.
	values["botToken"] = "tampered"
	got, err := s.LoadCredentials(ctx)
	if err != nil || got["slack:TM"]["botToken"] != "xoxb-mem" {
		t.Fatalf("load = %+v, %v", got, err)
	}
	if err := s.DeleteCredentials(ctx, "slack:TM"); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if got, err := s.LoadCredentials(ctx); err != nil || len(got) != 0 {
		t.Fatalf("load after delete = %+v, %v", got, err)
	}
}

// connectSlackWithStore runs a full Slack connect + complete against
// r and returns the page nonce; the grant carries the given token.
func connectSlackWithStore(t *testing.T, r *Registry, token, workspaceID string) {
	t.Helper()
	auth := &fakeAuthorizer{slackURL: "https://auth.example.invalid/slack?x=1"}
	r.Authorizer = auth
	ctx := context.Background()
	page, err := r.Connect(ctx, PlatformSlack, "group")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	grant := SlackGrant{BotToken: token, BotUserID: "U9", AppID: "A9", WorkspaceID: workspaceID, WorkspaceName: "Acme"}
	sealed := sealGrant(t, slackGrantKind, auth.slackPubKey, *page.Nonce, grant)
	accepted, err := r.Complete(ctx, PlatformSlack, *page.Nonce, sealed)
	if err != nil || !accepted {
		t.Fatalf("Complete = %v, %v", accepted, err)
	}
}

func TestRegistrySlackTokenPersisted(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	ctx := context.Background()
	fs := NewFileMessagingCredentialStore(cipher, dir)
	r := NewRegistry()
	r.CredentialStore = fs
	connectSlackWithStore(t, r, "xoxb-persisted-1", "TP")
	// The token is sealed on disk, under the slack:<workspace> key.
	stored, err := fs.LoadCredentials(ctx)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if stored["slack:TP"]["botToken"] != "xoxb-persisted-1" {
		t.Fatalf("stored credentials = %+v", stored)
	}
	// A fresh registry over the same store restores the connection
	// and the token on Load — the restart path.
	r2 := NewRegistry()
	r2.CredentialStore = NewFileMessagingCredentialStore(cipher, dir)
	if err := r2.Load(ctx); err != nil {
		t.Fatalf("Load: %v", err)
	}
	conns := r2.Overview(PlatformSlack)
	if len(conns) != 1 || conns[0].WorkspaceID != "TP" || conns[0].State != "connected" || !conns[0].Enabled || conns[0].WorkspaceName != "Acme" {
		t.Fatalf("restored overview = %+v", conns)
	}
	if tok := r2.tokens[PlatformSlack]["TP"]; tok != "xoxb-persisted-1" {
		t.Fatalf("restored token = %q", tok)
	}
	// Disconnect removes the sealed record too: the file goes away
	// with the last connection, so the token cannot resurrect.
	if err := r2.Disconnect(ctx, PlatformSlack, "TP"); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, messagingCredentialFile)); !os.IsNotExist(err) {
		t.Fatalf("credential file still exists after disconnect (err %v)", err)
	}
	if got, err := fs.LoadCredentials(ctx); err != nil || len(got) != 0 {
		t.Fatalf("load after disconnect = %+v, %v", got, err)
	}
	r3 := NewRegistry()
	r3.CredentialStore = NewFileMessagingCredentialStore(cipher, dir)
	if err := r3.Load(ctx); err != nil {
		t.Fatalf("Load after disconnect: %v", err)
	}
	if len(r3.Overview(PlatformSlack)) != 0 {
		t.Fatalf("overview after disconnect = %+v, want empty", r3.Overview(PlatformSlack))
	}
}

func TestRegistryLoadRestoresBunWrittenSlack(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	// A Bun-written record: opaque connection id, values carrying
	// the workspace id and the bot token.
	writeBunMessagingFile(t, cipher, dir, map[string]map[string]string{
		"messaging-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee": {
			"botToken": "xoxb-bun-restore", "botUserId": "UB", "appId": "AB", "workspaceId": "TB",
		},
		// A Discord record carries no secret and restores nothing.
		"messaging-aaaaaaaa-bbbb-cccc-dddd-ffffffffffff": {
			"guildId": "G1", "guildName": "Guild", "appId": "AB",
		},
	})
	r := NewRegistry()
	r.CredentialStore = NewFileMessagingCredentialStore(cipher, dir)
	if err := r.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	conns := r.Overview(PlatformSlack)
	if len(conns) != 1 || conns[0].WorkspaceID != "TB" || conns[0].State != "connected" {
		t.Fatalf("restored overview = %+v, want the Bun-written workspace", conns)
	}
	if tok := r.tokens[PlatformSlack]["TB"]; tok != "xoxb-bun-restore" {
		t.Fatalf("restored token = %q", tok)
	}
}

func TestRegistryLoadCorruptCredentials(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	good := map[string]string{"botToken": "xoxb-good", "botUserId": "UG", "appId": "AG", "workspaceId": "TG", "workspaceName": "Good"}
	envelope, err := json.Marshal(map[string]any{
		"version": 1,
		"connections": map[string]string{
			"slack:TG": mustSeal(t, cipher, good),
			"slack:TB": "!!!not-base64!!!",
		},
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, messagingCredentialFile), envelope, 0600); err != nil {
		t.Fatalf("write envelope: %v", err)
	}
	r := NewRegistry()
	r.CredentialStore = NewFileMessagingCredentialStore(cipher, dir)
	if err := r.Load(context.Background()); err == nil {
		t.Fatal("Load with an unreadable entry succeeded without an error")
	}
	conns := r.Overview(PlatformSlack)
	if len(conns) != 1 || conns[0].WorkspaceID != "TG" {
		t.Fatalf("restored overview = %+v, want the readable workspace", conns)
	}
}

type failingMessagingCredentialStore struct{ err error }

func (f failingMessagingCredentialStore) LoadCredentials(context.Context) (map[string]map[string]string, error) {
	return map[string]map[string]string{}, nil
}
func (f failingMessagingCredentialStore) SaveCredentials(context.Context, string, map[string]string) error {
	return f.err
}
func (f failingMessagingCredentialStore) DeleteCredentials(context.Context, string) error {
	return f.err
}

func TestRegistryCompleteStoreFailure(t *testing.T) {
	r := NewRegistry()
	r.CredentialStore = failingMessagingCredentialStore{err: errors.New("disk full")}
	connectSlack := func() error {
		auth := &fakeAuthorizer{slackURL: "https://auth.example.invalid/slack?x=1"}
		r.Authorizer = auth
		ctx := context.Background()
		page, err := r.Connect(ctx, PlatformSlack, "group")
		if err != nil {
			return err
		}
		grant := SlackGrant{BotToken: "xoxb-fail", BotUserID: "U9", AppID: "A9", WorkspaceID: "TF", WorkspaceName: "Acme"}
		sealed := sealGrant(t, slackGrantKind, auth.slackPubKey, *page.Nonce, grant)
		_, err = r.Complete(ctx, PlatformSlack, *page.Nonce, sealed)
		return err
	}
	if err := connectSlack(); err == nil {
		t.Fatal("Complete with a failing credential store succeeded")
	}
	if len(r.Overview(PlatformSlack)) != 0 {
		t.Fatalf("overview = %+v, want no half-created connection", r.Overview(PlatformSlack))
	}
	if tok := r.tokens[PlatformSlack]["TF"]; tok != "" {
		t.Fatalf("token stored despite the failed save = %q", tok)
	}
}

func TestRegistryDisconnectStoreFailure(t *testing.T) {
	dir := t.TempDir()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	r := NewRegistry()
	r.CredentialStore = NewFileMessagingCredentialStore(cipher, dir)
	connectSlackWithStore(t, r, "xoxb-disconnect-1", "TD")
	// Swap in a store whose delete fails: the disconnect aborts and
	// the connection stays, like the GitHub disconnect.
	r.CredentialStore = failingMessagingCredentialStore{err: errors.New("disk full")}
	if err := r.Disconnect(context.Background(), PlatformSlack, "TD"); err == nil {
		t.Fatal("Disconnect with a failing credential store succeeded")
	}
	if len(r.Overview(PlatformSlack)) != 1 {
		t.Fatalf("overview = %+v, want the connection still there", r.Overview(PlatformSlack))
	}
	if tok := r.tokens[PlatformSlack]["TD"]; tok != "xoxb-disconnect-1" {
		t.Fatalf("token = %q, want it still held", tok)
	}
}
