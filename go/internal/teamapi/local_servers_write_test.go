package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// local-servers-v1 write slice: create/delete (and the registry
// pin update) over the Bun registry file. Hermetic: temp dir,
// temp cipher, no supervisor, no network.

var localServersWriteUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func localServersWriteCipher(t *testing.T, dir string) *store.Cipher {
	t.Helper()
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		t.Fatalf("EnsureCipher: %v", err)
	}
	return cipher
}

func localServersWriteRouter(t *testing.T, dir string, cipher *store.Cipher) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithLocalServersWrite(LocalServersWriteDeps{Dir: dir, Cipher: cipher})
	if len(announced) != 1 || announced[0] != LocalServersCapability {
		t.Fatalf("announced = %v, want [%s]", announced, LocalServersCapability)
	}
	if !hostCapabilityAnnounced(router, LocalServersCapability) {
		t.Fatal("local-servers-v1 not announced after write attach")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return router
}

type wireLocalServerCreated struct {
	ServerID  string `json:"serverId"`
	Name      string `json:"name"`
	Published bool   `json:"published"`
}

func localServersWriteRegistryPath(dir string) string {
	return filepath.Join(dir, localServersRegistryFileName)
}

func readLocalServersWriteRegistry(t *testing.T, dir string) (localServersRegistryWriteFile, string) {
	t.Helper()
	raw, err := os.ReadFile(localServersWriteRegistryPath(dir))
	if err != nil {
		t.Fatalf("read registry: %v", err)
	}
	var file localServersRegistryWriteFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("decode registry: %v", err)
	}
	return file, string(raw)
}

func TestLocalServersWriteCRUDRoundTrip(t *testing.T) {
	dir := t.TempDir()
	// A pre-existing Bun-shaped entry: writes must preserve it
	// (sealed secret included) verbatim, and reads must never
	// leak its secret.
	writeLocalServersRegistry(t, dir, `{
		"version": 1,
		"servers": [
			{"id":"aaaaaaaa-1111-4111-8111-111111111111","name":"Casa","createdAt":"2026-01-01T00:00:00.000Z","encryptedSecret":"should-not-leak","serverId":"srv-seeded","fingerprint":"fp-seed","publicKey":"pk-seed"}
		]
	}`)
	cipher := localServersWriteCipher(t, dir)
	// Seed the key file before dispatching, then attach through
	// the read lane first (the daemon order): the write attach
	// must not duplicate the list route.
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithLocalServers(LocalServersDeps{Dir: dir}); announced != nil {
		t.Fatalf("read-only attach announced = %v, want nil", announced)
	}
	if res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, `{"name":"Servidor Casa"}`); res.Status != 404 {
		t.Fatalf("create before write attach status = %d, want 404", res.Status)
	}
	announced := router.WithLocalServersWrite(LocalServersWriteDeps{Dir: dir, Cipher: cipher})
	if len(announced) != 1 || announced[0] != LocalServersCapability {
		t.Fatalf("write attach announced = %v, want [%s]", announced, LocalServersCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Create: trimmed name, wire shape, unpublished.
	res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, `{"name":"  Servidor Escritório  "}`)
	if res.Status != 200 {
		t.Fatalf("create status = %d, want 200 (%v)", res.Status, res.Body)
	}
	created := decodeMemoryBody[wireLocalServerCreated](t, res)
	if created.Name != "Servidor Escritório" || created.Published {
		t.Fatalf("created = %+v, want trimmed name, unpublished", created)
	}
	if !localServersWriteUUIDPattern.MatchString(created.ServerID) {
		t.Fatalf("created serverId = %q, want a UUID per Bun", created.ServerID)
	}
	createText, _ := json.Marshal(res.Body)
	if strings.Contains(string(createText), "encryptedSecret") || strings.Contains(string(createText), "should-not-leak") {
		t.Fatalf("create wire leaks secrets: %s", createText)
	}

	// The registry file: Bun shape and key order, sealed secret,
	// seeded entry preserved byte-for-byte in its secret field.
	file, rawText := readLocalServersWriteRegistry(t, dir)
	if file.Version != 1 || len(file.Servers) != 2 {
		t.Fatalf("registry = %+v, want version 1 with 2 servers", file.Version)
	}
	if file.Servers[0].EncryptedSecret != "should-not-leak" || file.Servers[0].Fingerprint == nil ||
		*file.Servers[0].Fingerprint != "fp-seed" || file.Servers[0].PublicKey == nil || *file.Servers[0].PublicKey != "pk-seed" {
		t.Fatalf("seeded entry not preserved opaquely: %+v", file.Servers[0])
	}
	entry := file.Servers[1]
	if !localServersWriteUUIDPattern.MatchString(entry.ID) || entry.ID == created.ServerID {
		t.Fatalf("entry id = %q, want its own UUID distinct from serverId %q", entry.ID, created.ServerID)
	}
	if entry.Name != "Servidor Escritório" || entry.ServerID == nil || *entry.ServerID != created.ServerID {
		t.Fatalf("entry = %+v, want created server", entry)
	}
	if entry.Fingerprint != nil || entry.PublicKey != nil {
		t.Fatalf("entry pin fields = %v/%v, want null until a pin", entry.Fingerprint, entry.PublicKey)
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000Z", entry.CreatedAt); err != nil {
		t.Fatalf("createdAt = %q, want Bun ISO millis (%v)", entry.CreatedAt, err)
	}
	if entry.EncryptedSecret == "" || strings.Contains(string(createText), entry.EncryptedSecret) {
		t.Fatal("sealed secret missing from registry or present in the create wire")
	}
	// Sealed per Bun: opens under the dir cipher to the 32-byte
	// secret's base64url form (43 chars). The plaintext is only
	// length-checked here, never printed.
	secret, err := cipher.Open(entry.EncryptedSecret)
	if err != nil {
		t.Fatalf("sealed secret does not open under the dir cipher: %v", err)
	}
	if len(secret) != 43 || strings.Contains(string(createText), secret) || strings.Contains(rawText, secret) {
		t.Fatal("opened secret has the wrong shape or leaked into wire/file text")
	}
	for _, key := range []string{`"version"`, `"servers"`, `"id"`, `"name"`, `"createdAt"`, `"encryptedSecret"`, `"serverId"`, `"fingerprint"`, `"publicKey"`} {
		if !strings.Contains(rawText, key) {
			t.Fatalf("registry text missing key %s: %s", key, rawText)
		}
	}
	order := []string{`"version"`, `"servers"`, `"id"`, `"name"`, `"createdAt"`, `"encryptedSecret"`, `"serverId"`, `"fingerprint"`, `"publicKey"`}
	for i := 1; i < len(order); i++ {
		if strings.Index(rawText, order[i-1]) > strings.Index(rawText, order[i]) {
			t.Fatalf("registry key order %v..%v inverted in: %s", order[i-1], order[i], rawText)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(localServersWriteRegistryPath(dir))
		if err != nil {
			t.Fatalf("stat registry: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("registry perm = %o, want 0600 (sealed secrets)", perm)
		}
	}

	// List shows both, still without leaking the seeded secret.
	res = dispatchJSON(t, router, "POST", LocalServersListRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200", res.Status)
	}
	listText, _ := json.Marshal(res.Body)
	if strings.Contains(string(listText), "should-not-leak") || strings.Contains(string(listText), "encryptedSecret") ||
		strings.Contains(string(listText), entry.EncryptedSecret) {
		t.Fatalf("list wire leaks registry secrets: %s", listText)
	}
	got := decodeMemoryBody[wireLocalServers](t, res)
	if len(got.Servers) != 2 || got.Servers[1].ServerID != created.ServerID || got.Servers[1].Published {
		t.Fatalf("list = %+v, want seeded + created unpublished", got.Servers)
	}

	// Delete the created one: {} back, entry gone, id remembered
	// in removedHostIds (Bun registry.remove), seeded entry kept.
	res = dispatchJSON(t, router, "POST", LocalServersDeleteRoute, fmt.Sprintf(`{"serverId":%q}`, created.ServerID))
	if res.Status != 200 {
		t.Fatalf("delete status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if text, _ := json.Marshal(res.Body); string(text) != "{}" {
		t.Fatalf("delete body = %s, want {}", text)
	}
	file, _ = readLocalServersWriteRegistry(t, dir)
	if len(file.Servers) != 1 || file.Servers[0].ServerID == nil || *file.Servers[0].ServerID != "srv-seeded" {
		t.Fatalf("registry after delete = %+v, want only the seeded entry", file.Servers)
	}
	if len(file.RemovedHostIDs) != 1 || file.RemovedHostIDs[0] != created.ServerID {
		t.Fatalf("removedHostIds = %v, want [created serverId]", file.RemovedHostIDs)
	}
	// Second delete of the same id and any unknown id: honest 409.
	for _, body := range []string{
		fmt.Sprintf(`{"serverId":%q}`, created.ServerID),
		`{"serverId":"no-such-server"}`,
	} {
		if res := dispatchJSON(t, router, "POST", LocalServersDeleteRoute, body); res.Status != 409 {
			t.Errorf("delete %s status = %d, want 409", body, res.Status)
		}
	}
}

func TestLocalServersWriteOwnerGate(t *testing.T) {
	dir := t.TempDir()
	router := localServersWriteRouter(t, dir, localServersWriteCipher(t, dir))
	ctx := context.Background()
	createBody := json.RawMessage(`{"name":"Servidor Casa"}`)

	// Remote member: stopped by the Admin flag (403) before the
	// handler; remote admin: reaches the owner gate (403
	// owner_required, Bun requireOwner parity with the read lane).
	for _, tc := range []struct {
		route     string
		body      json.RawMessage
		ownerWant int
	}{
		{LocalServersCreateRoute, createBody, 200},
		// The owner passes both gates; the producer then answers
		// honestly that srv-1 does not exist (Bun 409).
		{LocalServersDeleteRoute, json.RawMessage(`{"serverId":"srv-1"}`), 409},
	} {
		for _, role := range []string{"member", "admin"} {
			res := router.DispatchPeer(ctx, "POST", tc.route, memberPeer(role), tc.body)
			if res.Status != 403 {
				t.Fatalf("%s as %s status = %d, want 403", tc.route, role, res.Status)
			}
		}
		res := router.DispatchPeer(ctx, "POST", tc.route, memberPeer("admin"), tc.body)
		code := decodeMemoryBody[struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}](t, res)
		if code.Error.Code != "owner_required" {
			t.Fatalf("%s admin error code = %q, want owner_required", tc.route, code.Error.Code)
		}
		if res := router.DispatchPeer(ctx, "POST", tc.route, memberPeer("owner"), tc.body); res.Status != tc.ownerWant {
			t.Fatalf("%s as owner status = %d, want %d (%v)", tc.route, res.Status, tc.ownerWant, res.Body)
		}
	}
	// The local socket is never gated.
	if res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, `{"name":"Servidor Local"}`); res.Status != 200 {
		t.Fatalf("local create status = %d, want 200", res.Status)
	}
}

func TestLocalServersWriteValidationAndLimit(t *testing.T) {
	dir := t.TempDir()
	router := localServersWriteRouter(t, dir, localServersWriteCipher(t, dir))

	// Parse-level failures are 400 (exact body, string type, the
	// codec's 120 bound); producer name validation is Bun's 409
	// (validateServerName: 6..32 trimmed, slug at least 6).
	bad := []struct {
		body string
		want int
	}{
		{`{}`, 400},
		{`{"name":"Servidor Casa","x":1}`, 400},
		{`{"name":7}`, 400},
		{`{"name":null}`, 409}, // Bun: non-string name becomes "" and fails producer validation
		{fmt.Sprintf(`{"name":%q}`, strings.Repeat("n", 121)), 400},
		{`{"name":"abc"}`, 409},
		{`{"name":"      "}`, 409},
		{`{"name":"!!!???"}`, 409},
		{fmt.Sprintf(`{"name":%q}`, strings.Repeat("n", 33)), 409},
	}
	for _, tc := range bad {
		if res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, tc.body); res.Status != tc.want {
			t.Errorf("create %s status = %d, want %d", tc.body, res.Status, tc.want)
		}
	}
	// Delete validation: malformed ids are 400, unknown ids 409.
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{}`, 400},
		{`{"serverId":""}`, 400},
		// Contract isIdentifier has no charset rule: a spaced id is
		// well-formed but unknown (409), not malformed (400).
		{`{"serverId":"has space"}`, 409},
		{`{"serverId":7}`, 400},
		{fmt.Sprintf(`{"serverId":%q}`, strings.Repeat("s", 129)), 400},
		{`{"serverId":"unknown-one"}`, 409},
	} {
		if res := dispatchJSON(t, router, "POST", LocalServersDeleteRoute, tc.body); res.Status != tc.want {
			t.Errorf("delete %s status = %d, want %d", tc.body, res.Status, tc.want)
		}
	}

	// The Bun limit counts every registry entry (5): five
	// creates succeed with distinct serverIds, the sixth is 409.
	seen := map[string]bool{}
	for i := 1; i <= LocalServerLimit; i++ {
		res := dispatchJSON(t, router, "POST", LocalServersCreateRoute,
			fmt.Sprintf(`{"name":"Server Number %d"}`, i))
		if res.Status != 200 {
			t.Fatalf("create %d status = %d, want 200 (%v)", i, res.Status, res.Body)
		}
		created := decodeMemoryBody[wireLocalServerCreated](t, res)
		if seen[created.ServerID] {
			t.Fatalf("duplicate serverId %q at create %d", created.ServerID, i)
		}
		seen[created.ServerID] = true
	}
	if res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, `{"name":"Server Overflow"}`); res.Status != 409 {
		t.Fatalf("sixth create status = %d, want 409 limit", res.Status)
	}
}

func TestLocalServersWriteAnnounceGating(t *testing.T) {
	// No Dir: the attach is a no-op and nothing is announced.
	router := NewRouter(newFakeStore(), "test")
	if announced := router.WithLocalServersWrite(LocalServersWriteDeps{}); announced != nil {
		t.Fatalf("empty Dir announced = %v, want nil", announced)
	}
	if res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, `{"name":"Servidor Casa"}`); res.Status != 404 {
		t.Fatalf("create without Dir status = %d, want 404", res.Status)
	}

	// Broken key file: a cipher cannot be ensured, so create
	// stays honest (400 unsupported, nothing written — never a
	// plaintext fallback) and the capability is NOT announced.
	dir := t.TempDir()
	if err := os.WriteFile(store.KeyPath(dir), []byte("not-a-valid-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	router2 := NewRouter(newFakeStore(), "test")
	if announced := router2.WithLocalServersWrite(LocalServersWriteDeps{Dir: dir}); announced != nil {
		t.Fatalf("cipherless attach announced = %v, want nil", announced)
	}
	if hostCapabilityAnnounced(router2, LocalServersCapability) {
		t.Fatal("local-servers-v1 announced without a sealing cipher")
	}
	if res := dispatchJSON(t, router2, "POST", LocalServersCreateRoute, `{"name":"Servidor Casa"}`); res.Status != 400 {
		t.Fatalf("cipherless create status = %d, want 400 unsupported", res.Status)
	}
	if _, err := os.Stat(localServersWriteRegistryPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("cipherless create wrote a registry (stat err = %v), want none", err)
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestLocalServersWriteUnreadableRegistry(t *testing.T) {
	dir := t.TempDir()
	router := localServersWriteRouter(t, dir, localServersWriteCipher(t, dir))
	// Bun goes read-only on a failed parse; writes refuse (409)
	// and leave the damaged file untouched for inspection.
	writeLocalServersRegistry(t, dir, "{nope")
	if res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, `{"name":"Servidor Casa"}`); res.Status != 409 {
		t.Fatalf("create on corrupt registry status = %d, want 409", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", LocalServersDeleteRoute, `{"serverId":"srv-1"}`); res.Status != 409 {
		t.Fatalf("delete on corrupt registry status = %d, want 409", res.Status)
	}
	raw, err := os.ReadFile(localServersWriteRegistryPath(dir))
	if err != nil {
		t.Fatalf("read corrupt registry: %v", err)
	}
	if string(raw) != "{nope" {
		t.Fatalf("corrupt registry was modified: %q", raw)
	}
	// A wrong-version file is unreadable the same way.
	writeLocalServersRegistry(t, dir, `{"version":2,"servers":[]}`)
	if res := dispatchJSON(t, router, "POST", LocalServersCreateRoute, `{"name":"Servidor Casa"}`); res.Status != 409 {
		t.Fatalf("create on v2 registry status = %d, want 409", res.Status)
	}
}

func TestLocalServersWritePinUpdate(t *testing.T) {
	dir := t.TempDir()
	writeLocalServersRegistry(t, dir, `{
		"version": 1,
		"servers": [
			{"id":"dddddddd-4444-4444-8444-444444444444","name":"Pending","createdAt":"2026-01-01T00:00:00.000Z","encryptedSecret":"sealed-sentinel","serverId":null,"fingerprint":null,"publicKey":null}
		]
	}`)
	svc := &localServersWriteService{path: localServersWriteRegistryPath(dir)}

	// First pin stamps the trio verbatim (opaque pass-through)
	// and preserves the sealed secret byte-for-byte.
	if err := svc.pinLocalServer("dddddddd-4444-4444-8444-444444444444", "srv-pinned", "fp-opaque", "pk-opaque"); err != nil {
		t.Fatalf("pin: %v", err)
	}
	file, _ := readLocalServersWriteRegistry(t, dir)
	entry := file.Servers[0]
	if entry.EncryptedSecret != "sealed-sentinel" || entry.Name != "Pending" ||
		entry.ServerID == nil || *entry.ServerID != "srv-pinned" ||
		entry.Fingerprint == nil || *entry.Fingerprint != "fp-opaque" ||
		entry.PublicKey == nil || *entry.PublicKey != "pk-opaque" {
		t.Fatalf("pinned entry = %+v, want trio stamped, secret preserved", entry)
	}
	// Re-pin with the same trio is a no-op; a different trio is
	// the Bun identityNotVerified conflict and writes nothing.
	if err := svc.pinLocalServer("dddddddd-4444-4444-8444-444444444444", "srv-pinned", "fp-opaque", "pk-opaque"); err != nil {
		t.Fatalf("re-pin same: %v", err)
	}
	before, _ := os.ReadFile(localServersWriteRegistryPath(dir))
	if err := svc.pinLocalServer("dddddddd-4444-4444-8444-444444444444", "srv-other", "fp-opaque", "pk-opaque"); err == nil || err.Status != 409 {
		t.Fatalf("re-pin mismatched err = %v, want 409", err)
	}
	after, _ := os.ReadFile(localServersWriteRegistryPath(dir))
	if string(before) != string(after) {
		t.Fatal("mismatched pin modified the registry")
	}
	// Unknown entry id and incomplete pins refuse honestly.
	if err := svc.pinLocalServer("eeeeeeee-5555-4555-8555-555555555555", "srv-x", "fp", "pk"); err == nil || err.Status != 409 {
		t.Fatalf("pin unknown id err = %v, want 409", err)
	}
	if err := svc.pinLocalServer("dddddddd-4444-4444-8444-444444444444", "", "fp", "pk"); err == nil {
		t.Fatal("pin with empty serverId accepted, want refusal")
	}
}
