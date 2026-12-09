package teamapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Hermetic host-key-rotation-v1 tests: synthetic Ed25519 keys from
// fixed seeds in t.TempDir() only. No real identity file is ever
// read or written; several tests assert the fixture file bytes are
// unchanged after status/prepare/validate/rotate.

const keyRotationFixtureIssuedAtMs = 1735689600000 // 2025-01-01T00:00:00Z

func keyRotationSeedKey(t *testing.T, seedByte byte) (string, ed25519.PrivateKey) {
	t.Helper()
	seed := bytes.Repeat([]byte{seedByte}, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		t.Fatalf("marshal fixture public key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), priv
}

func keyRotationPrivatePEM(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal fixture private key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// keyRotationFixtureFile writes a synthetic Bun-shaped team store
// and returns (dir, fileBytes, currentPublicPEM).
func keyRotationFixtureFile(t *testing.T, pending *HostKeyHandover, corruptPrivate bool) (string, []byte, string) {
	t.Helper()
	dir := t.TempDir()
	currentPub, currentPriv := keyRotationSeedKey(t, 0x11)
	privatePEM := keyRotationPrivatePEM(t, currentPriv)
	if corruptPrivate {
		privatePEM = "not a pem"
	}
	host := map[string]any{
		"serverId":   "host-fixture-1",
		"serverName": "Fixture Host",
		"publicKey":  currentPub,
		"privateKey": privatePEM,
		"members":    []map[string]any{{"id": "m-owner", "accountId": "acct-1", "role": "owner"}},
	}
	if pending != nil {
		candidatePub, candidatePriv := keyRotationSeedKey(t, 0x22)
		host["pendingKeyRotation"] = map[string]any{
			"publicKey":  candidatePub,
			"privateKey": keyRotationPrivatePEM(t, candidatePriv),
			"handover":   pending,
		}
	}
	raw, err := json.Marshal(map[string]any{
		"version":         2,
		"activeAccountId": "acct-1",
		"hosts":           []map[string]any{host},
	})
	if err != nil {
		t.Fatalf("marshal fixture team file: %v", err)
	}
	path := filepath.Join(dir, hostKeyTeamFileName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write fixture team file: %v", err)
	}
	return dir, raw, currentPub
}

// keyRotationCandidate is the fixed successor pair injected through
// the NewKeyPair seam so prepare plans are deterministic.
func keyRotationCandidate() (string, ed25519.PrivateKey, error) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x22}, ed25519.SeedSize))
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		return "", nil, err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), priv, nil
}

func keyRotationRouter(t *testing.T, dir string) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithHostKeyRotation(HostKeyRotationDeps{
		Dir: dir,
		Now: func() time.Time {
			return time.UnixMilli(keyRotationFixtureIssuedAtMs)
		},
		NewKeyPair: keyRotationCandidate,
	})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none (execution awaits owner decision)", announced)
	}
	if hostCapabilityAnnounced(router, HostKeyRotationCapability) {
		t.Fatal("host-key-rotation-v1 announced; announcing would promise rotation")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithHostKeyRotation: %v", err)
	}
	return router
}

func keyRotationAssertFileUnchanged(t *testing.T, dir string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, hostKeyTeamFileName))
	if err != nil {
		t.Fatalf("read fixture team file: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("team file mutated:\n got %s\nwant %s", got, want)
	}
}

func keyRotationError(t *testing.T, res Result) (string, string) {
	t.Helper()
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal error body: %v", err)
	}
	var shaped struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &shaped); err != nil {
		t.Fatalf("decode error body %s: %v", raw, err)
	}
	return shaped.Error.Code, shaped.Error.Message
}

func keyRotationFlipSignature(sig string) string {
	first := byte('A')
	if sig[0] == 'A' {
		first = 'B'
	}
	return string(first) + sig[1:]
}

func keyRotationExpectedFingerprint(publicKey string) string {
	sum := sha256.Sum256([]byte(publicKey))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type wireKeyRotationStatus struct {
	Supported   bool             `json:"supported"`
	ServerID    string           `json:"serverId"`
	PublicKey   string           `json:"publicKey"`
	Fingerprint string           `json:"fingerprint"`
	Pending     *HostKeyHandover `json:"pending"`
}

func TestKeyRotationStatusPrepareDoNotMutateFile(t *testing.T) {
	dir, fixtureBytes, currentPub := keyRotationFixtureFile(t, nil, false)
	router := keyRotationRouter(t, dir)
	candidatePub, _, err := keyRotationCandidate()
	if err != nil {
		t.Fatalf("candidate pair: %v", err)
	}

	// Status: honest read, execution unsupported, nothing pending.
	res := dispatchJSON(t, router, "POST", HostKeyRotationStatusRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("status status = %d, want 200 (%v)", res.Status, res.Body)
	}
	status := decodeMemoryBody[wireKeyRotationStatus](t, res)
	if status.Supported {
		t.Fatal("status.supported = true, want false (execution unwired)")
	}
	if status.ServerID != "host-fixture-1" || status.PublicKey != currentPub ||
		status.Fingerprint != keyRotationExpectedFingerprint(currentPub) || status.Pending != nil {
		t.Fatalf("status = %+v, want fixture identity, no pending", status)
	}

	// Prepare: deterministic plan from the injected pair + clock.
	res = dispatchJSON(t, router, "POST", HostKeyRotationPrepareRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("prepare status = %d, want 200 (%v)", res.Status, res.Body)
	}
	plan := decodeMemoryBody[HostKeyRotationPlan](t, res)
	if plan.Persisted {
		t.Fatal("plan.Persisted = true, want false (prepare writes nothing)")
	}
	h := plan.Handover
	if h.HostID != "host-fixture-1" || h.IssuedAt != keyRotationFixtureIssuedAtMs ||
		h.PreviousPublicKey != currentPub || h.PublicKey != candidatePub {
		t.Fatalf("plan handover = %+v, want fixture->candidate at fixture time", h)
	}
	if plan.PreviousFingerprint != keyRotationExpectedFingerprint(currentPub) ||
		plan.Fingerprint != keyRotationExpectedFingerprint(candidatePub) {
		t.Fatalf("plan fingerprints = %s/%s, want fixture/candidate", plan.PreviousFingerprint, plan.Fingerprint)
	}
	// Independent statement + signature recomputation.
	rawStatement, err := json.Marshal([]any{
		"openbot-host-key-handover-v1", h.HostID, h.IssuedAt, h.PreviousPublicKey, h.PublicKey,
	})
	if err != nil {
		t.Fatalf("marshal expected statement: %v", err)
	}
	if plan.Statement != string(rawStatement) {
		t.Fatalf("plan.Statement = %q, want %q", plan.Statement, rawStatement)
	}
	for _, tc := range []struct {
		name string
		pub  string
		sig  string
	}{
		{"previous", h.PreviousPublicKey, h.PreviousSignature},
		{"new", h.PublicKey, h.Signature},
	} {
		parsed, err := parseHostKeyPublicPEM(tc.pub)
		if err != nil {
			t.Fatalf("%s public key parse: %v", tc.name, err)
		}
		sigBytes, err := base64.RawURLEncoding.DecodeString(tc.sig)
		if err != nil {
			t.Fatalf("%s signature decode: %v", tc.name, err)
		}
		if !ed25519.Verify(parsed, []byte(plan.Statement), sigBytes) {
			t.Fatalf("%s signature does not verify over the statement", tc.name)
		}
	}
	if err := ValidateHostKeyHandover(h); err != nil {
		t.Fatalf("ValidateHostKeyHandover(plan) = %v, want nil", err)
	}

	// Determinism: a second prepare computes the identical plan.
	res2 := dispatchJSON(t, router, "POST", HostKeyRotationPrepareRoute, `{}`)
	plan2 := decodeMemoryBody[HostKeyRotationPlan](t, res2)
	if plan2 != plan {
		t.Fatalf("second prepare differs:\n got %+v\nwant %+v", plan2, plan)
	}

	// The whole point of the safe half: the key file is untouched.
	keyRotationAssertFileUnchanged(t, dir, fixtureBytes)
}

func TestKeyRotationValidateRoute(t *testing.T) {
	dir, fixtureBytes, currentPub := keyRotationFixtureFile(t, nil, false)
	router := keyRotationRouter(t, dir)
	candidatePub, candidatePriv, err := keyRotationCandidate()
	if err != nil {
		t.Fatalf("candidate pair: %v", err)
	}
	_, currentPriv := keyRotationSeedKey(t, 0x11)
	plan, err := PrepareHostKeyRotation(
		"host-fixture-1", currentPub, keyRotationPrivatePEM(t, currentPriv),
		candidatePub, candidatePriv, keyRotationFixtureIssuedAtMs,
	)
	if err != nil {
		t.Fatalf("PrepareHostKeyRotation: %v", err)
	}
	validBody, err := json.Marshal(map[string]any{"handover": plan.Handover})
	if err != nil {
		t.Fatalf("marshal validate body: %v", err)
	}
	res := dispatchJSON(t, router, "POST", HostKeyRotationValidateRoute, string(validBody))
	if res.Status != 200 {
		t.Fatalf("validate status = %d, want 200 (%v)", res.Status, res.Body)
	}
	validated := decodeMemoryBody[struct {
		Valid               bool   `json:"valid"`
		PreviousFingerprint string `json:"previousFingerprint"`
		Fingerprint         string `json:"fingerprint"`
	}](t, res)
	if !validated.Valid ||
		validated.PreviousFingerprint != keyRotationExpectedFingerprint(currentPub) ||
		validated.Fingerprint != keyRotationExpectedFingerprint(candidatePub) {
		t.Fatalf("validated = %+v, want valid fixture->candidate", validated)
	}

	sameKey := plan.Handover
	sameKey.PublicKey = sameKey.PreviousPublicKey
	sameKeyBytes, _ := json.Marshal(map[string]any{"handover": sameKey})
	tamperedPrev := plan.Handover
	tamperedPrev.PreviousSignature = keyRotationFlipSignature(tamperedPrev.PreviousSignature)
	tamperedPrevBody, _ := json.Marshal(map[string]any{"handover": tamperedPrev})
	tamperedNew := plan.Handover
	tamperedNew.Signature = keyRotationFlipSignature(tamperedNew.Signature)
	tamperedNewBody, _ := json.Marshal(map[string]any{"handover": tamperedNew})
	badCharset := plan.Handover
	badCharset.Signature = strings.Repeat("+", 86)
	badCharsetBody, _ := json.Marshal(map[string]any{"handover": badCharset})
	negativeIssued := plan.Handover
	negativeIssued.IssuedAt = -1
	negativeBody, _ := json.Marshal(map[string]any{"handover": negativeIssued})
	oversize := plan.Handover
	oversize.PublicKey = strings.Repeat("A", 513)
	oversizeBody, _ := json.Marshal(map[string]any{"handover": oversize})

	invalids := []string{
		string(sameKeyBytes),
		string(tamperedPrevBody),
		string(tamperedNewBody),
		string(badCharsetBody),
		string(negativeBody),
		string(oversizeBody),
		`{}`,
		`{"handover":{}}`,
		`{"handover":null}`,
		`{"handover":{"hostId":"host-fixture-1","issuedAt":1.5,"previousPublicKey":"x","publicKey":"y","previousSignature":"z","signature":"w"}}`,
		`{"handover":{"hostId":"host-fixture-1","issuedAt":1,"previousPublicKey":"x","publicKey":"y","previousSignature":"z","signature":"w","extra":1}}`,
		`{"handover":{},"extra":1}`,
		`[]`,
	}
	for _, body := range invalids {
		if res := dispatchJSON(t, router, "POST", HostKeyRotationValidateRoute, body); res.Status != 400 {
			t.Errorf("validate %s status = %d, want 400 (%v)", body, res.Status, res.Body)
		}
	}

	// Same-key handovers are rejected even when both signatures are
	// cryptographically valid for the statement.
	statement := HostKeyHandoverStatement("host-fixture-1", 7, currentPub, currentPub)
	sameKeySigned := HostKeyHandover{
		HostID:            "host-fixture-1",
		IssuedAt:          7,
		PreviousPublicKey: currentPub,
		PublicKey:         currentPub,
		PreviousSignature: base64.RawURLEncoding.EncodeToString(ed25519.Sign(currentPriv, []byte(statement))),
		Signature:         base64.RawURLEncoding.EncodeToString(ed25519.Sign(currentPriv, []byte(statement))),
	}
	if err := ValidateHostKeyHandover(sameKeySigned); err == nil {
		t.Fatal("ValidateHostKeyHandover accepted a same-key handover")
	}

	keyRotationAssertFileUnchanged(t, dir, fixtureBytes)
}

func TestKeyRotationExecuteRefusal(t *testing.T) {
	dir, fixtureBytes, _ := keyRotationFixtureFile(t, nil, false)
	router := keyRotationRouter(t, dir)
	ctx := context.Background()

	// Local socket, owner peer, member peer and garbage body all
	// get Bun's exact pre-confirmation refusal: the gate precedes
	// requireOwner and the body read (route-host-key-rotation.ts).
	for _, tc := range []struct {
		name string
		res  Result
	}{
		{"local empty body", dispatchJSON(t, router, "POST", HostKeyRotationRotateRoute, `{}`)},
		{"local garbage body", dispatchJSON(t, router, "POST", HostKeyRotationRotateRoute, `{`)},
		{"member peer", router.DispatchPeer(ctx, "POST", HostKeyRotationRotateRoute, memberPeer("member"), json.RawMessage(`{}`))},
		{"admin peer", router.DispatchPeer(ctx, "POST", HostKeyRotationRotateRoute, memberPeer("admin"), json.RawMessage(`{}`))},
		{"owner peer", router.DispatchPeer(ctx, "POST", HostKeyRotationRotateRoute, memberPeer("owner"), json.RawMessage(`{}`))},
	} {
		code, message := keyRotationError(t, tc.res)
		if tc.res.Status != 400 || code != "unsupported" || message != hostKeyRotationUnsupportedText {
			t.Errorf("%s: rotate = %d %s %q, want 400 unsupported Bun text", tc.name, tc.res.Status, code, message)
		}
	}

	// Without the attach the route does not exist at all.
	fresh := NewRouter(newFakeStore(), "test")
	if res := dispatchJSON(t, fresh, "POST", HostKeyRotationRotateRoute, `{}`); res.Status != 404 {
		t.Fatalf("unattached rotate status = %d, want 404", res.Status)
	}

	keyRotationAssertFileUnchanged(t, dir, fixtureBytes)
}

func TestKeyRotationGatesAndErrors(t *testing.T) {
	dir, fixtureBytes, _ := keyRotationFixtureFile(t, nil, false)
	router := keyRotationRouter(t, dir)
	ctx := context.Background()

	// Remote member: dispatcher Admin gate 403 on the safe halves.
	for _, pattern := range []string{HostKeyRotationStatusRoute, HostKeyRotationPrepareRoute, HostKeyRotationValidateRoute} {
		res := router.DispatchPeer(ctx, "POST", pattern, memberPeer("member"), json.RawMessage(`{}`))
		if res.Status != 403 {
			t.Errorf("member %s status = %d, want 403", pattern, res.Status)
		}
	}
	// Remote admin (not owner): in-handler Bun requireOwner 403.
	res := router.DispatchPeer(ctx, "POST", HostKeyRotationStatusRoute, memberPeer("admin"), json.RawMessage(`{}`))
	code, _ := keyRotationError(t, res)
	if res.Status != 403 || code != "owner_required" {
		t.Fatalf("admin status = %d code %s, want 403 owner_required", res.Status, code)
	}
	// Owner peer without the capability claim: Bun 400 gate.
	ownerNoClaim := memberPeer("owner")
	ownerNoClaim.Capabilities = []string{"some-other-capability-v1"}
	res = router.DispatchPeer(ctx, "POST", HostKeyRotationStatusRoute, ownerNoClaim, json.RawMessage(`{}`))
	code, message := keyRotationError(t, res)
	if res.Status != 400 || code != "unsupported" || message != hostKeyRotationUnsupportedText {
		t.Fatalf("owner-no-claim status = %d %s %q, want Bun 400 gate", res.Status, code, message)
	}
	// Owner peer with the claim passes.
	ownerClaim := memberPeer("owner")
	ownerClaim.Capabilities = []string{HostKeyRotationCapability}
	res = router.DispatchPeer(ctx, "POST", HostKeyRotationStatusRoute, ownerClaim, json.RawMessage(`{}`))
	if res.Status != 200 {
		t.Fatalf("owner-with-claim status = %d, want 200 (%v)", res.Status, res.Body)
	}

	// Non-empty bodies are rejected on the read/prepare routes.
	if res := dispatchJSON(t, router, "POST", HostKeyRotationStatusRoute, `{"x":1}`); res.Status != 400 {
		t.Fatalf("status with body = %d, want 400", res.Status)
	}
	if res := dispatchJSON(t, router, "POST", HostKeyRotationPrepareRoute, `{"x":1}`); res.Status != 400 {
		t.Fatalf("prepare with body = %d, want 400", res.Status)
	}

	// No identity file: status/prepare answer the Bun 409
	// not-configured text (validate is pure and still works).
	emptyRouter := keyRotationRouter(t, t.TempDir())
	res = dispatchJSON(t, emptyRouter, "POST", HostKeyRotationStatusRoute, `{}`)
	code, message = keyRotationError(t, res)
	if res.Status != 409 || code != "conflict" || message != hostKeyRotationNotConfigured {
		t.Fatalf("unconfigured status = %d %s %q, want 409 conflict Bun text", res.Status, code, message)
	}
	if res := dispatchJSON(t, emptyRouter, "POST", HostKeyRotationPrepareRoute, `{}`); res.Status != 409 {
		t.Fatalf("unconfigured prepare = %d, want 409", res.Status)
	}

	// Corrupt stored private key: prepare cannot sign (409), while
	// status still serves the stored public identity.
	corruptDir, corruptBytes, _ := keyRotationFixtureFile(t, nil, true)
	corruptRouter := keyRotationRouter(t, corruptDir)
	if res := dispatchJSON(t, corruptRouter, "POST", HostKeyRotationStatusRoute, `{}`); res.Status != 200 {
		t.Fatalf("corrupt-private status = %d, want 200", res.Status)
	}
	res = dispatchJSON(t, corruptRouter, "POST", HostKeyRotationPrepareRoute, `{}`)
	code, message = keyRotationError(t, res)
	if res.Status != 409 || message != hostKeyRotationUnreadable {
		t.Fatalf("corrupt-private prepare = %d %s %q, want 409 unreadable", res.Status, code, message)
	}
	keyRotationAssertFileUnchanged(t, corruptDir, corruptBytes)
	keyRotationAssertFileUnchanged(t, dir, fixtureBytes)
}

func TestKeyRotationPendingIdempotence(t *testing.T) {
	// Mint a valid pending handover for the fixture identity.
	_, _, currentPub := keyRotationFixtureFile(t, nil, false)
	_, currentPriv := keyRotationSeedKey(t, 0x11)
	candidatePub, candidatePriv, err := keyRotationCandidate()
	if err != nil {
		t.Fatalf("candidate pair: %v", err)
	}
	plan, err := PrepareHostKeyRotation(
		"host-fixture-1", currentPub, keyRotationPrivatePEM(t, currentPriv),
		candidatePub, candidatePriv, keyRotationFixtureIssuedAtMs,
	)
	if err != nil {
		t.Fatalf("PrepareHostKeyRotation: %v", err)
	}

	// A stored pending handover is served by status and returned
	// unchanged (persisted:true) by prepare — Bun begin idempotence.
	dir, fixtureBytes, _ := keyRotationFixtureFile(t, &plan.Handover, false)
	router := keyRotationRouter(t, dir)
	res := dispatchJSON(t, router, "POST", HostKeyRotationStatusRoute, `{}`)
	status := decodeMemoryBody[wireKeyRotationStatus](t, res)
	if res.Status != 200 || status.Pending == nil || *status.Pending != plan.Handover {
		t.Fatalf("status with pending = %d %+v, want stored handover", res.Status, status.Pending)
	}
	res = dispatchJSON(t, router, "POST", HostKeyRotationPrepareRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("prepare with pending = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeMemoryBody[HostKeyRotationPlan](t, res)
	if !got.Persisted || got.Handover != plan.Handover {
		t.Fatalf("prepare with pending = %+v persisted=%v, want stored plan persisted", got.Handover, got.Persisted)
	}
	keyRotationAssertFileUnchanged(t, dir, fixtureBytes)

	// A tampered stored pending handover is refused honestly (409)
	// by both status and prepare instead of being served.
	tampered := plan.Handover
	tampered.Signature = keyRotationFlipSignature(tampered.Signature)
	tamperDir, tamperBytes, _ := keyRotationFixtureFile(t, &tampered, false)
	tamperRouter := keyRotationRouter(t, tamperDir)
	for _, pattern := range []string{HostKeyRotationStatusRoute, HostKeyRotationPrepareRoute} {
		res := dispatchJSON(t, tamperRouter, "POST", pattern, `{}`)
		_, message := keyRotationError(t, res)
		if res.Status != 409 || message != hostKeyRotationPendingInvalidText {
			t.Errorf("tampered pending %s = %d %q, want 409 invalid-pending", pattern, res.Status, message)
		}
	}
	keyRotationAssertFileUnchanged(t, tamperDir, tamperBytes)
}
