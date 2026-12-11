// Router attach for the IMAP-backed email side-projections
// (lane email_imap): installs the suggest/attachment
// handlers and wraps overview/add-account/apply so the
// sync, multi-account and domain-rules producers become
// real when their seams are supplied, then announces each
// capability only when its producer is linked.
//
// Pinned contracts (fork @ 5221b9a222):
// team-protocol/email-v1.ts (routes + the five side
// strings) and ipc-email.ts (shapes). Bun producers:
// email-service.ts (overview sync/folders, addAccount with
// testAccount, ruleChange/domain-rule-set over
// knownFolders, suggest, attachment), route-email.ts
// (attachment answered as a raw file response).
//
// Wiring model: WithEmailIMAPCapabilities is called once
// at startup AFTER WithCrmEmail (which registers the base
// routes). It replaces the nil suggest/attachment handlers
// in place and wraps the overview/add-account/apply
// handlers, delegating every case the seams do not cover
// to the previously installed handler — so with no seams
// supplied nothing is installed and behavior is exactly
// the pre-existing deferrals. Announcement is gated per
// capability on (a) its producer seam being non-nil,
// (b) the wrapper/handler actually being installed, and
// (c) the wire-caps handler-presence gate. Attestation is
// one-way like the other With* attaches: call it once.
//
// Two transports are not dispatcher routes and gate their
// announcements explicitly:
//   - email-files-v1 needs FilesBridgeWired: over WebRTC
//     the attachment answer must ride the bridge binary
//     REF as a file result (remote bridge_binary.go
//     pattern, ResolveEmailIMAPAttachment below), because
//     the Bun codec for the route is `fileOnly`. The
//     dispatcher handler installed here is a JSON fallback
//     ({name,type,bytes} base64) for local dispatch only;
//     the coordinator registers the REF in the same batch
//     that flips FilesBridgeWired (see the lane report).
//   - email-sync-v1 needs OnSyncChanged wired to the
//     daemon's remote emitter, the same way
//     OnEmailChanged reaches email-changed today.
package teamapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// EmailIMAPFolderCache serves the folder list the sync
// producer already fetched (Bun sync.cachedFolders): the
// overview reads the cache, it never blocks on IMAP.
type EmailIMAPFolderCache interface {
	IMAPFolders(accountID string) ([]EmailFolder, bool)
}

// EmailIMAPDeps is the attach surface for
// WithEmailIMAPCapabilities. Every seam is optional; a nil
// seam means its producer is not linked and the matching
// capability is not announced.
type EmailIMAPDeps struct {
	// Email is the local email store (settings gate,
	// accounts, preferences). Required.
	Email *EmailStore
	// Dial opens IMAP sessions (folder lists, threads,
	// parts, account verification).
	Dial EmailIMAPDialer
	// SMTP verifies the SMTP side during account checks.
	SMTP EmailSMTPVerifier
	// Model generates reply suggestions (suggest route).
	Model EmailIMAPSuggestModel
	// Access opens a stored account's secret into an
	// in-memory password. Nil = existing accounts answer
	// "auth" like an undecryptable Bun account.
	Access EmailIMAPAccessResolver
	// Sync answers live per-account sync progress for the
	// overview (usually an EmailIMAPSyncTracker).
	Sync EmailIMAPSyncSource
	// Folders answers cached folder lists for the
	// overview. Nil = overview folders stay empty.
	Folders EmailIMAPFolderCache
	// OnEmailChanged fires after a verified add-account
	// save (the daemon emits `email-changed` from it).
	OnEmailChanged func()
	// OnSyncChanged receives email-sync-changed events
	// the tracker dedupes and emits.
	OnSyncChanged func(EmailIMAPSyncEvent)
	// FilesBridgeWired attests the coordinator registered
	// the bridge binary REF for /v1/email/attachment
	// (ResolveEmailIMAPAttachment). Gates email-files-v1.
	FilesBridgeWired bool
	// Now supplies timestamps for suggest prompts
	// (nil = time.Now; tests pin it).
	Now func() time.Time
}

func (d EmailIMAPDeps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d EmailIMAPDeps) crmDeps() CrmEmailDeps {
	return CrmEmailDeps{Email: d.Email}
}

// NotifyEmailIMAPSyncChanged forwards a tracker-deduped
// email-sync-changed event to OnSyncChanged. The watcher /
// sync engine calls it (via its tracker) whenever progress
// or a retry cooldown changes.
func (d EmailIMAPDeps) NotifyEmailIMAPSyncChanged(tracker *EmailIMAPSyncTracker, accountIDs []string) bool {
	if tracker == nil || d.OnSyncChanged == nil {
		return false
	}
	return tracker.NotifySyncChanged(accountIDs, d.OnSyncChanged)
}

func emailIMAPResolveAccess(ctx context.Context, deps EmailIMAPDeps, accountID string) (EmailIMAPAccess, *EmailIMAPError) {
	if deps.Access == nil {
		return EmailIMAPAccess{}, emailIMAPFail(EmailIMAPErrAuth)
	}
	return deps.Access.ResolveIMAPAccess(ctx, accountID)
}

// ResolveEmailIMAPAttachment is the bridge-ready attachment
// producer (route-email.ts attachment + sendEmailFile):
// gated like every email operation, unknown account
// "missing", seam failures mapped to wire errors, success
// as raw bytes for the binary REF file result.
func ResolveEmailIMAPAttachment(ctx context.Context, deps EmailIMAPDeps, input EmailIMAPAttachmentInput) (EmailIMAPFile, *Error) {
	if deps.Email == nil {
		return EmailIMAPFile{}, emailThrown(EmailIMAPErrServer)
	}
	if err := emailRequireEnabled(deps.crmDeps()); err != nil {
		if rpcErr, ok := err.(*Error); ok {
			return EmailIMAPFile{}, rpcErr
		}
		return EmailIMAPFile{}, emailThrown(EmailIMAPErrMissing)
	}
	if _, found := deps.Email.Account(input.AccountID); !found {
		return EmailIMAPFile{}, emailThrown(EmailIMAPErrMissing)
	}
	access, fail := emailIMAPResolveAccess(ctx, deps, input.AccountID)
	if fail != nil {
		return EmailIMAPFile{}, emailThrown(fail.Code)
	}
	file, fail := DownloadEmailIMAPAttachment(ctx, deps.Dial, access, input)
	if fail != nil {
		return EmailIMAPFile{}, emailThrown(fail.Code)
	}
	return file, nil
}

// emailIMAPAttachmentBody is the dispatcher JSON fallback
// for the attachment handler (see the file header): the
// real peer transport is the bridge binary REF.
type emailIMAPAttachmentBody struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Bytes []byte `json:"bytes"`
}

func emailIMAPAttachmentHandler(deps EmailIMAPDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		input, ok := emailIMAPDecodeAttachmentInput(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email attachment request.")
		}
		file, rpcErr := ResolveEmailIMAPAttachment(ctx, deps, input)
		if rpcErr != nil {
			return Result{}, rpcErr
		}
		return Result{Status: http.StatusOK, Body: emailIMAPAttachmentBody{
			Name: file.Name, Type: file.Type, Bytes: file.Bytes,
		}}, nil
	}
}

// DecodeEmailIMAPAttachmentInput is the exported decoder
// for the bridge binary REF (remote rpc dispatch cannot
// call the unexported one).
func DecodeEmailIMAPAttachmentInput(body json.RawMessage) (EmailIMAPAttachmentInput, bool) {
	return emailIMAPDecodeAttachmentInput(body)
}

func emailIMAPDecodeAttachmentInput(body json.RawMessage) (EmailIMAPAttachmentInput, bool) {
	obj, ok := crmExactKeys(body, []string{"accountId", "ref", "part"}, nil)
	if !ok {
		return EmailIMAPAttachmentInput{}, false
	}
	accountID, ok1 := crmDecodeIdentifier(obj["accountId"])
	ref, ok2 := emailDecodeMessageRef(obj["ref"])
	part, ok3 := crmDecodeString(obj["part"])
	if !ok1 || !ok2 || !ok3 || utf16Len(part) > 64 || !emailPartPattern.MatchString(part) {
		return EmailIMAPAttachmentInput{}, false
	}
	return EmailIMAPAttachmentInput{AccountID: accountID, Ref: ref, Part: part}, true
}

func emailIMAPSuggestHandler(deps EmailIMAPDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		input, ok := emailIMAPDecodeSuggestInput(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid email reply request.")
		}
		if err := emailRequireEnabled(deps.crmDeps()); err != nil {
			return Result{}, err
		}
		entry, found := deps.Email.Account(input.AccountID)
		if !found {
			return Result{}, emailThrown(EmailIMAPErrMissing)
		}
		access, fail := emailIMAPResolveAccess(ctx, deps, input.AccountID)
		if fail != nil {
			return Result{}, emailThrown(fail.Code)
		}
		if deps.Dial == nil {
			return Result{}, emailThrown(EmailIMAPErrNetwork)
		}
		refs := input.Refs
		if len(refs) > emailIMAPSuggestThread {
			refs = refs[len(refs)-emailIMAPSuggestThread:]
		}
		session, _, fail := deps.Dial.DialIMAP(ctx, access)
		if fail != nil {
			return Result{}, emailThrown(fail.Code)
		}
		if session == nil {
			return Result{}, emailThrown(EmailIMAPErrServer)
		}
		messages, fail := session.FetchThread(ctx, refs)
		_ = session.Close()
		if fail != nil {
			return Result{}, emailThrown(fail.Code)
		}
		from := input.From
		if !emailCanSendFrom(entry.Account, from) {
			from = entry.Account.Address
		}
		result, fail := emailIMAPSuggestReplies(ctx, deps.Model, input,
			EmailIMAPPerson{Name: entry.Account.Name, Address: from}, messages, deps.now())
		if fail != nil {
			return Result{}, emailThrown(fail.Code)
		}
		return Result{Status: http.StatusOK, Body: result}, nil
	}
}

// --- wrappers over the pre-existing handlers ---

func emailIMAPOverviewHandler(deps EmailIMAPDeps, prev Handler) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if deps.Sync == nil && deps.Folders == nil {
			if prev == nil {
				return Result{}, errUnsupported("This server does not support Email. Update OpenBot on the computer that runs it.")
			}
			return prev(ctx, req)
		}
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		if err := emailRequireEnabled(deps.crmDeps()); err != nil {
			return Result{}, err
		}
		prefs := deps.Email.Preferences()
		entries := deps.Email.Accounts()
		accounts := make([]EmailAccountView, 0, len(entries))
		sync := make([]emailSyncStatus, 0, len(entries))
		folders := []EmailFolder{}
		for _, entry := range entries {
			accounts = append(accounts, emailAccountView(entry.Account))
			sync = append(sync, emailIMAPSyncStatusFor(deps.Sync, entry.Account.ID))
			if deps.Folders != nil {
				if cached, ok := deps.Folders.IMAPFolders(entry.Account.ID); ok {
					for _, folder := range cached {
						folder.Icon = emailIMAPFolderIcon(prefs, folder)
						folders = append(folders, folder)
					}
				}
			}
		}
		return Result{Status: http.StatusOK, Body: emailOverviewBody{
			Accounts:         accounts,
			DefaultAccountID: deps.Email.defaultEmailAccountID(prefs),
			Folders:          folders,
			Tags:             prefs.Tags,
			Rules:            prefs.Rules,
			DomainRules:      prefs.DomainRules,
			Order:            prefs.Order,
			Sync:             sync,
		}}, nil
	}
}

func emailIMAPFolderIcon(prefs EmailPreferences, folder EmailFolder) *string {
	for _, icon := range prefs.Icons {
		if icon.AccountID == folder.AccountID && icon.Path == folder.Path {
			value := icon.Icon
			return &value
		}
	}
	return folder.Icon
}

// emailIMAPHues mirrors email-service.ts HUES/nextHue.
var emailIMAPHues = []int64{155, 75, 300, 25, 240, 95, 200, 340}

func emailIMAPNextHue(entries []emailAccountEntry) int64 {
	used := make(map[int64]bool, len(entries))
	for _, entry := range entries {
		used[entry.Account.Hue] = true
	}
	for _, hue := range emailIMAPHues {
		if !used[hue] {
			return hue
		}
	}
	return emailIMAPHues[len(entries)%len(emailIMAPHues)]
}

func emailIMAPNewUUID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func emailIMAPAddAccountHandler(deps EmailIMAPDeps, prev Handler) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if deps.Dial == nil || deps.SMTP == nil {
			if prev == nil {
				return Result{}, errUnsupported("This server does not support Email. Update OpenBot on the computer that runs it.")
			}
			return prev(ctx, req)
		}
		// Decode mirrors the pre-existing handler exactly
		// (Bun route parses before the gated service).
		obj, ok := crmExactKeys(req.Body,
			[]string{"address", "name", "username", "password", "imap", "smtp"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid email account.")
		}
		address, ok1 := emailDecodeAddress(obj["address"])
		name, ok2 := crmDecodeBounded(obj["name"], emailLimitName)
		username, ok3 := crmDecodeString(obj["username"])
		password, ok4 := crmDecodeString(obj["password"])
		imapServer, ok5 := emailDecodeServer(obj["imap"])
		smtpServer, ok6 := emailDecodeServer(obj["smtp"])
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 ||
			!emailIsFilledText(username, emailLimitUsername) ||
			password == "" || utf16Len(password) > emailLimitPassword {
			return Result{}, errInvalid("Invalid email account.")
		}
		if err := emailRequireEnabled(deps.crmDeps()); err != nil {
			return Result{}, err
		}
		// Bun addAccount local pre-checks, then testAccount:
		// nothing is saved unless verification passes.
		address = strings.TrimSpace(address)
		entries := deps.Email.Accounts()
		for _, entry := range entries {
			if strings.EqualFold(entry.Account.Address, address) {
				code := EmailIMAPErrDuplicate
				return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
			}
		}
		if len(entries) >= emailLimitAccounts {
			code := EmailIMAPErrLimit
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		candidate := storedEmailAccount{
			ID:         emailIMAPNewUUID(),
			Address:    address,
			Name:       strings.TrimSpace(name),
			Hue:        emailIMAPNextHue(entries),
			Username:   strings.TrimSpace(username),
			Imap:       imapServer,
			Smtp:       smtpServer,
			ProviderID: emailProviderIDFor(address, imapServer),
			SavesSent:  false,
			Aliases:    []string{},
		}
		access := EmailIMAPAccess{Account: candidate, Password: password}
		savesSent, fail := VerifyEmailIMAPAccount(ctx, deps.Dial, deps.SMTP, access)
		if fail != nil {
			code := fail.Code
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		candidate.SavesSent = savesSent
		entry, code, err := deps.Email.AddAccount(candidate, password, emailLimitAccounts)
		if err != nil {
			return Result{}, emailMapErr(err)
		}
		if code != "" {
			return Result{Status: http.StatusOK, Body: emailAccountResult{OK: false, Error: &code}}, nil
		}
		if deps.OnEmailChanged != nil {
			deps.OnEmailChanged()
		}
		view := emailAccountView(entry.Account)
		return Result{Status: http.StatusOK, Body: emailAccountResult{OK: true, Account: &view}}, nil
	}
}

func emailIMAPApplyHandler(deps EmailIMAPDeps, prev Handler) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if deps.Dial == nil || deps.Access == nil {
			if prev == nil {
				return Result{}, errUnsupported("This server does not support Email. Update OpenBot on the computer that runs it.")
			}
			return prev(ctx, req)
		}
		change, ok := emailDecodeChange(req.Body)
		if !ok || change == nil || change.kind != "domain-rule-set" || change.folderPath == nil {
			// Removal and every other kind keep the
			// pre-existing local handler (removal is a
			// real write there; the rest stay deferrals).
			if prev == nil {
				return Result{}, errUnsupported("This server does not support Email. Update OpenBot on the computer that runs it.")
			}
			return prev(ctx, req)
		}
		if err := emailRequireEnabled(deps.crmDeps()); err != nil {
			return Result{}, err
		}
		if _, found := deps.Email.Account(change.accountID); !found {
			return Result{Status: http.StatusOK, Body: emailApplyFail(EmailIMAPErrMissing)}, nil
		}
		access, fail := emailIMAPResolveAccess(ctx, deps, change.accountID)
		if fail != nil {
			return Result{Status: http.StatusOK, Body: emailApplyFail(fail.Code)}, nil
		}
		session, _, fail := deps.Dial.DialIMAP(ctx, access)
		if fail != nil {
			return Result{Status: http.StatusOK, Body: emailApplyFail(fail.Code)}, nil
		}
		if session == nil {
			return Result{Status: http.StatusOK, Body: emailApplyFail(EmailIMAPErrServer)}, nil
		}
		folders, _, fail := session.ListFolders(ctx)
		_ = session.Close()
		if fail != nil {
			return Result{Status: http.StatusOK, Body: emailApplyFail(fail.Code)}, nil
		}
		folderPath := *change.folderPath
		selectable := false
		for _, folder := range folders {
			if folder.Path == folderPath && folder.Selectable {
				selectable = true
				break
			}
		}
		if !selectable {
			return Result{Status: http.StatusOK, Body: emailApplyFail(EmailIMAPErrMissing)}, nil
		}
		// setDomainRule (email-apply.ts): replace any rule
		// for (account, lower(domain)); at the rules cap
		// the refusal maps to "server".
		lower := strings.ToLower(change.domain)
		refused := false
		if _, err := deps.Email.UpdatePreferences(func(prefs EmailPreferences) EmailPreferences {
			others := []EmailDomainRule{}
			for _, rule := range prefs.DomainRules {
				if rule.AccountID != change.accountID || rule.Domain != lower {
					others = append(others, rule)
				}
			}
			if len(others) >= emailLimitRules {
				refused = true
				return prefs
			}
			prefs.DomainRules = append(others, EmailDomainRule{
				AccountID: change.accountID, Domain: lower, FolderPath: folderPath,
			})
			return prefs
		}); err != nil {
			return Result{}, emailMapErr(err)
		}
		if refused {
			return Result{Status: http.StatusOK, Body: emailApplyFail(EmailIMAPErrServer)}, nil
		}
		if deps.OnEmailChanged != nil {
			deps.OnEmailChanged()
		}
		return Result{Status: http.StatusOK, Body: emailApplyOK(nil, nil)}, nil
	}
}

// --- attach ---

// emailIMAPSlotLocked finds the first POST route for
// pattern. The caller holds r.mu (write).
func (r *Router) emailIMAPSlotLocked(pattern string) (int, Handler) {
	for i := range r.routes {
		if r.routes[i].Method == "POST" && r.routes[i].Pattern == pattern {
			return i, r.routes[i].Handler
		}
	}
	return -1, nil
}

// emailIMAPSetLocked replaces the handler of the first
// POST route for pattern, or appends a route when none
// exists yet. The caller holds r.mu (write).
func (r *Router) emailIMAPSetLocked(pattern string, handler Handler) {
	if index, _ := r.emailIMAPSlotLocked(pattern); index >= 0 {
		r.routes[index].Handler = handler
		return
	}
	r.routes = append(r.routes, Route{
		Method: "POST", Pattern: pattern, Capability: EmailCapability, Handler: handler,
	})
}

// WithEmailIMAPCapabilities installs the IMAP-backed
// handlers whose seams deps supplies and announces each of
// the five side strings only when its producer is linked
// (see the file header for the per-capability conditions).
// It declares the defs idempotently through the same
// refs WithCrmEmailCapabilities uses, and returns the
// announced names for the daemon log. Call once at
// startup, after WithCrmEmail.
func (r *Router) WithEmailIMAPCapabilities(deps EmailIMAPDeps) []string {
	if deps.Email == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	syncLinked := deps.Sync != nil && deps.OnSyncChanged != nil
	domainLinked := deps.Dial != nil && deps.Access != nil
	multiLinked := deps.Dial != nil && deps.SMTP != nil
	suggestLinked := deps.Dial != nil && deps.Model != nil && deps.Access != nil
	filesLinked := deps.Dial != nil && deps.Access != nil && deps.FilesBridgeWired

	overviewInstalled := false
	if deps.Sync != nil || deps.Folders != nil {
		_, prev := r.emailIMAPSlotLocked(EmailOverviewRoute)
		r.emailIMAPSetLocked(EmailOverviewRoute, emailIMAPOverviewHandler(deps, prev))
		overviewInstalled = true
	}
	addInstalled := false
	if multiLinked {
		_, prev := r.emailIMAPSlotLocked(EmailAddAccountRoute)
		r.emailIMAPSetLocked(EmailAddAccountRoute, emailIMAPAddAccountHandler(deps, prev))
		addInstalled = true
	}
	applyInstalled := false
	if domainLinked {
		_, prev := r.emailIMAPSlotLocked(EmailApplyRoute)
		r.emailIMAPSetLocked(EmailApplyRoute, emailIMAPApplyHandler(deps, prev))
		applyInstalled = true
	}
	suggestInstalled := false
	if suggestLinked {
		if _, prev := r.emailIMAPSlotLocked(EmailSuggestRoute); prev == nil {
			r.emailIMAPSetLocked(EmailSuggestRoute, emailIMAPSuggestHandler(deps))
			suggestInstalled = true
		}
	}
	filesInstalled := false
	if deps.Dial != nil && deps.Access != nil {
		if _, prev := r.emailIMAPSlotLocked(EmailAttachmentRoute); prev == nil {
			r.emailIMAPSetLocked(EmailAttachmentRoute, emailIMAPAttachmentHandler(deps))
			filesInstalled = true
		}
	}

	specs := []struct {
		name     string
		refs     []RouteRef
		producer bool
	}{
		{EmailSuggestCapability, crmEmailWireSuggestRouteRefs, suggestLinked && suggestInstalled},
		{EmailFilesCapability, crmEmailWireFilesRouteRefs, filesLinked && filesInstalled},
		{EmailSyncCapability, crmEmailWireSyncRouteRefs, syncLinked && overviewInstalled},
		{EmailDomainRulesCapability, crmEmailWireDomainRulesRouteRefs, domainLinked && applyInstalled},
		{EmailMultiAccountCapability, crmEmailWireMultiAccountRouteRefs, multiLinked && addInstalled},
	}
	announced := make([]string, 0, len(specs))
	for _, spec := range specs {
		r.ensureCapabilityDefLocked(spec.name, spec.refs)
		if !spec.producer {
			continue
		}
		if !r.crmEmailWireServedLocked(spec.refs) {
			continue
		}
		r.setAnnouncedLocked(spec.name)
		announced = append(announced, spec.name)
	}
	return announced
}
