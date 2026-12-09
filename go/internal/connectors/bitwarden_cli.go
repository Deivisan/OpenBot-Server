package connectors

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Bitwarden CLI driver surface, mirroring the Bun host's injectable
// seams (bitwarden-connector-service.ts in the fork, pin 5221b9a):
// runBitwardenCli (execFile with a filtered environment), findCli
// (PATH search) and the optional managed installer. Tests substitute
// a fake; nothing here ever runs a real `bw` unless the host wires
// ExecBitwardenCLI.
//
// Secrets travel only in the per-call env map (BW_CLIENTID,
// BW_CLIENTSECRET, BW_PASSWORD, BW_SESSION), exactly like the Bun
// service: argv is always secret-free, so process listings and error
// text can never carry a credential. The runner classifies stderr
// (key-id backfill, outdated CLI) but never returns or logs it.
type BitwardenCLI interface {
	// Find locates the bw executable. ErrBitwardenCLIMissing is the
	// honest answer when no executable is found.
	Find(ctx context.Context, searchLoginShell bool) (string, error)
	// Run executes the CLI with args and the extra env entries and
	// returns stdout. Errors are the typed sentinels below; stderr
	// content is never included.
	Run(ctx context.Context, executable string, args []string, env map[string]string) (string, error)
}

// BitwardenCLIInstaller is the optional managed-install seam: when
// Find misses and an installer is wired, the service installs the
// pinned CLI (the Bun host downloads a sha256-pinned archive, see
// bitwarden-cli-installer.ts in the fork). This lane ships no
// installer: the seam is the activation point, and with no installer
// a missing CLI answers the honest cliMissing status text instead of
// fabricating a download.
type BitwardenCLIInstaller interface {
	Install(ctx context.Context) (string, error)
}

// Typed CLI failure sentinels. The service maps these to the Bun
// host's vernacular status texts; raw CLI output never crosses this
// boundary.
var (
	// ErrBitwardenCLIMissing: no bw executable found (and no
	// installer wired, or the finder does not cover this host).
	ErrBitwardenCLIMissing = errors.New("bitwarden cli not found")
	// ErrBitwardenKeyIdBackfill: stderr carried KeyIdBackfillError;
	// the Bun service retries the unlock once.
	ErrBitwardenKeyIdBackfill = errors.New("bitwarden cli key id backfill failed")
	// ErrBitwardenCLIOutdated: stderr carried an outdated-client
	// reply (invalid_client_version et al.).
	ErrBitwardenCLIOutdated = errors.New("bitwarden cli is outdated")
	// ErrBitwardenCLIFailed: any other non-zero exit, timeout or
	// output overflow. No output is attached.
	ErrBitwardenCLIFailed = errors.New("bitwarden cli failed")
)

// bitwardenCLIOutdatedReplies mirrors OUTDATED_CLI_REPLIES in
// bitwarden-connector-service.ts.
var bitwardenCLIOutdatedReplies = []string{
	"invalid_client_version",
	"Please update your app to continue using Bitwarden",
}

const (
	// bitwardenCLITimeout mirrors CLI_TIMEOUT_MS in the Bun service.
	bitwardenCLITimeout = 30 * time.Second
	// bitwardenCLIMaxOutput mirrors maxBuffer (8 MiB) there.
	bitwardenCLIMaxOutput = 8 * 1024 * 1024
	// bitwardenCLIStderrCap bounds the stderr kept for classification
	// only; it is never returned, logged or stored.
	bitwardenCLIStderrCap = 64 * 1024
)

// ExecBitwardenCLI is the real driver: PATH finder plus a
// shell-free exec runner. The zero value is ready to use.
type ExecBitwardenCLI struct {
	// Timeout overrides the per-call 30s when positive (tests).
	Timeout time.Duration
}

// bitwardenEnvAllowlist mirrors the variable copy list in
// runBitwardenCli: only these names cross from the host environment
// into the CLI child. BITWARDENCLI_INTERACTIVE=false is always set.
var bitwardenEnvAllowlist = []string{
	"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemRoot",
	"ComSpec", "PATHEXT", "TEMP", "TMP", "TMPDIR", "PATH",
	"BITWARDENCLI_APPDATA_DIR", "NODE_EXTRA_CA_CERTS",
}

func bitwardenChildEnv(extra map[string]string) []string {
	env := map[string]string{"BITWARDENCLI_INTERACTIVE": "false"}
	for _, name := range bitwardenEnvAllowlist {
		if v, ok := os.LookupEnv(name); ok && v != "" {
			env[name] = v
		}
	}
	for k, v := range extra {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// Find searches PATH plus /opt/homebrew/bin and /usr/local/bin for an
// executable `bw` — the search order of firstCli/findCli in the Bun
// service. searchLoginShell is accepted for parity: the headless host
// has no login-shell PATH producer (the Bun desktop reads one for GUI
// launches), so it is ignored here and the honest miss is answered
// instead. A host that later gains a login-shell finder injects it
// through the BitwardenCLI interface.
func (ExecBitwardenCLI) Find(_ context.Context, _ bool) (string, error) {
	names := []string{"bw"}
	if filepath.Separator == '\\' {
		names = []string{"bw.exe", "bw.cmd"}
	}
	dirs := []string{}
	if p := os.Getenv("PATH"); p != "" {
		dirs = append(dirs, filepath.SplitList(p)...)
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	seen := map[string]bool{}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || seen[dir] {
			continue
		}
		seen[dir] = true
		for _, name := range names {
			path := filepath.Join(dir, name)
			if resolved, err := filepath.EvalSymlinks(path); err == nil {
				path = resolved
			}
			info, err := os.Stat(path)
			if err != nil || info.IsDir() {
				continue
			}
			if info.Mode().Perm()&0o111 == 0 {
				continue
			}
			return path, nil
		}
	}
	return "", ErrBitwardenCLIMissing
}

// Run executes the bw binary directly (no shell), inheriting only
// the allowlisted environment plus extra. Stderr is captured in a
// bounded buffer purely to classify the two typed replies the Bun
// service distinguishes; it is discarded otherwise.
func (d ExecBitwardenCLI) Run(ctx context.Context, executable string, args []string, extra map[string]string) (string, error) {
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = bitwardenCLITimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = bitwardenChildEnv(extra)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: bitwardenCLIStderrCap}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w: %w", ErrBitwardenCLIFailed, ctx.Err())
		}
		text := stderr.String()
		switch {
		case strings.Contains(text, "KeyIdBackfillError"):
			return "", ErrBitwardenKeyIdBackfill
		case bitwardenStderrHasOutdatedReply(text):
			return "", ErrBitwardenCLIOutdated
		default:
			return "", ErrBitwardenCLIFailed
		}
	}
	if stdout.Len() > bitwardenCLIMaxOutput {
		return "", ErrBitwardenCLIFailed
	}
	return stdout.String(), nil
}

func bitwardenStderrHasOutdatedReply(text string) bool {
	for _, reply := range bitwardenCLIOutdatedReplies {
		if strings.Contains(text, reply) {
			return true
		}
	}
	return false
}

// limitedBuffer keeps at most max bytes (the tail is dropped: only
// classification substrings matter, and every reply fits easily).
type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.buf.Len() < b.max {
		room := b.max - b.buf.Len()
		if len(p) > room {
			p = p[:room]
		}
		b.buf.Write(p)
	}
	return n, nil
}

var _ io.Writer = (*limitedBuffer)(nil)
