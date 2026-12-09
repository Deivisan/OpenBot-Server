package teamapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Email local stores (src/main/email): the three JSON files the
// Bun host keeps in userData — email-accounts.json
// (email-account-store.ts), email-preferences.json
// (email-preferences.ts) and email-templates.json +
// email-template-pictures/ (email-template-store.ts) — with the
// Bun lenient decoders and write-then-assign persistence. The
// account `secret` is opaque here: Bun seals passwords with
// the host SecretStorageCipher, this host has no cipher seam,
// so secrets are carried verbatim on rewrites and never
// decrypted (see crm_email.go).

// File names (email-service.ts joins them onto userData).
const (
	EmailAccountsFile    = "email-accounts.json"
	EmailPreferencesFile = "email-preferences.json"
	EmailTemplatesFile   = "email-templates.json"
	EmailPicturesDir     = "email-template-pictures"
)

// EMAIL_LIMITS / EMAIL_TEMPLATE_LIMITS subsets used here.
const (
	emailLimitAddress                = 320
	emailLimitName                   = 200
	emailLimitHost                   = 253
	emailLimitUsername               = 320
	emailLimitPassword               = 1024
	emailLimitAccounts               = 10
	emailLimitAliases                = 50
	emailLimitFolders                = 1000
	emailLimitFolderPath             = 1000
	emailLimitFolderName             = 200
	emailLimitSubject                = 1000
	emailLimitText                   = 200000
	emailLimitSignature              = 2000
	emailLimitTags                   = 100
	emailLimitTagName                = 40
	emailLimitRules                  = 1000
	emailLimitHue                    = 359
	emailLimitIcon                   = 32
	emailTemplateLimitTemplates      = 100
	emailTemplateLimitName           = 100
	emailTemplateLimitSignatures     = 50
	emailTemplateLimitPictureBytes   = 700_000
	emailTemplateLimitPictureSide    = 10_000
	emailTemplateLimitUnusedPictures = 20
	emailTemplateLimitLibraryBytes   = 1_000_000
	emailSignatureCardField          = 200
	emailSignatureCardLines          = 6
	emailSignatureCardLinks          = 4
	emailSignatureCardURL            = 2000
	emailUnusedPictureAgeMS          = 24 * 60 * 60 * 1000
)

var (
	emailAddressPattern   = regexp.MustCompile(`^[^\s@<>()",;:\\[\]]+@[^\s@<>()",;:\\[\]]+\.[^\s@<>()",;:\\[\]]+$`)
	emailDomainPattern    = regexp.MustCompile(`^[^\s@<>()",;:\\[\]]+\.[^\s@<>()",;:\\[\]]+$`)
	emailHostPattern      = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	emailColorPattern     = regexp.MustCompile(`^#[0-9a-f]{6}$`)
	emailPictureIDPattern = regexp.MustCompile(`^[a-z0-9]{8,64}$`)
	emailBase64Pattern    = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)
	emailLinkURLPattern   = regexp.MustCompile(`^(?:https?:\/\/[^\s<>"']+|mailto:[^\s<>"']+|tel:\+?[0-9 ().-]+)$`)
	emailContentIDPattern = regexp.MustCompile(`^[^\s<>]+$`)
	emailPartPattern      = regexp.MustCompile(`^(\d+(\.\d+)*)?$`)
)

func emailIsAddress(v string) bool {
	return utf16Len(v) <= emailLimitAddress && emailAddressPattern.MatchString(v)
}

func emailIsDomain(v string) bool {
	return utf16Len(v) <= emailLimitAddress && emailDomainPattern.MatchString(v)
}

func emailDomainOf(address string) string {
	at := strings.LastIndex(address, "@")
	if at < 0 {
		return strings.ToLower(address)
	}
	return strings.ToLower(address[at+1:])
}

func emailIsHue(v int64) bool { return v >= 0 && v <= emailLimitHue }

// emailIsIcon approximates isEmailIcon (no whitespace, at most
// 32 UTF-16 units, contains an Extended_Pictographic /
// Regional_Indicator / keycap rune). Go has no
// Extended_Pictographic table; the ranges below cover the
// common emoji blocks. Only the folder-icon apply kind and
// the preferences decode filter consume this.
func emailIsIcon(v string) bool {
	if utf16Len(v) > emailLimitIcon || strings.ContainsAny(v, " \t\r\n\v\f") {
		return false
	}
	for _, r := range v {
		if emailIsPictographic(r) {
			return true
		}
	}
	return false
}

func emailIsPictographic(r rune) bool {
	switch {
	case r == 0x20E3:
		return true
	case r >= 0x1F1E6 && r <= 0x1F1FF: // regional indicators
		return true
	case r >= 0x1F000 && r <= 0x1FAFF: // pictographs, emoticons, transport, supplemental
		return true
	case r >= 0x2600 && r <= 0x27BF: // misc symbols + dingbats
		return true
	case r >= 0x2300 && r <= 0x23FF: // misc technical (⌚ ⏰ …)
		return true
	case r >= 0x2B00 && r <= 0x2BFF:
		return true
	case r == 0x203C || r == 0x2049 || r == 0x2122 || r == 0x2139 ||
		r == 0x2194 || r == 0x2195 || r == 0x2196 || r == 0x2197 ||
		r == 0x2198 || r == 0x2199 || r == 0x21A9 || r == 0x21AA ||
		r == 0x231A || r == 0x231B || r == 0x2328 || r == 0x23CF ||
		r == 0x23E9 || r == 0x23EA || r == 0x23EB || r == 0x23EC ||
		r == 0x23ED || r == 0x23EE || r == 0x23F0 || r == 0x23F1 ||
		r == 0x23F2 || r == 0x23F3 || r == 0x23F8 || r == 0x23F9 ||
		r == 0x23FA || r == 0x23FB || r == 0x23FC || r == 0x23FD || r == 0x23FE:
		return true
	}
	return false
}

func emailIsFilledText(v string, maximum int) bool {
	return utf16Len(v) <= maximum && strings.TrimSpace(v) != ""
}

func emailIsFolderPath(v string) bool {
	return emailIsFilledText(v, emailLimitFolderPath)
}

// emailMarshalJSON marshals like JS JSON.stringify (no HTML
// escaping), which the library byte budget counts.
func emailMarshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// --- wire shapes (ipc-email.ts) ---

type EmailServer struct {
	Host     string `json:"host"`
	Port     int64  `json:"port"`
	Security string `json:"security"`
}

func emailIsServer(s EmailServer) bool {
	return utf16Len(s.Host) <= emailLimitHost && emailHostPattern.MatchString(s.Host) &&
		s.Port >= 1 && s.Port <= 65535 && crmOneOf(s.Security, "tls", "starttls")
}

func (s EmailServer) same(o EmailServer) bool {
	return s.Host == o.Host && s.Port == o.Port && s.Security == o.Security
}

// storedEmailAccount is StoredEmailAccount (file shape minus
// the secret, which rides along in emailAccountEntry).
type storedEmailAccount struct {
	ID           string      `json:"id"`
	Address      string      `json:"address"`
	Name         string      `json:"name"`
	Hue          int64       `json:"hue"`
	Username     string      `json:"username"`
	Imap         EmailServer `json:"imap"`
	Smtp         EmailServer `json:"smtp"`
	ProviderID   *string     `json:"providerId"`
	SavesSent    bool        `json:"savesSent"`
	Aliases      []string    `json:"aliases"`
	AliasesFound bool        `json:"aliasesFound"`
	CatchAll     bool        `json:"catchAll"`
}

// EmailAccountView is the wire EmailAccount (view() in
// email-service.ts): the stored fields minus aliasesFound,
// plus state/errorCode. No watcher runs here, so state is
// always "ok" with a null errorCode (documented divergence).
type EmailAccountView struct {
	ID         string      `json:"id"`
	Address    string      `json:"address"`
	Name       string      `json:"name"`
	Hue        int64       `json:"hue"`
	Username   string      `json:"username"`
	Imap       EmailServer `json:"imap"`
	Smtp       EmailServer `json:"smtp"`
	ProviderID *string     `json:"providerId"`
	SavesSent  bool        `json:"savesSent"`
	Aliases    []string    `json:"aliases"`
	CatchAll   bool        `json:"catchAll"`
	State      string      `json:"state"`
	ErrorCode  *string     `json:"errorCode"`
}

func emailAccountView(a storedEmailAccount) EmailAccountView {
	aliases := a.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	return EmailAccountView{
		ID: a.ID, Address: a.Address, Name: a.Name, Hue: a.Hue, Username: a.Username,
		Imap: a.Imap, Smtp: a.Smtp, ProviderID: a.ProviderID, SavesSent: a.SavesSent,
		Aliases: aliases, CatchAll: a.CatchAll, State: "ok", ErrorCode: nil,
	}
}

type EmailTag struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Hue  int64  `json:"hue"`
}

func emailIsTag(t EmailTag) bool {
	return crmIsIdentifier(t.ID) && emailIsFilledText(t.Name, emailLimitTagName) && emailIsHue(t.Hue)
}

type EmailRule struct {
	AccountID  string `json:"accountId"`
	Address    string `json:"address"`
	FolderPath string `json:"folderPath"`
}

func emailIsRule(r EmailRule) bool {
	return crmIsIdentifier(r.AccountID) && emailIsAddress(r.Address) && emailIsFolderPath(r.FolderPath)
}

type EmailDomainRule struct {
	AccountID  string `json:"accountId"`
	Domain     string `json:"domain"`
	FolderPath string `json:"folderPath"`
}

func emailIsDomainRule(r EmailDomainRule) bool {
	return crmIsIdentifier(r.AccountID) && emailIsDomain(r.Domain) && emailIsFolderPath(r.FolderPath)
}

type EmailFolderIcon struct {
	AccountID string `json:"accountId"`
	Path      string `json:"path"`
	Icon      string `json:"icon"`
}

func emailIsFolderIcon(i EmailFolderIcon) bool {
	return crmIsIdentifier(i.AccountID) && emailIsFolderPath(i.Path) && emailIsIcon(i.Icon)
}

type EmailFolderPlace struct {
	AccountID string `json:"accountId"`
	Path      string `json:"path"`
}

func emailIsFolderPlace(p EmailFolderPlace) bool {
	return crmIsIdentifier(p.AccountID) && emailIsFolderPath(p.Path)
}

type EmailOrder struct {
	Tags    []string           `json:"tags"`
	Folders []EmailFolderPlace `json:"folders"`
}

// EmailPreferences is the stored preference set (file shape
// minus version).
type EmailPreferences struct {
	Enabled          bool              `json:"enabled"`
	DefaultAccountID *string           `json:"defaultAccountId"`
	Tags             []EmailTag        `json:"tags"`
	Rules            []EmailRule       `json:"rules"`
	DomainRules      []EmailDomainRule `json:"domainRules"`
	Icons            []EmailFolderIcon `json:"icons"`
	Order            EmailOrder        `json:"order"`
}

func defaultEmailPreferences() EmailPreferences {
	return EmailPreferences{
		Enabled: false, DefaultAccountID: nil,
		Tags: []EmailTag{}, Rules: []EmailRule{}, DomainRules: []EmailDomainRule{},
		Icons: []EmailFolderIcon{},
		Order: EmailOrder{Tags: []string{}, Folders: []EmailFolderPlace{}},
	}
}

func cloneEmailPreferences(p EmailPreferences) EmailPreferences {
	out := p
	if p.DefaultAccountID != nil {
		v := *p.DefaultAccountID
		out.DefaultAccountID = &v
	}
	out.Tags = append([]EmailTag{}, p.Tags...)
	out.Rules = append([]EmailRule{}, p.Rules...)
	out.DomainRules = append([]EmailDomainRule{}, p.DomainRules...)
	out.Icons = append([]EmailFolderIcon{}, p.Icons...)
	out.Order.Tags = append([]string{}, p.Order.Tags...)
	out.Order.Folders = append([]EmailFolderPlace{}, p.Order.Folders...)
	return out
}

type emailPreferencesFile struct {
	Version          *int64            `json:"version"`
	Enabled          *bool             `json:"enabled"`
	DefaultAccountID *string           `json:"defaultAccountId"`
	Tags             []EmailTag        `json:"tags"`
	Rules            []EmailRule       `json:"rules"`
	DomainRules      []EmailDomainRule `json:"domainRules"`
	Icons            []EmailFolderIcon `json:"icons"`
	Order            *EmailOrder       `json:"order"`
}

// decodeEmailPreferencesFile mirrors decodePreferences:
// wrong version -> null (defaults); lists filtered to valid
// entries and capped; domain rules lowercased; order tags
// deduped and filtered to known tags.
func decodeEmailPreferencesFile(parsed emailPreferencesFile) (EmailPreferences, bool) {
	if parsed.Version == nil || *parsed.Version != 1 {
		return EmailPreferences{}, false
	}
	prefs := defaultEmailPreferences()
	if parsed.Enabled != nil {
		prefs.Enabled = *parsed.Enabled
	}
	if parsed.DefaultAccountID != nil && crmIsIdentifier(*parsed.DefaultAccountID) {
		prefs.DefaultAccountID = parsed.DefaultAccountID
	}
	for _, tag := range parsed.Tags {
		if emailIsTag(tag) {
			prefs.Tags = append(prefs.Tags, tag)
		}
	}
	if len(prefs.Tags) > emailLimitTags {
		prefs.Tags = prefs.Tags[:emailLimitTags]
	}
	for _, rule := range parsed.Rules {
		if emailIsRule(rule) {
			prefs.Rules = append(prefs.Rules, rule)
		}
	}
	if len(prefs.Rules) > emailLimitRules {
		prefs.Rules = prefs.Rules[:emailLimitRules]
	}
	for _, rule := range parsed.DomainRules {
		if emailIsDomainRule(rule) {
			rule.Domain = strings.ToLower(rule.Domain)
			prefs.DomainRules = append(prefs.DomainRules, rule)
		}
	}
	if len(prefs.DomainRules) > emailLimitRules {
		prefs.DomainRules = prefs.DomainRules[:emailLimitRules]
	}
	for _, icon := range parsed.Icons {
		if emailIsFolderIcon(icon) {
			prefs.Icons = append(prefs.Icons, icon)
		}
	}
	if len(prefs.Icons) > emailLimitFolders*emailLimitAccounts {
		prefs.Icons = prefs.Icons[:emailLimitFolders*emailLimitAccounts]
	}
	if parsed.Order != nil {
		known := map[string]bool{}
		for _, tag := range prefs.Tags {
			known[tag.ID] = true
		}
		seen := map[string]bool{}
		for _, id := range parsed.Order.Tags {
			if known[id] && !seen[id] {
				seen[id] = true
				prefs.Order.Tags = append(prefs.Order.Tags, id)
			}
		}
		for _, place := range parsed.Order.Folders {
			if emailIsFolderPlace(place) {
				prefs.Order.Folders = append(prefs.Order.Folders, place)
			}
		}
		if len(prefs.Order.Folders) > emailLimitFolders*emailLimitAccounts {
			prefs.Order.Folders = prefs.Order.Folders[:emailLimitFolders*emailLimitAccounts]
		}
	}
	return prefs, true
}

// --- template library shapes (ipc-email.ts) ---

type EmailTemplatePicture struct {
	ID     string `json:"id"`
	Width  int64  `json:"width"`
	Height int64  `json:"height"`
}

func emailIsPictureID(v string) bool { return emailPictureIDPattern.MatchString(v) }

func emailIsTemplatePicture(p EmailTemplatePicture) bool {
	return emailIsPictureID(p.ID) &&
		p.Width >= 1 && p.Width <= emailTemplateLimitPictureSide &&
		p.Height >= 1 && p.Height <= emailTemplateLimitPictureSide
}

func emailIsTemplateColor(v string) bool { return emailColorPattern.MatchString(v) }

// EmailTemplateStyle is the shared design block.
type EmailTemplateStyle struct {
	Design  string                `json:"design"`
	Color   string                `json:"color"`
	Logo    *EmailTemplatePicture `json:"logo"`
	Picture *EmailTemplatePicture `json:"picture"`
}

func emailIsTemplateStyle(s EmailTemplateStyle) bool {
	return crmOneOf(s.Design, "banner", "card", "letter", "editorial") &&
		emailIsTemplateColor(s.Color) &&
		(s.Logo == nil || emailIsTemplatePicture(*s.Logo)) &&
		(s.Picture == nil || emailIsTemplatePicture(*s.Picture))
}

type EmailTemplate struct {
	Design    string                `json:"design"`
	Color     string                `json:"color"`
	Logo      *EmailTemplatePicture `json:"logo"`
	Picture   *EmailTemplatePicture `json:"picture"`
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Subject   string                `json:"subject"`
	Text      string                `json:"text"`
	UpdatedAt int64                 `json:"updatedAt"`
}

func (t EmailTemplate) style() EmailTemplateStyle {
	return EmailTemplateStyle{Design: t.Design, Color: t.Color, Logo: t.Logo, Picture: t.Picture}
}

func emailIsTemplate(t EmailTemplate) bool {
	return crmIsIdentifier(t.ID) && emailIsFilledText(t.Name, emailTemplateLimitName) &&
		utf16Len(t.Subject) <= emailLimitSubject && utf16Len(t.Text) <= emailLimitText &&
		t.UpdatedAt >= 0 && emailIsTemplateStyle(t.style())
}

type EmailSignature struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Text      string `json:"text"`
	UpdatedAt int64  `json:"updatedAt"`
}

func emailIsSignature(s EmailSignature) bool {
	return crmIsIdentifier(s.ID) && emailIsFilledText(s.Name, emailTemplateLimitName) &&
		utf16Len(s.Text) <= emailLimitSignature && s.UpdatedAt >= 0
}

type EmailSignatureDefault struct {
	AccountID   string  `json:"accountId"`
	SignatureID *string `json:"signatureId"`
}

func emailIsSignatureDefault(d EmailSignatureDefault) bool {
	return crmIsIdentifier(d.AccountID) &&
		(d.SignatureID == nil || crmIsIdentifier(*d.SignatureID))
}

type EmailSignatureLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type EmailSignatureCard struct {
	Color    string                `json:"color"`
	Logo     *EmailTemplatePicture `json:"logo"`
	FullName string                `json:"fullName"`
	JobTitle string                `json:"jobTitle"`
	Lines    []string              `json:"lines"`
	Links    []EmailSignatureLink  `json:"links"`
}

func emailIsSignatureLink(l EmailSignatureLink) bool {
	return emailIsFilledText(l.Label, emailSignatureCardField) &&
		utf16Len(l.URL) <= emailSignatureCardURL && emailLinkURLPattern.MatchString(l.URL)
}

func emailIsSignatureCard(c EmailSignatureCard) bool {
	if !emailIsTemplateColor(c.Color) ||
		(c.Logo != nil && !emailIsTemplatePicture(*c.Logo)) ||
		utf16Len(c.FullName) > emailSignatureCardField ||
		utf16Len(c.JobTitle) > emailSignatureCardField ||
		len(c.Lines) > emailSignatureCardLines || len(c.Links) > emailSignatureCardLinks {
		return false
	}
	for _, line := range c.Lines {
		if utf16Len(line) > emailSignatureCardField {
			return false
		}
	}
	for _, link := range c.Links {
		if !emailIsSignatureLink(link) {
			return false
		}
	}
	return true
}

type EmailSignatureCardEntry struct {
	SignatureID string             `json:"signatureId"`
	Card        EmailSignatureCard `json:"card"`
}

func emailIsSignatureCardEntry(e EmailSignatureCardEntry) bool {
	return crmIsIdentifier(e.SignatureID) && emailIsSignatureCard(e.Card)
}

// EmailTemplateLibrary is the wire library (templates route).
type EmailTemplateLibrary struct {
	Templates  []EmailTemplate         `json:"templates"`
	Signatures []EmailSignature        `json:"signatures"`
	Defaults   []EmailSignatureDefault `json:"defaults"`
}

type storedEmailLibrary struct {
	Templates    []EmailTemplate           `json:"templates"`
	Signatures   []EmailSignature          `json:"signatures"`
	Defaults     []EmailSignatureDefault   `json:"defaults"`
	Cards        []EmailSignatureCardEntry `json:"cards"`
	KeptPictures []string                  `json:"keptPictures"`
}

// EmailStore bundles the three email JSON stores.
type EmailStore struct {
	userData string

	prefsMu   sync.Mutex
	prefs     EmailPreferences
	prefsPath string

	accountsMu       sync.Mutex
	accounts         []emailAccountEntry
	accountsReadOnly bool
	accountsPath     string

	templatesMu   sync.Mutex
	library       storedEmailLibrary
	templatesPath string
	picturesDir   string
}

type emailAccountEntry struct {
	Account storedEmailAccount
	Secret  string
}

// LoadEmailStore loads the three stores from userData with
// the Bun lenient decoders. A missing file yields defaults;
// corrupt JSON yields defaults (PreferenceStore) or an empty
// read-only account list (EmailAccountStore); only the
// accounts store surfaces a hard load error (its Bun load
// fails the service load on non-missing read errors).
func LoadEmailStore(userData string) (*EmailStore, error) {
	s := &EmailStore{
		userData:      userData,
		prefs:         defaultEmailPreferences(),
		prefsPath:     filepath.Join(userData, EmailPreferencesFile),
		accountsPath:  filepath.Join(userData, EmailAccountsFile),
		templatesPath: filepath.Join(userData, EmailTemplatesFile),
		picturesDir:   filepath.Join(userData, EmailPicturesDir),
		library: storedEmailLibrary{
			Templates: []EmailTemplate{}, Signatures: []EmailSignature{},
			Defaults: []EmailSignatureDefault{}, Cards: []EmailSignatureCardEntry{},
			KeptPictures: []string{},
		},
	}
	if err := s.loadPreferences(); err != nil {
		return s, err
	}
	if err := s.loadTemplates(); err != nil {
		return s, err
	}
	if err := s.loadAccounts(); err != nil {
		return s, err
	}
	return s, nil
}

func readJSONFileLenient(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func (s *EmailStore) loadPreferences() error {
	data, present, err := readJSONFileLenient(s.prefsPath)
	if err != nil {
		return fmt.Errorf("email preferences: %w", err)
	}
	if !present {
		return nil
	}
	var file emailPreferencesFile
	if json.Unmarshal(data, &file) != nil {
		return nil // SyntaxError: Bun keeps the default silently
	}
	if prefs, ok := decodeEmailPreferencesFile(file); ok {
		s.prefs = prefs
	}
	return nil
}

func (s *EmailStore) writePreferencesLocked(prefs EmailPreferences) error {
	body := struct {
		Version int64 `json:"version"`
		EmailPreferences
	}{Version: 1, EmailPreferences: prefs}
	data, err := emailMarshalJSON(body)
	if err != nil {
		return err
	}
	return writeFileAtomicLocal(s.prefsPath, data)
}

// Preferences returns a copy of the current preferences.
func (s *EmailStore) Preferences() EmailPreferences {
	s.prefsMu.Lock()
	defer s.prefsMu.Unlock()
	return cloneEmailPreferences(s.prefs)
}

// UpdatePreferences applies fn to a copy, persists, then
// swaps (PreferenceStore.update order).
func (s *EmailStore) UpdatePreferences(fn func(EmailPreferences) EmailPreferences) (EmailPreferences, error) {
	s.prefsMu.Lock()
	defer s.prefsMu.Unlock()
	next := fn(cloneEmailPreferences(s.prefs))
	// Normalize nil slices so the file always carries arrays.
	next = normalizeEmailPreferences(next)
	if err := s.writePreferencesLocked(next); err != nil {
		return EmailPreferences{}, err
	}
	s.prefs = next
	return cloneEmailPreferences(next), nil
}

func normalizeEmailPreferences(p EmailPreferences) EmailPreferences {
	if p.Tags == nil {
		p.Tags = []EmailTag{}
	}
	if p.Rules == nil {
		p.Rules = []EmailRule{}
	}
	if p.DomainRules == nil {
		p.DomainRules = []EmailDomainRule{}
	}
	if p.Icons == nil {
		p.Icons = []EmailFolderIcon{}
	}
	if p.Order.Tags == nil {
		p.Order.Tags = []string{}
	}
	if p.Order.Folders == nil {
		p.Order.Folders = []EmailFolderPlace{}
	}
	return p
}

// --- accounts ---

type emailAccountFileEntry struct {
	storedEmailAccount
	Secret string `json:"secret"`
}

func (e emailAccountFileEntry) decode() (emailAccountEntry, bool) {
	a := e.storedEmailAccount
	if !crmIsIdentifier(a.ID) || !emailIsAddress(a.Address) ||
		utf16Len(a.Name) > emailLimitName || !emailIsHue(a.Hue) ||
		utf16Len(a.Username) > emailLimitUsername || a.Username == "" ||
		!emailIsServer(a.Imap) || !emailIsServer(a.Smtp) ||
		(a.ProviderID != nil && !crmIsIdentifier(*a.ProviderID)) ||
		!emailIsAliasList(a.Aliases) || e.Secret == "" {
		return emailAccountEntry{}, false
	}
	if a.Aliases == nil {
		a.Aliases = []string{}
	}
	return emailAccountEntry{Account: a, Secret: e.Secret}, true
}

func emailIsAliasList(v []string) bool {
	if v == nil {
		return true // absent in the file: Bun defaults to []
	}
	if len(v) > emailLimitAliases {
		return false
	}
	seen := map[string]bool{}
	for _, alias := range v {
		if !emailIsAddress(alias) {
			return false
		}
		key := strings.ToLower(alias)
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func (s *EmailStore) loadAccounts() error {
	data, present, err := readJSONFileLenient(s.accountsPath)
	if err != nil {
		return fmt.Errorf("email accounts: %w", err)
	}
	if !present {
		return nil
	}
	var envelope struct {
		Version  *int64                  `json:"version"`
		Accounts []emailAccountFileEntry `json:"accounts"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.Version == nil || *envelope.Version != 1 {
		s.accounts = []emailAccountEntry{}
		s.accountsReadOnly = true
		return nil
	}
	// Bun: read-only when any entry failed to decode or the
	// accounts field was not an array. A JSON null accounts
	// unmarshals to nil here with no error; treat nil-with-
	// fewer-listed the same way via a raw probe.
	s.accounts = []emailAccountEntry{}
	valid := 0
	for _, raw := range envelope.Accounts {
		if entry, ok := raw.decode(); ok {
			s.accounts = append(s.accounts, entry)
			valid++
		}
	}
	s.accountsReadOnly = valid != len(envelope.Accounts)
	if envelope.Accounts == nil {
		// Distinguish "accounts":[] (fine) from absent/null.
		var probe map[string]json.RawMessage
		if json.Unmarshal(data, &probe) == nil {
			raw, ok := probe["accounts"]
			if !ok || string(raw) == "null" || len(raw) == 0 || raw[0] != '[' {
				s.accountsReadOnly = true
			}
		}
	}
	return nil
}

func (s *EmailStore) writeAccountsLocked(entries []emailAccountEntry) error {
	fileEntries := make([]emailAccountFileEntry, 0, len(entries))
	for _, entry := range entries {
		a := entry.Account
		if a.Aliases == nil {
			a.Aliases = []string{}
		}
		fileEntries = append(fileEntries, emailAccountFileEntry{storedEmailAccount: a, Secret: entry.Secret})
	}
	body := struct {
		Version  int64                   `json:"version"`
		Accounts []emailAccountFileEntry `json:"accounts"`
	}{Version: 1, Accounts: fileEntries}
	data, err := emailMarshalJSON(body)
	if err != nil {
		return err
	}
	return writeFileAtomicLocal(s.accountsPath, data)
}

// Accounts lists the stored accounts (copies).
func (s *EmailStore) Accounts() []emailAccountEntry {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	out := make([]emailAccountEntry, len(s.accounts))
	copy(out, s.accounts)
	return out
}

// Account finds one stored account by id.
func (s *EmailStore) Account(id string) (emailAccountEntry, bool) {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	for _, entry := range s.accounts {
		if entry.Account.ID == id {
			return entry, true
		}
	}
	return emailAccountEntry{}, false
}

// AccountsReadOnly mirrors the Bun store's read-only load state.
func (s *EmailStore) AccountsReadOnly() bool {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	return s.accountsReadOnly
}

// UpdateAccount applies mutate to the stored account and
// persists with the existing secret verbatim (this host never
// re-seals: no cipher seam). Returns the saved account.
func (s *EmailStore) UpdateAccount(id string, mutate func(storedEmailAccount) storedEmailAccount) (storedEmailAccount, bool, error) {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if s.accountsReadOnly {
		return storedEmailAccount{}, false, emailSaveFailed()
	}
	index := -1
	for i, entry := range s.accounts {
		if entry.Account.ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return storedEmailAccount{}, false, nil
	}
	next := s.accounts[index]
	next.Account = mutate(next.Account)
	next.Account.ID = id
	entries := append([]emailAccountEntry{}, s.accounts...)
	entries[index] = next
	if err := s.writeAccountsLocked(entries); err != nil {
		return storedEmailAccount{}, false, emailSaveFailed()
	}
	s.accounts = entries
	return next.Account, true, nil
}

// RemoveAccount deletes one account (Bun store.remove).
func (s *EmailStore) RemoveAccount(id string) (bool, error) {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if s.accountsReadOnly {
		return false, emailSaveFailed()
	}
	entries := []emailAccountEntry{}
	removed := false
	for _, entry := range s.accounts {
		if entry.Account.ID == id {
			removed = true
			continue
		}
		entries = append(entries, entry)
	}
	if !removed {
		return false, nil
	}
	if err := s.writeAccountsLocked(entries); err != nil {
		return false, emailSaveFailed()
	}
	s.accounts = entries
	return true, nil
}

// AddAccount inserts a verified account (Bun store.add). The
// Go host has no IMAP verification producer yet, so routes do
// not call this today; it exists so the store is complete
// when one lands. Refusals mirror Bun: "duplicate" / "limit".
func (s *EmailStore) AddAccount(account storedEmailAccount, secret string, limit int) (emailAccountEntry, string, error) {
	s.accountsMu.Lock()
	defer s.accountsMu.Unlock()
	if s.accountsReadOnly {
		return emailAccountEntry{}, "", emailSaveFailed()
	}
	for _, entry := range s.accounts {
		if strings.EqualFold(entry.Account.Address, account.Address) {
			return emailAccountEntry{}, "duplicate", nil
		}
	}
	if limit >= 0 && len(s.accounts) >= limit {
		return emailAccountEntry{}, "limit", nil
	}
	entry := emailAccountEntry{Account: account, Secret: secret}
	entries := append(append([]emailAccountEntry{}, s.accounts...), entry)
	if err := s.writeAccountsLocked(entries); err != nil {
		return emailAccountEntry{}, "", emailSaveFailed()
	}
	s.accounts = entries
	return entry, "", nil
}

// --- templates ---

func (s *EmailStore) loadTemplates() error {
	data, present, err := readJSONFileLenient(s.templatesPath)
	if err != nil {
		return fmt.Errorf("email templates: %w", err)
	}
	if !present {
		return nil
	}
	var file struct {
		Version      *int64                    `json:"version"`
		Templates    []EmailTemplate           `json:"templates"`
		Signatures   []EmailSignature          `json:"signatures"`
		Defaults     []EmailSignatureDefault   `json:"defaults"`
		Cards        []EmailSignatureCardEntry `json:"cards"`
		KeptPictures []string                  `json:"keptPictures"`
	}
	if json.Unmarshal(data, &file) != nil || file.Version == nil || *file.Version != 1 {
		return nil // PreferenceStore: keep defaults
	}
	lib := storedEmailLibrary{
		Templates: []EmailTemplate{}, Signatures: []EmailSignature{},
		Defaults: []EmailSignatureDefault{}, Cards: []EmailSignatureCardEntry{},
		KeptPictures: []string{},
	}
	for _, t := range file.Templates {
		if emailIsTemplate(t) {
			lib.Templates = append(lib.Templates, normalizeTemplateSlices(t))
		}
	}
	if len(lib.Templates) > emailTemplateLimitTemplates {
		lib.Templates = lib.Templates[:emailTemplateLimitTemplates]
	}
	for _, sig := range file.Signatures {
		if emailIsSignature(sig) {
			lib.Signatures = append(lib.Signatures, sig)
		}
	}
	if len(lib.Signatures) > emailTemplateLimitSignatures {
		lib.Signatures = lib.Signatures[:emailTemplateLimitSignatures]
	}
	known := map[string]bool{}
	for _, sig := range lib.Signatures {
		known[sig.ID] = true
	}
	for _, d := range file.Defaults {
		if emailIsSignatureDefault(d) && d.SignatureID != nil && known[*d.SignatureID] {
			lib.Defaults = append(lib.Defaults, d)
		}
	}
	if len(lib.Defaults) > emailLimitAccounts {
		lib.Defaults = lib.Defaults[:emailLimitAccounts]
	}
	for _, card := range file.Cards {
		if emailIsSignatureCardEntry(card) && known[card.SignatureID] {
			lib.Cards = append(lib.Cards, normalizeCardSlices(card))
		}
	}
	for _, id := range file.KeptPictures {
		if emailIsPictureID(id) {
			lib.KeptPictures = append(lib.KeptPictures, id)
		}
	}
	s.library = lib
	return nil
}

func normalizeTemplateSlices(t EmailTemplate) EmailTemplate {
	if t.Logo != nil {
		logo := *t.Logo
		t.Logo = &logo
	}
	if t.Picture != nil {
		pic := *t.Picture
		t.Picture = &pic
	}
	return t
}

func normalizeCardSlices(e EmailSignatureCardEntry) EmailSignatureCardEntry {
	if e.Card.Lines == nil {
		e.Card.Lines = []string{}
	}
	if e.Card.Links == nil {
		e.Card.Links = []EmailSignatureLink{}
	}
	if e.Card.Logo != nil {
		logo := *e.Card.Logo
		e.Card.Logo = &logo
	}
	return e
}

func (s *EmailStore) writeLibraryLocked(lib storedEmailLibrary) error {
	body := struct {
		Version int64 `json:"version"`
		storedEmailLibrary
	}{Version: 1, storedEmailLibrary: lib}
	data, err := emailMarshalJSON(body)
	if err != nil {
		return err
	}
	return writeFileAtomicLocal(s.templatesPath, data)
}

func cloneEmailLibrary(lib storedEmailLibrary) storedEmailLibrary {
	out := lib
	out.Templates = append([]EmailTemplate{}, lib.Templates...)
	out.Signatures = append([]EmailSignature{}, lib.Signatures...)
	out.Defaults = append([]EmailSignatureDefault{}, lib.Defaults...)
	out.Cards = append([]EmailSignatureCardEntry{}, lib.Cards...)
	out.KeptPictures = append([]string{}, lib.KeptPictures...)
	return out
}

func normalizeEmailLibrary(lib *storedEmailLibrary) {
	if lib.Templates == nil {
		lib.Templates = []EmailTemplate{}
	}
	if lib.Signatures == nil {
		lib.Signatures = []EmailSignature{}
	}
	if lib.Defaults == nil {
		lib.Defaults = []EmailSignatureDefault{}
	}
	if lib.Cards == nil {
		lib.Cards = []EmailSignatureCardEntry{}
	}
	if lib.KeptPictures == nil {
		lib.KeptPictures = []string{}
	}
}

func emailLibraryBytes(lib storedEmailLibrary) int {
	body, err := emailMarshalJSON(struct {
		Templates  []EmailTemplate           `json:"templates"`
		Signatures []EmailSignature          `json:"signatures"`
		Defaults   []EmailSignatureDefault   `json:"defaults"`
		Cards      []EmailSignatureCardEntry `json:"cards"`
	}{lib.Templates, lib.Signatures, lib.Defaults, lib.Cards})
	if err != nil {
		return 0
	}
	return len(body)
}

func emailGrowsPastBudget(before, after storedEmailLibrary) bool {
	size := emailLibraryBytes(after)
	return size > emailTemplateLimitLibraryBytes && size > emailLibraryBytes(before)
}

// keptPictureIDs mirrors keptPictureIds: the stored
// keptPictures plus every template/card logo+picture id.
func emailKeptPictureIDs(lib storedEmailLibrary) map[string]bool {
	kept := map[string]bool{}
	for _, id := range lib.KeptPictures {
		kept[id] = true
	}
	for _, t := range lib.Templates {
		if t.Logo != nil {
			kept[t.Logo.ID] = true
		}
		if t.Picture != nil {
			kept[t.Picture.ID] = true
		}
	}
	for _, e := range lib.Cards {
		if e.Card.Logo != nil {
			kept[e.Card.Logo.ID] = true
		}
	}
	return kept
}

func emailKeptList(lib storedEmailLibrary) []string {
	// Bun spreads a Set (insertion order). Map iteration order
	// differs; the list is only ever read back as a set.
	kept := emailKeptPictureIDs(lib)
	out := make([]string, 0, len(kept))
	for id := range kept {
		out = append(out, id)
	}
	return out
}

// updateLibraryLocked runs one Bun #update: compute next,
// refuse (saveFailed) when it grows past the byte budget,
// else persist then assign. Must be called with templatesMu held.
func (s *EmailStore) updateLibraryLocked(change func(storedEmailLibrary) storedEmailLibrary) error {
	next := change(cloneEmailLibrary(s.library))
	normalizeEmailLibrary(&next)
	if emailGrowsPastBudget(s.library, next) {
		return emailSaveFailed()
	}
	if err := s.writeLibraryLocked(next); err != nil {
		return emailSaveFailed()
	}
	s.library = next
	return nil
}

// Library returns the wire template library.
func (s *EmailStore) Library() EmailTemplateLibrary {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	lib := s.library
	return EmailTemplateLibrary{
		Templates:  append([]EmailTemplate{}, lib.Templates...),
		Signatures: append([]EmailSignature{}, lib.Signatures...),
		Defaults:   append([]EmailSignatureDefault{}, lib.Defaults...),
	}
}

// SignatureCards returns the stored card entries.
func (s *EmailStore) SignatureCards() []EmailSignatureCardEntry {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	out := append([]EmailSignatureCardEntry{}, s.library.Cards...)
	for i := range out {
		out[i] = normalizeCardSlices(out[i])
	}
	return out
}

func (s *EmailStore) signatureCardLocked(signatureID string) *EmailSignatureCard {
	for _, entry := range s.library.Cards {
		if entry.SignatureID == signatureID {
			card := entry.Card
			return &card
		}
	}
	return nil
}

// emailTemplateRefusal distinguishes the Bun save outcomes:
// saved, missing (null -> {ok:false,error:"missing"}), and
// save-failed (thrown EmailError "server").
type emailTemplateOutcome int

const (
	emailTemplateSaved emailTemplateOutcome = iota
	emailTemplateMissing
	emailTemplateSaveFailed
)

// SaveTemplate mirrors EmailTemplateStore.save.
func (s *EmailStore) SaveTemplate(input EmailTemplate, now int64) (EmailTemplate, emailTemplateOutcome) {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	current := s.library.Templates
	found := false
	if input.ID != "" {
		for _, t := range current {
			if t.ID == input.ID {
				found = true
				break
			}
		}
		if !found {
			return EmailTemplate{}, emailTemplateMissing
		}
	} else if len(current) >= emailTemplateLimitTemplates {
		return EmailTemplate{}, emailTemplateSaveFailed
	}
	for _, picture := range []*EmailTemplatePicture{input.Logo, input.Picture} {
		if picture != nil {
			if _, _, ok, err := s.readPictureLocked(picture.ID); err != nil {
				return EmailTemplate{}, emailTemplateSaveFailed
			} else if !ok {
				return EmailTemplate{}, emailTemplateMissing
			}
		}
	}
	saved := input
	if saved.ID == "" {
		saved.ID = newUUID()
	}
	saved.UpdatedAt = now
	err := s.updateLibraryLocked(func(lib storedEmailLibrary) storedEmailLibrary {
		withSaved := append(append([]EmailTemplate{}, lib.Templates...), saved)
		lib.KeptPictures = emailKeptList(storedEmailLibrary{
			Templates: withSaved, Cards: lib.Cards, KeptPictures: lib.KeptPictures,
		})
		if input.ID == "" {
			lib.Templates = withSaved
		} else {
			templates := append([]EmailTemplate{}, lib.Templates...)
			for i, t := range templates {
				if t.ID == saved.ID {
					templates[i] = saved
				}
			}
			lib.Templates = templates
		}
		return lib
	})
	if err != nil {
		return EmailTemplate{}, emailTemplateSaveFailed
	}
	s.dropUnusedPicturesLocked(now)
	return saved, emailTemplateSaved
}

// RemoveTemplate mirrors EmailTemplateStore.remove.
func (s *EmailStore) RemoveTemplate(id string, now int64) (bool, emailTemplateOutcome) {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	found := false
	for _, t := range s.library.Templates {
		if t.ID == id {
			found = true
			break
		}
	}
	if !found {
		return false, emailTemplateMissing
	}
	err := s.updateLibraryLocked(func(lib storedEmailLibrary) storedEmailLibrary {
		// Bun computes keptPictures from the PRE-removal library.
		lib.KeptPictures = emailKeptList(lib)
		templates := []EmailTemplate{}
		for _, t := range lib.Templates {
			if t.ID != id {
				templates = append(templates, t)
			}
		}
		lib.Templates = templates
		return lib
	})
	if err != nil {
		return false, emailTemplateSaveFailed
	}
	s.dropUnusedPicturesLocked(now)
	return true, emailTemplateSaved
}

// SaveSignature mirrors EmailTemplateStore.saveSignature.
// Saving a signature drops its card (withoutCard).
func (s *EmailStore) SaveSignature(input EmailSignature, now int64) (EmailSignature, emailTemplateOutcome) {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	found := false
	if input.ID != "" {
		for _, sig := range s.library.Signatures {
			if sig.ID == input.ID {
				found = true
				break
			}
		}
		if !found {
			return EmailSignature{}, emailTemplateMissing
		}
	} else if len(s.library.Signatures) >= emailTemplateLimitSignatures {
		return EmailSignature{}, emailTemplateSaveFailed
	}
	saved := input
	if saved.ID == "" {
		saved.ID = newUUID()
	}
	saved.UpdatedAt = now
	err := s.updateLibraryLocked(func(lib storedEmailLibrary) storedEmailLibrary {
		lib.KeptPictures = emailKeptList(lib)
		if input.ID == "" {
			lib.Signatures = append(append([]EmailSignature{}, lib.Signatures...), saved)
		} else {
			sigs := append([]EmailSignature{}, lib.Signatures...)
			for i, sig := range sigs {
				if sig.ID == saved.ID {
					sigs[i] = saved
				}
			}
			lib.Signatures = sigs
		}
		cards := []EmailSignatureCardEntry{}
		for _, entry := range lib.Cards {
			if entry.SignatureID != saved.ID {
				cards = append(cards, entry)
			}
		}
		lib.Cards = cards
		return lib
	})
	if err != nil {
		return EmailSignature{}, emailTemplateSaveFailed
	}
	s.dropUnusedPicturesLocked(now)
	return saved, emailTemplateSaved
}

// SaveSignatureCard mirrors EmailTemplateStore.saveSignatureCard:
// the signature text is signatureCardText(card), capped at the
// signature text limit (else save-failed).
func (s *EmailStore) SaveSignatureCard(inputID, name string, card EmailSignatureCard, now int64) (EmailSignature, emailTemplateOutcome) {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	found := false
	if inputID != "" {
		for _, sig := range s.library.Signatures {
			if sig.ID == inputID {
				found = true
				break
			}
		}
		if !found {
			return EmailSignature{}, emailTemplateMissing
		}
	} else if len(s.library.Signatures) >= emailTemplateLimitSignatures {
		return EmailSignature{}, emailTemplateSaveFailed
	}
	if card.Logo != nil {
		if _, _, ok, err := s.readPictureLocked(card.Logo.ID); err != nil {
			return EmailSignature{}, emailTemplateSaveFailed
		} else if !ok {
			return EmailSignature{}, emailTemplateMissing
		}
	}
	text := emailSignatureCardText(card)
	if utf16Len(text) > emailLimitSignature {
		return EmailSignature{}, emailTemplateSaveFailed
	}
	saved := EmailSignature{ID: inputID, Name: name, Text: text, UpdatedAt: now}
	if saved.ID == "" {
		saved.ID = newUUID()
	}
	entry := EmailSignatureCardEntry{SignatureID: saved.ID, Card: card}
	err := s.updateLibraryLocked(func(lib storedEmailLibrary) storedEmailLibrary {
		lib.KeptPictures = emailKeptList(storedEmailLibrary{
			Templates: lib.Templates, Signatures: lib.Signatures, Defaults: lib.Defaults,
			Cards:        append(append([]EmailSignatureCardEntry{}, lib.Cards...), entry),
			KeptPictures: lib.KeptPictures,
		})
		if inputID == "" {
			lib.Signatures = append(append([]EmailSignature{}, lib.Signatures...), saved)
		} else {
			sigs := append([]EmailSignature{}, lib.Signatures...)
			for i, sig := range sigs {
				if sig.ID == saved.ID {
					sigs[i] = saved
				}
			}
			lib.Signatures = sigs
		}
		cards := []EmailSignatureCardEntry{}
		for _, e := range lib.Cards {
			if e.SignatureID != saved.ID {
				cards = append(cards, e)
			}
		}
		lib.Cards = append(cards, entry)
		return lib
	})
	if err != nil {
		return EmailSignature{}, emailTemplateSaveFailed
	}
	s.dropUnusedPicturesLocked(now)
	return saved, emailTemplateSaved
}

// RemoveSignature mirrors EmailTemplateStore.removeSignature.
func (s *EmailStore) RemoveSignature(id string, now int64) (bool, emailTemplateOutcome) {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	found := false
	for _, sig := range s.library.Signatures {
		if sig.ID == id {
			found = true
			break
		}
	}
	if !found {
		return false, emailTemplateMissing
	}
	err := s.updateLibraryLocked(func(lib storedEmailLibrary) storedEmailLibrary {
		lib.KeptPictures = emailKeptList(lib)
		sigs := []EmailSignature{}
		for _, sig := range lib.Signatures {
			if sig.ID != id {
				sigs = append(sigs, sig)
			}
		}
		lib.Signatures = sigs
		defaults := []EmailSignatureDefault{}
		for _, d := range lib.Defaults {
			if d.SignatureID == nil || *d.SignatureID != id {
				defaults = append(defaults, d)
			}
		}
		lib.Defaults = defaults
		cards := []EmailSignatureCardEntry{}
		for _, entry := range lib.Cards {
			if entry.SignatureID != id {
				cards = append(cards, entry)
			}
		}
		lib.Cards = cards
		return lib
	})
	if err != nil {
		return false, emailTemplateSaveFailed
	}
	s.dropUnusedPicturesLocked(now)
	return true, emailTemplateSaved
}

// SetDefaultSignature mirrors EmailTemplateStore.setDefaultSignature
// (the account existence check is the service layer's).
func (s *EmailStore) SetDefaultSignature(input EmailSignatureDefault) (bool, emailTemplateOutcome) {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	if input.SignatureID != nil {
		found := false
		for _, sig := range s.library.Signatures {
			if sig.ID == *input.SignatureID {
				found = true
				break
			}
		}
		if !found {
			return false, emailTemplateMissing
		}
	}
	err := s.updateLibraryLocked(func(lib storedEmailLibrary) storedEmailLibrary {
		defaults := []EmailSignatureDefault{}
		for _, d := range lib.Defaults {
			if d.AccountID != input.AccountID {
				defaults = append(defaults, d)
			}
		}
		if input.SignatureID != nil {
			defaults = append(defaults, input)
		}
		lib.Defaults = defaults
		return lib
	})
	if err != nil {
		return false, emailTemplateSaveFailed
	}
	return true, emailTemplateSaved
}

// ForgetAccount drops signature defaults for an account
// (EmailTemplateStore.forgetAccount; no write when none).
func (s *EmailStore) ForgetAccount(accountID string) error {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	found := false
	for _, d := range s.library.Defaults {
		if d.AccountID == accountID {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	return s.updateLibraryLocked(func(lib storedEmailLibrary) storedEmailLibrary {
		defaults := []EmailSignatureDefault{}
		for _, d := range lib.Defaults {
			if d.AccountID != accountID {
				defaults = append(defaults, d)
			}
		}
		lib.Defaults = defaults
		return lib
	})
}

var emailPictureExtensions = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpg",
	"image/gif":  "gif",
}

var emailPictureTypesOrder = []string{"image/png", "image/jpeg", "image/gif"}

// AddPicture mirrors EmailTemplateStore.addPicture. A nil
// picture with outcome Saved is impossible; refusal is
// reported as (nil, emailTemplateMissing) — the service maps
// any null to the "picture" error code.
func (s *EmailStore) AddPicture(uploadType, data string, now int64) (*EmailTemplatePicture, emailTemplateOutcome) {
	raw := emailDecodeBase64Loose(data)
	if len(raw) > emailTemplateLimitPictureBytes {
		return nil, emailTemplateMissing
	}
	size, ok := emailPictureSize(uploadType, raw)
	if !ok {
		return nil, emailTemplateMissing
	}
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	unused := s.dropUnusedPicturesLocked(now)
	if unused >= emailTemplateLimitUnusedPictures {
		return nil, emailTemplateMissing
	}
	id := newCrmID()
	path := filepath.Join(s.picturesDir, id+"."+emailPictureExtensions[uploadType])
	if err := writeFileAtomicLocal(path, raw); err != nil {
		return nil, emailTemplateSaveFailed
	}
	return &EmailTemplatePicture{ID: id, Width: size.width, Height: size.height}, emailTemplateSaved
}

// ReadPicture mirrors EmailTemplateStore.readPicture.
func (s *EmailStore) ReadPicture(id string) (string, []byte, bool, error) {
	s.templatesMu.Lock()
	defer s.templatesMu.Unlock()
	return s.readPictureLocked(id)
}

func (s *EmailStore) readPictureLocked(id string) (string, []byte, bool, error) {
	if !emailIsPictureID(id) {
		return "", nil, false, nil
	}
	for _, typ := range emailPictureTypesOrder {
		path := filepath.Join(s.picturesDir, id+"."+emailPictureExtensions[typ])
		data, err := os.ReadFile(path)
		if err == nil {
			return typ, data, true, nil
		}
		if !os.IsNotExist(err) {
			return "", nil, false, emailSaveFailed()
		}
	}
	return "", nil, false, nil
}

// dropUnusedPicturesLocked mirrors #dropUnusedPictures:
// unkept files older than 24h are deleted, younger ones count
// toward the unused cap. Errors read as 0 (Bun orElseSucceed).
func (s *EmailStore) dropUnusedPicturesLocked(now int64) int {
	kept := emailKeptPictureIDs(s.library)
	entries, err := os.ReadDir(s.picturesDir)
	if err != nil {
		return 0
	}
	unused := 0
	for _, entry := range entries {
		name := entry.Name()
		id := name
		if dot := strings.Index(name, "."); dot >= 0 {
			id = name[:dot]
		}
		if kept[id] {
			continue
		}
		path := filepath.Join(s.picturesDir, name)
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now-info.ModTime().UnixMilli() > emailUnusedPictureAgeMS {
			_ = os.Remove(path)
		} else {
			unused++
		}
	}
	return unused
}

type emailPictureSizeResult struct{ width, height int64 }

// emailPictureSize ports pictureSize (png/gif/jpeg dimension
// readers, sides within 1..pictureSide).
func emailPictureSize(typ string, data []byte) (emailPictureSizeResult, bool) {
	var size emailPictureSizeResult
	var ok bool
	switch typ {
	case "image/png":
		size, ok = emailPNGSize(data)
	case "image/gif":
		size, ok = emailGIFSize(data)
	case "image/jpeg":
		size, ok = emailJPEGSize(data)
	}
	if !ok {
		return size, false
	}
	fits := func(side int64) bool { return side >= 1 && side <= emailTemplateLimitPictureSide }
	return size, fits(size.width) && fits(size.height)
}

func emailPNGSize(b []byte) (emailPictureSizeResult, bool) {
	if len(b) < 24 || fmt.Sprintf("%x", b[:8]) != "89504e470d0a1a0a" {
		return emailPictureSizeResult{}, false
	}
	width := int64(b[16])<<24 | int64(b[17])<<16 | int64(b[18])<<8 | int64(b[19])
	height := int64(b[20])<<24 | int64(b[21])<<16 | int64(b[22])<<8 | int64(b[23])
	return emailPictureSizeResult{width, height}, true
}

func emailGIFSize(b []byte) (emailPictureSizeResult, bool) {
	if len(b) < 10 {
		return emailPictureSizeResult{}, false
	}
	header := string(b[:6])
	if header != "GIF87a" && header != "GIF89a" {
		return emailPictureSizeResult{}, false
	}
	width := int64(b[6]) | int64(b[7])<<8
	height := int64(b[8]) | int64(b[9])<<8
	return emailPictureSizeResult{width, height}, true
}

func emailJPEGSize(b []byte) (emailPictureSizeResult, bool) {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return emailPictureSizeResult{}, false
	}
	isFrameMarker := func(m byte) bool {
		return m >= 0xc0 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc
	}
	offset := 2
	for offset+9 < len(b) {
		marker := b[offset+1]
		if isFrameMarker(marker) {
			height := int64(b[offset+5])<<8 | int64(b[offset+6])
			width := int64(b[offset+7])<<8 | int64(b[offset+8])
			return emailPictureSizeResult{width, height}, true
		}
		offset += 2 + int(b[offset+2])<<8 + int(b[offset+3])
	}
	return emailPictureSizeResult{}, false
}

// emailDecodeBase64Loose mirrors Buffer.from(data, "base64"):
// decodes what it can, ignoring invalid trailing input.
func emailDecodeBase64Loose(data string) []byte {
	if decoded, err := base64.StdEncoding.DecodeString(data); err == nil {
		return decoded
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(data); err == nil {
		return decoded
	}
	// Trim to the longest valid prefix of complete quads.
	trimmed := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			return -1
		}
		return r
	}, data)
	for len(trimmed)%4 != 0 {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return decoded
	}
	return nil
}

// emailSignatureCardText is signatureCardText
// (packages/brand/src/email-designs.ts): name, title, lines
// and "label: target" links, trimmed, empties dropped.
func emailSignatureCardText(card EmailSignatureCard) string {
	lines := []string{card.FullName, card.JobTitle}
	lines = append(lines, card.Lines...)
	for _, link := range card.Links {
		target := link.URL
		lower := strings.ToLower(target)
		if strings.HasPrefix(lower, "mailto:") {
			target = target[len("mailto:"):]
		} else if strings.HasPrefix(lower, "tel:") {
			target = target[len("tel:"):]
		}
		lines = append(lines, strings.TrimSpace(link.Label)+": "+target)
	}
	kept := []string{}
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			kept = append(kept, trimmed)
		}
	}
	return strings.Join(kept, "\n")
}

// emailSaveFailed is the Bun saveFailedError (EmailError
// "server"); handlers map it through emailErrorStatus.
func emailSaveFailed() error {
	return &emailError{Code: "server"}
}

// emailError is a thrown-shaped email failure (Bun EmailError).
type emailError struct{ Code string }

func (e *emailError) Error() string { return e.Code }

// defaultEmailAccountID mirrors EmailService.defaultAccountId:
// the preferred id when it exists, else the first account.
func (s *EmailStore) defaultEmailAccountID(prefs EmailPreferences) *string {
	accounts := s.Accounts()
	if prefs.DefaultAccountID != nil {
		for _, entry := range accounts {
			if entry.Account.ID == *prefs.DefaultAccountID {
				v := *prefs.DefaultAccountID
				return &v
			}
		}
	}
	if len(accounts) > 0 {
		v := accounts[0].Account.ID
		return &v
	}
	return nil
}

// writeFileAtomicLocal writes via a temp file in the same
// directory and renames (the Bun writeFileAtomically shape).
func writeFileAtomicLocal(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
