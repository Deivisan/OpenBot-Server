// Admin dispatcher wiring: builds the skills library and the extras
// service from userData, takes the vault the daemon already built, and
// attaches the admin routes to the router.
//
// This file exists because daemon.go is owned by another lane in
// parallel: New does NOT call AttachAdmin yet. The coordinator adds
// the one line at merge, after the vault/files block in New:
//
//	if err := d.AttachAdmin(); err != nil {
//		d.logf("daemon: admin unavailable: %v", err)
//	}
//
// AttachAdmin must be called exactly once: AddAdminRoutes duplicates
// the routes on a second call.
package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	"github.com/Deivisan/OpenBot-Server/go/internal/account"
	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/hidden"
	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	storecrypto "github.com/Deivisan/OpenBot-Server/go/internal/store"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Compile-time proof that the account client backs google-apps-usage-v1.
var _ teamapi.GoogleAppsPaidCredits = (*account.Client)(nil)

// AttachAdmin builds the admin producers and attaches their routes.
// It is local-only: no account, no bridge, no network beyond the
// unauthenticated GitHub read. A vault the daemon could not build is
// nil and its routes are skipped by AddAdminRoutes; the extras
// service always loads (a store that fails to load yields the empty
// store plus a warning).
func (d *Daemon) AttachAdmin() error {
	home, _ := os.UserHomeDir()
	svc, warnings := extras.LoadService(d.userData)
	for _, warning := range warnings {
		d.logf("daemon: extras: %v", warning)
	}
	svc.AgentExists = func(id string) bool {
		_, found, err := d.sqlStore.Agent(context.Background(), id)
		return err == nil && found
	}
	svc.KnownAgentIDs = d.knownAgentIDs()
	svc.OnAgentsChanged = d.emitAgentsChanged
	svc.AgentSource = teamapi.NewMarketplaceAccountAgentSource(d.sqlStore)
	adminDeps := teamapi.AdminDeps{
		Store:   d.sqlStore,
		WorkDir: d.cfg.WorkDir,
		Skills: teamapi.SkillsDeps{
			LibraryRoot: filepath.Join(d.userData, "local-skills"),
			HomeDir:     home,
			GitHub:      &skills.GitHubSource{Client: http.DefaultClient},
			Learning:    &skills.LearningStore{Path: filepath.Join(d.userData, "openbot-skill-learning-v1.json")},
			Suggestions: &skills.SuggestionStore{Path: filepath.Join(d.userData, "openbot-skill-suggestions-v1.json")},
		},
		Vault:  d.vault,
		Extras: svc,
		OnSkillsChanged: func(agentID string) {
			d.emitSkillsChanged(agentID)
		},
	}
	feedbackWiring := teamapi.NewFeedbackWiring(adminDeps, true)
	skillsWiring := teamapi.NewSkillsTailWiring(adminDeps)
	attached := d.router.AddAdminRoutes(feedbackWiring.Admin)
	d.logf("daemon: admin attached: %v", attached)
	// Queue extras (lane queue2): the agent queue snapshot (window),
	// the queue/edit window wrap, and the pin sidebar-layout routes
	// over the extras store. Queue holds and welcomes stay
	// unannounced (no lifecycle caller yet).
	attachedQueueExt := d.router.WithQueueExt(teamapi.QueueExtDeps{
		Queue:   d.queue,
		Welcome: d.turns,
		Extras:  svc,
	})
	d.logf("daemon: queue ext attached: %v", attachedQueueExt)
	// Agent extras (lane agents2): waits, voices, host voice model and
	// the sidebar folder-pins gate. Retry/Publisher/Creator seams stay
	// nil, so those capabilities remain unannounced.
	attachedAgentExt := d.router.WithAgentExt(d.sqlStore, teamapi.AgentExtDeps{
		Dir:    d.userData,
		Vault:  d.vault,
		Extras: svc,
	})
	d.logf("daemon: agent ext attached: %v", attachedAgentExt)
	// Hidden agents: the user-hidden list (agent-hidden-v1) and the
	// router's per-request hidden filter. The router owns the store
	// reference, so no daemon field is needed; AttachAdmin runs once.
	store := hidden.Load(d.userData)
	store.OnChanged = d.emitHiddenAgentsChangedAgents
	// The extras service filters hidden agents out of the sidebar
	// layout and pins snapshots; the predicate is live, so a hide or
	// unhide reflects on the next read.
	svc.HiddenAgents = store.IsHidden
	svc.Library.SetTurnsExtOnChanged(d.emitTurnsExtLibraryFoldersChanged)
	d.router.WithHiddenAgents(store)
	// Attachment binary REF seam (preview/range/inline) + facts
	// enrichment (dims/thumbhash): announced only with the wiring.
	attachedBinaryREF := d.router.WithAttachmentBinaryREF()
	d.logf("daemon: attachment binary REF attached: %v", attachedBinaryREF)
	attachedFacts := d.router.WithAttachmentFacts(teamapi.NewAttachmentFacts(d.files))
	d.logf("daemon: attachment facts attached: %v", attachedFacts)
	// Host key rotation safe halves (status/prepare/validate);
	// execution awaits owner decision, capability never announced.
	d.router.WithHostKeyRotation(teamapi.HostKeyRotationDeps{Dir: d.userData})
	// sync-v1 hub + transport: producers over the stores above;
	// announced only with the bridge attached to serve it.
	d.syncHub = d.router.WithSync(teamapi.SyncHubDeps{
		Store:              d.sqlStore,
		Hidden:             store,
		Extras:             svc,
		NotificationLevels: &teamapi.AgentNotificationLevelsStore{Path: filepath.Join(d.userData, teamapi.AgentNotificationLevelsFile)},
		Workflows:          d.workflowStore,
		Routines:           d.routines,
		Channels:           d.channelStore,
	})
	if d.remoteGlue != nil {
		d.remoteGlue.SetSyncTransport(d.syncHub, func(string) map[string]bool { return store.HiddenSet() })
		d.router.AnnounceSync()
		d.logf("daemon: sync-v1 attached")
	}
	// Agent memories (agent-memories-v1 cluster, lane L1): CRUD +
	// selection/inclusion over the SQL store, preference files in
	// userData; mutations broadcast memories-changed.
	attachedMemories := d.router.WithAgentMemories(teamapi.AgentMemoriesDeps{
		Store:    d.sqlStore,
		Memories: d.sqlStore,
		Dir:      d.userData,
		OnMemoriesChanged: func(id string) {
			d.emitMemoriesChanged(id)
		},
	})
	d.logf("daemon: agent memories attached: %v", attachedMemories)
	if d.memoryReview != nil && d.router.WithMemoryReviewJob(d.memoryReview) {
		d.logf("daemon: memory review attached: %v", []string{teamapi.MemoryReviewCapability})
	}
	attachedVaultImport := d.router.WithVaultImport(d.vault)
	d.logf("daemon: vault import attached: %v", attachedVaultImport)
	// Password managers (password-managers-v1): Proton Pass is the
	// driver the Bun headless registers; 1Password/Bitwarden are the
	// separate connector surfaces. A missing CLI is reported per
	// manager in the status, never as a missing producer.
	if d.vault != nil {
		if cipher, cerr := storecrypto.EnsureCipher(storecrypto.KeyPath(d.userData)); cerr != nil {
			d.logf("daemon: password managers unavailable: %v", cerr)
		} else if driver, derr := vault.NewProtonPassDriver(vault.ProtonPassDriverOptions{
			Store:         vault.NewPMRecordStore(filepath.Join(d.userData, "openbot-protonpass-connector-v1.json"), cipher),
			DataDirectory: filepath.Join(d.userData, "provider-state", "protonpass-host"),
		}); derr != nil {
			d.logf("daemon: password managers unavailable: %v", derr)
		} else if pmSvc, serr := vault.NewPasswordManagersService([]vault.PasswordManagerDriver{driver}); serr != nil {
			d.logf("daemon: password managers unavailable: %v", serr)
		} else {
			if lerr := pmSvc.Load(context.Background()); lerr != nil {
				d.logf("daemon: password managers did not load: %v", lerr)
			}
			attachedPM := d.router.WithPasswordManagers(pmSvc)
			d.logf("daemon: password managers attached: %v", attachedPM)
		}
	}
	// Agent instructions + task-limit (agent-instructions-v1 /
	// agent-task-limit-v1) and usage-limit routes on seams (no
	// producer yet: honest empty list / 400 switch, unannounced).
	attachedInstructions := d.router.WithAgentInstructions(teamapi.AgentInstructionsDeps{
		Store:   d.sqlStore,
		WorkDir: d.cfg.WorkDir,
	})
	d.logf("daemon: agent instructions attached: %v", attachedInstructions)
	attachedTaskLimit := d.router.WithAgentTaskLimit(teamapi.AgentTaskLimitDeps{Store: d.sqlStore})
	d.logf("daemon: agent task-limit attached: %v", attachedTaskLimit)
	attachedUsageLimit := d.router.WithAgentUsageLimit(teamapi.AgentUsageLimitDeps{Store: d.sqlStore})
	d.logf("daemon: agent usage-limit attached: %v", attachedUsageLimit)
	// Agent settings part 2 (backup models, speed/fast-mode,
	// notification levels): store-backed settings; notification
	// levels broadcast on change.
	attachedSettings2 := d.router.WithAgentSettings2(teamapi.AgentSettings2Deps{
		Agents: d.sqlStore,
		Model:  d.sqlStore,
		Dir:    d.userData,
		OnNotificationLevelsChanged: func(snapshot teamapi.AgentNotificationLevelsSnapshot) {
			d.emitAgentNotificationLevelsChanged(snapshot)
		},
	})
	d.logf("daemon: agent settings 2 attached: %v", attachedSettings2)
	// Agent model catalog (GET /v1/agents/models): the ACP agent's
	// own model list, so the phone's model picker opens with the
	// real choices (including opencode-go/* ids).
	d.router.WithAgentModels(d.agentModelCatalog)
	d.logf("daemon: agent models catalog attached")
	// Notification rules (notification-rules-v1): routes + the
	// same store instance the push gate reads (announced only
	// together with the push wiring in daemon.New).
	notifRulesStore := d.router.WithNotificationRules(teamapi.NotificationRulesDeps{
		Store:  d.sqlStore,
		Dir:    d.userData,
		Levels: &teamapi.AgentNotificationLevelsStore{Path: filepath.Join(d.userData, teamapi.AgentNotificationLevelsFile)},
	})
	d.logf("daemon: notification rules attached: %v", notifRulesStore != nil)
	// Host admin core (L3): timezone / turn-limits / agent-limit
	// settings in userData preference files. Identity updater plumbed
	// from the account client when present (typed-nil guard: only a
	// real client becomes the updater, announcing host-admin-v1).
	var hostIdentity teamapi.HostIdentityUpdater
	var hostAppearance teamapi.HostAppearanceUpdater
	if c, ok := d.cfg.Account.(*account.Client); ok && c != nil {
		identityWriter := account.NewIdentityWriter(c)
		hostIdentity = identityWriter
		hostAppearance = identityWriter
	}
	attachedHostAdmin := d.router.WithHostAdmin(teamapi.HostAdminDeps{
		Dir:                     d.userData,
		Store:                   d.sqlStore,
		Identity:                hostIdentity,
		OnHostTurnLimitsChanged: d.emitHostTurnLimitsChanged,
	})
	d.logf("daemon: host admin attached: %v", attachedHostAdmin)
	attachedHostAppearance := d.router.WithHostAppearance(teamapi.HostAppearanceDeps{
		Updater:                 hostAppearance,
		OnHostAppearanceChanged: d.emitHostAppearance,
	})
	d.logf("daemon: host appearance attached: %v", attachedHostAppearance)
	// Machine resources + background processes (L3): real /proc
	// sampling and left-process discovery over the roster.
	attachedHostResources := d.router.WithHostResources(teamapi.MachineResourcesDeps{
		Dir: d.userData,
	})
	d.logf("daemon: machine resources attached: %v", attachedHostResources)
	attachedBackgroundProcesses := d.router.WithBackgroundProcesses(teamapi.BackgroundProcessesDeps{
		ListAgents: func(ctx context.Context) ([]teamapi.BackgroundAgent, error) {
			raws, err := d.sqlStore.ListAgents(ctx)
			if err != nil {
				return nil, err
			}
			agents := make([]teamapi.BackgroundAgent, 0, len(raws))
			for _, raw := range raws {
				var row struct {
					ID            string `json:"id"`
					WorkspacePath string `json:"workspacePath"`
				}
				if err := json.Unmarshal(raw, &row); err != nil || row.ID == "" {
					continue
				}
				agents = append(agents, teamapi.BackgroundAgent{ID: row.ID, WorkspacePath: row.WorkspacePath})
			}
			return agents, nil
		},
	})
	d.logf("daemon: background processes attached: %v", attachedBackgroundProcesses)
	// Local servers: registry read + create/delete writers over the
	// Bun registry file (announces only with cipher + all routes).
	attachedLocalServers := d.router.WithLocalServersWrite(teamapi.LocalServersWriteDeps{Dir: d.userData})
	d.logf("daemon: local servers attached: %v", attachedLocalServers)
	// Host personality (settings + prompt consumer share one store).
	personalityStore := &teamapi.HostPersonalityStore{Path: filepath.Join(d.userData, teamapi.HostPersonalityPreferenceFile)}
	attachedPersonality := d.router.WithHostPersonality(teamapi.HostPersonalityDeps{Store: personalityStore})
	d.turns.AttachPersonality(personalityStore)
	d.logf("daemon: host personality attached: %v", attachedPersonality)
	// Host signal home (L3): no list/current/setter producer exists in
	// account/remote yet, so deps stay nil: routes answer honest 400
	// unsupported and the capability stays off (see signal_home.go).
	attachedSignalHome := d.router.WithHostSignalHome(teamapi.HostSignalHomeDeps{})
	d.logf("daemon: host signal home attached: %v", attachedSignalHome)
	// Agent appearance/access/defaults (settings part 3): colors,
	// new-chat flag, host settings, plan-card, admin flags, pending
	// runtime, access levels + defaults files. Change events bridge.
	attachedAppearance := d.router.WithAgentAppearance(teamapi.AgentAppearanceDeps{
		Store:                d.sqlStore,
		OnAgentColorsChanged: d.emitAgentColorsChanged,
		OnChatColorsChanged:  d.emitChatColorsChanged,
	})
	d.logf("daemon: agent appearance attached: %v", attachedAppearance)
	attachedAccessDefaults := d.router.WithAgentAccessDefaults(teamapi.AgentAccessDefaultsDeps{
		Settings:             d.sqlStore,
		Dir:                  d.userData,
		OnAgentAccessChanged: d.emitAgentAccessChanged,
	})
	d.logf("daemon: agent access/defaults attached: %v", attachedAccessDefaults)
	attachedAgentTail := d.router.WithAgentTailCapabilities(teamapi.AgentTailDeps{
		Store:          d.sqlStore,
		Extras:         svc,
		ImportSpoolDir: filepath.Join(d.userData, "agent-import-v2-spool"),
	})
	d.logf("daemon: agent tail attached: %v", attachedAgentTail)
	createWiring := teamapi.NewAgentCreateWiring(teamapi.AgentCreateAttachDeps{
		Store:           d.sqlStore,
		Welcome:         d.turns,
		Sender:          d.turns,
		Extras:          svc,
		KnownAgentIDs:   d.knownAgentIDs,
		OnAgentsChanged: d.emitAgentsChanged,
		UserData:        d.userData,
	})
	attachedCreate := createWiring.Attach(d.router)
	if len(attachedCreate) > 0 {
		d.logf("daemon: agent create attached: %v", attachedCreate)
	}
	queueFinal := queue.NewLifecycleFinal(queue.LifecycleFinalDeps{
		Runtime:         d.queue,
		WelcomePending:  d.turns,
		WelcomeDelivery: d.turns,
		MemberLeave:     teamapi.NewQueueLifecycleFinalMemberStore(d.userData),
		Emit:            d.emitQueueChanged,
		CreationWired:   len(attachedCreate) > 0,
	})
	if announced := d.router.WithQueueLifecycleFinal(queueFinal); len(announced) > 0 {
		d.logf("daemon: queue lifecycle final attached: %v", announced)
	}
	d.holdProvider = turns.NewQueueHoldProviderSource(turns.QueueHoldProviderDeps{
		Sink:  queueFinal,
		Wired: true,
		// Sign-in needles (queue-hold-sign-in-v1): the provider
		// auth signal this host exposes is the ACP wire error
		// TEXT ("acp error <code>: <message>", acp/client.go).
		// Wording sourced from the Bun opencode flavour
		// classifier @5221b9a222: the typed gate is JSON-RPC
		// code -32000 (auth required, acp-client.ts:2340) and
		// the credentials-rejected detail regex
		// (acp-flavor-opencode.ts:369). A clean-env Rodin ACP
		// capture (2026-12-11) confirmed the free-limit error
		// (-32603) does NOT match these needles. Transport
		// needles still win in the classifier.
		SignInNeedles: []string{
			"acp error -32000",
			"invalid api key",
			"api key not valid",
			"unauthorized",
			"unauthorised",
			"token refresh failed",
			"authentication failed",
		},
	})
	if announced := d.router.WithQueueHoldProvider(d.holdProvider); len(announced) > 0 {
		d.logf("daemon: queue hold provider attached: %v", announced)
	}
	attachedAudit := d.router.WithAnnounceAuditCapabilities(teamapi.AnnounceAuditDeps{
		Store:                   d.sqlStore,
		Extras:                  svc,
		HostIdentity:            hostIdentity,
		HostAppearance:          hostAppearance,
		OnHostAppearanceChanged: d.emitHostAppearance,
	})
	d.logf("daemon: announce audit attached: %v", attachedAudit)
	var accountToken teamapi.MarketplaceRemoteTokenSource
	if c, ok := d.cfg.Account.(*account.Client); ok && c != nil {
		accountToken = c
	}
	marketplaceWiring := teamapi.NewMarketplaceAccountWiring(teamapi.MarketplaceAccountDepsInput{
		Account: accountToken,
		Local: teamapi.AgentMarketplaceDeps{
			Store:           d.sqlStore,
			TailStore:       d.sqlStore,
			Channels:        d.channelStore,
			AgentsRoot:      filepath.Join(d.userData, "agents"),
			HermesLinksPath: filepath.Join(d.userData, "openbot-hermes-imports-v1.json"),
			ImportSpoolDir:  filepath.Join(d.userData, "agent-import-v2-spool"),
		},
		Routines: d.routines,
	})
	if attachedMarket := marketplaceWiring.Attach(d.router, svc); len(attachedMarket) > 0 {
		d.logf("daemon: agent marketplace attached: %v", attachedMarket)
	}
	attachedAdminFinal := d.router.WithAgentAdminFinalCapabilities(teamapi.AgentAdminFinalDeps{
		Store:      d.sqlStore,
		Extras:     svc,
		AgentsRoot: filepath.Join(d.userData, "agents"),
		OnCreated:  func(ctx context.Context, a string) { d.emitAgentsChanged() },
		RetryStartTurn: func(ctx context.Context, a, t, s string) error {
			_, e := d.turns.StartTurn(ctx, a, t, s)
			return e
		},
		ProfileModel: func(ctx context.Context, sys, p string) (string, error) {
			return d.turns.PromptToolless(ctx, turns.ToollessRequest{System: sys, Prompt: p})
		},
	})
	d.logf("daemon: agent admin final attached: %v", attachedAdminFinal)
	attachedMiscAdmin := d.router.WithMiscAdminCapabilities(teamapi.MiscAdminDeps{
		Dir: d.userData,
	})
	d.logf("daemon: misc admin attached: %v", attachedMiscAdmin)
	acpRegistryWiring, err := teamapi.NewACPRegistryWiring(d.userData)
	if err != nil {
		d.logf("daemon: acp registry unavailable: %v", err)
		acpRegistryWiring = &teamapi.ACPRegistryWiring{}
	}
	if attached := acpRegistryWiring.Attach(d.router); len(attached) > 0 {
		d.logf("daemon: acp registry attached: %v", attached)
	}
	if attached := skillsWiring.Attach(d.router); len(attached) > 0 {
		d.logf("daemon: skills tail attached: %v", attached)
	}
	if attached := feedbackWiring.Attach(d.router); len(attached) > 0 {
		d.logf("daemon: feedback/memories attached: %v", attached)
	}
	if d.remoteGlue != nil {
		// The sidebar-folders REF serves the real extras layout;
		// without it the glue falls back to the empty snapshot.
		d.remoteGlue.SetExtras(svc)
	}
	return nil
}

// knownAgentIDs lists the roster ids at attach time. Agents created
// after boot are missing until a restart: AgentExists above is the
// live check and stays correct.
func (d *Daemon) knownAgentIDs() []string {
	raws, err := d.sqlStore.ListAgents(context.Background())
	if err != nil {
		d.logf("daemon: admin roster unavailable: %v", err)
		return []string{}
	}
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		var parsed struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
			continue
		}
		out = append(out, parsed.ID)
	}
	return out
}
