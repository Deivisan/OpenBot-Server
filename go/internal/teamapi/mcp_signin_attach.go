// MCP sign-in (lane mcp_signin): coordinator attach + browser
// openers. WithMCPSigninOAuth is the mount the daemon calls
// (after WithMCPAdmin, INSTEAD of the bare WithMCPWire call):
// it resolves the producers store and cipher with the same
// precedence as WithMCPWire (pre-loaded Store wins, else
// UserData + derived cipher), builds the real OAuth machine
// over that store, and delegates to WithMCPWire with
// OAuth=machine and the caller's Launcher passed through.
//
// Announce rule (unchanged wire law): capabilities announce
// only through WithMCPTailCapabilities' Bun pair gates, and
// only when a real producer sits behind the route. A nil
// Browser opener builds a nil machine, which OAuth() renders
// as a true nil interface — sign-ins stay gated 400, nothing
// is fabricated. A machine-construction failure (corrupt
// token envelope, cipher-less persistent dir, bad fixed
// redirect base) attaches the gated state and returns the
// error for the daemon log, mirroring WithMCPWire's posture.
//
// The machine's launcher doubles as the post-sign-in probe
// (tool count after exchange) — wiring the same launcher the
// test route uses is the coordinator's one-line choice.
//
// Browser openers shipped here are the two honest host shapes:
// xdg-open (desktop Unix) and Android's `am start VIEW` intent
// (the phone host). Both exec the opener with the URL as ONE
// argv element (never a shell), after validating http/https.
// A host whose opener is absent fails per-flow with the Bun
// "cannot open a browser" result — announced capability, real
// producer, honest degradation, never a fake success.
package teamapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// MCPSigninOAuthAttachDeps is everything WithMCPSigninOAuth
// needs. Store/UserData+Cipher follow WithMCPWire precedence;
// Browser is the only new requirement for sign-in announcement
// (nil = gated, exactly like OAuth=nil today); Launcher passes
// through to the wire (test route + post-sign-in probe);
// RedirectBase pins the fixed loopback callback origin for
// saved-app flows ("" = ephemeral per-flow listener). HTTPClient
// nil means the machine uses http.DefaultClient.
type MCPSigninOAuthAttachDeps struct {
	UserData string
	Store    *MCPProducersStore
	Cipher   *store.Cipher

	Browser    MCPSigninBrowserOpener
	Launcher   MCPProducersLauncher
	HTTPClient *http.Client

	RedirectBase  string
	SignInTimeout time.Duration
	HTTPTimeout   time.Duration
	ResultKept    time.Duration
	Roles         func() []AgentAccessRole
}

// WithMCPSigninOAuth mounts the MCP producers WITH the real
// sign-in machine and attaches them through WithMCPWire.
// Call once at startup AFTER WithMCPAdmin, replacing the
// WithMCPWire call (never in addition to a second store load —
// one store instance serves servers, access, apps and now the
// OAuth machine). Returns the newly announced capabilities.
//
// Failure posture mirrors WithMCPWire: no store source, cipher
// derivation failure, store load failure or machine build
// failure all re-assert the gated tail state and return the
// error; servers/access announcement is preserved by the wire
// delegation on the success path only.
func (r *Router) WithMCPSigninOAuth(deps MCPSigninOAuthAttachDeps) ([]string, error) {
	st := deps.Store
	cipher := deps.Cipher
	if st == nil {
		if deps.UserData == "" {
			announced := r.WithMCPTailCapabilities(MCPTailDeps{})
			return announced, fmt.Errorf("mcp_signin: no store source (Store is nil and UserData is empty)")
		}
		if cipher == nil {
			derived, err := store.EnsureCipher(store.KeyPath(deps.UserData))
			if err != nil {
				announced := r.WithMCPTailCapabilities(MCPTailDeps{})
				return announced, fmt.Errorf("mcp_signin: derive cipher: %w", err)
			}
			cipher = derived
		}
		loaded, err := LoadMCPWireStore(deps.UserData, cipher)
		if err != nil {
			announced := r.WithMCPTailCapabilities(MCPTailDeps{})
			return announced, err
		}
		st = loaded
	}
	if cipher == nil {
		cipher = st.cipher
	}
	dir := ""
	if st.Path != "" {
		dir = dirOfPath(st.Path)
	}
	machine, err := NewMCPSigninOAuthMachine(MCPSigninOAuthDeps{
		Dir:           dir,
		Cipher:        cipher,
		Store:         st,
		Browser:       deps.Browser,
		HTTPClient:    deps.HTTPClient,
		Launcher:      deps.Launcher,
		RedirectBase:  deps.RedirectBase,
		SignInTimeout: deps.SignInTimeout,
		HTTPTimeout:   deps.HTTPTimeout,
		ResultKept:    deps.ResultKept,
	})
	if err != nil {
		// OAuth stays nil: servers+access still wire honestly
		// through the producers, sign-ins gated, error logged.
		announced, _ := r.WithMCPWire(MCPWireDeps{Store: st, Launcher: deps.Launcher, Roles: deps.Roles})
		return announced, err
	}
	return r.WithMCPWire(MCPWireDeps{
		Store:    st,
		Launcher: deps.Launcher,
		OAuth:    machine.OAuth(),
		Roles:    deps.Roles,
	})
}

func dirOfPath(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			if i == 0 {
				return "/"
			}
			return path[:i]
		}
	}
	return ""
}

// ---------------------------------------------------------------------
// Host browser openers
// ---------------------------------------------------------------------

// MCPSigninExecBrowserOpener opens URLs with an external command
// (xdg-open on Unix desktops, Android `am` on the phone). The
// URL is a single argv element — CommandContext, never a shell —
// and only after http/https validation.
type MCPSigninExecBrowserOpener struct {
	Command    string
	ArgsPrefix []string
}

var _ MCPSigninBrowserOpener = (*MCPSigninExecBrowserOpener)(nil)

// NewMCPSigninExecBrowserOpener returns the desktop opener
// (`xdg-open <url>`).
func NewMCPSigninExecBrowserOpener() *MCPSigninExecBrowserOpener {
	return &MCPSigninExecBrowserOpener{Command: "xdg-open"}
}

// NewMCPSigninAndroidIntentBrowserOpener returns the Android
// opener (`am start -a android.intent.action.VIEW -d <url>`),
// the honest browser seam on the phone host where the daemon
// actually runs.
func NewMCPSigninAndroidIntentBrowserOpener() *MCPSigninExecBrowserOpener {
	return &MCPSigninExecBrowserOpener{
		Command:    "am",
		ArgsPrefix: []string{"start", "-a", "android.intent.action.VIEW", "-d"},
	}
}

// OpenMCPSigninBrowser starts the opener detached (the browser
// outlives the flow's HTTP wait) and returns no tab id.
func (o *MCPSigninExecBrowserOpener) OpenMCPSigninBrowser(ctx context.Context, rawURL string) (string, error) {
	if o == nil || o.Command == "" {
		return "", fmt.Errorf("mcp_signin: no browser opener configured")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("mcp_signin: browser opener refuses non-web URL")
	}
	args := append(append([]string{}, o.ArgsPrefix...), rawURL)
	cmd := exec.CommandContext(ctx, o.Command, args...)
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("mcp_signin: open browser: %w", err)
	}
	return "", nil
}
