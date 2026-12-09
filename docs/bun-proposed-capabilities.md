# Bun-proposed capabilities vs Go — coverage at the pin

Date: 2026-12-09. Contract pin: fork `Deivisan/openbot` clone `~/Projetos/openbot-0850` @ `5221b9a222`. Go tip: `d79126b` + the inventory re-audit.

Owner scope decision (2026-12-09): **100% = every capability the Bun headless host proposes in `/v1/compatibility`** (`#servedCapabilities` + the headless options), not the 294/287 contract universe. This file is the measured coverage against that ruler; `docs/go-parity-inventory.md` remains the per-module audit.

## Method

The filter callback of `#servedCapabilities` (`src/main/team-api-server.ts:3595-3894`) was extracted and evaluated verbatim against the headless options actually passed at `packages/server-headless/src/main.ts:1088`: `vault`, `passwordManagers`, `onePasswordConnector`, `bitwardenConnector`, `connectors`, `channels`, `sidebarLayout`, `sidebarPins`, `libraryFolders`, `dashboard`, `agentImport`, `hermesImport`, `voiceTranscription`, `pushNotifications`, `skills`, `admin` (`agentTemplates`, `voiceModel`, `skills`, `skillLearning`) and `routineRunPlaces`. Absent: `mcpServers`, `attachmentPreviews`, `machine`, `backgroundProcesses`, `events`, `workflows`, `providerAccounts`, `signInRelay`, `storage`, `liveVoice` (default off), `browserProfiles`, `remoteScreen`, `clientBrowser`, `hiddenAgents` (the headless passes `hiddenAgentIds`, a different option), `agentTasks`, `instanceTransfer`, `crm`, `email`, `routineFlows`, `routineResults`, `routineRunCommand`, `liveActivityPush`, `serverAudit`, `focusUse`, `notificationRules`, `agentNotificationLevels`.

Stubs for non-option predicates: `canConfineProcesses() = false` (Android/Linux proot), `devinSignInPageRelayed() = false` (default), `legacyTeamCapabilities() = []` (protocol ≥ 7). Protocol visibility follows `teamCapabilitiesVisibleToProtocol`: protocol 9 filters to `since ≤ 9`; protocol 10 to `since ≤ 10`. The phone WebRTC client ceiling is 9, so keep both columns.

## Counts

| Metric | Protocol 9 | Protocol 10 |
|---|---|---|
| Bun headless proposes | **135** | **194** |
| Go announces (plus 2 absent markers) | 127 | 127 |
| Covered by Go (announced + absent) | **56 (41.5%)** | **80 (41.2%)** |
| Missing (Bun proposes, Go neither announces nor marks absent) | **79** | **114** |
| Go extras (announced, Bun gates off) | 73 | 49 |

The previous 98–99% figure was route/surface coverage under a different ruler; it is **not** capability coverage of the Bun-proposed set.

## Missing at protocol 10 (114), by inventory area

### admin/host (1)

- `server-recap-v1` — MISSING

### agents (9)

- `agent-background-work-v1` — MISSING
- `agent-create-operation-v1` — MISSING
- `agent-error-link-v1` — MISSING
- `agent-import-v1` — PARTIAL
- `agent-plan-steps-v1` — MISSING
- `agent-publish-v1` — PARTIAL
- `agent-turn-retry-v1` — PARTIAL
- `agent-waits-v1` — MISSING
- `agent-welcome-v1` — MISSING

### baseline/literal/other (35)

- `agent-activity`
- `agent-analytics`
- `agent-create-model`
- `agent-duplication`
- `agent-import-v2`
- `agent-profile-generation`
- `agent-runtime-snapshots`
- `any-file-attachments`
- `browser-control`
- `channel-task-waits-v2`
- `conversation-pagination`
- `conversation-unread`
- `direct-messages`
- `eml-attachments`
- `file-request-id-v1`
- `host-analytics`
- `hosted-site-event-markers`
- `installed-skills`
- `local-providers`
- `local-providers-v2`
- `local-providers-v3`
- `media-attachments`
- `member-leave-v1`
- `model-scoped-usage`
- `mp4-attachments`
- `open-providers-v1`
- `opencode`
- `provider-many-accounts-v2`
- `queue-window-v1`
- `remote-desktop`
- `routine-event-markers`
- `routine-run-event-markers`
- `sidebar-layout`
- `svg-attachments`
- `zip-attachments`

### browser (2)

- `browser-secret-vault-v1` — PARTIAL
- `browser-vault-skip-v1` — MISSING

### channels (5)

- `channel-attention-v1` — MISSING
- `channel-picture-v1` — MISSING
- `channel-seen-subtasks-v1` — MISSING
- `channel-task-starts-v1` — MISSING
- `channel-task-waits-v1` — MISSING

### connectors (7)

- `bitwarden-connector-v1` — MISSING
- `discord-access-v1` — MISSING
- `onepassword-connector-v1` — MISSING
- `password-managers-v1` — MISSING
- `whatsapp-agent-connector-v1` — MISSING
- `whatsapp-status-reactions-v1` — MISSING
- `whatsapp-working-message-v1` — MISSING

### conversations & messages (4)

- `chat-history-v1` — MISSING
- `conversation-delta-item-type-v1` — MISSING
- `conversation-file-search-v1` — MISSING
- `message-client-id-v1` — MISSING

### folders & library (1)

- `library-folders-events-v1` — MISSING

### memories (1)

- `memory-changes-v1` — MISSING

### misc (turns/context/webhooks) (25)

- `context-compact-v1` — MISSING
- `context-reset-v1` — MISSING
- `feedback-withdraw-v1` — MISSING
- `hermes-import-v1` — PARTIAL
- `history-extent-v1` — MISSING
- `large-agent-lists-v1` — MISSING
- `media-approval-choice-v1` — MISSING
- `model-switch-error-v1` — MISSING
- `near-payment-v1` — MISSING
- `phone-feedback-v1` — MISSING
- `prompt-detail-v1` — MISSING
- `prompt-multi-select-v1` — MISSING
- `quiet-turn-v1` — PARTIAL
- `reasoning-efforts-v1` — MISSING
- `setting-link-markers-v1` — MISSING
- `sync-v1` — DONE
- `ui-block-auto-answer-v1` — MISSING
- `ui-block-health-v1` — MISSING
- `ui-block-location-v1` — MISSING
- `ui-block-preview-edit-v1` — MISSING
- `ui-block-vault-v1` — MISSING
- `ui-blocks-v1` — MISSING
- `user-answer-turn-v1` — MISSING
- `video-generation-v1` — MISSING
- `workspace-directory-v1` — MISSING

### routines (5)

- `routine-check-scripts-v1` — MISSING
- `routine-pause-reasons-v1` — MISSING
- `routine-quiet-answers-v1` — MISSING
- `routine-run-place-v1` — MISSING
- `routine-thread-turn-v1` — MISSING

### sidebar & dashboard (1)

- `sidebar-folder-pins-v1` — PARTIAL

### tasks & queue (3)

- `queue-hold-sign-in-v1` — MISSING
- `queue-hold-v1` — MISSING
- `queue-welcome-v1` — MISSING

### usage/credits (8)

- `agent-usage-limit-v1` — PARTIAL
- `context-usage-v1` — MISSING
- `openbot-credits-events-v1` — MISSING
- `usage-credits-v1` — PARTIAL
- `usage-groups-v1` — MISSING
- `usage-read-failed-reason-v1` — MISSING
- `usage-read-failed-v1` — MISSING
- `usage-tertiary-v1` — MISSING

### vault (1)

- `vault-member-save-v1` — MISSING

### voice (2)

- `agent-voices-v1` — MISSING
- `host-voice-model-v1` — MISSING

### workflows (4)

- `workflows-media-account-v1` — MISSING
- `workflows-media-clips-v1` — MISSING
- `workflows-media-size-v1` — MISSING
- `workflows-media-transparent-v1` — MISSING

## Missing at protocol 10 only (35)

- `agent-background-work-v1` — MISSING
- `agent-error-link-v1` — MISSING
- `agent-plan-steps-v1` — MISSING
- `agent-turn-retry-v1` — PARTIAL
- `agent-voices-v1` — MISSING
- `channel-task-starts-v1` — MISSING
- `channel-task-waits-v2`
- `conversation-delta-item-type-v1` — MISSING
- `file-request-id-v1`
- `host-voice-model-v1` — MISSING
- `large-agent-lists-v1` — MISSING
- `media-approval-choice-v1` — MISSING
- `model-switch-error-v1` — MISSING
- `near-payment-v1` — MISSING
- `openbot-credits-events-v1` — MISSING
- `prompt-detail-v1` — MISSING
- `provider-many-accounts-v2`
- `queue-hold-sign-in-v1` — MISSING
- `queue-hold-v1` — MISSING
- `queue-welcome-v1` — MISSING
- `routine-check-scripts-v1` — MISSING
- `routine-quiet-answers-v1` — MISSING
- `routine-thread-turn-v1` — MISSING
- `server-recap-v1` — MISSING
- `sidebar-folder-pins-v1` — PARTIAL
- `sync-v1` — DONE
- `ui-block-health-v1` — MISSING
- `ui-block-location-v1` — MISSING
- `usage-groups-v1` — MISSING
- `usage-read-failed-reason-v1` — MISSING
- `usage-read-failed-v1` — MISSING
- `user-answer-turn-v1` — MISSING
- `vault-member-save-v1` — MISSING
- `whatsapp-agent-connector-v1` — MISSING
- `workflows-media-clips-v1` — MISSING

## Go extras (Bun gates off), protocol 10 (49)

- `agent-access-v1` — DONE
- `agent-admin-v1` — DONE
- `agent-archived-threads-v1` — DONE
- `agent-backup-model-effort-v1` — DONE
- `agent-backup-models-v1` — DONE
- `agent-builtin-memory-v1` — DONE
- `agent-defaults-v1` — DONE
- `agent-fast-mode-v1` — DONE
- `agent-hidden-v1` — DONE
- `agent-host-settings-v1` — DONE
- `agent-instructions-v1` — DONE
- `agent-memory-limit-v1` — DONE
- `agent-new-chat-v1` — DONE
- `agent-notification-levels-v1` — DONE
- `agent-plan-card-v1` — DONE
- `agent-queue-task-v1` — DONE
- `agent-session-settings-v1` — DONE
- `agent-speed-v1` — DONE
- `agent-task-limit-v1` — DONE
- `agent-tasks-v1` — DONE
- `agent-thread-branches-v1` — DONE
- `agent-thread-files-v1` — DONE
- `agent-thread-pages-v1` — DONE
- `agent-thread-queue-v1` — DONE
- `agent-thread-reads-v1` — DONE
- `agent-thread-replies-v1` — DONE
- `agent-threads-v1` — DONE
- `attachment-preview-v1` — DONE
- `attachment-thumbhash-v1` — DONE
- `background-processes-v1` — DONE
- `browsing-memory-v1` — DONE
- `events-v1` — DONE
- `host-agent-limit-v1` — DONE
- `host-personality-v1` — DONE
- `host-timezone-v1` — DONE
- `host-turn-limits-events-v1` — DONE
- `host-turn-limits-v1` — DONE
- `local-servers-v1` — DONE
- `machine-resources-v1` — DONE
- `media-approval-credits-v1` — DONE
- `memory-review-v1` — DONE
- `notification-rules-v1` — DONE
- `shared-tables-v1` — DONE
- `storage-channel-v1` — DONE
- `storage-disk-v1` — DONE
- `storage-user-files-v1` — DONE
- `workflow-folders-v1` — DONE
- `workflows-pause-v1` — DONE
- `workflows-v1` — DONE

## Full table (Bun p9 / p10 / Go)

| Capability | Bun p9 | Bun p10 | Go | Area |
|---|---|---|---|---|
| `agent-access-v1` | — | — | announced | agents |
| `agent-active-queues-v1` | yes | yes | announced | tasks & queue |
| `agent-activity` | yes | yes | not-in-inventory |  |
| `agent-admin-v1` | — | — | announced | agents |
| `agent-analytics` | yes | yes | not-in-inventory |  |
| `agent-archived-threads-v1` | — | — | announced | threads |
| `agent-background-work-v1` | — | yes | missing | agents |
| `agent-backup-model-effort-v1` | — | — | announced | agents |
| `agent-backup-models-v1` | — | — | announced | agents |
| `agent-builtin-memory-v1` | — | — | announced | memories |
| `agent-colors-v1` | yes | yes | announced | agents |
| `agent-create-model` | yes | yes | not-in-inventory |  |
| `agent-create-operation-v1` | yes | yes | missing | agents |
| `agent-defaults-v1` | — | — | announced | agents |
| `agent-duplication` | yes | yes | not-in-inventory |  |
| `agent-error-link-v1` | — | yes | missing | agents |
| `agent-fast-mode-v1` | — | — | announced | agents |
| `agent-hidden-v1` | — | — | announced | agents |
| `agent-host-settings-v1` | — | — | announced | agents |
| `agent-import-v1` | yes | yes | served-unannounced | agents |
| `agent-import-v2` | yes | yes | not-in-inventory |  |
| `agent-instructions-v1` | — | — | announced | instructions |
| `agent-memories-v1` | yes | yes | announced | memories |
| `agent-memory-limit-v1` | — | — | announced | memories |
| `agent-new-chat-v1` | — | — | announced | agents |
| `agent-notification-levels-v1` | — | — | announced | agents |
| `agent-pending-runtime-v1` | yes | yes | announced | agents |
| `agent-plan-card-v1` | — | — | announced | agents |
| `agent-plan-steps-v1` | — | yes | missing | agents |
| `agent-profile-generation` | yes | yes | not-in-inventory |  |
| `agent-publish-v1` | yes | yes | served-unannounced | agents |
| `agent-queue-task-v1` | — | — | announced | tasks & queue |
| `agent-runtime-snapshots` | yes | yes | not-in-inventory |  |
| `agent-session-settings-v1` | — | — | announced | agents |
| `agent-speed-v1` | — | — | announced | agents |
| `agent-task-limit-v1` | — | — | announced | tasks & queue |
| `agent-tasks-v1` | — | — | announced | tasks & queue |
| `agent-thread-branches-v1` | — | — | announced | threads |
| `agent-thread-files-v1` | — | — | announced | threads |
| `agent-thread-naming-v1` | — | yes | announced | threads |
| `agent-thread-pages-v1` | — | — | announced | threads |
| `agent-thread-queue-v1` | — | — | announced | tasks & queue |
| `agent-thread-reads-events-v1` | — | yes | announced | threads |
| `agent-thread-reads-v1` | — | — | announced | threads |
| `agent-thread-replies-v1` | — | — | announced | threads |
| `agent-threads-v1` | — | — | announced | threads |
| `agent-turn-retry-v1` | — | yes | served-unannounced | agents |
| `agent-usage-limit-v1` | yes | yes | served-unannounced | usage/credits |
| `agent-voices-v1` | — | yes | missing | voice |
| `agent-waits-v1` | yes | yes | missing | agents |
| `agent-welcome-v1` | yes | yes | missing | agents |
| `any-file-attachments` | yes | yes | not-in-inventory |  |
| `attachment-dimensions-v1` | — | yes | announced | files & attachments |
| `attachment-preview-v1` | — | — | announced | files & attachments |
| `attachment-ranges-v1` | — | yes | announced | files & attachments |
| `attachment-thumbhash-v1` | — | — | announced | files & attachments |
| `attention-queue-v1` | — | yes | announced | tasks & queue |
| `background-processes-v1` | — | — | announced | admin/host |
| `bitwarden-connector-v1` | yes | yes | missing | connectors |
| `browser-control` | yes | yes | not-in-inventory |  |
| `browser-element-notes` | — | yes | announced | browser |
| `browser-http-sign-in` | — | yes | announced | browser |
| `browser-navigation` | yes | yes | announced | browser |
| `browser-page-state` | yes | yes | announced | browser |
| `browser-permissions` | — | yes | announced | browser |
| `browser-secret-handoff` | yes | yes | announced |  |
| `browser-secret-vault-v1` | yes | yes | served-unannounced | browser |
| `browser-sign-in` | yes | yes | announced | browser |
| `browser-sign-in-storage-v1` | yes | yes | announced | browser |
| `browser-teach-v1` | yes | yes | announced | browser |
| `browser-user-control` | yes | yes | announced | browser |
| `browser-vault-skip-v1` | yes | yes | missing | browser |
| `browser-view` | yes | yes | announced | browser |
| `browser-view-clipboard` | yes | yes | announced | browser |
| `browser-view-context-menu` | yes | yes | announced | browser |
| `browser-view-cursor` | yes | yes | announced | browser |
| `browser-view-dialog-v1` | — | yes | announced | browser |
| `browser-view-frame-point` | yes | yes | announced | browser |
| `browser-view-frame-size` | — | yes | announced | browser |
| `browser-view-page-copy-v1` | yes | yes | announced | browser |
| `browser-view-viewport` | yes | yes | announced | browser |
| `browsing-memory-v1` | — | — | announced | memories |
| `capability-baseline-v1` | — | yes | announced |  |
| `channel-attention-v1` | yes | yes | missing | channels |
| `channel-browser-v1` | yes | yes | announced | channels |
| `channel-chats-v1` | yes | yes | announced |  |
| `channel-compact-availability-v1` | — | yes | announced | channels |
| `channel-delete-v1` | yes | yes | announced |  |
| `channel-isolation-v1` | yes | yes | announced | channels |
| `channel-page-tasks-v1` | — | yes | announced | channels |
| `channel-picture-v1` | yes | yes | missing | channels |
| `channel-seen-subtasks-v1` | yes | yes | missing | channels |
| `channel-task-cancel-v1` | yes | yes | announced |  |
| `channel-task-starts-v1` | — | yes | missing | channels |
| `channel-task-waits-v1` | yes | yes | missing | channels |
| `channel-task-waits-v2` | — | yes | not-in-inventory |  |
| `chat-colors-v1` | yes | yes | announced | conversations & messages |
| `chat-history-v1` | yes | yes | missing | conversations & messages |
| `computer-activity-v1` | yes | yes | announced | admin/host |
| `connectors-v1` | yes | yes | announced | connectors |
| `context-compact-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `context-reset-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `context-usage-v1` | yes | yes | missing | usage/credits |
| `conversation-delta-item-type-v1` | — | yes | missing | conversations & messages |
| `conversation-file-search-v1` | yes | yes | missing | conversations & messages |
| `conversation-pagination` | yes | yes | not-in-inventory |  |
| `conversation-unread` | yes | yes | not-in-inventory |  |
| `conversation-unread-from-v1` | yes | yes | announced | conversations & messages |
| `dashboard-v1` | — | yes | announced | sidebar & dashboard |
| `direct-messages` | yes | yes | not-in-inventory |  |
| `discord-access-v1` | yes | yes | missing | connectors |
| `eml-attachments` | yes | yes | not-in-inventory |  |
| `events-v1` | — | — | announced | misc (turns/context/webhooks) |
| `feedback-withdraw-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `file-request-id-v1` | — | yes | not-in-inventory |  |
| `github-skills-v1` | yes | yes | announced | skills |
| `hermes-import-v1` | yes | yes | served-unannounced | misc (turns/context/webhooks) |
| `history-extent-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `host-agent-limit-v1` | — | — | announced | admin/host |
| `host-analytics` | yes | yes | not-in-inventory |  |
| `host-personality-v1` | — | — | announced | admin/host |
| `host-timezone-v1` | — | — | announced | admin/host |
| `host-turn-limits-events-v1` | — | — | announced | admin/host |
| `host-turn-limits-v1` | — | — | announced | admin/host |
| `host-voice-model-v1` | — | yes | missing | voice |
| `hosted-site-event-markers` | yes | yes | not-in-inventory |  |
| `inline-file-bodies-v1` | — | yes | announced | files & attachments |
| `installed-skills` | yes | yes | not-in-inventory |  |
| `large-agent-lists-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `library-folders-events-v1` | yes | yes | missing | folders & library |
| `library-folders-v1` | yes | yes | announced | folders & library |
| `local-providers` | yes | yes | not-in-inventory |  |
| `local-providers-v2` | yes | yes | not-in-inventory |  |
| `local-providers-v3` | yes | yes | not-in-inventory |  |
| `local-servers-v1` | — | — | announced | admin/host |
| `long-capability-lists-v1` | yes | yes | announced |  |
| `mac-apps-limit-v1` | yes | yes | absent-marker | misc (turns/context/webhooks) |
| `machine-resources-v1` | — | — | announced | admin/host |
| `mcp-many-servers-v1` | yes | yes | announced | mcp |
| `media-approval-choice-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `media-approval-credits-v1` | — | — | announced | usage/credits |
| `media-attachments` | yes | yes | not-in-inventory |  |
| `member-leave-v1` | yes | yes | not-in-inventory |  |
| `memory-changes-v1` | yes | yes | missing | memories |
| `memory-review-v1` | — | — | announced | memories |
| `message-client-id-v1` | yes | yes | missing | conversations & messages |
| `message-delete-v1` | yes | yes | announced | conversations & messages |
| `message-pins-v1` | yes | yes | announced | pins & sidebar |
| `model-scoped-usage` | yes | yes | not-in-inventory |  |
| `model-switch-error-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `mp4-attachments` | yes | yes | not-in-inventory |  |
| `near-payment-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `notification-rules-v1` | — | — | announced | push |
| `onepassword-connector-v1` | yes | yes | missing | connectors |
| `open-providers-v1` | yes | yes | not-in-inventory |  |
| `openbot-credits-events-v1` | — | yes | missing | usage/credits |
| `opencode` | yes | yes | not-in-inventory |  |
| `password-managers-v1` | yes | yes | missing | connectors |
| `pending-approval-v1` | yes | yes | announced | misc (turns/context/webhooks) |
| `pending-prompts-v1` | — | yes | announced | misc (turns/context/webhooks) |
| `phone-feedback-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `prompt-detail-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `prompt-multi-select-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `provider-many-accounts-v1` | — | yes | announced | providers |
| `provider-many-accounts-v2` | — | yes | not-in-inventory |  |
| `provider-model-source-v1` | yes | yes | announced | providers |
| `push-notification-threads-v1` | yes | yes | announced | push |
| `push-notification-voice-call-v1` | — | yes | announced | push |
| `push-notifications-android-v1` | yes | yes | announced | push |
| `push-notifications-v1` | yes | yes | announced | push |
| `queue-edit-v1` | yes | yes | announced | tasks & queue |
| `queue-hold-sign-in-v1` | — | yes | missing | tasks & queue |
| `queue-hold-v1` | — | yes | missing | tasks & queue |
| `queue-welcome-v1` | — | yes | missing | tasks & queue |
| `queue-window-v1` | yes | yes | not-in-inventory |  |
| `quiet-turn-v1` | yes | yes | served-unannounced | misc (turns/context/webhooks) |
| `reasoning-efforts-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `remote-desktop` | yes | yes | not-in-inventory |  |
| `routine-check-scripts-v1` | — | yes | missing | routines |
| `routine-event-markers` | yes | yes | not-in-inventory |  |
| `routine-pause-reasons-v1` | yes | yes | missing | routines |
| `routine-quiet-answers-v1` | — | yes | missing | routines |
| `routine-run-event-markers` | yes | yes | not-in-inventory |  |
| `routine-run-place-v1` | yes | yes | missing | routines |
| `routine-thread-turn-v1` | — | yes | missing | routines |
| `routines-once-v1` | yes | yes | announced | routines |
| `server-recap-v1` | — | yes | missing | admin/host |
| `setting-link-markers-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `shared-tables-v1` | — | — | announced | misc (turns/context/webhooks) |
| `side-question-threads-v1` | — | yes | announced | misc (turns/context/webhooks) |
| `side-question-v1` | yes | yes | announced | misc (turns/context/webhooks) |
| `sidebar-folder-pins-v1` | — | yes | served-unannounced | sidebar & dashboard |
| `sidebar-folders-v1` | yes | yes | announced | folders & library |
| `sidebar-layout` | yes | yes | not-in-inventory |  |
| `sidebar-pins-v1` | yes | yes | announced | sidebar & dashboard |
| `skill-learning-v1` | yes | yes | announced | skills |
| `skill-library-v1` | — | yes | announced | skills |
| `skill-problems-v1` | — | yes | announced | skills |
| `skills-admin-v1` | yes | yes | announced | skills |
| `skills-events-v1` | yes | yes | announced | skills |
| `storage-channel-v1` | — | — | announced | storage |
| `storage-disk-v1` | — | — | announced | storage |
| `storage-user-files-v1` | — | — | announced | storage |
| `subagents-v1` | yes | yes | announced | misc (turns/context/webhooks) |
| `svg-attachments` | yes | yes | not-in-inventory |  |
| `sync-v1` | — | yes | done | misc (turns/context/webhooks) |
| `thread-message-search-v1` | yes | yes | announced | conversations & messages |
| `ui-block-auto-answer-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `ui-block-health-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `ui-block-location-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `ui-block-preview-edit-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `ui-block-vault-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `ui-blocks-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `usage-credits-v1` | yes | yes | served-unannounced | usage/credits |
| `usage-groups-v1` | — | yes | missing | usage/credits |
| `usage-read-failed-reason-v1` | — | yes | missing | usage/credits |
| `usage-read-failed-v1` | — | yes | missing | usage/credits |
| `usage-tertiary-v1` | yes | yes | missing | usage/credits |
| `user-answer-turn-v1` | — | yes | missing | misc (turns/context/webhooks) |
| `vault-import-v1` | yes | yes | announced | vault |
| `vault-member-save-v1` | — | yes | missing | vault |
| `vault-v1` | yes | yes | announced | vault |
| `vault-v2` | yes | yes | announced |  |
| `vault-v3` | yes | yes | announced |  |
| `vault-v4` | yes | yes | announced |  |
| `video-generation-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `voice-transcription-v1` | — | yes | announced | voice |
| `whatsapp-agent-connector-v1` | — | yes | missing | connectors |
| `whatsapp-connector-v1` | yes | yes | announced | connectors |
| `whatsapp-every-message-v1` | — | yes | announced | connectors |
| `whatsapp-read-only-v1` | — | yes | announced | connectors |
| `whatsapp-status-reactions-v1` | yes | yes | missing | connectors |
| `whatsapp-working-message-v1` | yes | yes | missing | connectors |
| `workflow-folders-v1` | — | — | announced | workflows |
| `workflows-media-account-v1` | yes | yes | missing | workflows |
| `workflows-media-clips-v1` | — | yes | missing | workflows |
| `workflows-media-size-v1` | yes | yes | missing | workflows |
| `workflows-media-transparent-v1` | yes | yes | missing | workflows |
| `workflows-pause-v1` | — | — | announced | workflows |
| `workflows-v1` | — | — | announced | workflows |
| `workspace-directory-v1` | yes | yes | missing | misc (turns/context/webhooks) |
| `workspace-only-process-limit-v1` | yes | yes | absent-marker | misc (turns/context/webhooks) |
| `zip-attachments` | yes | yes | not-in-inventory |  |
