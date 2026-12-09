package turns

// Setting-link catalog (lane setting_link_marker; Bun fork pin
// 5221b9a222): a verbatim mirror of SETTING_LINKS in
// src/backend/agent/setting-links.ts, in SETTING_LINK_IDS
// order (contracts/setting-links.ts SETTING_LINK_SCOPES key
// order). Title/place/about were extracted by evaluating
// the Bun module and cross-checked field by field; the
// words column (unexported in Bun) was parsed from the
// same source table and is verified by the search probes
// in setting_link_marker_test.go. The ${APP}/${AGENT}
// templates are already resolved, exactly as
// settingLinkSummary returns them. No title here is
// invented: an id absent from this table is not a setting
// link and never builds a marker.

// settingLinkMarkerEntry is one Bun SettingLinkEntry plus
// its scope (SETTING_LINK_SCOPES) and id.
type settingLinkMarkerEntry struct {
	ID    string
	Scope string
	Title string
	Place string
	About string
	Words string
}

// settingLinkMarkerEntries is the catalog in Bun order.
var settingLinkMarkerEntries = []settingLinkMarkerEntry{
	{
		ID: "general.send-shortcut", Scope: "app",
		Title: "Send shortcut",
		Place: "OpenBot Settings > General",
		About: "Which keys send a message: Enter, or Cmd/Ctrl+Enter.",
		Words: "enter key newline keyboard composer submit",
	},
	{
		ID: "general.sort-chats", Scope: "app",
		Title: "Sort chats",
		Place: "OpenBot Settings > General",
		About: "The order of the chats in the sidebar.",
		Words: "sidebar order recent manual list",
	},
	{
		ID: "general.agent-steps", Scope: "app",
		Title: "Show agent steps",
		Place: "On a computer: OpenBot Settings > General. On the phone app: Settings > Appearance > the Chat tab > Reply details > Show agent thinking, Show subagents and Show saved memories.",
		About: "Show or hide the steps and tool calls of an agent in the chat. On the phone app, the switches hide the steps row and the thinking, the subagents row and the saved memories row. The progress messages that an agent writes stay in the chat.",
		Words: "tool calls thinking progress activity details verbose hide",
	},
	{
		ID: "general.compact-message-actions", Scope: "app",
		Title: "Compact message actions",
		Place: "OpenBot Settings > General",
		About: "Show the copy, retry and other buttons of a message only on hover.",
		Words: "buttons hover copy retry toolbar",
	},
	{
		ID: "general.external-links", Scope: "app",
		Title: "Open external links in",
		Place: "OpenBot Settings > General",
		About: "Open links from chats in the OpenBot browser or the default browser of the computer.",
		Words: "links browser chrome safari default open url",
	},
	{
		ID: "appearance.theme", Scope: "app",
		Title: "Theme",
		Place: "OpenBot Settings > Appearance",
		About: "Light, dark or system colors.",
		Words: "dark mode light mode night colors",
	},
	{
		ID: "appearance.language", Scope: "app",
		Title: "Language",
		Place: "OpenBot Settings > Appearance",
		About: "The language of the OpenBot menus, buttons and messages.",
		Words: "translation locale interface english polish german spanish french",
	},
	{
		ID: "appearance.interface-size", Scope: "app",
		Title: "Interface size",
		Place: "OpenBot Settings > Appearance",
		About: "The size of text and controls.",
		Words: "zoom scale bigger smaller font size text size",
	},
	{
		ID: "appearance.interface-font", Scope: "app",
		Title: "Interface font",
		Place: "OpenBot Settings > Appearance",
		About: "The font of menus, chats and settings.",
		Words: "typeface font family",
	},
	{
		ID: "appearance.code-font", Scope: "app",
		Title: "Code font",
		Place: "OpenBot Settings > Appearance",
		About: "The font of code, terminals and file paths.",
		Words: "monospace typeface terminal",
	},
	{
		ID: "appearance.chat-color", Scope: "app",
		Title: "Chat color",
		Place: "OpenBot Settings > Appearance",
		About: "The color of the user's own message bubbles. People on the user's servers see it too.",
		Words: "bubble color accent tint",
	},
	{
		ID: "appearance.bubble-style", Scope: "app",
		Title: "Your bubbles",
		Place: "OpenBot Settings > Appearance",
		About: "In a chat with an agent, the user's bubbles take the agent's color.",
		Words: "bubble color agent color style",
	},
	{
		ID: "appearance.chat-background", Scope: "app",
		Title: "Chat background",
		Place: "OpenBot Settings > Appearance",
		About: "The background picture or pattern of chats.",
		Words: "wallpaper pattern image",
	},
	{
		ID: "appearance.logo-color", Scope: "app",
		Title: "Logo color",
		Place: "OpenBot Settings > Appearance",
		About: "The color of the OpenBot icon in the Dock, the taskbar and the Dynamic Island.",
		Words: "app icon dock icon",
	},
	{
		ID: "notifications.desktop", Scope: "app",
		Title: "Desktop notifications",
		Place: "OpenBot Settings > Notifications",
		About: "Show a system notification when an agent needs attention or finishes.",
		Words: "alerts notify popup banner",
	},
	{
		ID: "notifications.preview", Scope: "app",
		Title: "Show message preview",
		Place: "OpenBot Settings > Notifications",
		About: "Show the start of the agent's reply in notifications.",
		Words: "privacy notification text content",
	},
	{
		ID: "notifications.task-sound", Scope: "app",
		Title: "Play a sound when a task finishes",
		Place: "OpenBot Settings > Notifications",
		About: "A short sound when an agent finishes a task.",
		Words: "sound chime ding done audio",
	},
	{
		ID: "notifications.action-sounds", Scope: "app",
		Title: "Action sounds",
		Place: "OpenBot Settings > Notifications",
		About: "Short sounds that confirm actions, such as sending a message.",
		Words: "sound effects click audio feedback",
	},
	{
		ID: "voice.dictation", Scope: "app",
		Title: "Dictation",
		Place: "OpenBot Settings > Voice",
		About: "Speak a message instead of typing it.",
		Words: "speech to text voice input microphone talk transcribe transcription whisper cloud elevenlabs groq api key",
	},
	{
		ID: "voice.dictation-language", Scope: "app",
		Title: "Dictation language",
		Place: "OpenBot Settings > Voice",
		About: "The language that dictation listens for.",
		Words: "speech language recognition",
	},
	{
		ID: "voice.read-replies", Scope: "app",
		Title: "Read replies aloud",
		Place: "OpenBot Settings > Voice",
		About: "When the user dictates a message, OpenBot reads the agent's reply aloud.",
		Words: "text to speech tts speak voice output read aloud audio say cloud elevenlabs xai api key",
	},
	{
		ID: "voice.speech-voice", Scope: "app",
		Title: "Voice",
		Place: "On a computer: OpenBot Settings > Voice. On the phone app: Settings > Voice > Reply voice, tap the model in use (such as Supertonic 3 or an ElevenLabs model), then Set up > Voice. The Voice row on the phone's Settings > Voice screen, shown only while GPT live voice is on, chooses the live conversation voice, not this one.",
		About: "The voice that reads replies aloud.",
		Words: "tts voice speaker",
	},
	{
		ID: "voice.speech-speed", Scope: "app",
		Title: "Speech speed",
		Place: "OpenBot Settings > Voice",
		About: "How fast replies are read aloud.",
		Words: "tts rate faster slower",
	},
	{
		ID: "voice.talk-key", Scope: "app",
		Title: "Push to talk key",
		Place: "OpenBot Settings > Voice",
		About: "The keys that the user holds to talk in a voice conversation with Push to talk. The user clicks the key button and presses the new keys.",
		Words: "hold keyboard shortcut hotkey hotkeys keybinding ptt",
	},
	{
		ID: "voice.codex-live", Scope: "app",
		Title: "Codex live voice",
		Place: "OpenBot Settings > Voice",
		About: "Voice conversations with any agent use OpenAI live voice with a Codex sign-in (a ChatGPT account). The voice, the requests and the replies go to OpenAI.",
		Words: "realtime live conversation talk openai chatgpt cloud speech to speech",
	},
	{
		ID: "voice.server", Scope: "app",
		Title: "Voice server",
		Place: "OpenBot Settings > Voice",
		About: "Use your own OpenAI-compatible voice server for dictation, spoken replies or both, with its address and an optional API key.",
		Words: "openai compatible self hosted local whisper endpoint url address api key cloud transcription tts stt",
	},
	{
		ID: "phones.devices", Scope: "app",
		Title: "Your phones",
		Place: "OpenBot Settings > Mobile Connect",
		About: "Connect the OpenBot phone app (iPhone, Android) to this computer, and see the connected phones.",
		Words: "mobile iphone android ios app pair qr code",
	},
	{
		ID: "app.launch-at-login", Scope: "app",
		Title: "Launch OpenBot at login",
		Place: "OpenBot Settings > App behavior",
		About: "Open OpenBot when the user signs in to the computer.",
		Words: "startup autostart boot login items",
	},
	{
		ID: "app.restore-workspace", Scope: "app",
		Title: "Restore the last workspace on launch",
		Place: "OpenBot Settings > App behavior",
		About: "Open the workspace and tasks of the previous session at start.",
		Words: "reopen session tabs",
	},
	{
		ID: "app.fast-server-connection", Scope: "app",
		Title: "Fast connection to servers",
		Place: "OpenBot Settings > App behavior",
		About: "Keep the connections to joined servers open in the background.",
		Words: "remote server connection background",
	},
	{
		ID: "app.keep-awake", Scope: "app",
		Title: "Keep this computer awake",
		Place: "OpenBot Settings > App behavior",
		About: "Prevent sleep while agents work, so routines and long tasks continue.",
		Words: "sleep caffeinate prevent sleep idle lid power",
	},
	{
		ID: "app.keep-awake-on-battery", Scope: "app",
		Title: "Also on battery",
		Place: "OpenBot Settings > App behavior",
		About: "Keep the computer awake also when it is not plugged in.",
		Words: "battery power sleep",
	},
	{
		ID: "island.show", Scope: "app",
		Title: "Dynamic Island",
		Place: "OpenBot Settings > Dynamic Island",
		About: "Show agent activity and items that need attention at the top of the screen (the MacBook notch).",
		Words: "notch status top of screen overlay",
	},
	{
		ID: "dock.show", Scope: "app",
		Title: "Show the agent dock",
		Place: "OpenBot Settings > Agent dock",
		About: "Show the agents at the edge of the screen, for a quick chat from any app.",
		Words: "dock floating edge quick chat overlay launcher",
	},
	{
		ID: "dock.agents", Scope: "app",
		Title: "Agents on the dock",
		Place: "OpenBot Settings > Agent dock",
		About: "Choose which agents the dock shows.",
		Words: "dock agents list",
	},
	{
		ID: "computer-use.permissions", Scope: "app",
		Title: "System permissions",
		Place: "OpenBot Settings > Computer Use",
		About: "Shows if Computer Use is ready on this computer, and what is missing when it is not, with a button to fix it. Show it when Computer Use is not ready.",
		Words: "computer use ready not ready permissions screen recording accessibility grant macos privacy driver",
	},
	{
		ID: "updates.track", Scope: "app",
		Title: "Early access",
		Place: "OpenBot Settings > Updates",
		About: "Get each OpenBot release while it rolls out, before most computers get it. It may be unstable.",
		Words: "early access staged rollout beta preview channel version unstable",
	},
	{
		ID: "updates.auto-install", Scope: "app",
		Title: "Install updates automatically",
		Place: "OpenBot Settings > Updates",
		About: "Install new OpenBot versions without a question.",
		Words: "auto update upgrade",
	},
	{
		ID: "credits.explainer", Scope: "app",
		Title: "What are credits?",
		Place: "OpenBot > Credits (the credits button in the narrow bar on the left, or Help > What are credits?)",
		About: "A short explainer of OpenBot credits: they pay for pictures, videos and voices that agents make, chats do not use them, each media model has its own price, and packs of credits can be bought.",
		Words: "credits credit tokens token price prices cost costs pay balance buy pack packs media picture video free",
	},
	{
		ID: "agent.model", Scope: "agent",
		Title: "Agent model",
		Place: "agent settings (side panel of the agent's chat)",
		About: "The provider and model of this agent, and its reasoning effort.",
		Words: "provider claude codex gpt gemini llm reasoning effort fast mode switch model",
	},
	{
		ID: "agent.backup-models", Scope: "agent",
		Title: "Backup models",
		Place: "agent settings (side panel of the agent's chat)",
		About: "Models that the agent uses when its own model hits a usage limit or fails.",
		Words: "fallback limit failover",
	},
	{
		ID: "agent.chat-color", Scope: "agent",
		Title: "Chat color",
		Place: "agent settings (side panel of the agent's chat)",
		About: "The color of this agent's chat.",
		Words: "agent color bubble",
	},
	{
		ID: "agent.instructions", Scope: "agent",
		Title: "Instructions",
		Place: "agent settings (side panel of the agent's chat)",
		About: "The standing instructions of this agent: persona, rules and reply style.",
		Words: "system prompt rules persona agents.md claude.md behavior",
	},
	{
		ID: "agent.memories", Scope: "agent",
		Title: "Memories",
		Place: "agent settings (side panel of the agent's chat)",
		About: "The facts that this agent remembers, to read, edit or delete.",
		Words: "memory remember forget saved facts",
	},
	{
		ID: "agent.skills", Scope: "agent",
		Title: "Skills",
		Place: "agent settings (side panel of the agent's chat)",
		About: "The skills that this agent can use.",
		Words: "skill plugins abilities",
	},
	{
		ID: "agent.routines", Scope: "agent",
		Title: "Routines",
		Place: "agent settings (side panel of the agent's chat)",
		About: "The scheduled and webhook routines of this agent.",
		Words: "schedule cron recurring every day reminder automation webhook",
	},
	{
		ID: "agent.notification-level", Scope: "agent",
		Title: "Notify me",
		Place: "agent settings (side panel of the agent's chat)",
		About: "Which messages of this agent send the user a notification.",
		Words: "notifications mute quiet alerts",
	},
	{
		ID: "agent.access", Scope: "agent",
		Title: "Access",
		Place: "agent settings (side panel of the agent's chat) > Permissions",
		About: "What the agent can do without approval: Workspace only, Ask first or Full access. The choices depend on the provider: read_agent gives them in permissionLevels.",
		Words: "permissions approvals sandbox full access ask workspace security",
	},
	{
		ID: "agent.computer-use", Scope: "agent",
		Title: "Computer Use",
		Place: "agent settings (side panel of the agent's chat) > Permissions",
		About: "Let this agent see the screen and control apps on this computer. It does not show if Computer Use is ready: computer-use.permissions does.",
		Words: "control apps click screen mouse keyboard desktop automation",
	},
	{
		ID: "agent.local-scripts", Scope: "agent",
		Title: "Local scripts",
		Place: "agent settings (side panel of the agent's chat) > Permissions. On a joined server, only the owner or an admin sees this row, and an older server shows it only after an update. A member asks the owner or an admin.",
		About: "Let scripts on the computer that runs the agent send messages to this agent, run its routines, answer its questions, accept or decline its approvals, change its provider, model and account, and start a new chat. It works on Mac, Windows and Linux. read_agent does not show its value.",
		Words: "applescript automation scripts osascript",
	},
	{
		ID: "agent.folders", Scope: "agent",
		Title: "Folders",
		Place: "agent settings (side panel of the agent's chat)",
		About: "Extra folders that this agent can read and change.",
		Words: "directories files access project folder workspace",
	},
	{
		ID: "agent.busy-message", Scope: "agent",
		Title: "While working",
		Place: "agent settings (side panel of the agent's chat) > Advanced",
		About: "What happens to a message from the user or another agent that arrives while the agent works: queue it or steer the work.",
		Words: "queue steer interrupt busy",
	},
	{
		ID: "agent.browser-profile", Scope: "agent",
		Title: "Browser profile",
		Place: "agent settings (side panel of the agent's chat) > Advanced",
		About: "Which browser profile, with its sign-ins, this agent uses.",
		Words: "browser cookies sign in logins profile chrome",
	},
	{
		ID: "agent.new-chat", Scope: "agent",
		Title: "New chat",
		Place: "agent settings (side panel of the agent's chat) > Advanced",
		About: "Start a new chat: the agent forgets this chat and keeps its setup.",
		Words: "reset clear context forget conversation",
	},
	{
		ID: "agent.starts-new-chats", Scope: "agent",
		Title: "Agent starts new chats",
		Place: "agent settings (side panel of the agent's chat) > Advanced",
		About: "Let the agent start a new chat by itself when the context is full.",
		Words: "context compaction reset",
	},
	{
		ID: "agent.plan-card", Scope: "agent",
		Title: "Show the plan before long tasks",
		Place: "agent settings (side panel of the agent's chat) > Advanced",
		About: "Before a long task, the agent shows its plan.",
		Words: "plan card confirm before start",
	},
	{
		ID: "agent.builtin-memory", Scope: "agent",
		Title: "OpenBot memory",
		Place: "agent settings (side panel of the agent's chat) > Advanced",
		About: "Turn off OpenBot memory to use only a memory app that you connect, such as Mem0. The agent then does not read or save OpenBot memories. Saved memories stay.",
		Words: "memory mem0 openviking provider external remember disable off",
	},
}

// settingLinkMarkerByID indexes the catalog by id
// (isSettingLinkId).
var settingLinkMarkerByID = func() map[string]settingLinkMarkerEntry {
	byID := make(map[string]settingLinkMarkerEntry, len(settingLinkMarkerEntries))
	for _, entry := range settingLinkMarkerEntries {
		byID[entry.ID] = entry
	}
	return byID
}()
