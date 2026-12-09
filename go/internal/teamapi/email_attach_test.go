package teamapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// emailAttachFakeDialer is a fresh fake dialer whose
// session lists INBOX+Work (Work selectable) and
// advertises savesSent, like the email_imap fixtures.
func emailAttachFakeDialer() *fakeEmailIMAPDialer {
	return &fakeEmailIMAPDialer{
		savesSent: true,
		session: &fakeEmailIMAPSession{
			delimiter: "/",
			folders: []EmailFolder{
				{AccountID: "acct-1", Path: "INBOX", Name: "INBOX", Selectable: true},
				{AccountID: "acct-1", Path: "Work", Name: "Work", Selectable: true},
			},
		},
	}
}

func emailAttachFakeAccess() fakeEmailIMAPAccessResolver {
	return fakeEmailIMAPAccessResolver{passwords: map[string]string{"acct-1": "pw"}}
}

// TestEmailIMAPWiringGatingFlags pins the honest opt-ins:
// a flag links its capability only with its seams in
// Deps, and a supplied-but-unflagged producer is
// withheld entirely (not merely unannounced).
func TestEmailIMAPWiringGatingFlags(t *testing.T) {
	emit := func(EmailIMAPSyncEvent) {}
	cases := []struct {
		name string
		opts EmailIMAPWiringOptions
		// deps checks beyond the announcement lists.
		checkDeps func(t *testing.T, w EmailIMAPWiring)
		want      []string
		wantNot   []string
	}{
		{
			name: "no flags withholds every producer",
			opts: EmailIMAPWiringOptions{
				Dial:             emailAttachFakeDialer(),
				SMTP:             &fakeEmailSMTPVerifier{},
				Access:           emailAttachFakeAccess(),
				Model:            &fakeEmailIMAPSuggestModel{},
				FilesBridgeWired: true,
				SyncTracker:      NewEmailIMAPSyncTracker(),
				OnSyncChanged:    emit,
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Dial != nil || w.Deps.SMTP != nil || w.Deps.Access != nil ||
					w.Deps.Model != nil || w.Deps.Sync != nil || w.Deps.OnSyncChanged != nil ||
					w.Deps.FilesBridgeWired {
					t.Fatalf("deps with no flags: %+v, want all producers withheld", w.Deps)
				}
				// The folder cache is the one default-on
				// seam: it announces nothing by itself.
				if w.FolderCache == nil || w.Deps.Folders == nil {
					t.Fatalf("folder cache must be built by default (announces nothing alone)")
				}
			},
			wantNot: []string{EmailMultiAccountCapability, EmailDomainRulesCapability,
				EmailSuggestCapability, EmailFilesCapability, EmailSyncCapability},
		},
		{
			name: "multi only needs dial+smtp in deps",
			opts: EmailIMAPWiringOptions{
				MultiAccount: true,
				Dial:         emailAttachFakeDialer(),
				SMTP:         &fakeEmailSMTPVerifier{},
				Access:       emailAttachFakeAccess(),
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Dial == nil || w.Deps.SMTP == nil {
					t.Fatalf("multi deps must carry Dial+SMTP: %+v", w.Deps)
				}
				if w.Deps.Access != nil {
					t.Fatalf("multi-only must withhold Access (domain off)")
				}
			},
			want:    []string{EmailMultiAccountCapability},
			wantNot: []string{EmailDomainRulesCapability, EmailSuggestCapability},
		},
		{
			name: "domain only needs dial+access in deps",
			opts: EmailIMAPWiringOptions{
				DomainRules: true,
				Dial:        emailAttachFakeDialer(),
				SMTP:        &fakeEmailSMTPVerifier{},
				Access:      emailAttachFakeAccess(),
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Dial == nil || w.Deps.Access == nil {
					t.Fatalf("domain deps must carry Dial+Access: %+v", w.Deps)
				}
				if w.Deps.SMTP != nil {
					t.Fatalf("domain-only must withhold SMTP (multi off)")
				}
			},
			want:    []string{EmailDomainRulesCapability},
			wantNot: []string{EmailMultiAccountCapability},
		},
		{
			name: "multi and domain link together, nothing else",
			opts: EmailIMAPWiringOptions{
				MultiAccount: true,
				DomainRules:  true,
				Dial:         emailAttachFakeDialer(),
				SMTP:         &fakeEmailSMTPVerifier{},
				Access:       emailAttachFakeAccess(),
			},
			want: []string{EmailMultiAccountCapability, EmailDomainRulesCapability},
			wantNot: []string{EmailSuggestCapability, EmailFilesCapability,
				EmailSyncCapability},
		},
		{
			name: "suggest flag without model stays off",
			opts: EmailIMAPWiringOptions{
				Suggest: true,
				Dial:    emailAttachFakeDialer(),
				Access:  emailAttachFakeAccess(),
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Model != nil {
					t.Fatalf("model must stay withheld without a supplied model")
				}
			},
			wantNot: []string{EmailSuggestCapability, EmailMultiAccountCapability,
				EmailDomainRulesCapability},
		},
		{
			name: "suggest with model links (and domain, shared seams)",
			opts: EmailIMAPWiringOptions{
				Suggest: true,
				Model:   &fakeEmailIMAPSuggestModel{reply: "{}"},
				Dial:    emailAttachFakeDialer(),
				Access:  emailAttachFakeAccess(),
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Model == nil {
					t.Fatalf("suggest deps must carry the supplied model")
				}
			},
			// Dial+Access in deps is also the domain-rules
			// producer, so it links too (see wiring header).
			want:    []string{EmailSuggestCapability, EmailDomainRulesCapability},
			wantNot: []string{EmailMultiAccountCapability, EmailFilesCapability},
		},
		{
			name: "files flag without bridge certification stays off",
			opts: EmailIMAPWiringOptions{
				Files:  true,
				Dial:   emailAttachFakeDialer(),
				Access: emailAttachFakeAccess(),
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.FilesBridgeWired {
					t.Fatalf("bridge certification must stay off without FilesBridgeWired")
				}
			},
			wantNot: []string{EmailFilesCapability, EmailDomainRulesCapability},
		},
		{
			name: "files with bridge certification links",
			opts: EmailIMAPWiringOptions{
				Files:            true,
				FilesBridgeWired: true,
				Dial:             emailAttachFakeDialer(),
				Access:           emailAttachFakeAccess(),
			},
			want:    []string{EmailFilesCapability},
			wantNot: []string{EmailMultiAccountCapability, EmailSuggestCapability},
		},
		{
			name: "sync without emitter stays off",
			opts: EmailIMAPWiringOptions{
				Sync:        true,
				SyncTracker: NewEmailIMAPSyncTracker(),
				Dial:        emailAttachFakeDialer(),
				Access:      emailAttachFakeAccess(),
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Sync != nil || w.Deps.OnSyncChanged != nil {
					t.Fatalf("sync must be withheld whole without the emitter")
				}
				if w.NotifyEmailSyncChanged([]string{"acct-1"}) {
					t.Fatalf("notify must not emit while sync is unlinked")
				}
			},
			wantNot: []string{EmailSyncCapability},
		},
		{
			name: "sync without tracker stays off",
			opts: EmailIMAPWiringOptions{
				Sync:          true,
				OnSyncChanged: emit,
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Sync != nil || w.Deps.OnSyncChanged != nil {
					t.Fatalf("sync must be withheld whole without the tracker")
				}
			},
			wantNot: []string{EmailSyncCapability},
		},
		{
			name: "sync trio links",
			opts: EmailIMAPWiringOptions{
				Sync:          true,
				SyncTracker:   NewEmailIMAPSyncTracker(),
				OnSyncChanged: emit,
				Dial:          emailAttachFakeDialer(),
				Access:        emailAttachFakeAccess(),
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.Deps.Sync == nil || w.Deps.OnSyncChanged == nil {
					t.Fatalf("sync deps must carry tracker+emitter: %+v", w.Deps)
				}
			},
			want:    []string{EmailSyncCapability},
			wantNot: []string{EmailMultiAccountCapability, EmailSuggestCapability},
		},
		{
			name: "folder cache disabled withholds it",
			opts: EmailIMAPWiringOptions{
				MultiAccount:       true,
				DisableFolderCache: true,
				Dial:               emailAttachFakeDialer(),
				SMTP:               &fakeEmailSMTPVerifier{},
			},
			checkDeps: func(t *testing.T, w EmailIMAPWiring) {
				t.Helper()
				if w.FolderCache != nil || w.Deps.Folders != nil {
					t.Fatalf("disabled folder cache must be withheld")
				}
				if fail := w.RefreshFolders(context.Background(), "acct-1"); fail == nil || fail.Code != EmailIMAPErrServer {
					t.Fatalf("refresh without cache: fail=%v, want server", fail)
				}
			},
			want: []string{EmailMultiAccountCapability},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
			wiring := NewEmailIMAPWiring(emailStore, tc.opts)
			if tc.checkDeps != nil {
				tc.checkDeps(t, wiring)
			}
			announced := wiring.Attach(router)
			for _, name := range tc.want {
				if !emailIMAPContainsString(announced, name) {
					t.Fatalf("announced=%v, want %s", announced, name)
				}
			}
			for _, name := range tc.wantNot {
				if emailIMAPContainsString(announced, name) {
					t.Fatalf("announced=%v, %s must stay unannounced", announced, name)
				}
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}

	// Nil store: nothing links, whatever the flags say.
	t.Run("nil store links nothing", func(t *testing.T) {
		router, _, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
		wiring := NewEmailIMAPWiring(nil, EmailIMAPWiringOptions{
			MultiAccount:     true,
			DomainRules:      true,
			Suggest:          true,
			Model:            &fakeEmailIMAPSuggestModel{},
			Files:            true,
			FilesBridgeWired: true,
			Sync:             true,
			SyncTracker:      NewEmailIMAPSyncTracker(),
			OnSyncChanged:    emit,
			Dial:             emailAttachFakeDialer(),
			SMTP:             &fakeEmailSMTPVerifier{},
			Access:           emailAttachFakeAccess(),
		})
		if wiring.Deps.Email != nil || wiring.Deps.Dial != nil || wiring.Deps.SMTP != nil ||
			wiring.Deps.Access != nil || wiring.FolderCache != nil {
			t.Fatalf("nil-store deps must be zero: %+v", wiring.Deps)
		}
		if announced := wiring.Attach(router); len(announced) != 0 {
			t.Fatalf("nil-store attach announced %v, want none", announced)
		}
	})
}

// TestEmailIMAPWiringRoundTripRoutes exercises the gated
// wiring end-to-end over fakes: folder refresh lands in
// the overview, add-account verifies+saves, and a
// domain-rule-set persists — all through the deps the
// helper built, with OnEmailChanged forwarded.
func TestEmailIMAPWiringRoundTripRoutes(t *testing.T) {
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	changed := 0
	wiring := NewEmailIMAPWiring(emailStore, EmailIMAPWiringOptions{
		MultiAccount:   true,
		DomainRules:    true,
		Dial:           emailAttachFakeDialer(),
		SMTP:           &fakeEmailSMTPVerifier{},
		Access:         emailAttachFakeAccess(),
		OnEmailChanged: func() { changed++ },
	})
	if wiring.FolderCache == nil {
		t.Fatalf("default wiring must retain the concrete folder cache")
	}
	announced := wiring.Attach(router)
	for _, name := range []string{EmailMultiAccountCapability, EmailDomainRulesCapability} {
		if !emailIMAPContainsString(announced, name) {
			t.Fatalf("announced=%v, want %s", announced, name)
		}
	}
	for _, name := range []string{EmailSyncCapability, EmailSuggestCapability, EmailFilesCapability} {
		if emailIMAPContainsString(announced, name) {
			t.Fatalf("announced=%v, %s must stay unannounced", announced, name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Folder round-trip: refresh over the fake dialer,
	// then the overview serves the cached list.
	if fail := wiring.RefreshFolders(context.Background(), "acct-1"); fail != nil {
		t.Fatalf("RefreshFolders: fail=%v", fail)
	}
	status, body := crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview after refresh", status, body)
	folders, _ := body["folders"].([]any)
	foundWork := false
	for _, raw := range folders {
		folder, _ := raw.(map[string]any)
		if folder["path"] == "Work" {
			foundWork = true
		}
	}
	if !foundWork {
		t.Fatalf("overview folders must carry cached Work: %v", body["folders"])
	}

	// Add-account round-trip (verified save, savesSent).
	status, result := crmEmailCall(t, router, EmailAddAccountRoute,
		`{"address":"new@example.com","name":"New","username":"new@example.com","password":"pw",`+
			`"imap":{"host":"imap.example.com","port":993,"security":"tls"},`+
			`"smtp":{"host":"smtp.example.com","port":465,"security":"tls"}}`)
	crmEmailOK(t, "wire add-account", status, result)
	if result["ok"] != true {
		t.Fatalf("add-account: %v, want ok", result)
	}
	account, _ := result["account"].(map[string]any)
	if account["savesSent"] != true {
		t.Fatalf("saved account savesSent: %v", account)
	}
	if changed < 1 {
		t.Fatalf("OnEmailChanged must fire after verified save, count=%d", changed)
	}

	// Domain-rule round-trip (persisted lowercase).
	status, result = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"domain-rule-set","accountId":"acct-1","domain":"Work.Example.COM","folderPath":"Work"}`)
	crmEmailOK(t, "wire domain-rule-set", status, result)
	if result["ok"] != true {
		t.Fatalf("domain-rule-set: %v, want ok", result)
	}
	rules := emailStore.Preferences().DomainRules
	if len(rules) != 1 || rules[0].Domain != "work.example.com" || rules[0].FolderPath != "Work" {
		t.Fatalf("domain rules after set: %+v", rules)
	}
	if changed < 2 {
		t.Fatalf("OnEmailChanged must fire after domain-rule-set, count=%d", changed)
	}
}

// TestEmailIMAPWiringSyncEventRoundTrip covers the sync
// trio: announcement, deduped notify through the wiring
// helper, and the wire map the daemon emitter broadcasts.
func TestEmailIMAPWiringSyncEventRoundTrip(t *testing.T) {
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	tracker := NewEmailIMAPSyncTracker()
	retry := time.Date(2026, 12, 9, 18, 30, 0, 0, time.UTC)
	tracker.SetProgress("acct-1", EmailIMAPSyncProgress{Loaded: 7, Total: 9, RetryAt: &retry})

	var events []EmailIMAPSyncEvent
	wiring := NewEmailIMAPWiring(emailStore, EmailIMAPWiringOptions{
		Sync:               true,
		SyncTracker:        tracker,
		OnSyncChanged:      func(event EmailIMAPSyncEvent) { events = append(events, event) },
		DisableFolderCache: true,
	})
	announced := wiring.Attach(router)
	if !emailIMAPContainsString(announced, EmailSyncCapability) {
		t.Fatalf("announced=%v, want sync", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	if !wiring.NotifyEmailSyncChanged([]string{"acct-1"}) {
		t.Fatalf("first notify must emit")
	}
	if wiring.NotifyEmailSyncChanged([]string{"acct-1"}) {
		t.Fatalf("unchanged notify must be deduped")
	}
	if len(events) != 1 {
		t.Fatalf("events=%d, want 1", len(events))
	}

	// Wire map round-trip: the exact JSON the emitter
	// forwards to peers.
	wireMap, ok := EmailIMAPSyncChangedWireMap(events[0])
	if !ok {
		t.Fatalf("wire map refused a tracker event: %+v", events[0])
	}
	raw, err := json.Marshal(wireMap)
	if err != nil {
		t.Fatalf("marshal wire map: %v", err)
	}
	for _, frag := range []string{`"type":"email-sync-changed"`, `"accountId":"acct-1"`, `"loaded":7`, `"total":9`, `"retryAt":"2026-12-09T18:30:00.000Z"`} {
		if !strings.Contains(string(raw), frag) {
			t.Fatalf("wire map JSON missing %s: %s", frag, raw)
		}
	}
	var decoded struct {
		Type     string `json:"type"`
		Accounts []struct {
			AccountID string `json:"accountId"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil ||
		decoded.Type != "email-sync-changed" || len(decoded.Accounts) != 1 ||
		decoded.Accounts[0].AccountID != "acct-1" {
		t.Fatalf("decoded wire map: %+v err=%v", decoded, err)
	}

	// Mistyped and over-limit events fail closed.
	if _, ok := EmailIMAPSyncChangedWireMap(EmailIMAPSyncEvent{Type: "nope"}); ok {
		t.Fatalf("mistyped event must be refused")
	}
	many := make([]EmailIMAPSyncStatus, emailLimitAccounts+1)
	if _, ok := EmailIMAPSyncChangedWireMap(EmailIMAPSyncEvent{
		Type: EmailIMAPSyncChangedType, Accounts: many,
	}); ok {
		t.Fatalf("over-limit event must be refused")
	}
	// Nil accounts render as [] (never null) like the guard.
	emptyMap, ok := EmailIMAPSyncChangedWireMap(EmailIMAPSyncEvent{Type: EmailIMAPSyncChangedType})
	if !ok {
		t.Fatalf("empty event must render")
	}
	rawEmpty, _ := json.Marshal(emptyMap)
	if !strings.Contains(string(rawEmpty), `"accounts":[]`) {
		t.Fatalf("empty accounts must render []: %s", rawEmpty)
	}
}

// TestEmailIMAPWiringTypedNilSafety pins the typed-nil
// guard: a (*T)(nil) seam override is treated as absent
// and replaced by the real wire producer, never linked
// as a nil behind a non-nil interface. The zero wiring
// and a nil router are safe no-ops.
func TestEmailIMAPWiringTypedNilSafety(t *testing.T) {
	router, emailStore, _ := emailIMAPFreshRouter(t, crmEmailAccountFixture)

	wiring := NewEmailIMAPWiring(emailStore, EmailIMAPWiringOptions{
		MultiAccount: true,
		DomainRules:  true,
		Dial:         (*fakeEmailIMAPDialer)(nil),
		SMTP:         (*fakeEmailSMTPVerifier)(nil),
		Access:       (*fakeEmailIMAPAccessResolver)(nil),
	})
	if _, ok := wiring.Deps.Dial.(*EmailWireIMAPDialer); !ok {
		t.Fatalf("typed-nil dial must fall back to the wire dialer, got %T", wiring.Deps.Dial)
	}
	if _, ok := wiring.Deps.SMTP.(*EmailWireSMTPVerifier); !ok {
		t.Fatalf("typed-nil smtp must fall back to the wire verifier, got %T", wiring.Deps.SMTP)
	}
	if _, ok := wiring.Deps.Access.(EmailWireAccessResolver); !ok {
		t.Fatalf("typed-nil access must fall back to the wire resolver, got %T", wiring.Deps.Access)
	}
	if wiring.FolderCache == nil {
		t.Fatalf("typed-nil overrides must still build the real folder cache")
	}
	if announced := wiring.Attach(nil); announced != nil {
		t.Fatalf("Attach(nil) = %v, want nil", announced)
	}

	// Zero value: safe no-ops everywhere.
	var zero EmailIMAPWiring
	if announced := zero.Attach(router); len(announced) != 0 {
		t.Fatalf("zero wiring announced %v, want none", announced)
	}
	if zero.NotifyEmailSyncChanged([]string{"acct-1"}) {
		t.Fatalf("zero wiring notify must not emit")
	}
	if fail := zero.RefreshFolders(context.Background(), "acct-1"); fail == nil || fail.Code != EmailIMAPErrServer {
		t.Fatalf("zero wiring refresh: fail=%v, want server", fail)
	}
	if fail := zero.RefreshFolders(nil, "acct-1"); fail == nil {
		t.Fatalf("zero wiring refresh with nil ctx must fail closed, not panic")
	}
}
