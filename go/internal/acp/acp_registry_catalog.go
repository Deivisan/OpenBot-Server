// ACP registry catalog (acp-registry-v1): the remote agent catalog the
// Bun host reads from the Agent Client Protocol registry CDN
// (src/main/acp-registry-catalog.ts @ fork pin 5221b9a222).
//
// The Bun reader downloads
// https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json
// (8 MiB cap, https-only final URL, 120 s timeout), decodes
// {agents: [...]} with a hard cap of 1000 raw entries, then validates
// each entry individually: invalid entries and duplicate ids are
// skipped (first valid wins), the response as a whole only fails when
// the envelope itself is invalid. ParseRegistryCatalog mirrors that:
// a malformed envelope is ErrRegistryInvalid; per-entry failures are
// skips, never a fabricated partial catalogue presented as complete
// beyond the Bun rule.
//
// This file is read-only over the network: Catalog fetches and parses.
// Downloading and preparing an agent binary is acp_registry_prepare.go.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf16"
)

// DefaultRegistryCatalogURL is the ACP registry document the Bun host
// reads (acp-registry-catalog.ts:5).
const DefaultRegistryCatalogURL = "https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json"

const (
	// registryCatalogMaxBytes caps the downloaded catalog (Bun: 8 MiB).
	registryCatalogMaxBytes = 8 * 1024 * 1024
	// registryCatalogMaxAgents caps raw catalog entries (Bun: 1000).
	registryCatalogMaxAgents = 1000
	// registryMaxEntries caps list lengths on the wire (4096 in the
	// acp-registry-v1 codec); the catalog cap keeps search below it.
	registryCatalogEntryLimit = 4096
)

// Distribution kinds, in the Bun registryDistributions order.
const (
	RegistryDistributionBinary = "binary"
	RegistryDistributionNpx    = "npx"
	RegistryDistributionUvx    = "uvx"
)

// ErrRegistryUnavailable marks a catalog fetch that could not complete
// (transport error, non-200, non-https final URL): the Bun
// registryUnavailable failure.
var ErrRegistryUnavailable = errors.New("acp: registry unavailable")

// ErrRegistryInvalid marks a catalog/installer payload that failed
// validation: the Bun registryInvalid failure.
var ErrRegistryInvalid = errors.New("acp: registry invalid data")

// RegistryBinaryDistribution is one per-target binary distribution
// (acp-registry-catalog.ts `binary`): archive URL, entry command,
// optional sha256 (hex, 64), optional args/env.
type RegistryBinaryDistribution struct {
	Archive string            `json:"archive"`
	Cmd     string            `json:"cmd"`
	SHA256  string            `json:"sha256,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// RegistryPackageDistribution is an npx or uvx distribution: an exact
// version pin (`pkg@1.2.3`, npm scoped names allowed) with optional
// args/env.
type RegistryPackageDistribution struct {
	Package string            `json:"package"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// RegistryDistributions is the catalog `distribution` object.
type RegistryDistributions struct {
	Binary map[string]RegistryBinaryDistribution `json:"binary,omitempty"`
	Npx    *RegistryPackageDistribution          `json:"npx,omitempty"`
	Uvx    *RegistryPackageDistribution          `json:"uvx,omitempty"`
}

// RegistryAgent is one validated catalog entry (Bun `RegistryAgent`).
// Website and License are empty when the catalog omits them (the wire
// entry renders them null).
type RegistryAgent struct {
	ID           string                `json:"id"`
	Name         string                `json:"name"`
	Version      string                `json:"version"`
	Description  string                `json:"description"`
	Website      string                `json:"website,omitempty"`
	License      string                `json:"license,omitempty"`
	Distribution RegistryDistributions `json:"distribution"`
}

// CatalogSource is the injectable catalog seam: the production source
// is HTTPCatalog; tests use fakes or a local TLS test server. A nil
// source means the registry surface stays gated (see teamapi).
type CatalogSource interface {
	Catalog(ctx context.Context) ([]RegistryAgent, error)
}

// RegistryTarget maps a Go os/arch pair to the catalog target key the
// Bun registryTarget uses: platform "windows" for win32 else the
// platform name; arch "aarch64" for arm64, "x86_64" for amd64 (x64),
// else the arch unchanged.
func RegistryTarget(goos, goarch string) string {
	platform := goos
	if platform == "windows" {
		platform = "windows"
	}
	arch := goarch
	switch arch {
	case "arm64":
		arch = "aarch64"
	case "amd64":
		arch = "x86_64"
	}
	return platform + "-" + arch
}

// DistributionsFor lists the distribution kinds available for target,
// in the Bun order: binary (when the target key exists), npx, uvx
// (registryDistributions, acp-registry-install.ts:29-35).
func DistributionsFor(agent RegistryAgent, target string) []string {
	out := []string{}
	if _, ok := agent.Distribution.Binary[target]; ok {
		out = append(out, RegistryDistributionBinary)
	}
	if agent.Distribution.Npx != nil {
		out = append(out, RegistryDistributionNpx)
	}
	if agent.Distribution.Uvx != nil {
		out = append(out, RegistryDistributionUvx)
	}
	return out
}

// FilterRegistryAgents applies the Bun search filter: a trimmed,
// lower-cased needle matched against "name id description"
// (AcpRegistry.search, acp-registry.ts:118-120). An empty needle
// matches everything.
func FilterRegistryAgents(entries []RegistryAgent, query string) []RegistryAgent {
	needle := strings.ToLower(strings.TrimSpace(query))
	out := make([]RegistryAgent, 0, len(entries))
	for _, entry := range entries {
		if needle == "" {
			out = append(out, entry)
			continue
		}
		haystack := strings.ToLower(entry.Name + " " + entry.ID + " " + entry.Description)
		if strings.Contains(haystack, needle) {
			out = append(out, entry)
		}
	}
	return out
}

// --- catalog parsing ---------------------------------------------------------

var (
	registryCatalogIDPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	registryEnvNamePattern    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	registrySHA256Pattern     = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	registryExactVersion      = `v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?`
	registryNpmPackagePattern = regexp.MustCompile(`^(?:@[a-z0-9._-]+/[a-z0-9._-]+|[a-z0-9][a-z0-9._-]*)@` + registryExactVersion + `$`)
	registryUvPackagePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(?:@|==)` + registryExactVersion + `$`)
)

// utf16LenCount counts UTF-16 code units, the unit of the Bun string
// limits (JS .length): astral runes count twice.
func utf16LenCount(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func registryBounded(s string, maxUTF16 int) bool {
	return utf16LenCount(s) <= maxUTF16
}

func registryHTTPSURL(value string, maxUTF16 int) bool {
	if !registryBounded(value, maxUTF16) {
		return false
	}
	u, err := url.Parse(value)
	if err != nil {
		return false
	}
	return u.Scheme == "https" && u.User == nil && u.Host != ""
}

func registryArgOK(arg string) bool {
	return registryBounded(arg, 1024) && !strings.ContainsAny(arg, "\x00\r\n")
}

// validRegistryCatalogAgent reports whether one raw catalog entry
// passes the Bun RegistryAgent schema (acp-registry-catalog.ts:40-52).
// Optional fields must be absent or valid; unknown distribution
// shapes fail the entry. This is the per-entry skip gate.
func validRegistryCatalogAgent(agent *RegistryAgent) bool {
	if !registryBounded(agent.ID, 128) || !registryCatalogIDPattern.MatchString(agent.ID) {
		return false
	}
	if !registryBounded(agent.Name, 160) || !registryBounded(agent.Version, 128) || !registryBounded(agent.Description, 4096) {
		return false
	}
	if agent.Website != "" && !registryHTTPSURL(agent.Website, 2048) {
		return false
	}
	if !registryBounded(agent.License, 128) {
		return false
	}
	for target, binary := range agent.Distribution.Binary {
		if target == "" || !registryHTTPSURL(binary.Archive, 2048) || !registryArgOK(binary.Cmd) {
			return false
		}
		if binary.SHA256 != "" && !registrySHA256Pattern.MatchString(binary.SHA256) {
			return false
		}
		if !registryOptionsOK(binary.Args, binary.Env) {
			return false
		}
	}
	if agent.Distribution.Npx != nil {
		pkg := agent.Distribution.Npx
		if !registryBounded(pkg.Package, 256) || !registryNpmPackagePattern.MatchString(pkg.Package) || !registryOptionsOK(pkg.Args, pkg.Env) {
			return false
		}
	}
	if agent.Distribution.Uvx != nil {
		pkg := agent.Distribution.Uvx
		if !registryBounded(pkg.Package, 256) || !registryUvPackagePattern.MatchString(pkg.Package) || !registryOptionsOK(pkg.Args, pkg.Env) {
			return false
		}
	}
	return true
}

func registryOptionsOK(args []string, env map[string]string) bool {
	if len(args) > 32 {
		return false
	}
	for _, arg := range args {
		if !registryArgOK(arg) {
			return false
		}
	}
	for name, value := range env {
		if !registryEnvNamePattern.MatchString(name) || !registryArgOK(value) {
			return false
		}
	}
	return true
}

// ParseRegistryCatalog decodes one registry document the way
// readAcpRegistry does: the envelope must be {agents: [...]} with at
// most 1000 raw entries (else ErrRegistryInvalid); each entry is
// validated on its own and invalid entries plus duplicate ids are
// skipped, keeping the first valid occurrence.
func ParseRegistryCatalog(data []byte) ([]RegistryAgent, error) {
	var envelope struct {
		Agents []json.RawMessage `json:"agents"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRegistryInvalid, err)
	}
	if envelope.Agents == nil || len(envelope.Agents) > registryCatalogMaxAgents {
		return nil, fmt.Errorf("%w: agents missing or over %d entries", ErrRegistryInvalid, registryCatalogMaxAgents)
	}
	out := make([]RegistryAgent, 0, len(envelope.Agents))
	seen := make(map[string]bool, len(envelope.Agents))
	for _, raw := range envelope.Agents {
		var agent RegistryAgent
		if err := json.Unmarshal(raw, &agent); err != nil {
			continue
		}
		if !validRegistryCatalogAgent(&agent) || seen[agent.ID] {
			continue
		}
		seen[agent.ID] = true
		out = append(out, agent)
	}
	return out, nil
}

// --- HTTP catalog ------------------------------------------------------------

// HTTPCatalog fetches the registry document over HTTPS. It mirrors
// registryDownload: the final URL after redirects must be https with
// no userinfo, the body is capped at 8 MiB, and the caller's context
// carries the deadline (Bun: 120 s). URL empty means
// DefaultRegistryCatalogURL; Client nil means http.DefaultClient.
type HTTPCatalog struct {
	URL    string
	Client *http.Client
}

// Catalog implements CatalogSource.
func (c *HTTPCatalog) Catalog(ctx context.Context) ([]RegistryAgent, error) {
	sourceURL := c.URL
	if sourceURL == "" {
		sourceURL = DefaultRegistryCatalogURL
	}
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, registryCatalogMaxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrRegistryUnavailable, err)
	}
	if len(data) > registryCatalogMaxBytes {
		return nil, fmt.Errorf("%w: catalog over %d bytes", ErrRegistryInvalid, registryCatalogMaxBytes)
	}
	return ParseRegistryCatalog(data)
}
