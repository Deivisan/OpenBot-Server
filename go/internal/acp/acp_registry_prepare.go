// ACP registry installer (acp-registry-v1): preparing one catalog
// agent for installation, mirroring Bun prepareRegistryAgent
// (src/main/acp-registry-install.ts @ fork pin 5221b9a222) under the
// RegistryInstaller seam the teamapi service depends on.
//
// Distributions:
//   - binary: download the per-target archive (https only, 512 MiB
//     cap, optional sha256 verify), extract .zip/.tar.gz/.tgz with
//     traversal and non-regular-file rejection, or copy the raw
//     download to the catalog cmd path; chmod +x off-Windows.
//   - npx: `npm install --prefix <folder>/runtime ... <pkg@ver>` via
//     the PackageRunner seam, then resolve the package bin from its
//     package.json exactly like the Bun code.
//   - uvx: `uv tool install ...` via the same runner, then pick the
//     installed binary from the tool bin dir.
//
// After preparation the command must resolve (symlinks evaluated) to
// a regular file inside the payload folder — the Bun realpath check.
//
// Deliberate divergence, stated plainly: the Bun prepare ends with
// checkAcpAgent (spawn the agent, ACP initialize handshake, 20 s).
// This installer exposes that probe as the optional Check hook; with
// Check nil no probe runs. The host's acp.Client cannot serve as the
// probe today (it spawns `<command> acp`, a subcommand shape registry
// agents do not share), so a real handshake probe is coordinator work
// behind the same hook — never a fabricated pass.
//
// Errors are wrapped sentinels (ErrRegistryInvalid,
// ErrRegistryPrerequisite, ErrNativeArchiveInvalid,
// ErrNativeChecksum) so the teamapi layer maps them to the Bun
// source-text messages without leaking download URLs or env secrets.
package acp

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// registryArchiveMaxBytes caps one binary download (Bun: 512 MiB).
	registryArchiveMaxBytes = 512 * 1024 * 1024
	// registryInstallerOutputCap caps captured installer output kept
	// for the error message tail.
	registryInstallerOutputCap = 64 * 1024
)

// Installer failure sentinels, named after the Bun source texts.
var (
	// ErrRegistryMissing: the catalog has no such distribution.
	ErrRegistryMissing = errors.New("acp: agent not in registry")
	// ErrRegistryPrerequisite: npm/uv is not installed on the host.
	// Wrap with the tool name via fmt.Errorf("%w: npm", ...).
	ErrRegistryPrerequisite = errors.New("acp: prerequisite missing")
	// ErrNativeArchiveInvalid: the download is not a valid install.
	ErrNativeArchiveInvalid = errors.New("acp: invalid installation archive")
	// ErrNativeChecksum: sha256 mismatch.
	ErrNativeChecksum = errors.New("acp: checksum mismatch")
)

// PreparedAgent is the runtime shape a prepared distribution saves as
// the custom agent command (Bun RegistryPrepared).
type PreparedAgent struct {
	Command string
	Args    []string
	Env     map[string]string
}

// RegistryInstaller prepares one distribution into folder (the
// generation folder; the installer owns <folder>/runtime). A nil
// RegistryInstaller keeps the whole registry surface gated.
type RegistryInstaller interface {
	Prepare(ctx context.Context, agent RegistryAgent, distribution, folder string) (PreparedAgent, error)
}

// PackageRunner runs the npm/uv installer subprocess. Tests fake it;
// the production runner is execRunner.
type PackageRunner interface {
	Run(ctx context.Context, name string, args []string, dir string, env map[string]string) error
}

// AgentChecker is the optional post-preparation ACP probe hook.
type AgentChecker func(ctx context.Context, prepared PreparedAgent) error

// RealRegistryInstaller is the production RegistryInstaller. Zero
// value works: DefaultClient download, exec runner, runtime target.
type RealRegistryInstaller struct {
	Client          *http.Client
	Runner          PackageRunner
	Check           AgentChecker
	Target          string // empty = RegistryTarget(runtime.GOOS, runtime.GOARCH)
	MaxArchiveBytes int64  // empty/0 = 512 MiB
}

func (i *RealRegistryInstaller) target() string {
	if i.Target != "" {
		return i.Target
	}
	return RegistryTarget(runtime.GOOS, runtime.GOARCH)
}

func (i *RealRegistryInstaller) httpClient() *http.Client {
	if i.Client != nil {
		return i.Client
	}
	return http.DefaultClient
}

func (i *RealRegistryInstaller) maxBytes() int64 {
	if i.MaxArchiveBytes > 0 {
		return i.MaxArchiveBytes
	}
	return registryArchiveMaxBytes
}

// Prepare implements RegistryInstaller.
func (i *RealRegistryInstaller) Prepare(ctx context.Context, agent RegistryAgent, distribution, folder string) (PreparedAgent, error) {
	payload := filepath.Join(folder, "runtime")
	if err := os.MkdirAll(payload, 0o700); err != nil {
		return PreparedAgent{}, err
	}
	var prepared PreparedAgent
	var err error
	switch distribution {
	case RegistryDistributionBinary:
		prepared, err = i.prepareBinary(ctx, agent, payload)
	case RegistryDistributionNpx:
		prepared, err = i.preparePackage(ctx, agent, RegistryDistributionNpx, payload, folder)
	case RegistryDistributionUvx:
		prepared, err = i.preparePackage(ctx, agent, RegistryDistributionUvx, payload, folder)
	default:
		return PreparedAgent{}, fmt.Errorf("%w: %s", ErrRegistryMissing, distribution)
	}
	if err != nil {
		return PreparedAgent{}, err
	}
	if err := validatePreparedCommand(payload, prepared.Command, prepared.Args); err != nil {
		return PreparedAgent{}, err
	}
	if i.Check != nil {
		if err := i.Check(ctx, prepared); err != nil {
			return PreparedAgent{}, err
		}
	}
	return prepared, nil
}

// registrySafeRelativePath mirrors registryRelativePath: strip a
// leading ./, then reject empty, absolute, drive-letter, backslash or
// NUL paths and any empty/dot/dotdot segment.
func registrySafeRelativePath(value string) (string, bool) {
	p := strings.TrimPrefix(value, "./")
	if p == "" || path.IsAbs(p) || filepath.IsAbs(p) {
		return "", false
	}
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return "", false
	}
	if strings.ContainsAny(p, "\\\x00") {
		return "", false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return p, true
}

func validatePreparedCommand(payload, command string, args []string) error {
	if len(args) > 32 {
		return fmt.Errorf("%w: too many args", ErrNativeArchiveInvalid)
	}
	for _, arg := range args {
		if !registryArgOK(arg) {
			return fmt.Errorf("%w: invalid arg", ErrNativeArchiveInvalid)
		}
	}
	executable, err := filepath.EvalSymlinks(command)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
	}
	payloadRoot, err := filepath.EvalSymlinks(payload)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
	}
	rel, err := filepath.Rel(payloadRoot, executable)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%w: command escapes payload", ErrNativeArchiveInvalid)
	}
	info, err := os.Stat(executable)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: command is not a file", ErrNativeArchiveInvalid)
	}
	return nil
}

// downloadRegistryHTTPS fetches url with the Bun download rules:
// https-only final URL without userinfo, 200, body capped at max.
func downloadRegistryHTTPS(ctx context.Context, client *http.Client, rawURL string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRegistryUnavailable, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrRegistryUnavailable, err)
	}
	defer resp.Body.Close()
	final := resp.Request
	if final == nil || final.URL.Scheme != "https" || final.URL.User != nil || resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: status %s", ErrRegistryUnavailable, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrRegistryUnavailable, err)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%w: download over %d bytes", ErrRegistryInvalid, max)
	}
	return data, nil
}

func (i *RealRegistryInstaller) prepareBinary(ctx context.Context, agent RegistryAgent, payload string) (PreparedAgent, error) {
	target, ok := agent.Distribution.Binary[i.target()]
	if !ok {
		return PreparedAgent{}, fmt.Errorf("%w: no binary for %s", ErrRegistryMissing, i.target())
	}
	cmdPath, ok := registrySafeRelativePath(target.Cmd)
	if !ok {
		return PreparedAgent{}, fmt.Errorf("%w: invalid cmd", ErrNativeArchiveInvalid)
	}
	data, err := downloadRegistryHTTPS(ctx, i.httpClient(), target.Archive, i.maxBytes())
	if err != nil {
		return PreparedAgent{}, err
	}
	if target.SHA256 != "" {
		sum := sha256.Sum256(data)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), target.SHA256) {
			return PreparedAgent{}, ErrNativeChecksum
		}
	}
	archiveURL := target.Archive
	switch {
	case strings.HasSuffix(archiveURL, ".zip"):
		if err := extractRegistryZip(data, payload); err != nil {
			return PreparedAgent{}, err
		}
	case strings.HasSuffix(archiveURL, ".tar.gz") || strings.HasSuffix(archiveURL, ".tgz"):
		if err := extractRegistryTarGz(data, payload); err != nil {
			return PreparedAgent{}, err
		}
	default:
		command := filepath.Join(payload, filepath.FromSlash(cmdPath))
		if err := os.MkdirAll(filepath.Dir(command), 0o755); err != nil {
			return PreparedAgent{}, err
		}
		if err := os.WriteFile(command, data, 0o644); err != nil {
			return PreparedAgent{}, err
		}
	}
	command := filepath.Join(payload, filepath.FromSlash(cmdPath))
	if runtime.GOOS != "windows" {
		if err := os.Chmod(command, 0o755); err != nil {
			return PreparedAgent{}, err
		}
	}
	return PreparedAgent{
		Command: command,
		Args:    append([]string(nil), target.Args...),
		Env:     copyRegistryEnv(target.Env),
	}, nil
}

func copyRegistryEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

// registryExtractPath maps one archive entry name to a safe path
// under payload. Rejects absolute names, backslashes, and any
// empty/dot/dotdot segment (after trimming a leading ./).
func registryExtractPath(payload, name string) (string, bool) {
	clean := strings.TrimPrefix(name, "./")
	if clean == "" || strings.Contains(clean, "\\") {
		return "", false
	}
	if path.IsAbs(clean) {
		return "", false
	}
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return filepath.Join(payload, filepath.FromSlash(clean)), true
}

func extractRegistryZip(data []byte, payload string) error {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
	}
	for _, entry := range reader.File {
		dest, ok := registryExtractPath(payload, entry.Name)
		if !ok {
			return fmt.Errorf("%w: unsafe entry %q", ErrNativeArchiveInvalid, entry.Name)
		}
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			continue
		}
		if !entry.FileInfo().Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular entry %q", ErrNativeArchiveInvalid, entry.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		rc, err := entry.Open()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
		}
		err = writeRegistryFile(dest, rc, entry.FileInfo().Mode().Perm())
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractRegistryTarGz(data []byte, payload string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
		}
		dest, ok := registryExtractPath(payload, header.Name)
		if !ok {
			return fmt.Errorf("%w: unsafe entry %q", ErrNativeArchiveInvalid, header.Name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			if err := writeRegistryFile(dest, tr, os.FileMode(header.Mode).Perm()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: non-regular entry %q", ErrNativeArchiveInvalid, header.Name)
		}
	}
}

func writeRegistryFile(dest string, src io.Reader, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, src)
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, copyErr)
	}
	return closeErr
}

// --- package distributions (npx / uvx) ---------------------------------------

type execRunner struct{}

// Run executes the installer tool directly (never through a shell).
// A missing executable is ErrRegistryPrerequisite naming the tool.
func (execRunner) Run(ctx context.Context, name string, args []string, dir string, env map[string]string) error {
	executable, err := exec.LookPath(name)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrRegistryPrerequisite, name)
	}
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = dir
	merged := os.Environ()
	for k, v := range env {
		merged = append(merged, k+"="+v)
	}
	cmd.Env = merged
	out := &limitedBuffer{limit: registryInstallerOutputCap}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		tail := registryOutputTail(out.String())
		if tail != "" {
			return fmt.Errorf("%s failed: %s", name, tail)
		}
		return fmt.Errorf("%s failed: %w", name, err)
	}
	return nil
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		room := b.limit - b.buf.Len()
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

func registryOutputTail(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			runes := []rune(line)
			if len(runes) > 300 {
				line = string(runes[len(runes)-300:])
			}
			return line
		}
	}
	return ""
}

func (i *RealRegistryInstaller) runner() PackageRunner {
	if i.Runner != nil {
		return i.Runner
	}
	return execRunner{}
}

func (i *RealRegistryInstaller) preparePackage(ctx context.Context, agent RegistryAgent, distribution, payload, folder string) (PreparedAgent, error) {
	if distribution == RegistryDistributionNpx {
		target := agent.Distribution.Npx
		if target == nil {
			return PreparedAgent{}, fmt.Errorf("%w: no npx distribution", ErrRegistryMissing)
		}
		err := i.runner().Run(ctx, "npm", []string{
			"install", "--prefix", payload, "--omit=dev", "--no-audit", "--no-fund", "--save-exact", target.Package,
		}, folder, map[string]string{})
		if err != nil {
			return PreparedAgent{}, err
		}
		name := target.Package[:strings.LastIndex(target.Package, "@")]
		manifestPath := filepath.Join(payload, "node_modules", filepath.FromSlash(name), "package.json")
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			return PreparedAgent{}, fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
		}
		binName, binRel, err := selectNpmBin(raw, path.Base(name))
		if err != nil {
			return PreparedAgent{}, err
		}
		if _, ok := registrySafeRelativePath(binRel); !ok {
			return PreparedAgent{}, fmt.Errorf("%w: invalid bin path", ErrNativeArchiveInvalid)
		}
		if strings.Contains(binName, "/") {
			return PreparedAgent{}, fmt.Errorf("%w: invalid bin name", ErrNativeArchiveInvalid)
		}
		binFile := binName
		if runtime.GOOS == "windows" {
			binFile += ".cmd"
		}
		return PreparedAgent{
			Command: filepath.Join(payload, "node_modules", ".bin", binFile),
			Args:    append([]string(nil), target.Args...),
			Env:     copyRegistryEnv(target.Env),
		}, nil
	}
	// uvx
	target := agent.Distribution.Uvx
	if target == nil {
		return PreparedAgent{}, fmt.Errorf("%w: no uvx distribution", ErrRegistryMissing)
	}
	binDir := filepath.Join(payload, "bin")
	env := map[string]string{
		"UV_TOOL_DIR":     filepath.Join(payload, "tools"),
		"UV_TOOL_BIN_DIR": binDir,
	}
	pkg := uvExactPin(target.Package)
	err := i.runner().Run(ctx, "uv", []string{
		"tool", "install", "--no-progress", "--no-managed-python", pkg,
	}, folder, env)
	if err != nil {
		return PreparedAgent{}, err
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return PreparedAgent{}, fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
	}
	packageName := target.Package
	if idx := strings.IndexAny(packageName, "@="); idx >= 0 {
		packageName = packageName[:idx]
	}
	wanted := packageName
	if runtime.GOOS == "windows" {
		wanted += ".exe"
	}
	var chosen string
	names := []string{}
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	for _, name := range names {
		if name == wanted {
			chosen = name
			break
		}
	}
	if chosen == "" && len(names) == 1 {
		chosen = names[0]
	}
	if chosen == "" {
		return PreparedAgent{}, fmt.Errorf("%w: no tool binary installed", ErrNativeArchiveInvalid)
	}
	return PreparedAgent{
		Command: filepath.Join(binDir, chosen),
		Args:    append([]string(nil), target.Args...),
		Env:     copyRegistryEnv(target.Env),
	}, nil
}

// uvExactPin rewrites an `pkg@<version>` pin to the uv exact form
// `pkg==<version>` (Bun: replace(/@(?=v?\d)/, "==")).
func uvExactPin(pkg string) string {
	for idx := 0; idx < len(pkg); idx++ {
		if pkg[idx] != '@' {
			continue
		}
		rest := pkg[idx+1:]
		if rest == "" {
			return pkg
		}
		c := rest[0]
		if (c >= '0' && c <= '9') || c == 'v' {
			return pkg[:idx] + "==" + rest
		}
		return pkg
	}
	return pkg
}

// selectNpmBin mirrors the Bun bin selection: a string bin names the
// package basename; an object bin prefers the basename key, else the
// single entry.
func selectNpmBin(manifest []byte, base string) (string, string, error) {
	var doc struct {
		Bin json.RawMessage `json:"bin"`
	}
	if err := json.Unmarshal(manifest, &doc); err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrNativeArchiveInvalid, err)
	}
	var single string
	if err := json.Unmarshal(doc.Bin, &single); err == nil {
		if single == "" {
			return "", "", fmt.Errorf("%w: empty bin", ErrNativeArchiveInvalid)
		}
		return base, single, nil
	}
	var entries map[string]string
	if err := json.Unmarshal(doc.Bin, &entries); err != nil {
		return "", "", fmt.Errorf("%w: invalid bin", ErrNativeArchiveInvalid)
	}
	if v, ok := entries[base]; ok && v != "" {
		return base, v, nil
	}
	if len(entries) == 1 {
		for k, v := range entries {
			return k, v, nil
		}
	}
	return "", "", fmt.Errorf("%w: no bin selected", ErrNativeArchiveInvalid)
}
