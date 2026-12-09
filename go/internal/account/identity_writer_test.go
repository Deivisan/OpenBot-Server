package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// --- identity writer (host-admin-v1 + host-appearance-v1 seam) ----------------

// writeIdentityTeamFile writes a team store carrying unknown fields
// at every level (top, host, member) plus a pendingKeyRotation the
// writer must never touch. mutate may preset serverLogo /
// serverAppearance on the host record.
func writeIdentityTeamFile(t *testing.T, dir string, h testHost, mutate func(host map[string]any)) {
	t.Helper()
	host := map[string]any{
		"version":            1,
		"serverId":           h.id,
		"serverName":         h.name,
		"enabledOnLaunch":    false,
		"publicKey":          h.pubPEM,
		"privateKey":         h.privPEM,
		"futureHostField":    []any{1, 2.5, "x"},
		"pendingKeyRotation": map[string]any{"note": "keep-me"},
		"members": []any{
			map[string]any{
				"id": h.ownerID, "accountId": h.ownerAcct, "role": "owner",
				"futureMemberField": true,
			},
			map[string]any{"id": "member-2", "accountId": "acct-2", "role": "member"},
		},
		"invites":  []any{},
		"sessions": []any{},
	}
	if mutate != nil {
		mutate(host)
	}
	file := map[string]any{
		"version":         2,
		"activeAccountId": h.ownerAcct,
		"futureTopField":  map[string]any{"v": 1},
		"hosts":           []any{host},
	}
	raw, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, TeamFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func loadIdentityWriterClient(t *testing.T, dir string) *Client {
	t.Helper()
	c, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.HostID() == "" || c.HostName() == "" {
		t.Fatalf("loaded identity empty: %q %q", c.HostID(), c.HostName())
	}
	return c
}

func readIdentityTeamRaw(t *testing.T, dir string) (map[string]any, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, TeamFileName))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("team file is not JSON after write: %v", err)
	}
	hosts, ok := top["hosts"].([]any)
	if !ok || len(hosts) == 0 {
		t.Fatalf("team file hosts shape: %v", top["hosts"])
	}
	host, ok := hosts[0].(map[string]any)
	if !ok {
		t.Fatalf("team file host shape: %T", hosts[0])
	}
	return top, host
}

var (
	identityWriterPNG  = append([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, []byte("png-payload")...)
	identityWriterJPEG = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, []byte("jpeg-payload")...)
)

func TestIdentityWriterNamePreservesUnknownFields(t *testing.T) {
	dir := t.TempDir()
	h := newTestHost(t)
	writeIdentityTeamFile(t, dir, h, nil)
	c := loadIdentityWriterClient(t, dir)
	w := NewIdentityWriter(c)
	ctx := context.Background()

	name := "Nova Casa"
	if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{ServerName: &name}); err != nil {
		t.Fatalf("UpdateHostIdentity: %v", err)
	}
	if got := c.HostName(); got != "Nova Casa" {
		t.Fatalf("HostName() = %q, want Nova Casa (cache update)", got)
	}

	top, host := readIdentityTeamRaw(t, dir)
	if host["serverName"] != "Nova Casa" {
		t.Fatalf("stored serverName = %v, want Nova Casa", host["serverName"])
	}
	// Unknown fields survive at every level, verbatim.
	if got, _ := top["futureTopField"].(map[string]any)["v"]; got != float64(1) {
		t.Fatalf("futureTopField lost: %v", top["futureTopField"])
	}
	if got := fmt.Sprint(host["futureHostField"]); got != "[1 2.5 x]" {
		t.Fatalf("futureHostField = %s, want [1 2.5 x]", got)
	}
	if got, _ := host["pendingKeyRotation"].(map[string]any)["note"]; got != "keep-me" {
		t.Fatalf("pendingKeyRotation touched: %v", host["pendingKeyRotation"])
	}
	members := host["members"].([]any)
	owner := members[0].(map[string]any)
	if owner["futureMemberField"] != true || owner["privateKey"] != nil {
		// (privateKey lives on the host, not the member — sanity.)
		t.Fatalf("owner member changed: %v", owner)
	}
	if host["privateKey"] != h.privPEM || host["publicKey"] != h.pubPEM {
		t.Fatal("host keys changed by a name-only update")
	}
	if top["activeAccountId"] != h.ownerAcct {
		t.Fatalf("activeAccountId = %v, want %s", top["activeAccountId"], h.ownerAcct)
	}
	// The team file holds the private key: 0600 after the write.
	info, err := os.Stat(filepath.Join(dir, TeamFileName))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("team file mode = %o, want 600", perm)
	}

	// Round-trip: a fresh Load reads the new name.
	c2 := loadIdentityWriterClient(t, dir)
	if got := c2.HostName(); got != "Nova Casa" {
		t.Fatalf("HostName() after reload = %q, want Nova Casa", got)
	}
}

func TestIdentityWriterSlugAndLengthFailures(t *testing.T) {
	dir := t.TempDir()
	h := newTestHost(t)
	writeIdentityTeamFile(t, dir, h, nil)
	c := loadIdentityWriterClient(t, dir)
	w := NewIdentityWriter(c)
	ctx := context.Background()

	failures := []struct {
		name string
		want error
	}{
		{"abc", ErrInvalidServerNameLength},
		{strings.Repeat("a", 33), ErrInvalidServerNameLength},
		{"ééééé", ErrInvalidServerNameLength}, // 5 UTF-16 units trimmed
		{"!!!!!!", ErrInvalidServerNameSlug},  // slug "" < 6
		{"a!b!c!", ErrInvalidServerNameSlug},  // slug "a-b-c" is 5
		{"😀😀😀", ErrInvalidServerNameSlug},     // 6 UTF-16 units, slug ""
		{"------", ErrInvalidServerNameSlug},  // slug ""
	}
	for _, tc := range failures {
		if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{ServerName: &tc.name}); !errors.Is(err, tc.want) {
			t.Errorf("name %q err = %v, want %v", tc.name, err, tc.want)
		}
	}
	// Nothing was persisted or cached by the failures.
	_, host := readIdentityTeamRaw(t, dir)
	if host["serverName"] != h.name {
		t.Fatalf("serverName after failures = %v, want unchanged %q", host["serverName"], h.name)
	}
	if got := c.HostName(); got != h.name {
		t.Fatalf("HostName() after failures = %q, want unchanged %q", got, h.name)
	}

	// Accented and combining-mark names slug to >= 6 and store
	// trimmed (NFKD: Café -> cafe).
	for _, valid := range []struct{ in, stored string }{
		{"  Café Teste  ", "Café Teste"},
		{"Cafe\u0301 Nome", "Cafe\u0301 Nome"},
		{"Ｆｕｌｌ Ｎａｍｅ", "Ｆｕｌｌ Ｎａｍｅ"},
	} {
		if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{ServerName: &valid.in}); err != nil {
			t.Errorf("valid name %q: %v", valid.in, err)
			continue
		}
		if got := c.HostName(); got != valid.stored {
			t.Errorf("HostName() = %q, want %q", got, valid.stored)
		}
	}
}

func TestIdentityWriterLogoLifecycle(t *testing.T) {
	dir := t.TempDir()
	h := newTestHost(t)
	writeIdentityTeamFile(t, dir, h, nil)
	c := loadIdentityWriterClient(t, dir)
	w := NewIdentityWriter(c)
	ctx := context.Background()
	logoRoot := filepath.Join(dir, TeamFileName+".assets", "logo")

	// Set a PNG logo: file at <uuid>.png (0600, dir 0700), ref in store.
	png := &teamapi.HostIdentityLogoUpdate{MimeType: "image/png", Data: identityWriterPNG}
	if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{Logo: png}); err != nil {
		t.Fatalf("set png logo: %v", err)
	}
	_, host := readIdentityTeamRaw(t, dir)
	logoRef, ok := host["serverLogo"].(map[string]any)
	if !ok {
		t.Fatalf("serverLogo missing after set: %v", host)
	}
	version1 := logoRef["version"].(string)
	if logoRef["mimeType"] != "image/png" || version1 == "" || w.LogoVersion() != version1 {
		t.Fatalf("logo ref = %v, cache = %q", logoRef, w.LogoVersion())
	}
	pngPath := filepath.Join(logoRoot, version1+".png")
	data, err := os.ReadFile(pngPath)
	if err != nil || string(data) != string(identityWriterPNG) {
		t.Fatalf("logo file = %q, %v; want the png bytes", data, err)
	}
	if info, err := os.Stat(pngPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("logo file mode = %v, %v; want 600", info, err)
	}
	if info, err := os.Stat(logoRoot); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("logo dir mode = %v, %v; want 700", info, err)
	}

	// A bad-signature direct call is refused and changes nothing.
	bad := &teamapi.HostIdentityLogoUpdate{MimeType: "image/png", Data: identityWriterJPEG}
	if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{Logo: bad}); !errors.Is(err, ErrInvalidIdentityLogo) {
		t.Fatalf("bad-signature logo err = %v, want ErrInvalidIdentityLogo", err)
	}
	if w.LogoVersion() != version1 {
		t.Fatalf("logo cache changed on refusal: %q", w.LogoVersion())
	}

	// Replace with JPEG: new <uuid>.jpg, old png retired.
	jpeg := &teamapi.HostIdentityLogoUpdate{MimeType: "image/jpeg", Data: identityWriterJPEG}
	if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{Logo: jpeg}); err != nil {
		t.Fatalf("replace with jpeg: %v", err)
	}
	_, host = readIdentityTeamRaw(t, dir)
	version2 := host["serverLogo"].(map[string]any)["version"].(string)
	if version2 == version1 {
		t.Fatal("logo version did not rotate on replace")
	}
	if _, err := os.Stat(pngPath); !os.IsNotExist(err) {
		t.Fatalf("replaced png still present (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(logoRoot, version2+".jpg")); err != nil {
		t.Fatalf("jpeg logo missing: %v", err)
	}

	// Clear: key deleted, file removed, cache empty.
	clear := &teamapi.HostIdentityLogoUpdate{Clear: true}
	if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{Logo: clear}); err != nil {
		t.Fatalf("clear logo: %v", err)
	}
	_, host = readIdentityTeamRaw(t, dir)
	if _, present := host["serverLogo"]; present {
		t.Fatalf("serverLogo present after clear: %v", host["serverLogo"])
	}
	if w.LogoVersion() != "" {
		t.Fatalf("logo cache after clear = %q, want empty", w.LogoVersion())
	}
	if _, err := os.Stat(filepath.Join(logoRoot, version2+".jpg")); !os.IsNotExist(err) {
		t.Fatalf("cleared jpeg still present (%v)", err)
	}
}

func TestIdentityWriterAppearanceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	h := newTestHost(t)
	writeIdentityTeamFile(t, dir, h, nil)
	c := loadIdentityWriterClient(t, dir)
	w := NewIdentityWriter(c)
	ctx := context.Background()

	color := "#12b886"
	app := &teamapi.ServerAppearance{Shape: "hexagone", Color: &color}
	if err := w.UpdateHostAppearance(ctx, app); err != nil {
		t.Fatalf("set appearance: %v", err)
	}
	_, host := readIdentityTeamRaw(t, dir)
	stored, ok := host["serverAppearance"].(map[string]any)
	if !ok || stored["shape"] != "hexagone" || stored["color"] != "#12b886" {
		t.Fatalf("stored appearance = %v", host["serverAppearance"])
	}
	// Cache returns a copy: mutating it must not poison the writer.
	got := w.Appearance()
	if got == nil || got.Shape != "hexagone" || got.Color == nil || *got.Color != "#12b886" {
		t.Fatalf("Appearance() = %+v", got)
	}
	*got.Color = "#000000"
	got.Shape = "nuage"
	if again := w.Appearance(); again.Shape != "hexagone" || *again.Color != "#12b886" {
		t.Fatalf("cache poisoned through Appearance(): %+v", again)
	}

	// Color-null set, then clear (nil) deletes the key.
	if err := w.UpdateHostAppearance(ctx, &teamapi.ServerAppearance{Shape: "squircle"}); err != nil {
		t.Fatalf("set color-null appearance: %v", err)
	}
	_, host = readIdentityTeamRaw(t, dir)
	stored = host["serverAppearance"].(map[string]any)
	if stored["shape"] != "squircle" || stored["color"] != nil {
		t.Fatalf("stored color-null appearance = %v", stored)
	}
	if err := w.UpdateHostAppearance(ctx, nil); err != nil {
		t.Fatalf("clear appearance: %v", err)
	}
	_, host = readIdentityTeamRaw(t, dir)
	if _, present := host["serverAppearance"]; present {
		t.Fatalf("serverAppearance present after clear: %v", host["serverAppearance"])
	}
	if w.Appearance() != nil {
		t.Fatalf("Appearance() after clear = %+v, want nil", w.Appearance())
	}

	// Invalid direct call refused, store unchanged (still cleared).
	badColor := "#12B886" // uppercase: Bun COLOR_PATTERN is lowercase-only
	bad := &teamapi.ServerAppearance{Shape: "hexagone", Color: &badColor}
	if err := w.UpdateHostAppearance(ctx, bad); !errors.Is(err, ErrInvalidServerAppearance) {
		t.Fatalf("uppercase color err = %v, want ErrInvalidServerAppearance", err)
	}
	if err := w.UpdateHostAppearance(ctx, &teamapi.ServerAppearance{Shape: "planta"}); !errors.Is(err, ErrInvalidServerAppearance) {
		t.Fatalf("unknown shape err = %v, want ErrInvalidServerAppearance", err)
	}
	_, host = readIdentityTeamRaw(t, dir)
	if _, present := host["serverAppearance"]; present {
		t.Fatal("appearance stored after refusals")
	}
}

func TestIdentityWriterNoIdentity(t *testing.T) {
	ctx := context.Background()
	name := "Valid Name"
	logo := &teamapi.HostIdentityLogoUpdate{MimeType: "image/png", Data: identityWriterPNG}

	// Signed-out load (empty userData): no identity configured.
	c, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load empty dir: %v", err)
	}
	w := NewIdentityWriter(c)
	if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{ServerName: &name}); !errors.Is(err, ErrIdentityNotConfigured) {
		t.Fatalf("name update without identity err = %v, want ErrIdentityNotConfigured", err)
	}
	if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{Logo: logo}); !errors.Is(err, ErrIdentityNotConfigured) {
		t.Fatalf("logo update without identity err = %v, want ErrIdentityNotConfigured", err)
	}
	if err := w.UpdateHostAppearance(ctx, &teamapi.ServerAppearance{Shape: "galet"}); !errors.Is(err, ErrIdentityNotConfigured) {
		t.Fatalf("appearance update without identity err = %v, want ErrIdentityNotConfigured", err)
	}

	// Nil client: usable writer, same refusal, no panic.
	nilWriter := NewIdentityWriter(nil)
	if nilWriter == nil {
		t.Fatal("NewIdentityWriter(nil) = nil, want a usable writer")
	}
	if err := nilWriter.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{ServerName: &name}); !errors.Is(err, ErrIdentityNotConfigured) {
		t.Fatalf("nil-client update err = %v, want ErrIdentityNotConfigured", err)
	}
	if nilWriter.LogoVersion() != "" || nilWriter.Appearance() != nil {
		t.Fatal("nil-client getters not empty")
	}
}

func TestIdentityWriterErrorsLeakNoSecrets(t *testing.T) {
	dir := t.TempDir()
	h := newTestHost(t)
	writeIdentityTeamFile(t, dir, h, nil)
	c := loadIdentityWriterClient(t, dir)
	w := NewIdentityWriter(c)
	ctx := context.Background()

	badName := "!!!!!!"
	oversize := append(append([]byte{}, identityWriterPNG...), make([]byte, teamapi.HostIdentityLogoMaxBytes)...)
	errs := []error{
		w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{ServerName: &badName}),
		w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{Logo: &teamapi.HostIdentityLogoUpdate{MimeType: "image/png", Data: oversize}}),
		w.UpdateHostAppearance(ctx, &teamapi.ServerAppearance{Shape: "planta"}),
	}
	for _, err := range errs {
		if err == nil {
			t.Fatal("expected an error, got nil")
		}
		text := err.Error()
		if strings.Contains(text, h.privPEM) || strings.Contains(text, "PRIVATE KEY") ||
			strings.Contains(text, dir) || strings.Contains(text, h.pubPEM) {
			t.Fatalf("error leaks secret/path material: %q", text)
		}
	}
}

func TestIdentityWriterConcurrentNameUpdates(t *testing.T) {
	dir := t.TempDir()
	h := newTestHost(t)
	writeIdentityTeamFile(t, dir, h, nil)
	c := loadIdentityWriterClient(t, dir)
	w := NewIdentityWriter(c)
	ctx := context.Background()

	names := []string{"Casa Um CP", "Casa Dois CP", "Casa Tres CP", "Casa Quatro"}
	var wg sync.WaitGroup
	for i := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			for range 5 {
				if err := w.UpdateHostIdentity(ctx, teamapi.HostIdentityUpdate{ServerName: &name}); err != nil {
					t.Errorf("concurrent update %q: %v", name, err)
					return
				}
			}
		}(names[i])
	}
	wg.Wait()

	_, host := readIdentityTeamRaw(t, dir)
	final, _ := host["serverName"].(string)
	known := false
	for _, n := range names {
		if final == n {
			known = true
		}
	}
	if !known {
		t.Fatalf("final serverName = %q, want one of %v", final, names)
	}
	if got := c.HostName(); got != final {
		t.Fatalf("cache HostName() = %q, stored = %q (diverged)", got, final)
	}
}
