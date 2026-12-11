package vault

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Limits from ipc-vault.ts and the vault-v1..v4 codecs.
const (
	// ItemLimit is VAULT_WIRE_ITEM_LIMIT (5_000).
	ItemLimit = 5000
	// TextLimit is VAULT_TEXT_LIMIT (512): website, username, label,
	// nameOnCard, contact fields, addedBy.
	TextLimit = 512
	// NotesLimit is VAULT_NOTES_LIMIT (4_096).
	NotesLimit = 4096
	// PasswordLimit is VAULT_PASSWORD_LIMIT (1_024).
	PasswordLimit = 1024
	// APIKeyLimit is VAULT_API_KEY_LIMIT (8_192).
	APIKeyLimit = 8192
	// APIKeyNameLimit is the apiKey name limit (64).
	APIKeyNameLimit = 64
	// FillSiteLimit is VAULT_FILL_SITE_LIMIT (100).
	FillSiteLimit = 100
	// AgentScopeLimit is VAULT_AGENT_SCOPE_LIMIT (1_000).
	AgentScopeLimit = 1000
	// AgentIDLimit is VAULT_AGENT_ID_LIMIT (128).
	AgentIDLimit = 128
	// TwoStepKeyLimit is the twoStepKey save limit (1_024, vault-v3).
	TwoStepKeyLimit = 1024
	// CardNumberLimit is the card number save limit (32).
	CardNumberLimit = 32
	// CardSecurityCodeLimit is the card security code save limit (8).
	CardSecurityCodeLimit = 8
	// StoreVersion is the on-disk vault.json version.
	StoreVersion = 1
	// StoreFileName is the vault JSON store file in userData. The exact Bun
	// vault store file name is not visible in the available fork sources;
	// see doc.go.
	StoreFileName = "vault.json"
)

// Kind is a vault item kind (VaultItemKind in ipc-vault.ts).
type Kind string

const (
	KindLogin   Kind = "login"
	KindCard    Kind = "card"
	KindContact Kind = "contact"
	KindAPIKey  Kind = "apiKey"
)

// Status is the vault state status (VaultStatus in ipc-vault.ts).
type Status string

const (
	// StatusReady is reported when the store loads (even when empty).
	StatusReady Status = "ready"
	// StatusUnavailable is reported when the vault has no usable keystore.
	// The Go host always has the obk1 file key, so this status is only
	// reachable when the caller constructs a State by hand; it is kept so
	// the wire enum stays complete.
	StatusUnavailable Status = "unavailable"
	// StatusUnreadable is reported when the store file exists but cannot
	// be parsed or decrypted.
	StatusUnreadable Status = "unreadable"
)

var (
	// ErrNotFound is returned when an item id is unknown.
	ErrNotFound = errors.New("vault: item not found")
	// ErrValidation is returned when a save input breaks a wire limit.
	ErrValidation = errors.New("vault: invalid input")
	// ErrUnreadable is returned when the store is unreadable; only Reset
	// (recovery) is allowed in that state.
	ErrUnreadable = errors.New("vault: vault store is unreadable")
	// ErrLimit is returned when the vault already holds ItemLimit items.
	ErrLimit = errors.New("vault: vault item limit reached")
	// ErrNoSecret is returned when the requested secret is absent.
	ErrNoSecret = errors.New("vault: item has no such secret")
	// ErrField is returned for an unknown secret field or a field that
	// does not belong to the item kind.
	ErrField = errors.New("vault: invalid secret field")
)

// SecretField is a revealable secret field (VaultSecretField in
// ipc-vault.ts). twoStepKey is deliberately absent: it is used through
// Codes, never revealed.
type SecretField string

const (
	FieldPassword     SecretField = "password"
	FieldNumber       SecretField = "number"
	FieldSecurityCode SecretField = "securityCode"
	FieldKey          SecretField = "key"
)

// ContactFields holds the contact-kind fields (VaultContactFields in
// ipc-vault.ts). It is embedded in Item and SaveInput; Label doubles as
// the card label.
type ContactFields struct {
	Label      string `json:"label,omitempty"`
	FullName   string `json:"fullName,omitempty"`
	Address    string `json:"address,omitempty"`
	Address2   string `json:"address2,omitempty"`
	City       string `json:"city,omitempty"`
	Region     string `json:"region,omitempty"`
	PostalCode string `json:"postalCode,omitempty"`
	Country    string `json:"country,omitempty"`
	Phone      string `json:"phone,omitempty"`
	Email      string `json:"email,omitempty"`
}

// Item is one stored vault entry. Secret fields hold base64 obk1 sealed
// values (empty when the item has no secret); they are never exposed in
// summaries — see Summary.
type Item struct {
	ContactFields

	ID      string   `json:"id"`
	Kind    Kind     `json:"kind"`
	AddedBy string   `json:"addedBy,omitempty"`
	Agents  []string `json:"agents,omitempty"`

	// Login.
	Website    string `json:"website,omitempty"`
	Username   string `json:"username,omitempty"`
	Notes      string `json:"notes,omitempty"`
	Password   string `json:"password,omitempty"`   // sealed
	TwoStepKey string `json:"twoStepKey,omitempty"` // sealed

	// Card.
	NameOnCard       string   `json:"nameOnCard,omitempty"`
	Brand            string   `json:"brand,omitempty"` // visa|mastercard|amex|discover, "" = unknown
	Last4            string   `json:"last4,omitempty"`
	ExpMonth         int      `json:"expMonth,omitempty"`
	ExpYear          int      `json:"expYear,omitempty"`
	BillingContactID string   `json:"billingContactId,omitempty"`
	FillSites        []string `json:"fillSites,omitempty"`
	Number           string   `json:"number,omitempty"`       // sealed
	SecurityCode     string   `json:"securityCode,omitempty"` // sealed

	// ApiKey.
	Name string `json:"name,omitempty"`
	Key  string `json:"key,omitempty"` // sealed
}

// firstSealed returns the first non-empty sealed secret, or "".
func (it *Item) firstSealed() string {
	for _, s := range []string{it.Password, it.TwoStepKey, it.Number, it.SecurityCode, it.Key} {
		if s != "" {
			return s
		}
	}
	return ""
}

// ItemSummary is the wire summary of an item (VaultItemSummary in
// ipc-vault.ts): public fields only, secrets replaced by has* booleans.
// MarshalJSON emits exactly the per-kind fields the wire decoders require
// (brand and billingContactId are present as null for cards with no value;
// fillSites is always an array for cards).
type ItemSummary struct {
	ContactFields

	ID      string
	Kind    Kind
	AddedBy string
	Agents  []string

	// Login.
	Website     string
	Username    string
	Notes       string
	HasPassword bool
	HasTwoStep  bool

	// Card.
	NameOnCard       string
	Brand            *string
	Last4            string
	ExpMonth         int
	ExpYear          int
	BillingContactID *string
	FillSites        []string

	// ApiKey.
	Name   string
	HasKey bool
}

// MarshalJSON emits the per-kind wire shape.
func (s ItemSummary) MarshalJSON() ([]byte, error) {
	m := map[string]any{
		"id":   s.ID,
		"kind": string(s.Kind),
	}
	if s.AddedBy != "" {
		m["addedBy"] = s.AddedBy
	}
	if len(s.Agents) > 0 {
		m["agents"] = s.Agents
	}
	switch s.Kind {
	case KindLogin:
		m["website"] = s.Website
		m["username"] = s.Username
		m["notes"] = s.Notes
		m["hasPassword"] = s.HasPassword
		m["hasTwoStep"] = s.HasTwoStep
	case KindCard:
		m["label"] = s.Label
		m["nameOnCard"] = s.NameOnCard
		m["brand"] = s.Brand
		m["last4"] = s.Last4
		m["expMonth"] = s.ExpMonth
		m["expYear"] = s.ExpYear
		m["billingContactId"] = s.BillingContactID
		fill := s.FillSites
		if fill == nil {
			fill = []string{}
		}
		m["fillSites"] = fill
	case KindContact:
		m["label"] = s.Label
		m["fullName"] = s.FullName
		m["address"] = s.Address
		m["address2"] = s.Address2
		m["city"] = s.City
		m["region"] = s.Region
		m["postalCode"] = s.PostalCode
		m["country"] = s.Country
		m["phone"] = s.Phone
		m["email"] = s.Email
	case KindAPIKey:
		m["name"] = s.Name
		m["notes"] = s.Notes
		m["hasKey"] = s.HasKey
	}
	return json.Marshal(m)
}

// Summary builds the wire summary of an item (secrets never leave).
func (it *Item) Summary() ItemSummary {
	s := ItemSummary{ID: it.ID, Kind: it.Kind, AddedBy: it.AddedBy}
	s.Agents = append([]string(nil), it.Agents...)
	s.ContactFields = it.ContactFields
	switch it.Kind {
	case KindLogin:
		s.Website, s.Username, s.Notes = it.Website, it.Username, it.Notes
		s.HasPassword = it.Password != ""
		s.HasTwoStep = it.TwoStepKey != ""
	case KindCard:
		s.NameOnCard = it.NameOnCard
		if it.Brand != "" {
			b := it.Brand
			s.Brand = &b
		}
		s.Last4 = it.Last4
		s.ExpMonth, s.ExpYear = it.ExpMonth, it.ExpYear
		if it.BillingContactID != "" {
			b := it.BillingContactID
			s.BillingContactID = &b
		}
		s.FillSites = append([]string(nil), it.FillSites...)
	case KindAPIKey:
		s.Name, s.Notes = it.Name, it.Notes
		s.HasKey = it.Key != ""
	}
	return s
}

// SaveInput is one upsert (VaultSaveInput in ipc-vault.ts). A nil ID creates
// a new item. A nil secret pointer keeps the existing secret on update and
// means "absent" on create; a non-nil pointer (even "") sets it. A nil
// BillingContactID clears the billing contact (the wire field is nullable,
// not optional); nil Agents keeps the existing scope on update.
type SaveInput struct {
	ContactFields

	Kind Kind
	ID   *string

	AddedBy string
	Agents  []string

	// Login.
	Website    string
	Username   string
	Notes      string
	Password   *string
	TwoStepKey *string

	// Card.
	NameOnCard       string
	ExpMonth         int
	ExpYear          int
	BillingContactID *string
	Number           *string
	SecurityCode     *string
	FillSites        []string

	// ApiKey.
	Name string
	Key  *string
}

// State is the wire vault state (VaultState in ipc-vault.ts).
type State struct {
	Status Status        `json:"status"`
	Items  []ItemSummary `json:"items"`
}

// storeDoc is the on-disk vault.json layout.
type storeDoc struct {
	Version int     `json:"version"`
	Items   []*Item `json:"items"`
}

// Vault is the local vault over one userData dir.
type Vault struct {
	mu      sync.Mutex
	dir     string
	path    string
	cipher  *store.Cipher
	items   []*Item
	status  Status
	loadErr error
}

// New opens the vault in dir: it ensures the obk1 key file exists and loads
// the store file. A missing store file is an empty ready vault. A store
// file that cannot be parsed or decrypted yields status unreadable (New
// still succeeds; only Reset recovers it).
func New(dir string) (*Vault, error) {
	cipher, err := store.EnsureCipher(store.KeyPath(dir))
	if err != nil {
		return nil, err
	}
	v := &Vault{
		dir:    dir,
		path:   filepath.Join(dir, StoreFileName),
		cipher: cipher,
		status: StatusReady,
	}
	v.load()
	return v, nil
}

// StorePath returns the vault JSON store file path.
func (v *Vault) StorePath() string { return v.path }

// KeyPath returns the obk1 key file path this vault uses.
func (v *Vault) KeyPath() string { return v.cipher.KeyPath() }

// MadeKeyFile reports whether New created the key file.
func (v *Vault) MadeKeyFile() bool { return v.cipher.MadeKeyFile() }

// Status returns the current vault status.
func (v *Vault) Status() Status {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.status
}

// LoadError returns the error that made the vault unreadable, or nil.
func (v *Vault) LoadError() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.loadErr
}

// State returns the wire state (summaries only, never secrets).
func (v *Vault) State() State {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.stateLocked()
}

func (v *Vault) stateLocked() State {
	items := make([]ItemSummary, 0, len(v.items))
	for _, it := range v.items {
		items = append(items, it.Summary())
	}
	return State{Status: v.status, Items: items}
}

// Save creates or updates one item and returns the new state.
func (v *Vault) Save(in SaveInput) (State, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.status == StatusUnreadable {
		return State{}, ErrUnreadable
	}
	if err := validateSave(in); err != nil {
		return State{}, err
	}
	isNew := in.ID == nil || *in.ID == ""
	var it *Item
	var idx int
	if isNew {
		if len(v.items) >= ItemLimit {
			return State{}, ErrLimit
		}
		it = &Item{ID: newID(), Kind: in.Kind}
	} else {
		idx = v.indexLocked(*in.ID)
		if idx < 0 {
			return State{}, ErrNotFound
		}
		it = v.items[idx]
		if it.Kind != in.Kind {
			return State{}, fmt.Errorf("%w: kind mismatch for item %s", ErrValidation, *in.ID)
		}
	}
	// Work on a copy so a failed seal or persist leaves the stored item
	// untouched.
	next := *it
	if err := v.applySave(&next, in); err != nil {
		return State{}, err
	}
	if isNew {
		v.items = append(v.items, &next)
	} else {
		old := v.items[idx]
		v.items[idx] = &next
		if err := v.persistLocked(); err != nil {
			v.items[idx] = old
			return State{}, err
		}
		return v.stateLocked(), nil
	}
	if err := v.persistLocked(); err != nil {
		v.items = v.items[:len(v.items)-1]
		return State{}, err
	}
	return v.stateLocked(), nil
}

// Delete removes one item and returns the new state.
func (v *Vault) Delete(id string) (State, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.status == StatusUnreadable {
		return State{}, ErrUnreadable
	}
	idx := v.indexLocked(id)
	if idx < 0 {
		return State{}, ErrNotFound
	}
	removed := v.items[idx]
	v.items = append(append([]*Item{}, v.items[:idx]...), v.items[idx+1:]...)
	if err := v.persistLocked(); err != nil {
		v.items = append(v.items, nil)
		copy(v.items[idx+1:], v.items[idx:])
		v.items[idx] = removed
		return State{}, err
	}
	return v.stateLocked(), nil
}

// Reveal decrypts and returns one secret field of an item.
func (v *Vault) Reveal(id string, field SecretField) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.status == StatusUnreadable {
		return "", ErrUnreadable
	}
	it := v.findLocked(id)
	if it == nil {
		return "", ErrNotFound
	}
	var sealed string
	switch field {
	case FieldPassword:
		if it.Kind != KindLogin {
			return "", fmt.Errorf("%w: password belongs to login items", ErrField)
		}
		sealed = it.Password
	case FieldNumber:
		if it.Kind != KindCard {
			return "", fmt.Errorf("%w: number belongs to card items", ErrField)
		}
		sealed = it.Number
	case FieldSecurityCode:
		if it.Kind != KindCard {
			return "", fmt.Errorf("%w: securityCode belongs to card items", ErrField)
		}
		sealed = it.SecurityCode
	case FieldKey:
		if it.Kind != KindAPIKey {
			return "", fmt.Errorf("%w: key belongs to apiKey items", ErrField)
		}
		sealed = it.Key
	default:
		return "", fmt.Errorf("%w: %q", ErrField, field)
	}
	if sealed == "" {
		return "", ErrNoSecret
	}
	return v.cipher.Open(sealed)
}

// Reset clears every item (the key file is untouched) and returns the new
// state. On an unreadable store Reset is the recovery path: it clears the
// corrupt file and returns the vault to ready.
func (v *Vault) Reset() (State, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.items = []*Item{}
	if err := v.persistLocked(); err != nil {
		return State{}, err
	}
	v.status = StatusReady
	v.loadErr = nil
	return v.stateLocked(), nil
}

// Codes returns the live two-step (TOTP) codes for every login item that
// has a twoStepKey (vault-v3 codes route). Items whose key cannot be
// decrypted or decoded are skipped; the list is never failed by one bad
// key. now is injected so the codes are testable; pass time.Now in
// production.
func (v *Vault) Codes(now time.Time) TwoStepCodes {
	v.mu.Lock()
	defer v.mu.Unlock()
	codes := TwoStepCodes{Codes: []TwoStepCode{}}
	if v.status == StatusUnreadable {
		return codes
	}
	for _, it := range v.items {
		if it.Kind != KindLogin || it.TwoStepKey == "" {
			continue
		}
		secret, err := v.cipher.Open(it.TwoStepKey)
		if err != nil {
			continue
		}
		key, err := decodeBase32Secret(secret)
		if err != nil {
			continue
		}
		code, period, remaining := totpAt(key, now)
		codes.Codes = append(codes.Codes, TwoStepCode{
			ID:          it.ID,
			Code:        code,
			Period:      period,
			RemainingMs: remaining,
		})
	}
	return codes
}

// load reads the store file into memory. A missing file is an empty vault.
// A bad version or a sealed secret that does not open under the current key
// marks the vault unreadable.
func (v *Vault) load() {
	var doc storeDoc
	if err := store.ReadJSON(v.path, &doc); err != nil {
		if os.IsNotExist(err) {
			v.items = nil
			return
		}
		v.status = StatusUnreadable
		v.loadErr = err
		return
	}
	if doc.Version != StoreVersion {
		v.status = StatusUnreadable
		v.loadErr = fmt.Errorf("vault: unsupported store version %d", doc.Version)
		return
	}
	v.items = doc.Items
	for _, it := range v.items {
		sealed := it.firstSealed()
		if sealed == "" {
			continue
		}
		if _, err := v.cipher.Open(sealed); err != nil {
			v.status = StatusUnreadable
			v.loadErr = err
			v.items = nil
			return
		}
		break
	}
}

func (v *Vault) persistLocked() error {
	return store.WriteJSONAtomic(v.path, storeDoc{Version: StoreVersion, Items: v.items}, 0o600)
}

func (v *Vault) findLocked(id string) *Item {
	if idx := v.indexLocked(id); idx >= 0 {
		return v.items[idx]
	}
	return nil
}

func (v *Vault) indexLocked(id string) int {
	for i, it := range v.items {
		if it.ID == id {
			return i
		}
	}
	return -1
}

func (v *Vault) sealOrEmpty(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	return v.cipher.Seal(plain)
}

// applySave copies the input into it. Nil secret pointers keep the
// existing sealed value; non-nil pointers (even "") set it. Nil
// BillingContactID clears the billing contact; nil Agents keeps the
// existing scope.
func (v *Vault) applySave(it *Item, in SaveInput) error {
	it.AddedBy = in.AddedBy
	if in.Agents != nil {
		it.Agents = append([]string(nil), in.Agents...)
	}
	switch in.Kind {
	case KindLogin:
		it.Website, it.Username, it.Notes = in.Website, in.Username, in.Notes
		if in.Password != nil {
			sealed, err := v.sealOrEmpty(*in.Password)
			if err != nil {
				return err
			}
			it.Password = sealed
		}
		if in.TwoStepKey != nil {
			sealed, err := v.sealOrEmpty(*in.TwoStepKey)
			if err != nil {
				return err
			}
			it.TwoStepKey = sealed
		}
	case KindCard:
		it.Label, it.NameOnCard = in.Label, in.NameOnCard
		it.ExpMonth, it.ExpYear = in.ExpMonth, in.ExpYear
		it.BillingContactID = strOrEmpty(in.BillingContactID)
		if in.FillSites != nil {
			it.FillSites = append([]string(nil), in.FillSites...)
		}
		if in.Number != nil {
			sealed, err := v.sealOrEmpty(*in.Number)
			if err != nil {
				return err
			}
			it.Number = sealed
			it.Brand = cardBrand(*in.Number)
			it.Last4 = last4(*in.Number)
		}
		if in.SecurityCode != nil {
			sealed, err := v.sealOrEmpty(*in.SecurityCode)
			if err != nil {
				return err
			}
			it.SecurityCode = sealed
		}
	case KindContact:
		it.ContactFields = in.ContactFields
	case KindAPIKey:
		it.Name, it.Notes = in.Name, in.Notes
		if in.Key != nil {
			sealed, err := v.sealOrEmpty(*in.Key)
			if err != nil {
				return err
			}
			it.Key = sealed
		}
	}
	return nil
}

func validateSave(in SaveInput) error {
	switch in.Kind {
	case KindLogin, KindCard, KindContact, KindAPIKey:
	default:
		return fmt.Errorf("%w: unknown kind %q", ErrValidation, in.Kind)
	}
	if err := checkText("addedBy", in.AddedBy); err != nil {
		return err
	}
	if err := validateAgents(in.Agents); err != nil {
		return err
	}
	switch in.Kind {
	case KindLogin:
		if err := checkText("website", in.Website); err != nil {
			return err
		}
		if err := checkText("username", in.Username); err != nil {
			return err
		}
		if utf16Units(in.Notes) > NotesLimit {
			return fmt.Errorf("%w: notes exceeds %d characters", ErrValidation, NotesLimit)
		}
		if in.Password != nil && utf16Units(*in.Password) > PasswordLimit {
			return fmt.Errorf("%w: password exceeds %d characters", ErrValidation, PasswordLimit)
		}
		if in.TwoStepKey != nil && utf16Units(*in.TwoStepKey) > TwoStepKeyLimit {
			return fmt.Errorf("%w: twoStepKey exceeds %d characters", ErrValidation, TwoStepKeyLimit)
		}
	case KindCard:
		if err := checkText("label", in.Label); err != nil {
			return err
		}
		if err := checkText("nameOnCard", in.NameOnCard); err != nil {
			return err
		}
		if in.ExpMonth < 1 || in.ExpMonth > 12 {
			return fmt.Errorf("%w: expMonth must be 1..12", ErrValidation)
		}
		if in.ExpYear < 0 {
			return fmt.Errorf("%w: expYear must be >= 0", ErrValidation)
		}
		if len(in.FillSites) > FillSiteLimit {
			return fmt.Errorf("%w: fillSites exceeds %d entries", ErrValidation, FillSiteLimit)
		}
		for _, site := range in.FillSites {
			if err := checkText("fillSite", site); err != nil {
				return err
			}
		}
		if in.Number != nil && *in.Number != "" && len(onlyDigits(*in.Number)) < 4 {
			return fmt.Errorf("%w: number needs at least 4 digits for last4", ErrValidation)
		}
		if in.Number != nil && utf16Units(*in.Number) > CardNumberLimit {
			return fmt.Errorf("%w: number exceeds %d characters", ErrValidation, CardNumberLimit)
		}
		if in.SecurityCode != nil && utf16Units(*in.SecurityCode) > CardSecurityCodeLimit {
			return fmt.Errorf("%w: securityCode exceeds %d characters", ErrValidation, CardSecurityCodeLimit)
		}
	case KindContact:
		for _, field := range []struct {
			name  string
			value string
		}{
			{"label", in.Label},
			{"fullName", in.FullName},
			{"address", in.Address},
			{"address2", in.Address2},
			{"city", in.City},
			{"region", in.Region},
			{"postalCode", in.PostalCode},
			{"country", in.Country},
			{"phone", in.Phone},
			{"email", in.Email},
		} {
			if err := checkText(field.name, field.value); err != nil {
				return err
			}
		}
	case KindAPIKey:
		if !apiKeyNamePattern.MatchString(in.Name) {
			return fmt.Errorf("%w: name must match %s", ErrValidation, apiKeyNamePattern.String())
		}
		if utf16Units(in.Notes) > NotesLimit {
			return fmt.Errorf("%w: notes exceeds %d characters", ErrValidation, NotesLimit)
		}
		if in.Key != nil && utf16Units(*in.Key) > APIKeyLimit {
			return fmt.Errorf("%w: key exceeds %d characters", ErrValidation, APIKeyLimit)
		}
	}
	return nil
}

// utf16Units counts JS .length units — the unit every vault wire
// limit uses (ipc-vault.ts/vault-inputs.ts). Byte counting wrongly
// rejected astral text whose UTF-16 length fits.
func utf16Units(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func checkText(name, value string) error {
	if utf16Units(value) > TextLimit {
		return fmt.Errorf("%w: %s exceeds %d characters", ErrValidation, name, TextLimit)
	}
	return nil
}

func validateAgents(agents []string) error {
	if len(agents) > AgentScopeLimit {
		return fmt.Errorf("%w: agents exceeds %d entries", ErrValidation, AgentScopeLimit)
	}
	for _, id := range agents {
		if utf16Units(id) > AgentIDLimit {
			return fmt.Errorf("%w: agent id exceeds %d characters", ErrValidation, AgentIDLimit)
		}
	}
	return nil
}

func strOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand.Read only fails when the OS CSPRNG is broken; fall back to
		// a time-based id so Save never fails for this reason.
		return fmt.Sprintf("vault-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

var (
	mastercardPattern = regexp.MustCompile(`^(5[1-5]|2(2[2-9]|[3-6][0-9]|7[01]|720))`)
	discoverPattern   = regexp.MustCompile(`^(6011|65|64[4-9])`)
	apiKeyNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
)

// onlyDigits strips everything but 0-9 (card numbers are often typed with
// spaces or dashes).
func onlyDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// cardBrand detects the card brand from the number, mirroring cardBrand in
// ipc-vault.ts. "" means unknown (the wire emits brand: null).
func cardBrand(number string) string {
	digits := onlyDigits(number)
	switch {
	case strings.HasPrefix(digits, "4"):
		return "visa"
	case mastercardPattern.MatchString(digits):
		return "mastercard"
	case strings.HasPrefix(digits, "34") || strings.HasPrefix(digits, "37"):
		return "amex"
	case discoverPattern.MatchString(digits):
		return "discover"
	default:
		return ""
	}
}

// last4 returns the last four digits of a card number.
func last4(number string) string {
	digits := onlyDigits(number)
	if len(digits) <= 4 {
		return digits
	}
	return digits[len(digits)-4:]
}
