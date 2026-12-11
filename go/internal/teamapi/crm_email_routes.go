package teamapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Email team routes (route-email.ts): POST-only; settings
// ungated; set-settings/detect/add-account/update-account/
// remove-account Admin; the workspace-disabled gate
// (email-service.ts `gated`) answers 404 `missing` after the
// body codec runs, exactly like the Bun route (parse first,
// then the gated service call). IMAP/SMTP-backed operations
// are honest deferrals (see crm_email.go): result-shaped
// services answer the Bun requireAccess outcomes ("missing"
// for an unknown account, "auth" when the account exists but
// its secret cannot be opened here — the outcome Bun itself
// produces for an undecryptable account); thrown-shaped
// services answer the mapped 404/502. enhance, suggest and
// attachment are registered with nil handlers in
// crm_email.go.

var emailErrorStatus = map[string]int{
	"auth": 502, "app-password": 502, "oauth-only": 502, "network": 502,
	"tls": 502, "timeout": 502, "server": 502,
	"keywords": 400, "duplicate": 400, "limit": 400,
	"missing": 404, "too-large": 413, "files-gone": 409,
}

var emailErrorMessages = map[string]string{
	"auth":         "The mail server does not accept this user name and password.",
	"app-password": "This provider needs an app password, not your normal password. Make an app password in your account settings and use it here.",
	"oauth-only":   "This provider accepts only its own sign-in, not a password. OpenBot cannot connect to it yet.",
	"network":      "OpenBot cannot connect to the mail server. Check the server name, the port and the internet connection.",
	"tls":          "The mail server did not give a valid secure connection. Check the server name and the security setting.",
	"timeout":      "The mail server did not answer in time. Try again.",
	"server":       "The mail server refused the request. Try again later.",
	"keywords":     "This mail server cannot keep tags on messages.",
	"duplicate":    "This already exists.",
	"limit":        "This server has the maximum number of mailboxes. Remove one before you add another.",
	"missing":      "This no longer exists. Load the mail again.",
	"too-large":    "The files are too large. Send fewer files or smaller files.",
	"files-gone":   "The attached files are no longer on the server. Remove them and attach them again.",
}

// emailThrown maps a Bun EmailErrorCode to the wire error
// (route-email.ts EMAIL_ERROR_STATUS).
func emailThrown(code string) *Error {
	status, ok := emailErrorStatus[code]
	if !ok {
		status = 502
	}
	message, ok := emailErrorMessages[code]
	if !ok {
		message = code
	}
	return &Error{Code: code, Message: message, Status: status}
}

// emailMapErr converts a store *emailError into the wire error.
func emailMapErr(err error) error {
	var emailErr *emailError
	if errors.As(err, &emailErr) {
		return emailThrown(emailErr.Code)
	}
	return err
}

// emailRequireEnabled is the Bun `gated` wrapper: every
// operation except settings/setSettings fails with
// EmailError("missing") while the feature is disabled.
func emailRequireEnabled(deps CrmEmailDeps) error {
	if !deps.Email.Preferences().Enabled {
		return emailThrown("missing")
	}
	return nil
}

// --- result shapes ---

type emailSaveResult struct {
	OK    bool    `json:"ok"`
	Error *string `json:"error,omitempty"`
}

func emailOKResult(ok bool, errCode string) emailSaveResult {
	if ok {
		return emailSaveResult{OK: true}
	}
	return emailSaveResult{OK: false, Error: &errCode}
}

// emailApplyResult is {ok:true,id,refs} | {ok:false,error}
// (id is present-but-null on the ok branch).
type emailApplyResult struct {
	OK    bool              `json:"ok"`
	ID    *string           `json:"id"`
	Refs  []EmailMessageRef `json:"refs"`
	Error *string           `json:"error,omitempty"`
}

func emailApplyOK(id *string, refs []EmailMessageRef) emailApplyResult {
	if refs == nil {
		refs = []EmailMessageRef{}
	}
	return emailApplyResult{OK: true, ID: id, Refs: refs}
}

func emailApplyFail(code string) emailApplyResult {
	return emailApplyResult{OK: false, ID: nil, Refs: []EmailMessageRef{}, Error: &code}
}

type emailAccountResult struct {
	OK      bool              `json:"ok"`
	Account *EmailAccountView `json:"account,omitempty"`
	Error   *string           `json:"error,omitempty"`
}

type emailTemplateResult struct {
	OK       bool           `json:"ok"`
	Template *EmailTemplate `json:"template,omitempty"`
	Error    *string        `json:"error,omitempty"`
}

type emailSignatureResult struct {
	OK        bool            `json:"ok"`
	Signature *EmailSignature `json:"signature,omitempty"`
	Error     *string         `json:"error,omitempty"`
}

type emailPictureResult struct {
	OK      bool                  `json:"ok"`
	Picture *EmailTemplatePicture `json:"picture,omitempty"`
	Error   *string               `json:"error,omitempty"`
}

type emailPictureData struct {
	OK    bool    `json:"ok"`
	Type  string  `json:"type,omitempty"`
	Data  string  `json:"data,omitempty"`
	Error *string `json:"error,omitempty"`
}

type emailDraftResult struct {
	OK    bool             `json:"ok"`
	Ref   *EmailMessageRef `json:"ref,omitempty"`
	Error *string          `json:"error,omitempty"`
}

// EmailMessageRef is {folderPath, uid}.
type EmailMessageRef struct {
	FolderPath string `json:"folderPath"`
	UID        int64  `json:"uid"`
}

// EmailFolder is the wire folder shape. The Go host has no
// IMAP sync producer, so overview folders are always empty
// today; the type is declared for that producer.
type EmailFolder struct {
	AccountID  string  `json:"accountId"`
	Path       string  `json:"path"`
	Name       string  `json:"name"`
	ParentPath *string `json:"parentPath"`
	Role       *string `json:"role"`
	Unread     int64   `json:"unread"`
	Total      int64   `json:"total"`
	Selectable bool    `json:"selectable"`
	Icon       *string `json:"icon"`
}

type emailSyncStatus struct {
	AccountID string  `json:"accountId"`
	Loaded    int64   `json:"loaded"`
	Total     int64   `json:"total"`
	RetryAt   *string `json:"retryAt"`
}

type emailOverviewBody struct {
	Accounts         []EmailAccountView `json:"accounts"`
	DefaultAccountID *string            `json:"defaultAccountId"`
	Folders          []EmailFolder      `json:"folders"`
	Tags             []EmailTag         `json:"tags"`
	Rules            []EmailRule        `json:"rules"`
	DomainRules      []EmailDomainRule  `json:"domainRules"`
	Order            EmailOrder         `json:"order"`
	Sync             []emailSyncStatus  `json:"sync"`
}

// --- decoders (ipc-email guards) ---

func emailDecodeAddress(raw json.RawMessage) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok || !emailIsAddress(s) {
		return "", false
	}
	return s, true
}

func emailDecodeServer(raw json.RawMessage) (EmailServer, bool) {
	obj, ok := crmExactKeys(raw, []string{"host", "port", "security"}, nil)
	if !ok {
		return EmailServer{}, false
	}
	host, ok1 := crmDecodeString(obj["host"])
	port, ok2 := crmDecodeSafeInt(obj["port"])
	security, ok3 := crmDecodeString(obj["security"])
	server := EmailServer{Host: host, Port: port, Security: security}
	if !ok1 || !ok2 || !ok3 || !emailIsServer(server) {
		return EmailServer{}, false
	}
	return server, true
}

func emailDecodeMessageRef(raw json.RawMessage) (EmailMessageRef, bool) {
	obj, ok := crmExactKeys(raw, []string{"folderPath", "uid"}, nil)
	if !ok {
		return EmailMessageRef{}, false
	}
	folderPath, ok1 := crmDecodeString(obj["folderPath"])
	uid, ok2 := crmDecodeSafeInt(obj["uid"])
	if !ok1 || !ok2 || !emailIsFolderPath(folderPath) || uid < 1 || uid > 4294967295 {
		return EmailMessageRef{}, false
	}
	return EmailMessageRef{FolderPath: folderPath, UID: uid}, true
}

func emailDecodeRefs(raw json.RawMessage, filled bool) ([]EmailMessageRef, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil || len(items) > 200 {
		return nil, false
	}
	if filled && len(items) == 0 {
		return nil, false
	}
	out := make([]EmailMessageRef, 0, len(items))
	for _, item := range items {
		ref, ok := emailDecodeMessageRef(item)
		if !ok {
			return nil, false
		}
		out = append(out, ref)
	}
	return out, true
}

func emailDecodeAddresses(raw json.RawMessage, maximum int, filled bool) ([]string, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil || len(items) > maximum {
		return nil, false
	}
	if filled && len(items) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		address, ok := emailDecodeAddress(item)
		if !ok {
			return nil, false
		}
		out = append(out, address)
	}
	return out, true
}

func emailDecodeAliasList(raw json.RawMessage) ([]string, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil || len(items) > emailLimitAliases {
		return nil, false
	}
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		address, ok := emailDecodeAddress(item)
		if !ok {
			return nil, false
		}
		key := strings.ToLower(address)
		if seen[key] {
			return nil, false
		}
		seen[key] = true
		out = append(out, address)
	}
	return out, true
}

func emailDecodeTemplatePicture(raw json.RawMessage) (EmailTemplatePicture, bool) {
	obj, ok := crmExactKeys(raw, []string{"id", "width", "height"}, nil)
	if !ok {
		return EmailTemplatePicture{}, false
	}
	id, ok1 := crmDecodeString(obj["id"])
	width, ok2 := crmDecodeSafeInt(obj["width"])
	height, ok3 := crmDecodeSafeInt(obj["height"])
	picture := EmailTemplatePicture{ID: id, Width: width, Height: height}
	if !ok1 || !ok2 || !ok3 || !emailIsTemplatePicture(picture) {
		return EmailTemplatePicture{}, false
	}
	return picture, true
}

func emailDecodeTemplateStyle(obj map[string]json.RawMessage) (EmailTemplateStyle, bool) {
	design, ok1 := crmCheckEnum(obj["design"], "banner", "card", "letter", "editorial")
	color, ok2 := crmDecodeString(obj["color"])
	style := EmailTemplateStyle{Design: design, Color: color}
	if !ok1 || !ok2 || !emailIsTemplateColor(color) {
		return style, false
	}
	for _, key := range []string{"logo", "picture"} {
		raw, present := obj[key]
		if !present {
			return style, false
		}
		if string(raw) == "null" {
			continue
		}
		picture, valid := emailDecodeTemplatePicture(raw)
		if !valid {
			return style, false
		}
		pic := picture
		if key == "logo" {
			style.Logo = &pic
		} else {
			style.Picture = &pic
		}
	}
	return style, emailIsTemplateStyle(style)
}

// emailDecodeSettingsBody is isEmailSettings.
func emailDecodeSettingsBody(body json.RawMessage) (bool, bool) {
	obj, ok := crmExactKeys(body, []string{"enabled"}, nil)
	if !ok {
		return false, false
	}
	return crmDecodeBool(obj["enabled"])
}

// --- handlers ---

type emailSettingsBody struct {
	Enabled bool `json:"enabled"`
}

func emailSettings(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: emailSettingsBody{Enabled: deps.Email.Preferences().Enabled}}, nil
	}
}

func emailSetSettings(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		enabled, ok := emailDecodeSettingsBody(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email settings.")
		}
		if deps.Email.Preferences().Enabled == enabled {
			return Result{Status: http.StatusOK, Body: emailSettingsBody{Enabled: enabled}}, nil
		}
		if _, err := deps.Email.UpdatePreferences(func(prefs EmailPreferences) EmailPreferences {
			prefs.Enabled = enabled
			return prefs
		}); err != nil {
			return Result{}, emailMapErr(err)
		}
		if deps.OnEmailChanged != nil {
			deps.OnEmailChanged()
		}
		return Result{Status: http.StatusOK, Body: emailSettingsBody{Enabled: enabled}}, nil
	}
}

func emailOverview(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		prefs := deps.Email.Preferences()
		entries := deps.Email.Accounts()
		accounts := make([]EmailAccountView, 0, len(entries))
		sync := make([]emailSyncStatus, 0, len(entries))
		for _, entry := range entries {
			accounts = append(accounts, emailAccountView(entry.Account))
			sync = append(sync, emailSyncStatus{
				AccountID: entry.Account.ID, Loaded: 0, Total: 0, RetryAt: nil,
			})
		}
		return Result{Status: http.StatusOK, Body: emailOverviewBody{
			Accounts:         accounts,
			DefaultAccountID: deps.Email.defaultEmailAccountID(prefs),
			Folders:          []EmailFolder{},
			Tags:             prefs.Tags,
			Rules:            prefs.Rules,
			DomainRules:      prefs.DomainRules,
			Order:            prefs.Order,
			Sync:             sync,
		}}, nil
	}
}

func emailDetect(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"address"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email detect request.")
		}
		address, valid := emailDecodeAddress(obj["address"])
		if !valid {
			return Result{}, errInvalid("Invalid email detect request.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: deps.detectEmailSettings(ctx, address)}, nil
	}
}

func emailAddAccount(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body,
			[]string{"address", "name", "username", "password", "imap", "smtp"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email account.")
		}
		address, ok1 := emailDecodeAddress(obj["address"])
		_, ok2 := crmDecodeBounded(obj["name"], emailLimitName)
		username, ok3 := crmDecodeString(obj["username"])
		password, ok4 := crmDecodeString(obj["password"])
		imapServer, ok5 := emailDecodeServer(obj["imap"])
		smtpServer, ok6 := emailDecodeServer(obj["smtp"])
		_, _ = imapServer, smtpServer
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 ||
			!emailIsFilledText(username, emailLimitUsername) ||
			password == "" || utf16Len(password) > emailLimitPassword {
			return Result{}, errInvalid("Invalid email account.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		// Bun's local pre-checks run before testAccount; the
		// IMAP/SMTP verification has no producer here, so the
		// account is refused unsaved with the network code.
		for _, entry := range deps.Email.Accounts() {
			if strings.EqualFold(entry.Account.Address, strings.TrimSpace(address)) {
				code := "duplicate"
				return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
			}
		}
		if len(deps.Email.Accounts()) >= emailLimitAccounts {
			code := "limit"
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		code := "network"
		return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
	}
}

type emailAccountPatchInput struct {
	accountID  string
	name       *string
	hue        *int64
	username   *string
	password   *string
	imap       *EmailServer
	smtp       *EmailServer
	aliases    []string
	aliasesSet bool
	catchAll   *bool
}

func emailDecodeAccountPatch(body json.RawMessage) (emailAccountPatchInput, bool) {
	obj, ok := crmExactKeys(body, []string{"accountId"}, []string{
		"name", "hue", "username", "password", "imap", "smtp", "aliases", "catchAll",
	})
	if !ok {
		return emailAccountPatchInput{}, false
	}
	var patch emailAccountPatchInput
	var valid bool
	patch.accountID, valid = crmDecodeIdentifier(obj["accountId"])
	if !valid {
		return patch, false
	}
	if raw, present := obj["name"]; present {
		value, ok := crmDecodeBounded(raw, emailLimitName)
		if !ok {
			return patch, false
		}
		patch.name = &value
	}
	if raw, present := obj["hue"]; present {
		value, ok := crmDecodeSafeInt(raw)
		if !ok || !emailIsHue(value) {
			return patch, false
		}
		patch.hue = &value
	}
	if raw, present := obj["username"]; present {
		value, ok := crmDecodeString(raw)
		if !ok || !emailIsFilledText(value, emailLimitUsername) {
			return patch, false
		}
		patch.username = &value
	}
	if raw, present := obj["password"]; present {
		value, ok := crmDecodeString(raw)
		if !ok || value == "" || utf16Len(value) > emailLimitPassword {
			return patch, false
		}
		patch.password = &value
	}
	if raw, present := obj["imap"]; present {
		value, ok := emailDecodeServer(raw)
		if !ok {
			return patch, false
		}
		patch.imap = &value
	}
	if raw, present := obj["smtp"]; present {
		value, ok := emailDecodeServer(raw)
		if !ok {
			return patch, false
		}
		patch.smtp = &value
	}
	if raw, present := obj["aliases"]; present {
		value, ok := emailDecodeAliasList(raw)
		if !ok {
			return patch, false
		}
		patch.aliases = value
		patch.aliasesSet = true
	}
	if raw, present := obj["catchAll"]; present {
		value, ok := crmDecodeBool(raw)
		if !ok {
			return patch, false
		}
		patch.catchAll = &value
	}
	return patch, true
}

// emailAliasesOf mirrors aliasesOf (email-service.ts).
func emailAliasesOf(address string, aliases []string) []string {
	own := map[string]bool{strings.ToLower(address): true}
	out := []string{}
	for _, alias := range aliases {
		trimmed := strings.TrimSpace(alias)
		key := strings.ToLower(trimmed)
		if own[key] {
			continue
		}
		own[key] = true
		out = append(out, trimmed)
	}
	return out
}

// emailProviderIDFor mirrors providerIdFor (presets by host,
// then by domain).
func emailProviderIDFor(address string, imap EmailServer) *string {
	if preset := emailPresetForHost(imap.Host); preset != nil {
		return emailStrPtr(preset.providerID)
	}
	if preset := emailPresetForDomain(emailDomainOf(address)); preset != nil {
		return emailStrPtr(preset.providerID)
	}
	return nil
}

func emailUpdateAccount(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		patch, ok := emailDecodeAccountPatch(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email account change.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		entry, found := deps.Email.Account(patch.accountID)
		if !found {
			code := "missing"
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		current := entry.Account
		imap := current.Imap
		if patch.imap != nil {
			imap = *patch.imap
		}
		smtp := current.Smtp
		if patch.smtp != nil {
			smtp = *patch.smtp
		}
		username := current.Username
		if patch.username != nil {
			username = strings.TrimSpace(*patch.username)
		}
		serverMoved := !imap.same(current.Imap) || !smtp.same(current.Smtp)
		reconnect := patch.password != nil || username != current.Username || serverMoved
		if serverMoved && patch.password == nil {
			code := "auth"
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		if reconnect {
			// Bun re-verifies against IMAP/SMTP before
			// saving (testAccount); deferred here, unsaved.
			code := "network"
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		name := current.Name
		if patch.name != nil {
			name = strings.TrimSpace(*patch.name)
		}
		hue := current.Hue
		if patch.hue != nil {
			hue = *patch.hue
		}
		aliases := current.Aliases
		if patch.aliasesSet {
			aliases = emailAliasesOf(current.Address, patch.aliases)
		}
		catchAll := current.CatchAll
		if patch.catchAll != nil {
			catchAll = *patch.catchAll
		}
		next := current
		next.Name = name
		next.Hue = hue
		next.Aliases = aliases
		next.CatchAll = catchAll
		next.AliasesFound = current.AliasesFound || patch.aliasesSet || patch.catchAll != nil
		if !imap.same(current.Imap) {
			next.ProviderID = emailProviderIDFor(current.Address, imap)
		}
		saved, updated, err := deps.Email.UpdateAccount(patch.accountID,
			func(storedEmailAccount) storedEmailAccount { return next })
		if err != nil {
			return Result{}, emailMapErr(err)
		}
		if !updated {
			code := "missing"
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		if deps.OnEmailChanged != nil {
			deps.OnEmailChanged()
		}
		view := emailAccountView(saved)
		return Result{Status: http.StatusOK, Body: emailAccountResult{OK: true, Account: &view}}, nil
	}
}

func emailDecodeAccountRef(body json.RawMessage) (string, bool) {
	obj, ok := crmExactKeys(body, []string{"accountId"}, nil)
	if !ok {
		return "", false
	}
	return crmDecodeIdentifier(obj["accountId"])
}

func emailRemoveAccount(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		accountID, ok := emailDecodeAccountRef(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email account.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		removed, err := deps.Email.RemoveAccount(accountID)
		if err != nil {
			return Result{}, emailMapErr(err)
		}
		if !removed {
			return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
		}
		if _, err := deps.Email.UpdatePreferences(func(prefs EmailPreferences) EmailPreferences {
			if prefs.DefaultAccountID != nil && *prefs.DefaultAccountID == accountID {
				prefs.DefaultAccountID = nil
			}
			rules := []EmailRule{}
			for _, rule := range prefs.Rules {
				if rule.AccountID != accountID {
					rules = append(rules, rule)
				}
			}
			prefs.Rules = rules
			domainRules := []EmailDomainRule{}
			for _, rule := range prefs.DomainRules {
				if rule.AccountID != accountID {
					domainRules = append(domainRules, rule)
				}
			}
			prefs.DomainRules = domainRules
			icons := []EmailFolderIcon{}
			for _, icon := range prefs.Icons {
				if icon.AccountID != accountID {
					icons = append(icons, icon)
				}
			}
			prefs.Icons = icons
			places := []EmailFolderPlace{}
			for _, place := range prefs.Order.Folders {
				if place.AccountID != accountID {
					places = append(places, place)
				}
			}
			prefs.Order.Folders = places
			return prefs
		}); err != nil {
			return Result{}, emailMapErr(err)
		}
		if err := deps.Email.ForgetAccount(accountID); err != nil {
			return Result{}, emailMapErr(err)
		}
		if deps.OnEmailChanged != nil {
			deps.OnEmailChanged()
		}
		if deps.OnEmailTemplatesChanged != nil {
			deps.OnEmailTemplatesChanged()
		}
		return Result{Status: http.StatusOK, Body: emailApplyOK(nil, nil)}, nil
	}
}

type emailListInput struct {
	accountID  string
	folderPath string
	query      *string
	before     *int64
	tagID      *string
	flag       *string
}

func emailDecodeListInput(body json.RawMessage) (emailListInput, bool) {
	obj, ok := crmExactKeys(body, []string{"accountId", "folderPath"},
		[]string{"query", "before", "tagId", "flag"})
	if !ok {
		return emailListInput{}, false
	}
	var input emailListInput
	var valid bool
	input.accountID, valid = crmDecodeIdentifier(obj["accountId"])
	if !valid {
		return input, false
	}
	folderPath, valid := crmDecodeString(obj["folderPath"])
	if !valid || !emailIsFolderPath(folderPath) {
		return input, false
	}
	input.folderPath = folderPath
	if raw, present := obj["query"]; present {
		value, ok := crmDecodeBounded(raw, 200)
		if !ok {
			return input, false
		}
		input.query = &value
	}
	if raw, present := obj["before"]; present {
		value, ok := crmDecodeSafeInt(raw)
		if !ok || value < 1 || value > 4294967295 {
			return input, false
		}
		input.before = &value
	}
	if raw, present := obj["tagId"]; present {
		value, ok := crmDecodeIdentifier(raw)
		if !ok {
			return input, false
		}
		input.tagID = &value
	}
	if raw, present := obj["flag"]; present {
		value, ok := crmCheckEnum(raw, "starred", "unread")
		if !ok {
			return input, false
		}
		input.flag = &value
	}
	return input, true
}

type emailThreadSummary struct {
	ID          string            `json:"id"`
	AccountID   string            `json:"accountId"`
	FolderPath  string            `json:"folderPath"`
	Subject     string            `json:"subject"`
	From        emailPerson       `json:"from"`
	Preview     string            `json:"preview"`
	At          string            `json:"at"`
	Unread      bool              `json:"unread"`
	Starred     bool              `json:"starred"`
	Attachments bool              `json:"attachments"`
	NoReply     bool              `json:"noReply"`
	TagIDs      []string          `json:"tagIds"`
	Count       int64             `json:"count"`
	Refs        []EmailMessageRef `json:"refs"`
}

type emailPerson struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type emailListPage struct {
	Threads []emailThreadSummary `json:"threads"`
	Next    *int64               `json:"next"`
}

func emailList(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		input, ok := emailDecodeListInput(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email list request.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		// Bun's local shortcut: an unknown tag filters to an
		// empty page before any account access.
		if input.tagID != nil {
			known := false
			for _, tag := range deps.Email.Preferences().Tags {
				if tag.ID == *input.tagID {
					known = true
					break
				}
			}
			if !known {
				return Result{Status: http.StatusOK, Body: emailListPage{Threads: []emailThreadSummary{}, Next: nil}}, nil
			}
		}
		if _, found := deps.Email.Account(input.accountID); !found {
			return Result{}, emailThrown("missing")
		}
		// IMAP listing/sync has no producer here.
		return Result{}, emailThrown("network")
	}
}

func emailThread(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"accountId", "refs"}, []string{"drafts"})
		if !ok {
			return Result{}, errInvalid("Invalid email thread request.")
		}
		accountID, valid := crmDecodeIdentifier(obj["accountId"])
		if !valid {
			return Result{}, errInvalid("Invalid email thread request.")
		}
		if _, valid := emailDecodeRefs(obj["refs"], true); !valid {
			return Result{}, errInvalid("Invalid email thread request.")
		}
		if raw, present := obj["drafts"]; present {
			if _, valid := crmDecodeBool(raw); !valid {
				return Result{}, errInvalid("Invalid email thread request.")
			}
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		if _, found := deps.Email.Account(accountID); !found {
			return Result{}, emailThrown("missing")
		}
		return Result{}, emailThrown("network")
	}
}

// --- apply ---

type emailChange struct {
	kind        string
	accountID   string
	accountNull bool // default-account with a null accountId
	refs        []EmailMessageRef
	seen        *bool
	flagged     *bool
	add         []string
	remove      []string
	to          string
	parentPath  *string
	name        string
	nameSet     bool
	path        string
	icon        **string
	tagID       string
	tagIDs      []string
	paths       []string
	address     string
	folderPath  *string
	domain      string
	hue         int64
	hueSet      bool
}

var emailChangeKinds = []string{
	"flags", "tags", "move", "archive", "trash",
	"folder-create", "folder-rename", "folder-delete", "folder-icon", "folder-read",
	"tag-create", "tag-update", "tag-delete", "tag-order",
	"folder-order", "rule-set", "domain-rule-set", "default-account",
}

func emailDecodeChange(body json.RawMessage) (*emailChange, bool) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil || probe == nil {
		return nil, false
	}
	kind, ok := crmCheckEnum(probe["kind"], emailChangeKinds...)
	if !ok {
		return nil, false
	}
	change := &emailChange{kind: kind}
	hasOnly := func(keys ...string) bool {
		for key := range probe {
			found := key == "kind"
			for _, allowed := range keys {
				if key == allowed {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	accountAndRefs := func() bool {
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		refs, ok2 := emailDecodeRefs(probe["refs"], true)
		if !ok1 || !ok2 {
			return false
		}
		change.accountID = id
		change.refs = refs
		return true
	}
	switch kind {
	case "flags":
		if !hasOnly("accountId", "refs", "seen", "flagged") || !accountAndRefs() {
			return nil, false
		}
		if raw, present := probe["seen"]; present {
			value, valid := crmDecodeBool(raw)
			if !valid {
				return nil, false
			}
			change.seen = &value
		}
		if raw, present := probe["flagged"]; present {
			value, valid := crmDecodeBool(raw)
			if !valid {
				return nil, false
			}
			change.flagged = &value
		}
		if change.seen == nil && change.flagged == nil {
			return nil, false
		}
	case "tags":
		if !hasOnly("accountId", "refs", "add", "remove") || !accountAndRefs() {
			return nil, false
		}
		tagIDs := func(key string) ([]string, bool) {
			raw, present := probe[key]
			if !present {
				return nil, false
			}
			var items []json.RawMessage
			if err := json.Unmarshal(raw, &items); err != nil || items == nil || len(items) > emailLimitTags {
				return nil, false
			}
			out := []string{}
			seen := map[string]bool{}
			for _, item := range items {
				id, valid := crmDecodeIdentifier(item)
				if !valid || seen[id] {
					return nil, false
				}
				seen[id] = true
				out = append(out, id)
			}
			return out, true
		}
		add, ok1 := tagIDs("add")
		remove, ok2 := tagIDs("remove")
		if !ok1 || !ok2 {
			return nil, false
		}
		change.add = add
		change.remove = remove
	case "move":
		if !hasOnly("accountId", "refs", "to") || !accountAndRefs() {
			return nil, false
		}
		to, valid := crmDecodeString(probe["to"])
		if !valid || !emailIsFolderPath(to) {
			return nil, false
		}
		change.to = to
	case "archive", "trash":
		if !hasOnly("accountId", "refs") || !accountAndRefs() {
			return nil, false
		}
	case "folder-create":
		if !hasOnly("accountId", "parentPath", "name") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		parentPath, ok2 := crmDecodeNullable(probe["parentPath"], func(raw json.RawMessage) (string, bool) {
			s, valid := crmDecodeString(raw)
			if !valid || !emailIsFolderPath(s) {
				return "", false
			}
			return s, true
		})
		name, ok3 := crmDecodeString(probe["name"])
		if !ok1 || !ok2 || !ok3 || !emailIsFilledText(name, emailLimitFolderName) {
			return nil, false
		}
		change.accountID = id
		change.parentPath = parentPath
		change.name = name
	case "folder-rename":
		if !hasOnly("accountId", "path", "name") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		path, ok2 := crmDecodeString(probe["path"])
		name, ok3 := crmDecodeString(probe["name"])
		if !ok1 || !ok2 || !ok3 || !emailIsFolderPath(path) || !emailIsFilledText(name, emailLimitFolderName) {
			return nil, false
		}
		change.accountID = id
		change.path = path
		change.name = name
	case "folder-delete", "folder-read":
		if !hasOnly("accountId", "path") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		path, ok2 := crmDecodeString(probe["path"])
		if !ok1 || !ok2 || !emailIsFolderPath(path) {
			return nil, false
		}
		change.accountID = id
		change.path = path
	case "folder-icon":
		if !hasOnly("accountId", "path", "icon") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		path, ok2 := crmDecodeString(probe["path"])
		icon, ok3 := crmDecodeNullable(probe["icon"], func(raw json.RawMessage) (string, bool) {
			s, valid := crmDecodeString(raw)
			if !valid || !emailIsIcon(s) {
				return "", false
			}
			return s, true
		})
		if !ok1 || !ok2 || !ok3 || !emailIsFolderPath(path) {
			return nil, false
		}
		change.accountID = id
		change.path = path
		change.icon = &icon
	case "tag-create":
		if !hasOnly("name", "hue") {
			return nil, false
		}
		name, ok1 := crmDecodeString(probe["name"])
		hue, ok2 := crmDecodeSafeInt(probe["hue"])
		if !ok1 || !ok2 || !emailIsFilledText(name, emailLimitTagName) || !emailIsHue(hue) {
			return nil, false
		}
		change.name = name
		change.hue = hue
	case "tag-update":
		if !hasOnly("tagId", "name", "hue") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["tagId"])
		if !ok1 {
			return nil, false
		}
		change.tagID = id
		if raw, present := probe["name"]; present {
			value, valid := crmDecodeString(raw)
			if !valid || !emailIsFilledText(value, emailLimitTagName) {
				return nil, false
			}
			change.name = value
			change.nameSet = true
		}
		if raw, present := probe["hue"]; present {
			value, valid := crmDecodeSafeInt(raw)
			if !valid || !emailIsHue(value) {
				return nil, false
			}
			change.hue = value
			change.hueSet = true
		}
		if !change.nameSet && !change.hueSet {
			return nil, false
		}
	case "tag-delete":
		if !hasOnly("tagId") {
			return nil, false
		}
		id, ok := crmDecodeIdentifier(probe["tagId"])
		if !ok {
			return nil, false
		}
		change.tagID = id
	case "tag-order":
		if !hasOnly("tagIds") {
			return nil, false
		}
		ids, ok := emailDecodeTagIDList(probe["tagIds"])
		if !ok {
			return nil, false
		}
		change.tagIDs = ids
	case "folder-order":
		if !hasOnly("accountId", "paths") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		paths, ok2 := emailDecodeFolderPaths(probe["paths"])
		if !ok1 || !ok2 {
			return nil, false
		}
		change.accountID = id
		change.paths = paths
	case "rule-set":
		if !hasOnly("accountId", "address", "folderPath") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		address, ok2 := emailDecodeAddress(probe["address"])
		folderPath, ok3 := crmDecodeNullable(probe["folderPath"], func(raw json.RawMessage) (string, bool) {
			s, valid := crmDecodeString(raw)
			if !valid || !emailIsFolderPath(s) {
				return "", false
			}
			return s, true
		})
		if !ok1 || !ok2 || !ok3 {
			return nil, false
		}
		change.accountID = id
		change.address = address
		change.folderPath = folderPath
	case "domain-rule-set":
		if !hasOnly("accountId", "domain", "folderPath") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["accountId"])
		domainRaw, ok2 := crmDecodeString(probe["domain"])
		folderPath, ok3 := crmDecodeNullable(probe["folderPath"], func(raw json.RawMessage) (string, bool) {
			s, valid := crmDecodeString(raw)
			if !valid || !emailIsFolderPath(s) {
				return "", false
			}
			return s, true
		})
		if !ok1 || !ok3 || !ok2 || !emailIsDomain(domainRaw) {
			return nil, false
		}
		change.accountID = id
		change.domain = domainRaw
		change.folderPath = folderPath
	case "default-account":
		if !hasOnly("accountId") {
			return nil, false
		}
		raw, present := probe["accountId"]
		if !present {
			return nil, false
		}
		id, ok := crmDecodeNullable(raw, crmDecodeIdentifier)
		if !ok {
			return nil, false
		}
		if id != nil {
			change.accountID = *id
		} else {
			change.accountNull = true
		}
	default:
		return nil, false
	}
	return change, true
}

func emailDecodeTagIDList(raw json.RawMessage) ([]string, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil || len(items) > emailLimitTags {
		return nil, false
	}
	out := []string{}
	seen := map[string]bool{}
	for _, item := range items {
		id, valid := crmDecodeIdentifier(item)
		if !valid || seen[id] {
			return nil, false
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, true
}

func emailDecodeFolderPaths(raw json.RawMessage) ([]string, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil || len(items) > emailLimitFolders {
		return nil, false
	}
	out := []string{}
	seen := map[string]bool{}
	for _, item := range items {
		s, valid := crmDecodeString(item)
		if !valid || !emailIsFolderPath(s) || seen[s] {
			return nil, false
		}
		seen[s] = true
		out = append(out, s)
	}
	return out, true
}

// --- preference-only apply kinds (email-apply.ts pure fns) ---

func emailTagSlug(name string) string {
	normalized := strings.ToLower(normalizeCrmSearch(name))
	var b strings.Builder
	lastDash := true // also trims leading dashes
	for _, r := range normalized {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteRune('-')
			lastDash = true
		}
	}
	slug := strings.TrimSuffix(b.String(), "-")
	if len(slug) > 32 {
		slug = slug[:32]
	}
	if slug == "" {
		return "tag"
	}
	return slug
}

func emailUniqueTagID(name string, tags []EmailTag) string {
	taken := map[string]bool{}
	for _, tag := range tags {
		taken[strings.ToLower(tag.ID)] = true
	}
	for {
		candidate := "$ob-" + emailTagSlug(name) + "-" + emailRandomHex3()
		if !taken[strings.ToLower(candidate)] {
			return candidate
		}
	}
}

func emailRandomHex3() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 0, 6)
	for _, v := range b {
		out = append(out, hexDigits[v>>4], hexDigits[v&0x0f])
	}
	return string(out)
}

func emailHasTagName(tags []EmailTag, name, except string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, tag := range tags {
		if tag.ID != except && strings.ToLower(strings.TrimSpace(tag.Name)) == lower {
			return true
		}
	}
	return false
}

// emailSentFirst mirrors sentFirst.
func emailSentFirst(sent, saved []string, keep func(string) bool) []string {
	placed := map[string]bool{}
	out := []string{}
	for _, id := range sent {
		if keep(id) && !placed[id] {
			placed[id] = true
			out = append(out, id)
		}
	}
	for _, id := range saved {
		if keep(id) && !placed[id] {
			placed[id] = true
			out = append(out, id)
		}
	}
	return out
}

func emailApply(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		// Bun route-email.ts: apply kind=default-account is
		// admin-only (checked on the raw body kind).
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(req.Body, &probe); err == nil && probe != nil {
			if kindRaw, present := probe["kind"]; present {
				if kind, valid := crmDecodeString(kindRaw); valid && kind == "default-account" {
					if req.Peer.IsRemote() && !req.Peer.IsAdmin() {
						return Result{}, errAdminRequired()
					}
				}
			}
		}
		change, ok := emailDecodeChange(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email change.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		accountExists := func() bool {
			_, found := deps.Email.Account(change.accountID)
			return found
		}
		finishPrefs := func(resultID *string, apply func(*EmailPreferences)) (Result, error) {
			if _, err := deps.Email.UpdatePreferences(func(prefs EmailPreferences) EmailPreferences {
				apply(&prefs)
				return prefs
			}); err != nil {
				return Result{}, emailMapErr(err)
			}
			if deps.OnEmailChanged != nil {
				deps.OnEmailChanged()
			}
			return Result{Status: http.StatusOK, Body: emailApplyOK(resultID, nil)}, nil
		}

		switch change.kind {
		case "tag-create":
			prefs := deps.Email.Preferences()
			trimmed := strings.TrimSpace(change.name)
			if emailHasTagName(prefs.Tags, trimmed, "") {
				return Result{Status: http.StatusOK, Body: emailApplyFail("duplicate")}, nil
			}
			if len(prefs.Tags) >= emailLimitTags {
				return Result{Status: http.StatusOK, Body: emailApplyFail("server")}, nil
			}
			newID := emailUniqueTagID(trimmed, prefs.Tags)
			return finishPrefs(&newID, func(prefs *EmailPreferences) {
				prefs.Tags = append(prefs.Tags, EmailTag{ID: newID, Name: trimmed, Hue: change.hue})
			})
		case "tag-update":
			prefs := deps.Email.Preferences()
			var existing *EmailTag
			for i := range prefs.Tags {
				if prefs.Tags[i].ID == change.tagID {
					existing = &prefs.Tags[i]
					break
				}
			}
			if existing == nil {
				return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
			}
			name := existing.Name
			if change.nameSet {
				name = strings.TrimSpace(change.name)
			}
			if emailHasTagName(prefs.Tags, name, change.tagID) {
				return Result{Status: http.StatusOK, Body: emailApplyFail("duplicate")}, nil
			}
			id := change.tagID
			existingHue := existing.Hue
			return finishPrefs(&id, func(prefs *EmailPreferences) {
				for i := range prefs.Tags {
					if prefs.Tags[i].ID == id {
						prefs.Tags[i].Name = name
						if change.hueSet {
							prefs.Tags[i].Hue = change.hue
						} else {
							prefs.Tags[i].Hue = existingHue
						}
					}
				}
			})
		case "tag-delete":
			prefs := deps.Email.Preferences()
			found := false
			for _, tag := range prefs.Tags {
				if tag.ID == change.tagID {
					found = true
					break
				}
			}
			if !found {
				return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
			}
			return finishPrefs(nil, func(prefs *EmailPreferences) {
				tags := []EmailTag{}
				for _, tag := range prefs.Tags {
					if tag.ID != change.tagID {
						tags = append(tags, tag)
					}
				}
				prefs.Tags = tags
				order := []string{}
				for _, id := range prefs.Order.Tags {
					if id != change.tagID {
						order = append(order, id)
					}
				}
				prefs.Order.Tags = order
			})
		case "tag-order":
			prefs := deps.Email.Preferences()
			known := map[string]bool{}
			for _, tag := range prefs.Tags {
				known[tag.ID] = true
			}
			ordered := emailSentFirst(change.tagIDs, prefs.Order.Tags, func(id string) bool {
				return known[id]
			})
			return finishPrefs(nil, func(prefs *EmailPreferences) {
				prefs.Order.Tags = ordered
			})
		case "folder-order":
			if !accountExists() {
				return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
			}
			prefs := deps.Email.Preferences()
			saved := []string{}
			for _, place := range prefs.Order.Folders {
				if place.AccountID == change.accountID {
					saved = append(saved, place.Path)
				}
			}
			// No folder list (no IMAP cache): keep every path.
			places := emailSentFirst(change.paths, saved, func(string) bool { return true })
			if len(places) > emailLimitFolders {
				places = places[:emailLimitFolders]
			}
			return finishPrefs(nil, func(prefs *EmailPreferences) {
				others := []EmailFolderPlace{}
				for _, place := range prefs.Order.Folders {
					if place.AccountID != change.accountID {
						others = append(others, place)
					}
				}
				for _, path := range places {
					others = append(others, EmailFolderPlace{AccountID: change.accountID, Path: path})
				}
				prefs.Order.Folders = others
			})
		case "default-account":
			var targetID *string
			if !change.accountNull {
				if !accountExists() {
					return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
				}
				targetID = &change.accountID
			}
			return finishPrefs(targetID, func(prefs *EmailPreferences) {
				prefs.DefaultAccountID = targetID
			})
		case "rule-set":
			if !accountExists() {
				return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
			}
			if change.folderPath != nil {
				// Setting a rule requires the IMAP folder
				// list (knownFolders); deferred.
				return Result{Status: http.StatusOK, Body: emailApplyFail("auth")}, nil
			}
			lower := strings.ToLower(change.address)
			return finishPrefs(nil, func(prefs *EmailPreferences) {
				rules := []EmailRule{}
				for _, rule := range prefs.Rules {
					if rule.AccountID != change.accountID ||
						strings.ToLower(rule.Address) != lower {
						rules = append(rules, rule)
					}
				}
				prefs.Rules = rules
			})
		case "domain-rule-set":
			if !accountExists() {
				return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
			}
			if change.folderPath != nil {
				return Result{Status: http.StatusOK, Body: emailApplyFail("auth")}, nil
			}
			lower := strings.ToLower(change.domain)
			return finishPrefs(nil, func(prefs *EmailPreferences) {
				rules := []EmailDomainRule{}
				for _, rule := range prefs.DomainRules {
					if rule.AccountID != change.accountID || rule.Domain != lower {
						rules = append(rules, rule)
					}
				}
				prefs.DomainRules = rules
			})
		default:
			// IMAP kinds: flags, tags (message keywords),
			// move, archive, trash, folder-create/-rename/
			// -delete/-read, folder-icon. Bun resolves them
			// through an IMAP session (mailChange catches
			// EmailError into {ok:false,error}); with no
			// session producer the requireAccess outcomes
			// are the honest answers.
			if !accountExists() {
				return Result{Status: http.StatusOK, Body: emailApplyFail("missing")}, nil
			}
			return Result{Status: http.StatusOK, Body: emailApplyFail("auth")}, nil
		}
	}
}

// --- send + drafts (SMTP/IMAP deferrals; see crm_email.go) ---

func emailCanSendFrom(account storedEmailAccount, address string) bool {
	key := strings.ToLower(strings.TrimSpace(address))
	if !emailIsAddress(key) {
		return false
	}
	own := []string{account.Address}
	own = append(own, account.Aliases...)
	for _, candidate := range own {
		if strings.ToLower(candidate) == key {
			return true
		}
	}
	return account.CatchAll && emailDomainOf(key) == emailDomainOf(account.Address)
}

type emailSendInput struct {
	accountID string
	from      string
}

func emailDecodeSendAddress(input *emailSendInput, body json.RawMessage, draft bool) (string, bool) {
	obj, ok := crmExactKeys(body,
		[]string{"accountId", "from", "to", "cc", "subject", "text", "replyTo"},
		[]string{"attachments", "draft", "template", "signature", "replaces"})
	if !ok {
		return "", false
	}
	// The exact key set differs per operation; the caller
	// re-checks with its own key list. This helper only
	// extracts accountId/from after the caller validated.
	accountID, valid := crmDecodeIdentifier(obj["accountId"])
	if !valid {
		return "", false
	}
	from, valid := emailDecodeAddress(obj["from"])
	if !valid {
		return "", false
	}
	input.accountID = accountID
	input.from = from
	return accountID, true
}

func emailValidateMessageBody(obj map[string]json.RawMessage, withTo bool) bool {
	to, ok := emailDecodeAddresses(obj["to"], 100, withTo)
	if !ok {
		_ = to
		return false
	}
	if _, ok := emailDecodeAddresses(obj["cc"], 100, false); !ok {
		return false
	}
	if _, ok := crmDecodeBounded(obj["subject"], emailLimitSubject); !ok {
		return false
	}
	if _, ok := crmDecodeBounded(obj["text"], emailLimitText); !ok {
		return false
	}
	return true
}

func emailSend(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body,
			[]string{"accountId", "from", "to", "cc", "subject", "text", "replyTo"},
			[]string{"attachments", "draft", "template", "signature"})
		if !ok {
			return Result{}, errInvalid("Invalid email message.")
		}
		var input emailSendInput
		if _, valid := emailDecodeSendAddress(&input, req.Body, false); !valid {
			return Result{}, errInvalid("Invalid email message.")
		}
		if !emailValidateMessageBody(obj, true) {
			return Result{}, errInvalid("Invalid email message.")
		}
		if _, valid := crmDecodeNullable(obj["replyTo"], func(raw json.RawMessage) (string, bool) {
			ref, ok := emailDecodeMessageRef(raw)
			if !ok {
				return "", false
			}
			return ref.FolderPath, true
		}); !valid {
			return Result{}, errInvalid("Invalid email message.")
		}
		if raw, present := obj["attachments"]; present {
			if _, valid := crmDecodeIDList(raw, 10); !valid {
				return Result{}, errInvalid("Invalid email message.")
			}
		}
		if raw, present := obj["draft"]; present {
			if _, valid := emailDecodeMessageRef(raw); !valid {
				return Result{}, errInvalid("Invalid email message.")
			}
		}
		if raw, present := obj["template"]; present {
			var styleObj map[string]json.RawMessage
			if err := json.Unmarshal(raw, &styleObj); err != nil {
				return Result{}, errInvalid("Invalid email message.")
			}
			if _, valid := emailDecodeTemplateStyle(styleObj); !valid {
				return Result{}, errInvalid("Invalid email message.")
			}
		}
		if raw, present := obj["signature"]; present {
			if _, valid := crmDecodeIdentifier(raw); !valid {
				return Result{}, errInvalid("Invalid email message.")
			}
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		entry, found := deps.Email.Account(input.accountID)
		if !found {
			return Result{Status: http.StatusOK, Body: emailOKResult(false, "missing")}, nil
		}
		if !emailCanSendFrom(entry.Account, input.from) {
			return Result{Status: http.StatusOK, Body: emailOKResult(false, "missing")}, nil
		}
		// SMTP delivery has no producer here (and the Gmail
		// draft tool is a separate agent surface with no Go
		// seam either): refuse unsent with the Bun
		// undecryptable-account code.
		return Result{Status: http.StatusOK, Body: emailOKResult(false, "auth")}, nil
	}
}

func emailSaveDraft(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body,
			[]string{"accountId", "from", "to", "cc", "subject", "text", "replyTo", "replaces"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email draft.")
		}
		var input emailSendInput
		if _, valid := emailDecodeSendAddress(&input, req.Body, true); !valid {
			return Result{}, errInvalid("Invalid email draft.")
		}
		if !emailValidateMessageBody(obj, false) {
			return Result{}, errInvalid("Invalid email draft.")
		}
		for _, key := range []string{"replyTo", "replaces"} {
			if _, valid := crmDecodeNullable(obj[key], func(raw json.RawMessage) (string, bool) {
				ref, ok := emailDecodeMessageRef(raw)
				if !ok {
					return "", false
				}
				return ref.FolderPath, true
			}); !valid {
				return Result{}, errInvalid("Invalid email draft.")
			}
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		entry, found := deps.Email.Account(input.accountID)
		if !found {
			return Result{Status: http.StatusOK, Body: emailDraftResult{OK: false, Error: emailStrPtr("missing")}}, nil
		}
		if !emailCanSendFrom(entry.Account, input.from) {
			return Result{Status: http.StatusOK, Body: emailDraftResult{OK: false, Error: emailStrPtr("missing")}}, nil
		}
		// IMAP APPEND to the Drafts folder: deferred.
		return Result{Status: http.StatusOK, Body: emailDraftResult{OK: false, Error: emailStrPtr("auth")}}, nil
	}
}

func emailDeleteDraft(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"accountId", "ref"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email draft.")
		}
		accountID, valid := crmDecodeIdentifier(obj["accountId"])
		if !valid {
			return Result{}, errInvalid("Invalid email draft.")
		}
		if _, valid := emailDecodeMessageRef(obj["ref"]); !valid {
			return Result{}, errInvalid("Invalid email draft.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		if _, found := deps.Email.Account(accountID); !found {
			return Result{Status: http.StatusOK, Body: emailOKResult(false, "missing")}, nil
		}
		// IMAP delete from the Drafts folder: deferred.
		return Result{Status: http.StatusOK, Body: emailOKResult(false, "auth")}, nil
	}
}

// --- templates + signature cards (complete local surface) ---

func emailTemplates(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: deps.Email.Library()}, nil
	}
}

func emailDecodeTemplateInput(body json.RawMessage) (EmailTemplate, bool) {
	obj, ok := crmExactKeys(body,
		[]string{"id", "design", "color", "logo", "picture", "name", "subject", "text"}, nil)
	if !ok {
		return EmailTemplate{}, false
	}
	id, valid := crmDecodeNullable(obj["id"], crmDecodeIdentifier)
	if !valid {
		return EmailTemplate{}, false
	}
	style, valid := emailDecodeTemplateStyle(obj)
	if !valid {
		return EmailTemplate{}, false
	}
	name, ok1 := crmDecodeString(obj["name"])
	subject, ok2 := crmDecodeBounded(obj["subject"], emailLimitSubject)
	text, ok3 := crmDecodeBounded(obj["text"], emailLimitText)
	if !ok1 || !ok2 || !ok3 || !emailIsFilledText(name, emailTemplateLimitName) {
		return EmailTemplate{}, false
	}
	template := EmailTemplate{
		Design: style.Design, Color: style.Color, Logo: style.Logo, Picture: style.Picture,
		Name: name, Subject: subject, Text: text,
	}
	if id != nil {
		template.ID = *id
	}
	return template, true
}

func emailSaveTemplate(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		input, ok := emailDecodeTemplateInput(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email template.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		saved, outcome := deps.Email.SaveTemplate(input, deps.now().UnixMilli())
		switch outcome {
		case emailTemplateSaved:
			if deps.OnEmailTemplatesChanged != nil {
				deps.OnEmailTemplatesChanged()
			}
			return Result{Status: http.StatusOK, Body: emailTemplateResult{OK: true, Template: &saved}}, nil
		case emailTemplateSaveFailed:
			return Result{}, emailThrown("server")
		default:
			code := "missing"
			return Result{Status: http.StatusOK, Body: emailTemplateResult{OK: false, Error: &code}}, nil
		}
	}
}

func emailDecodeTemplateRef(body json.RawMessage) (string, bool) {
	obj, ok := crmExactKeys(body, []string{"id"}, nil)
	if !ok {
		return "", false
	}
	return crmDecodeIdentifier(obj["id"])
}

func emailRemoveTemplate(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		id, ok := emailDecodeTemplateRef(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email template.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		removed, outcome := deps.Email.RemoveTemplate(id, deps.now().UnixMilli())
		if outcome == emailTemplateSaveFailed {
			return Result{}, emailThrown("server")
		}
		if !removed {
			return Result{Status: http.StatusOK, Body: emailOKResult(false, "missing")}, nil
		}
		if deps.OnEmailTemplatesChanged != nil {
			deps.OnEmailTemplatesChanged()
		}
		return Result{Status: http.StatusOK, Body: emailOKResult(true, "")}, nil
	}
}

func emailDecodeSignatureInput(body json.RawMessage) (EmailSignature, bool) {
	obj, ok := crmExactKeys(body, []string{"id", "name", "text"}, nil)
	if !ok {
		return EmailSignature{}, false
	}
	id, valid := crmDecodeNullable(obj["id"], crmDecodeIdentifier)
	if !valid {
		return EmailSignature{}, false
	}
	name, ok1 := crmDecodeString(obj["name"])
	text, ok2 := crmDecodeBounded(obj["text"], emailLimitSignature)
	if !ok1 || !ok2 || !emailIsFilledText(name, emailTemplateLimitName) {
		return EmailSignature{}, false
	}
	signature := EmailSignature{Name: name, Text: text}
	if id != nil {
		signature.ID = *id
	}
	return signature, true
}

func emailSaveSignature(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		input, ok := emailDecodeSignatureInput(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email signature.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		saved, outcome := deps.Email.SaveSignature(input, deps.now().UnixMilli())
		switch outcome {
		case emailTemplateSaved:
			if deps.OnEmailTemplatesChanged != nil {
				deps.OnEmailTemplatesChanged()
			}
			return Result{Status: http.StatusOK, Body: emailSignatureResult{OK: true, Signature: &saved}}, nil
		case emailTemplateSaveFailed:
			return Result{}, emailThrown("server")
		default:
			code := "missing"
			return Result{Status: http.StatusOK, Body: emailSignatureResult{OK: false, Error: &code}}, nil
		}
	}
}

func emailRemoveSignature(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		id, ok := emailDecodeTemplateRef(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email signature.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		removed, outcome := deps.Email.RemoveSignature(id, deps.now().UnixMilli())
		if outcome == emailTemplateSaveFailed {
			return Result{}, emailThrown("server")
		}
		if !removed {
			return Result{Status: http.StatusOK, Body: emailOKResult(false, "missing")}, nil
		}
		if deps.OnEmailTemplatesChanged != nil {
			deps.OnEmailTemplatesChanged()
		}
		return Result{Status: http.StatusOK, Body: emailOKResult(true, "")}, nil
	}
}

func emailSetDefaultSignature(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"accountId", "signatureId"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email signature.")
		}
		accountID, ok1 := crmDecodeIdentifier(obj["accountId"])
		signatureID, ok2 := crmDecodeNullable(obj["signatureId"], crmDecodeIdentifier)
		if !ok1 || !ok2 {
			return Result{}, errInvalid("Invalid email signature.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		if _, found := deps.Email.Account(accountID); !found {
			return Result{Status: http.StatusOK, Body: emailOKResult(false, "missing")}, nil
		}
		set, outcome := deps.Email.SetDefaultSignature(EmailSignatureDefault{
			AccountID: accountID, SignatureID: signatureID,
		})
		if outcome == emailTemplateSaveFailed {
			return Result{}, emailThrown("server")
		}
		if !set {
			return Result{Status: http.StatusOK, Body: emailOKResult(false, "missing")}, nil
		}
		if deps.OnEmailTemplatesChanged != nil {
			deps.OnEmailTemplatesChanged()
		}
		return Result{Status: http.StatusOK, Body: emailOKResult(true, "")}, nil
	}
}

type emailSignatureCardsBody struct {
	Cards []EmailSignatureCardEntry `json:"cards"`
}

func emailSignatureCards(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: emailSignatureCardsBody{Cards: deps.Email.SignatureCards()}}, nil
	}
}

func emailDecodeSignatureCard(body json.RawMessage) (string, string, EmailSignatureCard, bool) {
	obj, ok := crmExactKeys(body, []string{"id", "name", "card"}, nil)
	if !ok {
		return "", "", EmailSignatureCard{}, false
	}
	id, valid := crmDecodeNullable(obj["id"], crmDecodeIdentifier)
	if !valid {
		return "", "", EmailSignatureCard{}, false
	}
	name, ok1 := crmDecodeString(obj["name"])
	if !ok1 || !emailIsFilledText(name, emailTemplateLimitName) {
		return "", "", EmailSignatureCard{}, false
	}
	cardObj, ok := crmExactKeys(obj["card"],
		[]string{"color", "logo", "fullName", "jobTitle", "lines", "links"}, nil)
	if !ok {
		return "", "", EmailSignatureCard{}, false
	}
	color, ok2 := crmDecodeString(cardObj["color"])
	fullName, ok3 := crmDecodeBounded(cardObj["fullName"], emailSignatureCardField)
	jobTitle, ok4 := crmDecodeBounded(cardObj["jobTitle"], emailSignatureCardField)
	if !ok2 || !ok3 || !ok4 || !emailIsTemplateColor(color) {
		return "", "", EmailSignatureCard{}, false
	}
	card := EmailSignatureCard{Color: color, FullName: fullName, JobTitle: jobTitle}
	if string(cardObj["logo"]) != "null" {
		picture, valid := emailDecodeTemplatePicture(cardObj["logo"])
		if !valid {
			return "", "", EmailSignatureCard{}, false
		}
		card.Logo = &picture
	}
	var lines []json.RawMessage
	if err := json.Unmarshal(cardObj["lines"], &lines); err != nil || lines == nil ||
		len(lines) > emailSignatureCardLines {
		return "", "", EmailSignatureCard{}, false
	}
	card.Lines = []string{}
	for _, item := range lines {
		value, valid := crmDecodeBounded(item, emailSignatureCardField)
		if !valid {
			return "", "", EmailSignatureCard{}, false
		}
		card.Lines = append(card.Lines, value)
	}
	var links []json.RawMessage
	if err := json.Unmarshal(cardObj["links"], &links); err != nil || links == nil ||
		len(links) > emailSignatureCardLinks {
		return "", "", EmailSignatureCard{}, false
	}
	card.Links = []EmailSignatureLink{}
	for _, item := range links {
		linkObj, ok := crmExactKeys(item, []string{"label", "url"}, nil)
		if !ok {
			return "", "", EmailSignatureCard{}, false
		}
		label, valid := crmDecodeString(linkObj["label"])
		linkURL, valid2 := crmDecodeBounded(linkObj["url"], emailSignatureCardURL)
		link := EmailSignatureLink{Label: label, URL: linkURL}
		if !valid || !valid2 || !emailIsSignatureLink(link) {
			return "", "", EmailSignatureCard{}, false
		}
		card.Links = append(card.Links, link)
	}
	if !emailIsSignatureCard(card) {
		return "", "", EmailSignatureCard{}, false
	}
	idValue := ""
	if id != nil {
		idValue = *id
	}
	return idValue, name, card, true
}

func emailSaveSignatureCard(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		id, name, card, ok := emailDecodeSignatureCard(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email signature.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		saved, outcome := deps.Email.SaveSignatureCard(id, name, card, deps.now().UnixMilli())
		switch outcome {
		case emailTemplateSaved:
			if deps.OnEmailTemplatesChanged != nil {
				deps.OnEmailTemplatesChanged()
			}
			return Result{Status: http.StatusOK, Body: emailSignatureResult{OK: true, Signature: &saved}}, nil
		case emailTemplateSaveFailed:
			return Result{}, emailThrown("server")
		default:
			code := "missing"
			return Result{Status: http.StatusOK, Body: emailSignatureResult{OK: false, Error: &code}}, nil
		}
	}
}

func emailAddPicture(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"type", "data"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email picture.")
		}
		typ, ok1 := crmCheckEnum(obj["type"], "image/png", "image/jpeg", "image/gif")
		data, ok2 := crmDecodeString(obj["data"])
		if !ok1 || !ok2 || data == "" ||
			utf16Len(data) > (emailTemplateLimitPictureBytes+2)/3*4 ||
			!emailBase64Pattern.MatchString(data) {
			return Result{}, errInvalid("Invalid email picture.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		picture, outcome := deps.Email.AddPicture(typ, data, deps.now().UnixMilli())
		if outcome == emailTemplateSaveFailed {
			return Result{}, emailThrown("server")
		}
		if picture == nil {
			code := "picture"
			return Result{Status: http.StatusOK, Body: emailPictureResult{OK: false, Error: &code}}, nil
		}
		return Result{Status: http.StatusOK, Body: emailPictureResult{OK: true, Picture: picture}}, nil
	}
}

func emailPicture(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"id"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email picture.")
		}
		id, valid := crmDecodeString(obj["id"])
		if !valid || !emailIsPictureID(id) {
			return Result{}, errInvalid("Invalid email picture.")
		}
		if err := emailRequireEnabled(deps); err != nil {
			return Result{}, err
		}
		typ, data, found, err := deps.Email.ReadPicture(id)
		if err != nil {
			return Result{}, emailMapErr(err)
		}
		if !found {
			code := "missing"
			return Result{Status: http.StatusOK, Body: emailPictureData{OK: false, Error: &code}}, nil
		}
		return Result{Status: http.StatusOK, Body: emailPictureData{
			OK: true, Type: typ, Data: base64.StdEncoding.EncodeToString(data),
		}}, nil
	}
}
