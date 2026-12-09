package teamapi

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Email detect (email-detect.ts + email-presets.ts +
// email-autoconfig.ts): provider preset by domain, then
// autoconfig documents, then MX, then SRV — the Bun order,
// with the Bun 5s per-lookup timeouts and the 64 KiB
// autoconfig body cap. Every failure path collapses to the
// next source (NOTHING_FOUND at the end), exactly like Bun.

type emailDetectResult struct {
	ProviderID *string      `json:"providerId"`
	Auth       string       `json:"auth"`
	Imap       *EmailServer `json:"imap"`
	Smtp       *EmailServer `json:"smtp"`
	HelpURL    *string      `json:"helpUrl"`
}

type emailPreset struct {
	providerID string
	auth       string
	imap       EmailServer
	smtp       EmailServer
	helpURL    *string
}

func emailTLSServer(host string, port int64) EmailServer {
	return EmailServer{Host: host, Port: port, Security: "tls"}
}

func emailStartTLSServer(host string, port int64) EmailServer {
	return EmailServer{Host: host, Port: port, Security: "starttls"}
}

func emailStrPtr(s string) *string { return &s }

var (
	emailPresetGmail = emailPreset{
		providerID: "gmail", auth: "app-password",
		imap: emailTLSServer("imap.gmail.com", 993), smtp: emailTLSServer("smtp.gmail.com", 465),
		helpURL: emailStrPtr("https://myaccount.google.com/apppasswords"),
	}
	emailPresetIcloud = emailPreset{
		providerID: "icloud", auth: "app-password",
		imap: emailTLSServer("imap.mail.me.com", 993), smtp: emailStartTLSServer("smtp.mail.me.com", 587),
		helpURL: emailStrPtr("https://account.apple.com/account/manage"),
	}
	emailPresetYahoo = emailPreset{
		providerID: "yahoo", auth: "app-password",
		imap: emailTLSServer("imap.mail.yahoo.com", 993), smtp: emailTLSServer("smtp.mail.yahoo.com", 465),
		helpURL: emailStrPtr("https://login.yahoo.com/account/security"),
	}
	emailPresetAOL = emailPreset{
		providerID: "aol", auth: "app-password",
		imap: emailTLSServer("imap.aol.com", 993), smtp: emailTLSServer("smtp.aol.com", 465),
		helpURL: emailStrPtr("https://login.aol.com/account/security"),
	}
	emailPresetFastmail = emailPreset{
		providerID: "fastmail", auth: "app-password",
		imap: emailTLSServer("imap.fastmail.com", 993), smtp: emailTLSServer("smtp.fastmail.com", 465),
		helpURL: emailStrPtr("https://app.fastmail.com/settings/security/apps"),
	}
	emailPresetZoho = emailPreset{
		providerID: "zoho", auth: "password",
		imap: emailTLSServer("imap.zoho.com", 993), smtp: emailTLSServer("smtp.zoho.com", 465),
	}
	emailPresetZohoEU = emailPreset{
		providerID: "zoho", auth: "password",
		imap: emailTLSServer("imap.zoho.eu", 993), smtp: emailTLSServer("smtp.zoho.eu", 465),
	}
	emailPresetGMXCom = emailPreset{
		providerID: "gmx", auth: "password",
		imap: emailTLSServer("imap.gmx.com", 993), smtp: emailStartTLSServer("mail.gmx.com", 587),
	}
	emailPresetGMXNet = emailPreset{
		providerID: "gmx", auth: "password",
		imap: emailTLSServer("imap.gmx.net", 993), smtp: emailStartTLSServer("mail.gmx.net", 587),
	}
	emailPresetOutlook = emailPreset{
		providerID: "outlook", auth: "oauth-only",
		imap: emailTLSServer("outlook.office365.com", 993), smtp: emailStartTLSServer("smtp-mail.outlook.com", 587),
	}
	emailPresetProton = emailPreset{
		providerID: "proton", auth: "password",
		imap: emailStartTLSServer("127.0.0.1", 1143), smtp: emailStartTLSServer("127.0.0.1", 1025),
		helpURL: emailStrPtr("https://proton.me/mail/bridge"),
	}
	emailPresetPrivateEmail = emailPreset{
		providerID: "privateemail", auth: "password",
		imap: emailTLSServer("mail.privateemail.com", 993), smtp: emailTLSServer("mail.privateemail.com", 465),
	}
)

var emailDomainPresets = map[string]emailPreset{
	"gmail.com": emailPresetGmail, "googlemail.com": emailPresetGmail,
	"icloud.com": emailPresetIcloud, "me.com": emailPresetIcloud, "mac.com": emailPresetIcloud,
	"ymail.com": emailPresetYahoo, "rocketmail.com": emailPresetYahoo,
	"aol.com":      emailPresetAOL,
	"fastmail.com": emailPresetFastmail, "fastmail.fm": emailPresetFastmail,
	"zoho.com": emailPresetZoho, "zohomail.com": emailPresetZoho, "zoho.eu": emailPresetZohoEU,
	"gmx.com": emailPresetGMXCom, "gmx.us": emailPresetGMXCom,
	"gmx.net": emailPresetGMXNet, "gmx.de": emailPresetGMXNet, "gmx.at": emailPresetGMXNet, "gmx.ch": emailPresetGMXNet,
	"outlook.com": emailPresetOutlook, "hotmail.com": emailPresetOutlook, "live.com": emailPresetOutlook, "msn.com": emailPresetOutlook,
	"proton.me": emailPresetProton, "protonmail.com": emailPresetProton, "protonmail.ch": emailPresetProton, "pm.me": emailPresetProton,
	"privateemail.com": emailPresetPrivateEmail,
}

var (
	emailYahooDomainPattern   = regexp.MustCompile(`^yahoo\.(?:com|[a-z]{2}|co\.[a-z]{2}|com\.[a-z]{2})$`)
	emailOutlookDomainPattern = regexp.MustCompile(`^(?:outlook|hotmail|live)\.(?:[a-z]{2}|co\.[a-z]{2}|com\.[a-z]{2})$`)
)

func emailPresetForDomain(domain string) *emailPreset {
	normalized := strings.ToLower(domain)
	if preset, ok := emailDomainPresets[normalized]; ok {
		return &preset
	}
	if normalized != "yahoo.co.jp" && emailYahooDomainPattern.MatchString(normalized) {
		return &emailPresetYahoo
	}
	if emailOutlookDomainPattern.MatchString(normalized) {
		return &emailPresetOutlook
	}
	return nil
}

var emailHostSuffixPresets = []struct {
	suffix string
	preset emailPreset
}{
	{"gmail.com", emailPresetGmail},
	{"googlemail.com", emailPresetGmail},
	{"mail.me.com", emailPresetIcloud},
	{"mail.yahoo.com", emailPresetYahoo},
	{"aol.com", emailPresetAOL},
	{"fastmail.com", emailPresetFastmail},
	{"messagingengine.com", emailPresetFastmail},
	{"zoho.com", emailPresetZoho},
	{"zoho.eu", emailPresetZohoEU},
	{"gmx.com", emailPresetGMXCom},
	{"gmx.net", emailPresetGMXNet},
	{"office365.com", emailPresetOutlook},
	{"outlook.com", emailPresetOutlook},
	{"privateemail.com", emailPresetPrivateEmail},
}

func emailHostMatches(host, suffix string) bool {
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}

func emailPresetForHost(host string) *emailPreset {
	normalized := strings.ToLower(host)
	for _, entry := range emailHostSuffixPresets {
		if emailHostMatches(normalized, entry.suffix) {
			preset := entry.preset
			return &preset
		}
	}
	return nil
}

func emailGoogleAccountURL(page, address string) string {
	target, err := url.Parse(page)
	if err != nil {
		return page
	}
	query := target.Query()
	query.Set("authuser", address)
	target.RawQuery = query.Encode()
	chooser, err := url.Parse("https://accounts.google.com/AccountChooser")
	if err != nil {
		return page
	}
	cq := chooser.Query()
	cq.Set("Email", address)
	cq.Set("continue", target.String())
	chooser.RawQuery = cq.Encode()
	if utf16Len(chooser.String()) <= 2000 {
		return chooser.String()
	}
	return page
}

func emailHelpURLFor(preset *emailPreset, address string) *string {
	if preset == nil || preset.helpURL == nil {
		return nil
	}
	if preset.providerID == emailPresetGmail.providerID {
		return emailStrPtr(emailGoogleAccountURL(*preset.helpURL, address))
	}
	return preset.helpURL
}

func emailDetectFromPreset(preset emailPreset, address string) emailDetectResult {
	imap := preset.imap
	smtp := preset.smtp
	return emailDetectResult{
		ProviderID: emailStrPtr(preset.providerID), Auth: preset.auth,
		Imap: &imap, Smtp: &smtp, HelpURL: emailHelpURLFor(&preset, address),
	}
}

func emailDetectFromServers(servers emailDetectedServers, address string) emailDetectResult {
	preset := emailPresetForHost(servers.imap.Host)
	result := emailDetectResult{Auth: "password", Imap: &servers.imap, Smtp: &servers.smtp}
	if preset != nil {
		result.ProviderID = emailStrPtr(preset.providerID)
		result.Auth = preset.auth
	}
	result.HelpURL = emailHelpURLFor(preset, address)
	return result
}

var emailNothingFound = emailDetectResult{Auth: "password"}

type emailDetectedServers struct {
	imap EmailServer
	smtp EmailServer
}

const (
	emailDetectTimeout       = 5 * time.Second
	emailAutoconfigBodyLimit = 64 * 1024
	emailAutoconfigRedirects = 3
)

func (d CrmEmailDeps) dnsResolver() crmEmailDNS {
	if d.DNS != nil {
		return d.DNS
	}
	return net.DefaultResolver
}

func (d CrmEmailDeps) detectHTTPClient() *http.Client {
	if d.HTTPClient != nil {
		clone := *d.HTTPClient
		if clone.CheckRedirect == nil {
			clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			}
		}
		return &clone
	}
	return &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// detectEmailSettings ports detectEmailSettings: preset ->
// autoconfigs -> MX -> SRV -> nothing found.
func (d CrmEmailDeps) detectEmailSettings(ctx context.Context, address string) emailDetectResult {
	address = strings.TrimSpace(address)
	domain := emailDomainOf(address)
	if preset := emailPresetForDomain(domain); preset != nil {
		return emailDetectFromPreset(*preset, address)
	}
	for _, rawURL := range emailAutoconfigURLs(domain, address) {
		if servers := d.fetchAutoconfig(ctx, rawURL, address); servers != nil {
			return emailDetectFromServers(*servers, address)
		}
	}
	if result := d.detectFromMX(ctx, domain, address); result != nil {
		return *result
	}
	if result := d.detectFromSRV(ctx, domain, address); result != nil {
		return *result
	}
	return emailNothingFound
}

func emailAutoconfigURLs(domain, address string) []string {
	return []string{
		fmt.Sprintf("https://autoconfig.%s/mail/config-v1.1.xml?emailaddress=%s",
			domain, url.QueryEscape(address)),
		fmt.Sprintf("https://%s/.well-known/autoconfig/mail/config-v1.1.xml", domain),
		"https://autoconfig.thunderbird.net/v1.1/" + domain,
	}
}

func (d CrmEmailDeps) detectFromMX(ctx context.Context, domain, address string) *emailDetectResult {
	lookupCtx, cancel := context.WithTimeout(ctx, emailDetectTimeout)
	defer cancel()
	records, err := d.dnsResolver().LookupMX(lookupCtx, domain)
	if err != nil || len(records) == 0 {
		return nil
	}
	sorted := append([]*net.MX{}, records...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Pref < sorted[j].Pref })
	host := strings.ToLower(strings.TrimSuffix(sorted[0].Host, "."))
	for _, entry := range emailMXPresets {
		if emailHostMatches(host, entry.suffix) {
			preset := entry.preset
			result := emailDetectFromPreset(preset, address)
			return &result
		}
	}
	base := emailBaseDomain(host)
	if base == domain {
		return nil
	}
	if servers := d.fetchAutoconfig(ctx,
		"https://autoconfig.thunderbird.net/v1.1/"+base, address); servers != nil {
		result := emailDetectFromServers(*servers, address)
		return &result
	}
	return nil
}

var emailMXPresets = []struct {
	suffix string
	preset emailPreset
}{
	{"google.com", emailPresetGmail},
	{"googlemail.com", emailPresetGmail},
	{"privateemail.com", emailPresetPrivateEmail},
	{"mail.protection.outlook.com", emailPresetOutlook},
	{"messagingengine.com", emailPresetFastmail},
	{"zoho.com", emailPresetZoho},
	{"zoho.eu", emailPresetZohoEU},
	{"icloud.com", emailPresetIcloud},
	{"yahoodns.net", emailPresetYahoo},
}

// emailBaseDomain mirrors baseDomain: the last 2 labels (3
// for a country-coded short SLD like example.co.uk).
func emailBaseDomain(host string) string {
	labels := strings.Split(strings.TrimSuffix(strings.ToLower(host), "."), ".")
	country := len(labels[len(labels)-1]) == 2
	size := 2
	if len(labels) >= 3 && country && len(labels[len(labels)-2]) <= 3 {
		size = 3
	}
	if size > len(labels) {
		size = len(labels)
	}
	return strings.Join(labels[len(labels)-size:], ".")
}

func (d CrmEmailDeps) detectFromSRV(ctx context.Context, domain, address string) *emailDetectResult {
	queries := []struct {
		service  string
		security string
	}{
		{"imaps", "tls"}, {"imap", "starttls"}, {"submissions", "tls"}, {"submission", "starttls"},
	}
	results := make([]*EmailServer, len(queries))
	var wg sync.WaitGroup
	for i, query := range queries {
		wg.Add(1)
		go func(i int, service, security string) {
			defer wg.Done()
			results[i] = d.srvServer(ctx, service, domain, security)
		}(i, query.service, query.security)
	}
	wg.Wait()
	incoming := results[0]
	if incoming == nil {
		incoming = results[1]
	}
	outgoing := results[2]
	if outgoing == nil {
		outgoing = results[3]
	}
	if incoming == nil || outgoing == nil {
		return nil
	}
	result := emailDetectFromServers(emailDetectedServers{imap: *incoming, smtp: *outgoing}, address)
	return &result
}

func (d CrmEmailDeps) srvServer(ctx context.Context, service, domain, security string) *EmailServer {
	lookupCtx, cancel := context.WithTimeout(ctx, emailDetectTimeout)
	defer cancel()
	_, records, err := d.dnsResolver().LookupSRV(lookupCtx, service, "tcp", domain)
	if err != nil || len(records) == 0 {
		return nil
	}
	first := records[0]
	if first.Target == "." || first.Target == "" {
		return nil
	}
	host := strings.ToLower(strings.TrimSuffix(first.Target, "."))
	server := EmailServer{Host: host, Port: int64(first.Port), Security: security}
	if !emailIsServer(server) {
		return nil
	}
	return &server
}

// fetchAutoconfig ports fetchAutoconfig: https-only GET,
// manual redirects (<=3), 64 KiB body cap, XML parse.
func (d CrmEmailDeps) fetchAutoconfig(ctx context.Context, rawURL, address string) *emailDetectedServers {
	client := d.detectHTTPClient()
	current := rawURL
	for step := 0; step <= emailAutoconfigRedirects; step++ {
		parsed, err := url.Parse(current)
		if err != nil || parsed.Scheme != "https" {
			return nil
		}
		reqCtx, cancel := context.WithTimeout(ctx, emailDetectTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, current, nil)
		if err != nil {
			cancel()
			return nil
		}
		req.Header.Set("Accept", "application/xml, text/xml")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			return nil
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location := resp.Header.Get("Location")
			resp.Body.Close()
			cancel()
			if location == "" {
				return nil
			}
			next, err := parsed.Parse(location)
			if err != nil {
				return nil
			}
			current = next.String()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			cancel()
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, emailAutoconfigBodyLimit+1))
		resp.Body.Close()
		cancel()
		if err != nil || len(body) > emailAutoconfigBodyLimit {
			return nil
		}
		return emailParseAutoconfig(string(body), address)
	}
	return nil
}

func emailAutoconfigSecurity(socketType string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(socketType)) {
	case "SSL", "TLS":
		return "tls", true
	case "STARTTLS":
		return "starttls", true
	}
	return "", false
}

func emailAutoconfigElementText(block, name string) string {
	pattern := regexp.MustCompile(`(?is)<` + regexp.QuoteMeta(name) + `\b[^>]*>(.*?)</` + regexp.QuoteMeta(name) + `\s*>`)
	match := pattern.FindStringSubmatch(block)
	if match == nil {
		return ""
	}
	return strings.TrimSpace(emailDecodeEntities(match[1]))
}

func emailAutoconfigFillPlaceholders(value, address string) string {
	separator := strings.LastIndex(address, "@")
	local := address
	domain := ""
	if separator >= 0 {
		local = address[:separator]
		domain = address[separator+1:]
	}
	value = strings.ReplaceAll(value, "%EMAILADDRESS%", address)
	value = strings.ReplaceAll(value, "%EMAILLOCALPART%", local)
	value = strings.ReplaceAll(value, "%EMAILDOMAIN%", domain)
	return value
}

func emailAutoconfigFirstServer(xml, element, typ, address string) *EmailServer {
	pattern := regexp.MustCompile(`(?is)<` + regexp.QuoteMeta(element) + `\b([^>]*)>(.*?)</` + regexp.QuoteMeta(element) + `\s*>`)
	typePattern := regexp.MustCompile(`(?i)\btype\s*=\s*["']([^"']*)["']`)
	for _, match := range pattern.FindAllStringSubmatch(xml, -1) {
		attributes := match[1]
		typeMatch := typePattern.FindStringSubmatch(attributes)
		if typeMatch == nil || !strings.EqualFold(typeMatch[1], typ) {
			continue
		}
		block := match[2]
		security, ok := emailAutoconfigSecurity(emailAutoconfigElementText(block, "socketType"))
		if !ok {
			continue
		}
		host := strings.ToLower(emailAutoconfigFillPlaceholders(
			emailAutoconfigElementText(block, "hostname"), address))
		port, err := strconv.ParseInt(emailAutoconfigElementText(block, "port"), 10, 64)
		if err != nil {
			continue
		}
		server := EmailServer{Host: host, Port: port, Security: security}
		if emailIsServer(server) {
			return &server
		}
	}
	return nil
}

func emailParseAutoconfig(xml, address string) *emailDetectedServers {
	imap := emailAutoconfigFirstServer(xml, "incomingServer", "imap", address)
	smtp := emailAutoconfigFirstServer(xml, "outgoingServer", "smtp", address)
	if imap == nil || smtp == nil {
		return nil
	}
	return &emailDetectedServers{imap: *imap, smtp: *smtp}
}

var emailNamedEntities = map[string]string{
	"amp": "&", "lt": "<", "gt": ">", "quot": "\"", "apos": "'",
	"nbsp": " ", "ndash": "–", "mdash": "—", "hellip": "…",
	"rsquo": "’", "lsquo": "‘", "rdquo": "”", "ldquo": "“",
	"copy": "©", "reg": "®", "trade": "™", "euro": "€",
	"bull": "•", "middot": "·", "zwnj": "", "zwj": "",
}

var emailEntityPattern = regexp.MustCompile(`(?i)&(#x[0-9a-f]+|#\d+|[a-z][a-z0-9]*);`)

// emailDecodeEntities ports decodeEntities (email-text.ts).
func emailDecodeEntities(text string) string {
	return emailEntityPattern.ReplaceAllStringFunc(text, func(entity string) string {
		body := entity[1 : len(entity)-1]
		lower := strings.ToLower(body)
		if strings.HasPrefix(lower, "#x") {
			value, err := strconv.ParseInt(body[2:], 16, 32)
			if err != nil {
				return ""
			}
			return emailCodePointText(value)
		}
		if strings.HasPrefix(body, "#") {
			value, err := strconv.ParseInt(body[1:], 10, 32)
			if err != nil {
				return ""
			}
			return emailCodePointText(value)
		}
		if decoded, ok := emailNamedEntities[lower]; ok {
			return decoded
		}
		return entity
	})
}

func emailCodePointText(value int64) string {
	if value <= 0 || value > 0x10FFFF {
		return ""
	}
	return string(rune(value))
}
