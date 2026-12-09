// messaging_list_places: the discovery tool (Bun
// MessagingThreads.outboundTool for messaging_list_places,
// messaging-threads.ts:462-491, and MessagingService.#outboundPlaces,
// messaging-service.ts:1708-1721, fork pin e65d5921e7). The agent
// cannot post anywhere until it knows the connection ids and the
// place ids — this tool is how it learns them.
//
// Two shapes, like Bun:
//
//   - No connection argument: the enabled connections, from the
//     connections table (Bun store.connections(), enabled only):
//     {connections: [{connection, platform, name, stopped?}], note?}.
//     The note is TELEGRAM_LINKED_CHATS when any enabled Telegram
//     connection exists. Bun lists in store order; Go sorts by
//     (platform, workspace) because its connections live in a map.
//   - With a connection: the places of that connection, from the
//     live adapter (Bun outbound.places): {places: [{id, name,
//     kind}], note?}. Unknown or disabled id fails with the Bun
//     verbatim text; a platform that does not answer within the
//     15s HISTORY_TIMEOUT_MS fails with "The platform did not
//     answer. Try again in a minute."; an adapter refusal maps
//     through refusal() (Bun MessagingService.refusal).
//
// Per-platform places (Bun adapter.places):
//
//   - Slack: users.conversations {types:
//     "public_channel,private_channel", exclude_archived: true,
//     limit: 200} paged by cursor, cap 500 (slack-driver.ts:449).
//   - Discord: relay listChannels {guildId}, strict decode
//     (decodeDiscordChannels, discord-api.ts:362), cap 500, with
//     the omitted-places note when the relay omits threads.
//   - Telegram: the single linked chat from the chat state
//     (telegram-driver.ts:283), kind "chat", plus the linked-chats
//     note (PLACES_NOTES).
//   - WhatsApp: no Go producer — the connection answers
//     not-running, like a connection without a live adapter.
package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/ingress"
)

// messagingListPlacesToolDescription is the Bun description of
// messaging_list_places (messaging-tools.ts:137-140), verbatim.
const messagingListPlacesToolDescription = "List the connected Slack workspaces, Discord servers, Telegram and WhatsApp chats, with their connection ids. Give connection to list the channels and threads of one connection that OpenBot can post in. Works in any turn."

// messagingListPlacesInputSchema is the messaging_list_places input
// schema (Bun listPlacesShape, messaging-tools.ts:38): connection
// optional, no other keys.
func messagingListPlacesInputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"connection": map[string]any{"type": "string", "description": "The connection id of one connection, from a previous call without arguments."},
		},
		"additionalProperties": false,
	}
}

// messagingListPlacesTimeout bounds one places lookup (Bun
// HISTORY_TIMEOUT_MS, messaging-threads.ts:245). A var, not a
// const, so tests can shrink it.
var messagingListPlacesTimeout = 15 * time.Second

// messagingPlace is one place a post can target (Bun
// MessagingPlace, messaging-types.ts:20): the channel/thread/chat
// id, its display name, and its kind.
type messagingPlace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// messagingPlatformDisplayName is the Bun PLATFORM_NAMES table
// (messaging-threads.ts:274): the platform name the connections
// list shows the agent.
func messagingPlatformDisplayName(platform Platform) string {
	switch platform {
	case PlatformSlack:
		return "Slack"
	case PlatformDiscord:
		return "Discord"
	case PlatformTelegram:
		return "Telegram"
	default:
		return string(platform)
	}
}

// telegramLinkedChatsNote is the Bun TELEGRAM_LINKED_CHATS text
// (messaging-threads.ts:258), verbatim. It rides the connections
// list when any enabled Telegram connection exists, and every
// Telegram places answer (Bun PLACES_NOTES).
const telegramLinkedChatsNote = "Each Telegram connection is one chat that the user linked in OpenBot. A group where somebody added the bot in Telegram is not linked, and a mention or /start there does not link it. For a Telegram chat that is not here, tell the user to open Marketplace > Apps > Telegram, select Link a chat, then Add to a group or Open a direct chat, and select the chat in Telegram. It then shows as a new connection."

// discordNotLinked is the Bun DISCORD_NOT_LINKED text
// (messaging-service.ts:2595), verbatim: the refusal for an
// unknown_guild from the relay.
const discordNotLinked = "This Discord server is not linked to this OpenBot server now. Another OpenBot server of the user may answer there. Tell the user to open Marketplace, then Apps, then Discord, and to select Reconnect for this Discord server if this server must answer there."

// messagingListPlacesTool runs one messaging_list_places tool call
// (Bun MessagingThreads.outboundTool for messaging_list_places): a
// validation failure is a tool failure the agent can correct; a
// lookup that ran answers its result, or the Bun failure text.
func (r *Registry) messagingListPlacesTool(ctx context.Context, args map[string]any) (any, error) {
	for key := range args {
		if key != "connection" {
			return nil, fmt.Errorf("Remove %s: unknown argument. Correct the arguments and retry.", key)
		}
	}
	connection, err := messagingPostIdentifier(args, "connection", false)
	if err != nil {
		return nil, fmt.Errorf("%s. Correct the arguments and retry.", err)
	}
	if connection == "" {
		return r.messagingListConnections(ctx)
	}
	return r.messagingListPlacesForConnection(ctx, connection)
}

// messagingListConnections lists the enabled connections (Bun
// outboundTool's no-connection branch): one entry per enabled
// connection with its opaque id, display platform and workspace
// name, plus the Telegram note when any enabled Telegram
// connection exists. Bun has no stopped-connection producer in
// Go, so no entry ever carries `stopped` — a connection the host
// cannot run is simply not enabled.
func (r *Registry) messagingListConnections(ctx context.Context) (any, error) {
	r.mu.Lock()
	enabled := make([]*MessagingConnection, 0)
	for _, byWorkspace := range r.connections {
		for _, conn := range byWorkspace {
			if conn.Enabled {
				enabled = append(enabled, conn)
			}
		}
	}
	r.mu.Unlock()
	sort.Slice(enabled, func(i, j int) bool {
		if enabled[i].Platform != enabled[j].Platform {
			return enabled[i].Platform < enabled[j].Platform
		}
		return enabled[i].WorkspaceID < enabled[j].WorkspaceID
	})
	entries := make([]map[string]any, 0, len(enabled))
	hasTelegram := false
	for _, conn := range enabled {
		id := r.ensureMessagingConnectionID(ctx, conn.Platform, conn.WorkspaceID, conn.WorkspaceName)
		entries = append(entries, map[string]any{
			"connection": id,
			"platform":   messagingPlatformDisplayName(conn.Platform),
			"name":       conn.WorkspaceName,
		})
		if conn.Platform == PlatformTelegram {
			hasTelegram = true
		}
	}
	out := map[string]any{"connections": entries}
	if hasTelegram {
		out["note"] = telegramLinkedChatsNote
	}
	return out, nil
}

// messagingListPlacesForConnection lists the places of one
// connection (Bun outboundTool's with-connection branch into
// #outboundPlaces): unknown or disabled id fails with the Bun
// verbatim text; a platform that does not answer within the
// timeout fails with the Bun timeout text.
func (r *Registry) messagingListPlacesForConnection(ctx context.Context, connectionID string) (any, error) {
	platform, workspaceID, ok := r.resolveMessagingConnectionID(ctx, connectionID)
	if !ok {
		return nil, errors.New("No enabled connection has that id. Call openbot.messaging_list_places for the ids.")
	}
	conn := r.outboundConnection(platform, workspaceID)
	if conn == nil || !conn.Enabled {
		return nil, errors.New("No enabled connection has that id. Call openbot.messaging_list_places for the ids.")
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, messagingListPlacesTimeout)
	defer cancel()
	places, note, err := r.messagingPlacesFor(timeoutCtx, platform, workspaceID)
	if err != nil {
		if timeoutCtx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("The platform did not answer. Try again in a minute.")
		}
		return nil, err
	}
	out := map[string]any{"places": places}
	if note != "" {
		out["note"] = note
	}
	return out, nil
}

// messagingPlacesFor dispatches one places lookup to the platform
// adapter (Bun outbound.places). A platform without a live adapter
// answers not-running, like Bun's #outboundPlaces when #live has
// no identity.
func (r *Registry) messagingPlacesFor(ctx context.Context, platform Platform, workspaceID string) ([]messagingPlace, string, error) {
	switch platform {
	case PlatformSlack:
		return r.slackPlaces(ctx, workspaceID)
	case PlatformDiscord:
		return r.discordPlaces(ctx, workspaceID)
	case PlatformTelegram:
		return r.telegramPlaces(workspaceID), telegramLinkedChatsNote, nil
	default:
		return nil, "", errors.New(messagingNotRunning)
	}
}

// slackPlacesPageLimit is the Bun CHANNEL_PAGE_LIMIT
// (slack-driver.ts:52): one users.conversations page.
const slackPlacesPageLimit = 200

// slackPlacesLimit is the Bun PLACES_LIMIT (slack-driver.ts:53):
// the most places one list returns.
const slackPlacesLimit = 500

// slackPlaces lists the Slack channels of a workspace (Bun
// SlackAdapter.places): users.conversations with types
// public_channel,private_channel and exclude_archived, paged by
// cursor until the cursor ends or the cap is reached. Entries
// without a string id or name are skipped, like Bun's filter;
// the kind is "private" for private channels, "channel" else.
func (r *Registry) slackPlaces(ctx context.Context, workspaceID string) ([]messagingPlace, string, error) {
	r.mu.Lock()
	api := r.SlackAPI
	token := r.tokens[PlatformSlack][workspaceID]
	r.mu.Unlock()
	if api == nil || token == "" {
		return nil, "", errors.New(messagingNotRunning)
	}
	places := make([]messagingPlace, 0, slackPlacesPageLimit)
	cursor := ""
	for {
		params := map[string]any{
			"types":            "public_channel,private_channel",
			"exclude_archived": true,
			"limit":            slackPlacesPageLimit,
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		resp, err := api.Call(ctx, token, "users.conversations", params)
		if err != nil {
			return nil, "", messagingPlacesRefusal(err)
		}
		rawChannels, ok := resp["channels"].([]any)
		if !ok {
			return nil, "", errors.New("connectors: slack users.conversations answer is invalid")
		}
		for _, raw := range rawChannels {
			channel, ok := dynMap(raw)
			if !ok {
				continue
			}
			id, okID := dynStr(channel["id"])
			name, okName := dynStr(channel["name"])
			if !okID || !okName || id == "" || name == "" {
				continue
			}
			kind := "channel"
			if isPrivate, _ := channel["is_private"].(bool); isPrivate {
				kind = "private"
			}
			places = append(places, messagingPlace{ID: id, Name: "#" + name, Kind: kind})
		}
		if len(places) >= slackPlacesLimit {
			break
		}
		next := ""
		if meta, ok := dynMap(resp["response_metadata"]); ok {
			next, _ = dynStr(meta["next_cursor"])
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(places) > slackPlacesLimit {
		places = places[:slackPlacesLimit]
	}
	return places, "", nil
}

// discordPlacesLimit is the Bun DISCORD_LIST_CHANNELS_LIMIT
// (discord-api.ts:9): the most channels one listChannels answer
// may carry.
const discordPlacesLimit = 500

// discordPlaces lists the channels and threads of a Discord guild
// (Bun DiscordAdapter.places): the relay listChannels op through
// the driver, so the rate-limit retry applies, with the strict
// decode of decodeDiscordChannels. The omitted-places note rides
// when the relay leaves threads out.
func (r *Registry) discordPlaces(ctx context.Context, workspaceID string) ([]messagingPlace, string, error) {
	conn := r.outboundConnection(PlatformDiscord, workspaceID)
	if conn == nil {
		return nil, "", errors.New(messagingNotRunning)
	}
	driver := r.discordDriverFor(conn)
	if driver.callAPI == nil {
		return nil, "", errors.New(messagingNotRunning)
	}
	raw, err := driver.call(ctx, map[string]any{"op": "listChannels", "guildId": workspaceID})
	if err != nil {
		return nil, "", messagingPlacesRefusal(err)
	}
	channels, omitted, err := decodeDiscordChannels(raw)
	if err != nil {
		return nil, "", err
	}
	places := make([]messagingPlace, 0, len(channels))
	for _, channel := range channels {
		name := channel.name
		if channel.kind == "channel" {
			name = "#" + name
		}
		places = append(places, messagingPlace{ID: channel.id, Name: name, Kind: channel.kind})
	}
	note := ""
	if omitted > 0 {
		note = discordOmittedPlacesNote(omitted)
	}
	return places, note, nil
}

// discordChannel is one entry of a listChannels answer (Bun
// DiscordChannelList, discord-api.ts:362).
type discordChannel struct {
	id   string
	name string
	kind string
}

// decodeDiscordChannels decodes a listChannels answer strictly
// (Bun decodeDiscordChannels): at most 500 channels, each a
// record with kind channel|thread, a snowflake id and a text name,
// and a non-negative integer omitted count.
func decodeDiscordChannels(body json.RawMessage) ([]discordChannel, int, error) {
	invalid := errors.New("connectors: discord listChannels answer is invalid")
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, 0, invalid
	}
	rawList, ok := decoded["channels"].([]any)
	if !ok || len(rawList) > discordPlacesLimit {
		return nil, 0, invalid
	}
	omitted := 0
	if rawOmitted, ok := decoded["omitted"]; ok {
		omittedFloat, ok := rawOmitted.(float64)
		if !ok || omittedFloat < 0 || omittedFloat != float64(int(omittedFloat)) {
			return nil, 0, invalid
		}
		omitted = int(omittedFloat)
	}
	out := make([]discordChannel, 0, len(rawList))
	for _, rawEntry := range rawList {
		entry, ok := dynMap(rawEntry)
		if !ok {
			return nil, 0, invalid
		}
		kind, ok := dynStr(entry["kind"])
		if !ok || (kind != "channel" && kind != "thread") {
			return nil, 0, invalid
		}
		id, ok := dynSnowflake(entry["id"])
		if !ok {
			return nil, 0, invalid
		}
		name, ok := dynStr(entry["name"])
		if !ok || name == "" {
			return nil, 0, invalid
		}
		out = append(out, discordChannel{id: id, name: name, kind: kind})
	}
	return out, omitted, nil
}

// discordOmittedPlacesNote is the Bun omittedPlaces text
// (discord-driver.ts:544), verbatim.
func discordOmittedPlacesNote(count int) string {
	return fmt.Sprintf("This server has %d more places that this list leaves out: the oldest threads first. messaging_post also takes the id of a place that is not listed, such as the last number of its Discord link. messaging_history reads only listed places.", count)
}

// telegramPlaces lists the single linked Telegram chat (Bun
// TelegramAdapter.places): the chat id with the chat title from
// the chat state, falling back to the id when no title was ever
// seen. No relay call: the place is local state.
func (r *Registry) telegramPlaces(workspaceID string) []messagingPlace {
	r.mu.Lock()
	title := ""
	if state := r.telegramChats[workspaceID]; state != nil {
		title = state.title
	}
	r.mu.Unlock()
	name := title
	if name == "" {
		name = workspaceID
	}
	return []messagingPlace{{ID: workspaceID, Name: name, Kind: "chat"}}
}

// messagingPlacesRefusal maps a platform API error to the Bun
// refusal text (MessagingService.refusal,
// messaging-service.ts:2621): "The platform refused the call:
// <code>. Check the connection and place ids with
// openbot.messaging_list_places." An unknown_guild from the
// Discord relay is the not-linked text instead; anything without
// a platform code is no_answer.
func messagingPlacesRefusal(err error) error {
	var slackErr *SlackAPIError
	if errors.As(err, &slackErr) {
		return fmt.Errorf("The platform refused the call: %s. Check the connection and place ids with openbot.messaging_list_places.", slackErr.Code)
	}
	var discordErr *ingress.DiscordAPIError
	if errors.As(err, &discordErr) {
		if discordErr.Code == "unknown_guild" {
			return errors.New(discordNotLinked)
		}
		return fmt.Errorf("The platform refused the call: %s. Check the connection and place ids with openbot.messaging_list_places.", discordErr.Code)
	}
	var telegramErr *ingress.CallError
	if errors.As(err, &telegramErr) {
		return fmt.Errorf("The platform refused the call: telegram_%d. Check the connection and place ids with openbot.messaging_list_places.", telegramErr.Code)
	}
	return errors.New("The platform refused the call: no_answer. Check the connection and place ids with openbot.messaging_list_places.")
}
