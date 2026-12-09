// Host key rotation SAFE halves (host-key-rotation-v1, inventory §6
// admin/host, lane L3).
//
// EXECUTION AWAITS AN OWNER DECISION. This file deliberately does NOT
// implement key rotation: no identity key is ever replaced, no
// pending handover is ever persisted by this code, and the
// host-key-rotation-v1 capability is NEVER announced (announcing it
// would promise the app a working rotation). Rotating the host
// identity key is destructive/security-critical (every paired client
// must follow the signed handover chain or lose the host), so the
// execute half stays behind HostKeyRotationDeps.Rotate, a
// coordinator seam that is nil in this lane and may only be wired
// after that decision.
//
// Bun evidence (fork Deivisan/openbot, read-only):
//
//   - Contract (packages/contracts/src/team-protocol/
//     host-key-rotation-v1.ts): exactly ONE route,
//     POST /v1/admin/host/key/rotate, empty body in,
//     {publicKey: string(512)} out. There is no Bun status, prepare
//     or validate route; the routes below decompose the Bun internal
//     phases (see next bullet) into Go safe-half routes that are
//     never announced, so the app never calls them.
//   - Route (src/main/team-api/route-host-key-rotation.ts): when the
//     hostKey admin seam is unwired OR the peer did not claim the
//     capability, it answers 400
//     error.team.hostKeyRotationUnsupported BEFORE requireOwner and
//     before reading the body. Only then requireOwner (403
//     ownerRequired), then rotate().
//   - Producer (src/main/team-store.ts beginKeyRotation /
//     completeKeyRotation / discardKeyRotation /
//     getPendingKeyHandover, driven by host-service.ts
//     #rotateIdentityKeyForOwner under a lock): begin is the prepare
//     half — if a pending handover exists it returns it unchanged
//     (idempotent); otherwise it generates a fresh Ed25519 pair,
//     builds the handover {hostId, issuedAt, previousPublicKey,
//     publicKey}, signs the statement (host-key-handover.ts
//     hostKeyHandoverStatement: JSON ["openbot-host-key-handover-v1",
//     hostId, issuedAt, previousPublicKey, publicKey]) with BOTH the
//     current private key (previousSignature) and the new private
//     key (signature), and stores pendingKeyRotation WITHOUT
//     changing the current publicKey/privateKey or the serverId.
//     complete is the destructive execute half: it requires the
//     pending handover, swaps the keys, deletes the pending entry
//     and persists. The headless host wires neither half of the
//     account-service handover (host-service.ts only attaches
//     admin.hostKey when handOverRemoteHostKey &&
//     registerRemoteHost are set), so in Bun headless the route
//     always answers the pre-confirmation 400 above and the
//     capability stays gated off (team-api-server.ts
//     #servedCapabilities: admin?.hostKey !== undefined).
//
// What is real here (the safe halves, over the team store file):
//
//   - Status (POST /v1/admin/host/key/status, Go safe-half route):
//     the Bun getPendingKeyHandover + identityOf read — serverId,
//     current publicKey, fingerprint (base64url SHA-256 of the
//     publicKey string, team-store.ts fingerprint()), the stored
//     pending handover (validated before it is served), and
//     supported:false (execution is not wired, by design).
//   - Prepare (POST /v1/admin/host/key/prepare, Go safe-half route):
//     the Bun beginKeyRotation computation WITHOUT its persistence
//     step. It computes the signed handover plan in memory only;
//     the team file bytes are never touched (the tests assert this),
//     and plan.Persisted is false. When a pending handover already
//     exists in the file it is validated and returned unchanged
//     with Persisted:true (Bun begin idempotence). Determinism is a
//     seam property: with an injected NewKeyPair and Now (the
//     tests), equal fixtures produce byte-identical plans; the
//     production default generator is crypto/rand, like Bun's
//     generateKeyPairSync.
//   - Validate (POST /v1/admin/host/key/validate, Go safe-half
//     route): structural decode (host-key-handover.ts
//     decodeHostKeyHandover bounds) plus cryptographic verification
//     of BOTH signatures against their stated public keys. Pure:
//     it reads no identity state and writes nothing.
//   - Rotate (POST /v1/admin/host/key/rotate, the Bun route): with
//     no coordinator seam it answers Bun's exact pre-confirmation
//     refusal (400 hostKeyRotationUnsupported text) before any
//     capability, owner or body check, for every caller. That is
//     the documented 400 unsupported behind the coordinator flag
//     seam (Deps.Rotate): a wired handler owns the full Bun order
//     itself (peer capability claim -> requireOwner -> empty body
//     -> account-service handover -> complete) and is only wired
//     after the owner decision.
//
// The identity read mirrors account.loadIdentity's file-level rule
// (openbot-team-server-v2.json; active-account host selection) but
// lives here because account imports teamapi (import cycle); the
// coordinator may later replace it with an account-backed source.
// The private key is used only in-process to sign the prepare
// statement; it is never returned, logged or written by this file.
//
// Gating: status/prepare/validate carry the Admin flag and an
// in-handler owner check (Bun requireOwner on the rotate route;
// local socket never gated; a remote capability list that does not
// claim host-key-rotation-v1 gets the Bun 400 unsupported text).
// The rotate route carries NO Admin flag so the dispatcher cannot
// 403 a member ahead of Bun's pre-gate 400.
package teamapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Capability and routes (host-key-rotation-v1.ts). Only the rotate
// route exists in the Bun codec; status/prepare/validate are the Go
// safe-half decompositions documented in the file header.
const (
	HostKeyRotationCapability      = "host-key-rotation-v1"
	HostKeyRotationRotateRoute     = "/v1/admin/host/key/rotate"
	HostKeyRotationStatusRoute     = "/v1/admin/host/key/status"
	HostKeyRotationPrepareRoute    = "/v1/admin/host/key/prepare"
	HostKeyRotationValidateRoute   = "/v1/admin/host/key/validate"
	hostKeyRotationUnsupportedText = "Server key changes are not supported by this connection."
	hostKeyRotationNotConfigured   = "The team server is not configured."
	hostKeyRotationUnreadable      = "The host identity could not be read."
	hostKeyTeamFileName            = "openbot-team-server-v2.json"

	// Handover bounds (host-key-handover.ts decodeHostKeyHandover).
	hostKeyHandoverHostIDMaxUTF16       = 128
	hostKeyHandoverPublicKeyMaxUTF16    = 512
	hostKeyHandoverSignatureLen         = 86 // base64url of 64 signature bytes
	hostKeyHandoverStatementDomain      = "openbot-host-key-handover-v1"
	hostKeyRotationSignatureInvalidText = "Invalid host key handover signature."
	hostKeyRotationPendingInvalidText   = "The pending server key change is invalid."
	hostKeyRotationKeyGenerationError   = "The new server key could not be generated."
)

// HostKeyHandover is the signed one-step key-change record
// (contracts/host-key-handover.ts HostKeyHandover). It carries only
// public material: both public keys and both signatures.
type HostKeyHandover struct {
	HostID            string `json:"hostId"`
	IssuedAt          int64  `json:"issuedAt"`
	PreviousPublicKey string `json:"previousPublicKey"`
	PublicKey         string `json:"publicKey"`
	PreviousSignature string `json:"previousSignature"`
	Signature         string `json:"signature"`
}

// HostKeyRotationPlan is the computed prepare result: the signed
// handover plus the exact statement that was signed and both
// fingerprints. Persisted reports whether the handover was already
// stored in the team file by a prior begin (Bun idempotence); a
// freshly computed plan is never persisted by this lane.
type HostKeyRotationPlan struct {
	Handover            HostKeyHandover `json:"handover"`
	Statement           string          `json:"statement"`
	PreviousFingerprint string          `json:"previousFingerprint"`
	Fingerprint         string          `json:"fingerprint"`
	Persisted           bool            `json:"persisted"`
}

// HostKeyPairGenerator mints a candidate successor key pair: the
// SPKI PEM public key (Bun generateKeyPairSync spki/pem encoding)
// and the Ed25519 private key. Nil in Deps selects the
// crypto/rand default.
type HostKeyPairGenerator func() (publicKeyPEM string, privateKey ed25519.PrivateKey, err error)

// HostKeyRotationDeps is the attach surface for WithHostKeyRotation.
// Dir is userData (openbot-team-server-v2.json lives there; an empty
// Dir reads as not configured). Now and NewKeyPair are the prepare
// seams (nil = time.Now / crypto/rand generation). Rotate is the
// coordinator execute seam: nil (this lane, pending the owner
// decision) refuses every rotate with Bun's exact pre-confirmation
// 400; a wired handler receives the request unchanged and must
// implement the full Bun gate order itself.
type HostKeyRotationDeps struct {
	Dir        string
	Now        func() time.Time
	NewKeyPair HostKeyPairGenerator
	Rotate     Handler
}

// WithHostKeyRotation attaches the host-key-rotation safe halves
// and declares host-key-rotation-v1 UNANNOUNCED (execution awaits
// the owner decision; announcing would promise rotation). It
// announces nothing and returns an empty list for the daemon log.
// Call it once at startup. Coordinator wiring line:
// router.WithHostKeyRotation(teamapi.HostKeyRotationDeps{Dir:
// userData}).
func (r *Router) WithHostKeyRotation(deps HostKeyRotationDeps) []string {
	svc := &hostKeyRotationService{deps: deps}
	routes := []Route{
		{Method: "POST", Pattern: HostKeyRotationStatusRoute, Capability: HostKeyRotationCapability, Handler: svc.statusHandler, Admin: true},
		{Method: "POST", Pattern: HostKeyRotationPrepareRoute, Capability: HostKeyRotationCapability, Handler: svc.prepareHandler, Admin: true},
		{Method: "POST", Pattern: HostKeyRotationValidateRoute, Capability: HostKeyRotationCapability, Handler: svc.validateHandler, Admin: true},
		{Method: "POST", Pattern: HostKeyRotationRotateRoute, Capability: HostKeyRotationCapability, Handler: svc.rotateHandler()},
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, route := range r.routes {
		if route.Pattern == HostKeyRotationRotateRoute {
			return []string{}
		}
	}
	r.routes = append(r.routes, routes...)
	r.ensureCapabilityDefLocked(HostKeyRotationCapability, routeRefsOf(routes))
	return []string{}
}

type hostKeyRotationService struct {
	deps HostKeyRotationDeps
}

func (s *hostKeyRotationService) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now()
	}
	return time.Now()
}

func (s *hostKeyRotationService) newKeyPair() (string, ed25519.PrivateKey, error) {
	if s.deps.NewKeyPair != nil {
		return s.deps.NewKeyPair()
	}
	return defaultHostKeyPair()
}

// defaultHostKeyPair is Bun generateKeyPairSync("ed25519", spki/pem +
// pkcs8/pem): a fresh crypto/rand Ed25519 pair.
func defaultHostKeyPair() (string, ed25519.PrivateKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(priv.Public())
	if err != nil {
		return "", nil, err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), priv, nil
}

// hostKeyRotationGate mirrors the Bun route gates for the safe
// halves: a peer that sent a capability list without
// host-key-rotation-v1 gets the Bun 400 unsupported text, and a
// remote non-owner peer gets 403 owner_required (Bun requireOwner).
// The local socket (no peer) passes both.
func hostKeyRotationGate(req Request) error {
	if req.Peer.Capabilities != nil && !hasPeerCapability(req, HostKeyRotationCapability) {
		return errUnsupported(hostKeyRotationUnsupportedText)
	}
	if req.Peer.IsRemote() && req.Peer.Role != RoleOwner {
		return errOwnerRequired()
	}
	return nil
}

func hostKeyRotationConflict(message string) *Error {
	return &Error{Code: "conflict", Message: message, Status: http.StatusConflict}
}

// hostKeyRotationIdentity is the file-level identity read: current
// key material plus the stored pending handover, if any. The
// private key never leaves this struct.
type hostKeyRotationIdentity struct {
	serverID      string
	publicKey     string
	privateKeyPEM string
	pending       *HostKeyHandover
}

// readHostKeyRotationIdentity reads openbot-team-server-v2.json
// from dir with account.loadIdentity's host selection (first host
// whose members include activeAccountId, else the first host).
// Missing/unconfigured identity answers the Bun 409
// serverNotConfigured text; an unreadable or corrupt file collapses
// to a generic 409 without leaking paths or parse detail (the
// identity_writer.go ErrIdentityWrite precedent). When the stored
// publicKey is empty it is derived from the private key (Bun pairs
// are always stored together; account.HostPublicKeyPEM parity).
// This function never writes.
func readHostKeyRotationIdentity(dir string) (hostKeyRotationIdentity, error) {
	notConfigured := func() (hostKeyRotationIdentity, error) {
		return hostKeyRotationIdentity{}, hostKeyRotationConflict(hostKeyRotationNotConfigured)
	}
	if dir == "" {
		return notConfigured()
	}
	data, err := os.ReadFile(filepath.Join(dir, hostKeyTeamFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return notConfigured()
		}
		return hostKeyRotationIdentity{}, hostKeyRotationConflict(hostKeyRotationUnreadable)
	}
	var file struct {
		ActiveAccountID string `json:"activeAccountId"`
		Hosts           []struct {
			ServerID   string `json:"serverId"`
			PublicKey  string `json:"publicKey"`
			PrivateKey string `json:"privateKey"`
			Members    []struct {
				AccountID string `json:"accountId"`
			} `json:"members"`
			PendingKeyRotation *struct {
				Handover *HostKeyHandover `json:"handover"`
			} `json:"pendingKeyRotation"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return hostKeyRotationIdentity{}, hostKeyRotationConflict(hostKeyRotationUnreadable)
	}
	hostIdx := -1
	if file.ActiveAccountID != "" {
		for i := range file.Hosts {
			for _, m := range file.Hosts[i].Members {
				if m.AccountID == file.ActiveAccountID {
					hostIdx = i
					break
				}
			}
			if hostIdx >= 0 {
				break
			}
		}
	}
	if hostIdx < 0 {
		hostIdx = 0
	}
	if len(file.Hosts) == 0 {
		return notConfigured()
	}
	host := file.Hosts[hostIdx]
	if strings.TrimSpace(host.ServerID) == "" || strings.TrimSpace(host.PrivateKey) == "" {
		return notConfigured()
	}
	publicKey := host.PublicKey
	if publicKey == "" {
		priv, err := parseHostKeyPrivatePEM(host.PrivateKey)
		if err != nil {
			return hostKeyRotationIdentity{}, hostKeyRotationConflict(hostKeyRotationUnreadable)
		}
		der, err := x509.MarshalPKIXPublicKey(priv.Public())
		if err != nil {
			return hostKeyRotationIdentity{}, hostKeyRotationConflict(hostKeyRotationUnreadable)
		}
		publicKey = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	}
	identity := hostKeyRotationIdentity{
		serverID:      host.ServerID,
		publicKey:     publicKey,
		privateKeyPEM: host.PrivateKey,
	}
	if host.PendingKeyRotation != nil && host.PendingKeyRotation.Handover != nil {
		pending := *host.PendingKeyRotation.Handover
		identity.pending = &pending
	}
	return identity, nil
}

// parseHostKeyPrivatePEM parses a PKCS#8 PEM Ed25519 private key
// (Bun pkcs8/pem encoding). Errors carry no key material.
func parseHostKeyPrivatePEM(encoded string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(encoded))
	if block == nil {
		return nil, errors.New("host key rotation: private key is not PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("host key rotation: private key is not PKCS#8: %w", err)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("host key rotation: private key is not Ed25519")
	}
	return priv, nil
}

// parseHostKeyPublicPEM parses an SPKI PEM Ed25519 public key.
func parseHostKeyPublicPEM(encoded string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(encoded))
	if block == nil {
		return nil, errors.New("host key rotation: public key is not PEM")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("host key rotation: public key is not SPKI: %w", err)
	}
	pub, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("host key rotation: public key is not Ed25519")
	}
	return pub, nil
}

// HostKeyFingerprint is Bun fingerprint(): base64url SHA-256 of the
// publicKey string bytes.
func HostKeyFingerprint(publicKey string) string {
	sum := sha256.Sum256([]byte(publicKey))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// HostKeyHandoverStatement is Bun hostKeyHandoverStatement: the
// JSON array string both keys sign. HTML escaping is disabled to
// match JSON.stringify byte-for-byte on the fields it can carry.
func HostKeyHandoverStatement(hostID string, issuedAt int64, previousPublicKey, publicKey string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([]any{
		hostKeyHandoverStatementDomain,
		hostID,
		issuedAt,
		previousPublicKey,
		publicKey,
	})
	return strings.TrimRight(buf.String(), "\n")
}

func validHostKeyHandoverSignature(encoded string) bool {
	if len(encoded) != hostKeyHandoverSignatureLen {
		return false
	}
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// validateHostKeyHandover is the pure validate half: Bun
// decodeHostKeyHandover bounds, distinct keys, parseable Ed25519
// public keys, and both signatures verified over the statement.
// Failures return plain errors whose messages are the Bun decode
// texts (or the one documented signature text); callers map them to
// the wire status (400 for route input, 409 for stored state).
func validateHostKeyHandover(h HostKeyHandover) error {
	invalid := func(field string) error {
		return fmt.Errorf("Invalid host key handover %s.", field)
	}
	if h.HostID == "" || utf16Len(h.HostID) > hostKeyHandoverHostIDMaxUTF16 {
		return invalid("hostId")
	}
	if h.IssuedAt < 0 {
		return invalid("issuedAt")
	}
	if h.PreviousPublicKey == "" || utf16Len(h.PreviousPublicKey) > hostKeyHandoverPublicKeyMaxUTF16 {
		return invalid("previousPublicKey")
	}
	if h.PublicKey == "" || utf16Len(h.PublicKey) > hostKeyHandoverPublicKeyMaxUTF16 {
		return invalid("publicKey")
	}
	if !validHostKeyHandoverSignature(h.PreviousSignature) {
		return invalid("previousSignature")
	}
	if !validHostKeyHandoverSignature(h.Signature) {
		return invalid("signature")
	}
	if h.PreviousPublicKey == h.PublicKey {
		return invalid("publicKey")
	}
	previousPub, err := parseHostKeyPublicPEM(h.PreviousPublicKey)
	if err != nil {
		return invalid("previousPublicKey")
	}
	newPub, err := parseHostKeyPublicPEM(h.PublicKey)
	if err != nil {
		return invalid("publicKey")
	}
	statement := []byte(HostKeyHandoverStatement(h.HostID, h.IssuedAt, h.PreviousPublicKey, h.PublicKey))
	previousSig, err := base64.RawURLEncoding.DecodeString(h.PreviousSignature)
	if err != nil || len(previousSig) != ed25519.SignatureSize {
		return invalid("previousSignature")
	}
	if !ed25519.Verify(previousPub, statement, previousSig) {
		return errors.New(hostKeyRotationSignatureInvalidText)
	}
	sig, err := base64.RawURLEncoding.DecodeString(h.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return invalid("signature")
	}
	if !ed25519.Verify(newPub, statement, sig) {
		return errors.New(hostKeyRotationSignatureInvalidText)
	}
	return nil
}

// ValidateHostKeyHandover is the exported pure validator (the
// coordinator seam for the future account-service handover check):
// it accepts exactly the handovers the prepare half can mint.
func ValidateHostKeyHandover(h HostKeyHandover) error {
	return validateHostKeyHandover(h)
}

// PrepareHostKeyRotation is the pure prepare computation (Bun
// beginKeyRotation minus persistence): sign the statement with the
// current private key and the candidate private key and return the
// plan. It writes nothing. Errors are safe to surface: they name
// the failing field, never key material or paths.
func PrepareHostKeyRotation(serverID, currentPublicKey, currentPrivateKeyPEM, newPublicKey string, newPrivateKey ed25519.PrivateKey, issuedAt int64) (HostKeyRotationPlan, error) {
	handoverText := func(field string) error {
		return fmt.Errorf("Invalid host key handover %s.", field)
	}
	if serverID == "" || utf16Len(serverID) > hostKeyHandoverHostIDMaxUTF16 {
		return HostKeyRotationPlan{}, handoverText("hostId")
	}
	if currentPublicKey == "" || utf16Len(currentPublicKey) > hostKeyHandoverPublicKeyMaxUTF16 {
		return HostKeyRotationPlan{}, handoverText("previousPublicKey")
	}
	if newPublicKey == "" || utf16Len(newPublicKey) > hostKeyHandoverPublicKeyMaxUTF16 {
		return HostKeyRotationPlan{}, handoverText("publicKey")
	}
	if issuedAt < 0 {
		return HostKeyRotationPlan{}, handoverText("issuedAt")
	}
	if currentPublicKey == newPublicKey {
		return HostKeyRotationPlan{}, handoverText("publicKey")
	}
	if len(newPrivateKey) != ed25519.PrivateKeySize {
		return HostKeyRotationPlan{}, errors.New(hostKeyRotationKeyGenerationError)
	}
	currentPrivate, err := parseHostKeyPrivatePEM(currentPrivateKeyPEM)
	if err != nil {
		return HostKeyRotationPlan{}, hostKeyRotationConflict(hostKeyRotationUnreadable)
	}
	statement := HostKeyHandoverStatement(serverID, issuedAt, currentPublicKey, newPublicKey)
	message := []byte(statement)
	handover := HostKeyHandover{
		HostID:            serverID,
		IssuedAt:          issuedAt,
		PreviousPublicKey: currentPublicKey,
		PublicKey:         newPublicKey,
		PreviousSignature: base64.RawURLEncoding.EncodeToString(ed25519.Sign(currentPrivate, message)),
		Signature:         base64.RawURLEncoding.EncodeToString(ed25519.Sign(newPrivateKey, message)),
	}
	if err := validateHostKeyHandover(handover); err != nil {
		return HostKeyRotationPlan{}, err
	}
	return HostKeyRotationPlan{
		Handover:            handover,
		Statement:           statement,
		PreviousFingerprint: HostKeyFingerprint(currentPublicKey),
		Fingerprint:         HostKeyFingerprint(newPublicKey),
		Persisted:           false,
	}, nil
}

// pendingPlan validates a stored pending handover and wraps it as
// the (already persisted) plan Bun beginKeyRotation returns for an
// existing pending entry.
func pendingPlan(pending HostKeyHandover) (HostKeyRotationPlan, error) {
	if err := validateHostKeyHandover(pending); err != nil {
		return HostKeyRotationPlan{}, hostKeyRotationConflict(hostKeyRotationPendingInvalidText)
	}
	return HostKeyRotationPlan{
		Handover:            pending,
		Statement:           HostKeyHandoverStatement(pending.HostID, pending.IssuedAt, pending.PreviousPublicKey, pending.PublicKey),
		PreviousFingerprint: HostKeyFingerprint(pending.PreviousPublicKey),
		Fingerprint:         HostKeyFingerprint(pending.PublicKey),
		Persisted:           true,
	}, nil
}

// statusHandler serves POST /v1/admin/host/key/status {} ->
// {supported:false, serverId, publicKey, fingerprint, pending}.
// supported is always false in this lane: execution is unwired
// pending the owner decision.
func (s *hostKeyRotationService) statusHandler(ctx context.Context, req Request) (Result, error) {
	if err := hostKeyRotationGate(req); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	identity, err := readHostKeyRotationIdentity(s.deps.Dir)
	if err != nil {
		return Result{}, err
	}
	var pending *HostKeyHandover
	if identity.pending != nil {
		if _, err := pendingPlan(*identity.pending); err != nil {
			return Result{}, err
		}
		pending = identity.pending
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"supported":   false,
		"serverId":    identity.serverID,
		"publicKey":   identity.publicKey,
		"fingerprint": HostKeyFingerprint(identity.publicKey),
		"pending":     pending,
	}}, nil
}

// prepareHandler serves POST /v1/admin/host/key/prepare {} -> the
// HostKeyRotationPlan. The team file is only read; a fresh plan is
// computed in memory and persisted:false says so.
func (s *hostKeyRotationService) prepareHandler(ctx context.Context, req Request) (Result, error) {
	if err := hostKeyRotationGate(req); err != nil {
		return Result{}, err
	}
	if err := decodeEmptyBody(req.Body); err != nil {
		return Result{}, err
	}
	identity, err := readHostKeyRotationIdentity(s.deps.Dir)
	if err != nil {
		return Result{}, err
	}
	if identity.pending != nil {
		plan, err := pendingPlan(*identity.pending)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: plan}, nil
	}
	newPublicKey, newPrivateKey, err := s.newKeyPair()
	if err != nil {
		return Result{}, hostKeyRotationConflict(hostKeyRotationKeyGenerationError)
	}
	plan, err := PrepareHostKeyRotation(
		identity.serverID,
		identity.publicKey,
		identity.privateKeyPEM,
		newPublicKey,
		newPrivateKey,
		s.now().UnixMilli(),
	)
	if err != nil {
		// Stored-state problems (a corrupt fixture key, an oversize
		// stored public key) are a 409 on this route, never a 500:
		// the prepare inputs come from the team file, not the
		// caller, so the Bun decode texts ride a conflict here.
		var rpcErr *Error
		if errors.As(err, &rpcErr) {
			return Result{}, rpcErr
		}
		return Result{}, hostKeyRotationConflict(err.Error())
	}
	return Result{Status: http.StatusOK, Body: plan}, nil
}

// validateHandler serves POST /v1/admin/host/key/validate
// {handover} -> {valid:true, hostId, issuedAt, previousPublicKey,
// publicKey, previousFingerprint, fingerprint}. Structural or
// cryptographic failures are honest 400s.
func (s *hostKeyRotationService) validateHandler(ctx context.Context, req Request) (Result, error) {
	if err := hostKeyRotationGate(req); err != nil {
		return Result{}, err
	}
	raw, err := decodeExactBody(req.Body, "handover")
	if err != nil {
		return Result{}, err
	}
	var handover HostKeyHandover
	dec := json.NewDecoder(bytes.NewReader(raw["handover"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&handover); err != nil {
		return Result{}, errInvalid("Invalid host key handover.")
	}
	if err := validateHostKeyHandover(handover); err != nil {
		return Result{}, errInvalid(err.Error())
	}
	return Result{Status: http.StatusOK, Body: map[string]any{
		"valid":               true,
		"hostId":              handover.HostID,
		"issuedAt":            handover.IssuedAt,
		"previousPublicKey":   handover.PreviousPublicKey,
		"publicKey":           handover.PublicKey,
		"previousFingerprint": HostKeyFingerprint(handover.PreviousPublicKey),
		"fingerprint":         HostKeyFingerprint(handover.PublicKey),
	}}, nil
}

// rotateHandler is the Bun /v1/admin/host/key/rotate route. With no
// coordinator seam it answers Bun's exact pre-confirmation refusal
// (route-host-key-rotation.ts: the hostKey/capability gate throws
// 400 before requireOwner and before the body is read) for every
// caller. A wired Deps.Rotate handler owns the full Bun order and
// is only wired after the owner decision.
func (s *hostKeyRotationService) rotateHandler() Handler {
	if s.deps.Rotate != nil {
		return s.deps.Rotate
	}
	return func(ctx context.Context, req Request) (Result, error) {
		return Result{}, errUnsupported(hostKeyRotationUnsupportedText)
	}
}
