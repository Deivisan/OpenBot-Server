package account

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
)

// Google Apps credits (google-apps-usage-v1).
//
// GoogleAppsAllowance (src/main/google-apps-allowance.ts) reads and buys
// monthly paid credits through CentralAuth's /v1/google-apps/credits,
// authenticating the host with the X-OpenBot-Host / X-OpenBot-Host-Token
// headers (packages/contracts/src/credit-media.ts). This client covers
// the read; the Go host never performs Google app calls, so it never
// buys credits.

// GoogleAppsCreditsPath is the CentralAuth credits route.
const GoogleAppsCreditsPath = "/v1/google-apps/credits"

const (
	creditMediaHostHeader      = "X-OpenBot-Host"
	creditMediaHostTokenHeader = "X-OpenBot-Host-Token"
)

// googleAppsMonthPattern is the contract's GOOGLE_APPS_MONTH_PATTERN.
var googleAppsMonthPattern = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)

// GoogleAppsPaidCredits returns the month's paid credits for this host.
// month is YYYY-MM; the caller passes the current UTC month.
func (c *Client) GoogleAppsPaidCredits(ctx context.Context, month string) (int, error) {
	if !googleAppsMonthPattern.MatchString(month) {
		return 0, fmt.Errorf("account: invalid google apps month")
	}
	hostID := c.HostID()
	if hostID == "" {
		return 0, ErrNoIdentity
	}
	token, err := c.MachineToken(ctx)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	apiURL := c.apiURL
	c.mu.Unlock()

	target := apiURL + GoogleAppsCreditsPath + "?month=" + url.QueryEscape(month)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, fmt.Errorf("account: request: %w", err)
	}
	req.Header.Set(creditMediaHostHeader, hostID)
	req.Header.Set(creditMediaHostTokenHeader, token)

	// Refuse redirects: X-OpenBot-Host-Token is a custom header, and Go
	// does not strip it across origins like it does Authorization.
	client := *c.httpClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("account: google apps credits request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, fmt.Errorf("account: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The body is a short billing error code; never a token.
		return 0, fmt.Errorf("account: google apps credits HTTP %d %s", resp.StatusCode, truncateForError(raw))
	}
	var out struct {
		Month       string `json:"month"`
		PaidCredits int    `json:"paidCredits"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, fmt.Errorf("account: google apps credits response is not JSON: %w", err)
	}
	if out.Month != month {
		return 0, fmt.Errorf("account: google apps credits month mismatch")
	}
	if out.PaidCredits < 0 {
		return 0, fmt.Errorf("account: google apps credits response is invalid")
	}
	return out.PaidCredits, nil
}
