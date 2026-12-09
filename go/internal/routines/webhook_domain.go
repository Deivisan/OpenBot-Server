package routines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The custom webhook domain (webhook-domain-v1): an owner/admin may
// show webhook URLs on their own domain (hooks.example.com) behind a
// reverse proxy that forwards to the relay. Ported from the Bun
// host (src/main/webhook-domain.ts):
//
//   - the setting persists in a preference file
//     (`openbot-webhook-domain-v1.json`, {"version":1,"domain":...});
//   - before saving a NEW domain, the host probes it with two
//     unsigned requests to /v1/webhooks/openbot-domain-check: the
//     text/plain one must answer 415 and the application/json one
//     401, proving the domain forwards to the webhook relay. A
//     domain that does not answer that way is never saved;
//   - clearing the domain (null) needs no probe and always saves.
//
// Honest gap: this Go host has no relay registration, so a probe can
// only pass when the domain truly forwards to a relay that knows
// this host's routes — until the ingress/relay lane lands, the
// checker below is real HTTP but will (correctly) refuse. The
// coordinator wires HTTPWebhookDomainChecker only when a deployment
// can actually pass it; with no checker, setting a domain answers
// ErrWebhookDomainCheckUnavailable instead of saving unchecked.
const (
	// WebhookDomainPreferenceFile is the Bun preference file name.
	WebhookDomainPreferenceFile = "openbot-webhook-domain-v1.json"
	// WebhookDomainMaxLength is the contract bound (253).
	WebhookDomainMaxLength = 253

	webhookDomainCheckRouteID  = "openbot-domain-check"
	webhookDomainCheckTimeout  = 10 * time.Second
	webhookEventsPath          = "/v1/webhooks"
	signalUnsupportedMediaType = 415
	signalUnsigned             = 401
)

// ErrWebhookDomainUnreachable / ErrWebhookDomainNotForwarded mirror
// the Bun failure messages; ErrWebhookDomainCheckUnavailable is the
// honest answer when no checker is wired.
var (
	ErrWebhookDomainUnreachable      = errors.New("webhook domain unreachable")
	ErrWebhookDomainNotForwarded     = errors.New("webhook domain does not forward webhook requests")
	ErrWebhookDomainCheckUnavailable = errors.New("webhook domain check is not available on this host")
	ErrWebhookDomainInvalid          = ErrInvalid("webhook domain is invalid")
)

var (
	domainLabelPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	domainTopPattern   = regexp.MustCompile(`^(?:[a-z]{2,63}|xn--[a-z0-9-]{1,59})$`)
)

var privateTopLabels = map[string]bool{
	"localhost": true, "local": true, "internal": true,
	"test": true, "invalid": true, "onion": true,
}

// NormalizeWebhookDomain validates and canonicalises a domain value
// (normalizeWebhookDomain): trim, lowercase, strip an https://
// prefix and trailing slashes, then require a DNS host name of at
// least two labels with a public top label. It returns nil when
// invalid.
func NormalizeWebhookDomain(value string) *string {
	text := strings.ToLower(strings.TrimSpace(value))
	text = strings.TrimPrefix(text, "https://")
	text = strings.TrimRight(text, "/")
	if text == "" || strings.ContainsAny(text, "/:@?#\\") || containsSpace(text) {
		return nil
	}
	parsed, err := url.Parse("https://" + text)
	if err != nil {
		return nil
	}
	host := parsed.Hostname()
	if len(host) > WebhookDomainMaxLength {
		return nil
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return nil
	}
	for _, label := range labels {
		if !domainLabelPattern.MatchString(label) {
			return nil
		}
	}
	top := labels[len(labels)-1]
	if !domainTopPattern.MatchString(top) || privateTopLabels[top] {
		return nil
	}
	return &host
}

func containsSpace(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) >= 0
}

// WebhookDomainURL builds the routine URL for a route id on a custom
// domain (webhookDomainUrl).
func WebhookDomainURL(domain, routeID string) string {
	return fmt.Sprintf("https://%s%s/%s", domain, webhookEventsPath, routeID)
}

// FileWebhookDomainStore persists the domain setting in the Bun
// preference-file shape. A missing or undecodable file reads as no
// domain (the PreferenceStore default).
type FileWebhookDomainStore struct {
	path string
}

// NewFileWebhookDomainStore binds the store to a preference file
// path (coordinator: Join(userData, WebhookDomainPreferenceFile)).
func NewFileWebhookDomainStore(path string) *FileWebhookDomainStore {
	return &FileWebhookDomainStore{path: path}
}

type webhookDomainFile struct {
	Version int     `json:"version"`
	Domain  *string `json:"domain"`
}

// Get returns the stored domain (nil = default relay domain).
func (s *FileWebhookDomainStore) Get() (*string, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("routines: read webhook domain: %w", err)
	}
	var decoded webhookDomainFile
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Version != 1 {
		return nil, nil
	}
	if decoded.Domain == nil {
		return nil, nil
	}
	if normalized := NormalizeWebhookDomain(*decoded.Domain); normalized != nil && *normalized == *decoded.Domain {
		return decoded.Domain, nil
	}
	return nil, nil
}

// Save persists the domain (nil clears it).
func (s *FileWebhookDomainStore) Save(domain *string) error {
	data, err := json.Marshal(webhookDomainFile{Version: 1, Domain: domain})
	if err != nil {
		return fmt.Errorf("routines: encode webhook domain: %w", err)
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("routines: create webhook domain dir: %w", err)
		}
	}
	if err := os.WriteFile(s.path, data, 0o600); err != nil {
		return fmt.Errorf("routines: save webhook domain: %w", err)
	}
	return nil
}

// WebhookDomainChecker probes a candidate domain before it is saved
// (HostWebhookDomain.check).
type WebhookDomainChecker interface {
	Check(ctx context.Context, domain string) error
}

// WebhookDomain is the domain service the teamapi routes call: the
// file store plus the (optional) checker. With Checker nil, Check
// answers ErrWebhookDomainCheckUnavailable.
type WebhookDomain struct {
	Store   *FileWebhookDomainStore
	Checker WebhookDomainChecker
}

// Get returns the current setting.
func (d *WebhookDomain) Get() (*string, error) {
	if d == nil || d.Store == nil {
		return nil, ErrWebhookDomainCheckUnavailable
	}
	return d.Store.Get()
}

// Save persists the setting (already normalized/null by the caller).
func (d *WebhookDomain) Save(domain *string) error {
	if d == nil || d.Store == nil {
		return ErrWebhookDomainCheckUnavailable
	}
	return d.Store.Save(domain)
}

// Check probes the domain through the wired checker.
func (d *WebhookDomain) Check(ctx context.Context, domain string) error {
	if d == nil || d.Checker == nil {
		return ErrWebhookDomainCheckUnavailable
	}
	return d.Checker.Check(ctx, domain)
}

// HTTPWebhookDomainChecker is the real probe: two unsigned POSTs to
// the domain's check route (text/plain must answer 415,
// application/json must answer 401), 10 s timeout, no redirects.
type HTTPWebhookDomainChecker struct {
	// Client may be nil (a timeout client is built).
	Client *http.Client
}

func (c HTTPWebhookDomainChecker) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{
		Timeout: webhookDomainCheckTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c HTTPWebhookDomainChecker) probe(ctx context.Context, domain, contentType string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, WebhookDomainURL(domain, webhookDomainCheckRouteID), strings.NewReader("{}"))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// Check implements WebhookDomainChecker.
func (c HTTPWebhookDomainChecker) Check(ctx context.Context, domain string) error {
	ctx, cancel := context.WithTimeout(ctx, webhookDomainCheckTimeout)
	defer cancel()
	unsupported, err := c.probe(ctx, domain, "text/plain")
	if err != nil {
		return fmt.Errorf("%w: %s", ErrWebhookDomainUnreachable, domain)
	}
	unsigned, err := c.probe(ctx, domain, "application/json")
	if err != nil {
		return fmt.Errorf("%w: %s", ErrWebhookDomainUnreachable, domain)
	}
	if unsupported != signalUnsupportedMediaType || unsigned != signalUnsigned {
		return fmt.Errorf("%w: %s", ErrWebhookDomainNotForwarded, domain)
	}
	return nil
}
