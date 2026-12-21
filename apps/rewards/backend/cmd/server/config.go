// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package main

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/dbconn"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/httpsec"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/middleware"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
)

// upstreamConfig is one upstream service: its base URL and the OAuth2
// client-credentials app it authenticates with.
type upstreamConfig struct {
	BaseURL      string
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
}

// EvidenceConfig is the evidence storage setting (backend-spec §4.4). It is a
// plain copy of the environment; the evidence package maps it to its own Config.
// AccountURL empty means uploads are off. RetentionDays is how many days after a
// claim is approved, rejected or withdrawn the evidence_retention job deletes its
// files (REWARDS_EVIDENCE_RETENTION_DAYS).
type EvidenceConfig struct {
	AccountURL     string
	Container      string
	TenantID       string
	ClientID       string
	ClientSecret   string
	AccountKey     string
	MaxUploadBytes int64
	OrphanTTL      time.Duration
	RetentionDays  int
}

// The bounds of REWARDS_EVIDENCE_RETENTION_DAYS. There is no "off": the files of an approved, rejected or withdrawn
// claim are always deleted in the end, at the latest ten years after the claim reached that state.
const (
	defaultRetentionDays = 30
	minRetentionDays     = 1
	maxRetentionDays     = 3650
)

// The values of REWARDS_ENVIRONMENT, the deployment a process runs as. Nothing else ties a component to its
// environment, so a Stage component given a production value would pay real coins and email real employees; the
// marker lets startup refuse the settings that are wrong for the environment it names (environmentRules). Every
// environment but production also refuses an upstream on a host of REWARDS_PRODUCTION_HOSTS.
const (
	envLocal      = "local"      // a developer's machine, against the fakes (cmd/fakes): no email rule
	envDev        = "dev"        // email needs the debug redirect
	envStage      = "stage"      // the same rules as dev
	envProduction = "production" // the debug redirect is refused, and REWARDS_PRODUCTION_HOSTS is ignored
)

// environments is every value REWARDS_ENVIRONMENT takes, in the order its error names them.
var environments = []string{envLocal, envDev, envStage, envProduction}

// Config is every setting the service reads. All of it comes from env vars.
type Config struct {
	// Environment is REWARDS_ENVIRONMENT: local, dev, stage or production. loadConfig refuses any other value.
	Environment string
	// ProductionHosts is REWARDS_PRODUCTION_HOSTS, lower-cased and without repeats: the host names of production's
	// upstreams, which no upstream may point at outside production. It is nil in production, which ignores the
	// setting, and when the setting is unset (startup warns then, warnNoProductionHosts).
	ProductionHosts []string

	Port string
	// ListenHost is the address the server listens on: every interface (""), or only 127.0.0.1 when tokens are
	// decoded without a signature check (AUTH_TOKEN_VALIDATOR_ENABLED=false), so a hand-made token works only on
	// this machine (security review TM-6).
	ListenHost         string
	ReadTimeout        time.Duration
	WriteTimeout       time.Duration
	UpstreamTimeout    time.Duration
	CORSAllowedOrigins []string
	JobsEnabled        bool

	JWKSEndpoint string
	Auth         middleware.AuthConfig
	Access       handler.AccessConfig

	DatabaseDSN    string
	DBMaxOpenConns int
	// DB is what the DSN says about where the database is and how it is reached, for the startup log.
	DB dbSettings

	OAuth2TokenURL     string
	TransactionService upstreamConfig
	HR                 upstreamConfig
	HRCacheTTL         time.Duration // one employee's status and lead
	HRDirectoryTTL     time.Duration // the active-employee list behind the organizer search

	// TreasuryWallet is the address of the wallet Rewards pays from (REWARDS_TREASURY_WALLET_ADDRESS). Payments go out
	// only while transaction-service reports this very wallet as Rewards' own. TreasuryLowBalance is the number of
	// coins under which People Operations is told the treasury is low; 0 turns the warning off.
	TreasuryWallet     string
	TreasuryLowBalance int

	// LaunchDate is the earliest date a claim may name, as UTC midnight.
	LaunchDate time.Time
	// ClaimWindowDays is how many days back a claim may name; 0 means no limit.
	ClaimWindowDays int
	// MaxWaitingClaims is how many claims one person may have WAITING at once (REWARDS_MAX_WAITING_CLAIMS, at least
	// 1): a send past it is refused with 409 waiting_limit_reached. Every waiting claim emails the approver it names,
	// so without a cap one person could fill an approver's inbox (security review).
	MaxWaitingClaims int
	// ReadsPerMinute is how many reads one user may make a minute on this replica (REWARDS_READS_PER_MINUTE, at least
	// 1): the size of the reads bucket every GET shares but the organizer search (routeTable). Over it, 429
	// rate_limited. GET /wallets calls transaction-service on every request, so the reads had to have a limit
	// (security review).
	ReadsPerMinute int

	Evidence EvidenceConfig

	// Email is the email-service app; an empty BaseURL means email is not configured, and then nothing is queued
	// (plan's call 21). EmailFromAddress is the one From address; EmailDebug, when set, replaces every recipient.
	Email            upstreamConfig
	EmailFromAddress string
	EmailDebug       []string
	// WebURL is One WSO2's address, the base of the links in emails (REWARDS_WEB_URL).
	WebURL string
	// PeopleOpsEmail is People Operations' mailing list: it gets the claims routed to People Operations, the daily
	// digest of failing payments and the catalog-change notices (a new activity, or an edit of an activity's coins,
	// yearly limit, hackathon switch or approver: an independent check on the Catalog Managers, from a security
	// review), and is the reply-to and the contact line of every email. HouseApproverEmails has one address per
	// House. Both are lower-cased; "" and a missing House mean no address.
	PeopleOpsEmail      string
	HouseApproverEmails map[int]string
}

// containerNameRe is Azure's container naming rule, without the length.
var containerNameRe = regexp.MustCompile(`^[a-z0-9](?:-?[a-z0-9])*$`)

// evidenceStorage checks the evidence settings. Nothing here calls Azure: a
// Blob outage or a missing role must never stop the service from starting.
func (e *envReader) evidenceStorage(ev *EvidenceConfig) {
	if n := len(ev.Container); n < 3 || n > 63 || !containerNameRe.MatchString(ev.Container) {
		e.errs = append(e.errs, fmt.Errorf("EVIDENCE_CONTAINER must be 3 to 63 lower-case letters, digits and single hyphens, got %q", ev.Container))
	}
	if ev.AccountURL == "" {
		return
	}
	ev.AccountURL = strings.TrimRight(ev.AccountURL, "/")
	e.secureURL("EVIDENCE_ACCOUNT_URL", ev.AccountURL)
	u, err := url.Parse(ev.AccountURL)
	if err != nil {
		return // secureURL has reported it
	}
	loopback := httpsec.IsLoopbackURL(ev.AccountURL)
	switch {
	case u.RawQuery != "" || u.Fragment != "":
		e.errs = append(e.errs, errors.New("EVIDENCE_ACCOUNT_URL must not carry a query"))
	case u.Path != "" && !loopback:
		e.errs = append(e.errs, errors.New("EVIDENCE_ACCOUNT_URL takes no path; a path is only for the local emulator"))
	}
	if ev.AccountKey != "" && !loopback {
		e.errs = append(e.errs, errors.New("EVIDENCE_ACCOUNT_KEY is only for the local emulator on a loopback EVIDENCE_ACCOUNT_URL"))
	}
	if u.Scheme == "http" && ev.AccountKey == "" {
		e.errs = append(e.errs, errors.New("EVIDENCE_ACCOUNT_KEY is required with an http EVIDENCE_ACCOUNT_URL: Entra sign-in needs https"))
	}
	if ev.ClientSecret != "" && (ev.TenantID == "" || ev.ClientID == "") {
		e.errs = append(e.errs, errors.New("AZURE_CLIENT_SECRET needs AZURE_TENANT_ID and AZURE_CLIENT_ID"))
	}
}

// sqlMode is the strict mode every connection runs with.
const sqlMode = "'STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION,ONLY_FULL_GROUP_BY'"

// envReader collects every problem, so one failed start names all of them.
type envReader struct {
	get  func(string) string
	errs []error
}

func (e *envReader) str(name string) string { return strings.TrimSpace(e.get(name)) }

func (e *envReader) or(name, def string) string {
	if v := e.str(name); v != "" {
		return v
	}
	return def
}

func (e *envReader) must(name string) string {
	v := e.str(name)
	if v == "" {
		e.errs = append(e.errs, fmt.Errorf("%s is required", name))
	}
	return v
}

func (e *envReader) duration(name string, def time.Duration) time.Duration {
	v := e.str(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		e.errs = append(e.errs, fmt.Errorf("%s must be a positive Go duration such as 45s, got %q", name, v))
		return def
	}
	return d
}

func (e *envReader) count(name string, def, min int) int {
	v := e.str(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min {
		e.errs = append(e.errs, fmt.Errorf("%s must be a whole number of at least %d, got %q", name, min, v))
		return def
	}
	return n
}

// countBetween reads a whole number from lo to hi, def when unset. Anything else is named, with the range.
func (e *envReader) countBetween(name string, def, lo, hi int) int {
	v := e.str(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		e.errs = append(e.errs, fmt.Errorf("%s must be a whole number from %d to %d, got %q", name, lo, hi, v))
		return def
	}
	return n
}

func (e *envReader) boolOn(name string) bool {
	switch strings.ToLower(e.str(name)) {
	case "", "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	default:
		e.errs = append(e.errs, fmt.Errorf("%s must be true or false, got %q", name, e.str(name)))
		return true
	}
}

// date reads a required YYYY-MM-DD value as UTC midnight.
func (e *envReader) date(name string) time.Time {
	v := e.must(name)
	if v == "" {
		return time.Time{}
	}
	d, err := time.Parse(time.DateOnly, v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s must be a date as YYYY-MM-DD, got %q", name, v))
		return time.Time{}
	}
	return d
}

func (e *envReader) port(name, def string) string {
	v := e.or(name, def)
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		e.errs = append(e.errs, fmt.Errorf("%s must be a port number, got %q", name, v))
	}
	return v
}

func (e *envReader) secureURL(name, value string) {
	if value == "" {
		return
	}
	if err := httpsec.RequireSecureURL(value); err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", name, err))
	}
}

// splitComma splits on commas, trims, and drops empty items.
func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// houseID reads a House id: a whole number of at least 1. Atoi would accept a sign, so the text must also be all
// digits; Atoi still catches an overflow.
func houseID(text string) (int, bool) {
	id, err := strconv.Atoi(text)
	if text == "" || strings.Trim(text, "0123456789") != "" || err != nil || id < 1 {
		return 0, false
	}
	return id, true
}

// parseHouseGroups reads REWARDS_HOUSE_APPROVER_GROUPS: comma-separated houseId:group pairs, where the House id is
// a whole number of at least 1 and a House id may repeat to give that House several groups. Empty items are
// skipped, and an unset variable is an empty map. The error names the variable and the first bad pair.
func parseHouseGroups(raw string) (map[int][]string, error) {
	const name = "REWARDS_HOUSE_APPROVER_GROUPS"
	out := map[int][]string{}
	for _, pair := range splitComma(raw) {
		idText, group, found := strings.Cut(pair, ":")
		idText, group = strings.TrimSpace(idText), strings.TrimSpace(group)
		id, ok := houseID(idText)
		if !found || group == "" || !ok {
			return nil, fmt.Errorf("%s must be comma-separated houseId:group pairs with a House id of 1 or more, got %q", name, pair)
		}
		if !slices.Contains(out[id], group) {
			out[id] = append(out[id], group)
		}
	}
	return out, nil
}

// mailAddress trims and lower-cases an email address and reports whether the outbox takes it
// (repository.UsableAddress, the rule enqueue skips by): a setting it accepts is never skipped on every event.
// Mail goes out in lower case only (the stored column compares byte for byte and refuses a capital).
func mailAddress(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	return s, repository.UsableAddress(s)
}

// parseHouseEmails reads REWARDS_HOUSE_APPROVER_EMAILS: comma-separated houseId:address pairs, one address per
// House (a House named twice is an error, even with the same address), the House id a whole number of at least 1
// and an address the outbox takes (repository.UsableAddress). Addresses are lower-cased. Empty items are skipped,
// and an unset variable is an empty map. An error names the variable and the pair's position or the House, never
// the address: it is logged at startup.
func parseHouseEmails(raw string) (map[int]string, error) {
	const name = "REWARDS_HOUSE_APPROVER_EMAILS"
	out := map[int]string{}
	for i, pair := range splitComma(raw) {
		idText, addrText, found := strings.Cut(pair, ":")
		id, idOK := houseID(strings.TrimSpace(idText))
		addr, addrOK := mailAddress(addrText)
		if !found || !idOK || !addrOK {
			return nil, fmt.Errorf("%s must be comma-separated houseId:address pairs, each with a House id of 1 or more and one plain ASCII email address; pair %d is not", name, i+1)
		}
		if _, taken := out[id]; taken {
			return nil, fmt.Errorf("%s gives House %d more than one address", name, id)
		}
		out[id] = addr
	}
	return out, nil
}

// optionalAddress checks an email address setting that may be unset (REWARDS_PEOPLE_OPS_EMAIL) and returns it
// lower-cased. An error does not echo the value.
func (e *envReader) optionalAddress(name, value string) string {
	if value == "" {
		return ""
	}
	addr, ok := mailAddress(value)
	if !ok {
		e.errs = append(e.errs, badAddress(name))
	}
	return addr
}

// badAddress is the error for a setting that is not one address the outbox takes. It names the variable and never
// echoes the value, which is logged at startup.
func badAddress(name string) error {
	return fmt.Errorf("%s must be one plain ASCII email address, with no space, list, bracket, quote or colon characters", name)
}

// addressList checks a comma-separated list of email addresses (EMAIL_DEBUG_RECIPIENTS) and returns them
// lower-cased, empty items dropped. Each goes through the same rule as the other recipient settings, so a debug
// address the mail service would refuse stops startup instead of losing every email in a debug run. A value that is
// set but holds no address at all (",", " , ") also stops startup: it would turn the redirect off silently, and
// every email would go to its real recipients (security review TM-12). The error names the variable and the item's
// position, never the address.
func (e *envReader) addressList(name, value string) []string {
	if strings.TrimSpace(value) != "" && len(splitComma(value)) == 0 {
		e.errs = append(e.errs, fmt.Errorf("%s is set but holds no address; unset it to send to the real recipients", name))
		return nil
	}
	var out []string
	for i, item := range splitComma(value) {
		addr, ok := mailAddress(item)
		if !ok {
			e.errs = append(e.errs, fmt.Errorf("%s must be comma-separated plain ASCII email addresses, one each; item %d is not", name, i+1))
			continue
		}
		out = append(out, addr)
	}
	return out
}

// loadConfig reads and checks every setting. The error names each variable
// that is missing or malformed.
func loadConfig(get func(string) string) (*Config, error) {
	e := &envReader{get: get}
	c := &Config{
		Environment:        e.environment(),
		Port:               e.port("PORT", "8080"),
		ReadTimeout:        e.duration("REST_READ_TIMEOUT", 60*time.Second),
		WriteTimeout:       e.duration("REST_WRITE_TIMEOUT", 60*time.Second),
		UpstreamTimeout:    e.duration("UPSTREAM_TIMEOUT", 25*time.Second),
		CORSAllowedOrigins: splitComma(e.str("CORS_ALLOWED_ORIGINS")),
		JobsEnabled:        e.boolOn("JOBS_ENABLED"),
		JWKSEndpoint:       e.must("AUTH_JWKS_ENDPOINT"),
	}
	e.secureURL("AUTH_JWKS_ENDPOINT", c.JWKSEndpoint)
	c.Auth = middleware.AuthConfig{
		Issuer:           e.must("AUTH_ISSUER"),
		Audiences:        splitComma(e.must("AUTH_AUDIENCE")),
		ClockSkew:        30 * time.Second,
		ValidatorEnabled: e.boolOn("AUTH_TOKEN_VALIDATOR_ENABLED"),
	}
	c.Access = handler.AccessConfig{
		AllowedDomains:       splitComma(e.or("AUTH_ALLOWED_EMAIL_DOMAINS", "wso2.com")),
		PeopleOpsGroups:      splitComma(e.str("AUTH_PEOPLE_OPS_GROUPS")),
		CatalogManagerGroups: splitComma(e.str("AUTH_CATALOG_MANAGER_GROUPS")),
	}
	houseGroups, err := parseHouseGroups(e.str("REWARDS_HOUSE_APPROVER_GROUPS"))
	if err != nil {
		e.errs = append(e.errs, err)
	}
	c.Access.HouseGroups = houseGroups
	houseEmails, err := parseHouseEmails(e.str("REWARDS_HOUSE_APPROVER_EMAILS"))
	if err != nil {
		e.errs = append(e.errs, err)
	}
	c.HouseApproverEmails = houseEmails
	c.PeopleOpsEmail = e.optionalAddress("REWARDS_PEOPLE_OPS_EMAIL", e.str("REWARDS_PEOPLE_OPS_EMAIL"))

	c.DatabaseDSN, c.DB = databaseDSN(e)
	c.DBMaxOpenConns = e.count("DB_MAX_OPEN_CONNS", 10, 1)

	clientID := e.must("OAUTH2_CLIENT_ID")
	secret := e.must("OAUTH2_CLIENT_SECRET")
	c.OAuth2TokenURL = e.must("OAUTH2_TOKEN_URL")
	e.secureURL("OAUTH2_TOKEN_URL", c.OAuth2TokenURL)
	shared := func(base, scopes string) upstreamConfig {
		return upstreamConfig{BaseURL: base, TokenURL: c.OAuth2TokenURL, ClientID: clientID, ClientSecret: secret, Scopes: splitComma(scopes)}
	}
	c.TransactionService = shared(e.must("TRANSACTION_SERVICE_BASE_URL"), e.str("TRANSACTION_SERVICE_SCOPES"))
	e.secureURL("TRANSACTION_SERVICE_BASE_URL", c.TransactionService.BaseURL)
	c.HR = shared(e.must("HR_ENTITY_BASE_URL"), e.str("HR_ENTITY_SCOPES"))
	e.secureURL("HR_ENTITY_BASE_URL", c.HR.BaseURL)
	if v := e.str("HR_ENTITY_TOKEN_URL"); v != "" {
		c.HR.TokenURL = v
		e.secureURL("HR_ENTITY_TOKEN_URL", v)
	}
	if v := e.str("HR_ENTITY_CLIENT_ID"); v != "" {
		c.HR.ClientID = v
		c.HR.ClientSecret = e.must("HR_ENTITY_CLIENT_SECRET")
	}
	c.HRCacheTTL = e.duration("HR_CACHE_TTL", time.Hour)
	c.HRDirectoryTTL = e.duration("HR_DIRECTORY_TTL", 24*time.Hour)

	c.TreasuryWallet = e.must("REWARDS_TREASURY_WALLET_ADDRESS")
	c.TreasuryLowBalance = e.count("REWARDS_TREASURY_LOW_BALANCE", 1000, 0)

	c.LaunchDate = e.date("REWARDS_LAUNCH_DATE")
	c.ClaimWindowDays = e.count("REWARDS_CLAIM_WINDOW_DAYS", 0, 0)
	c.MaxWaitingClaims = e.count("REWARDS_MAX_WAITING_CLAIMS", 20, 1)
	c.ReadsPerMinute = e.count("REWARDS_READS_PER_MINUTE", 120, 1)

	c.Evidence = EvidenceConfig{
		AccountURL:     e.str("EVIDENCE_ACCOUNT_URL"),
		Container:      e.or("EVIDENCE_CONTAINER", "rewards-evidence"),
		TenantID:       e.str("AZURE_TENANT_ID"),
		ClientID:       e.str("AZURE_CLIENT_ID"),
		ClientSecret:   e.str("AZURE_CLIENT_SECRET"),
		AccountKey:     e.str("EVIDENCE_ACCOUNT_KEY"),
		MaxUploadBytes: int64(e.count("EVIDENCE_MAX_UPLOAD_BYTES", 5<<20, 1)),
		OrphanTTL:      e.duration("EVIDENCE_ORPHAN_TTL", 24*time.Hour),
		RetentionDays:  e.countBetween("REWARDS_EVIDENCE_RETENTION_DAYS", defaultRetentionDays, minRetentionDays, maxRetentionDays),
	}
	e.evidenceStorage(&c.Evidence)

	// Email is optional: without EMAIL_BASE_URL nothing is queued or sent. With it, the From address and the
	// base of the links are required.
	c.Email = shared(e.str("EMAIL_BASE_URL"), e.str("EMAIL_SCOPES"))
	e.secureURL("EMAIL_BASE_URL", c.Email.BaseURL)
	if c.Email.BaseURL != "" {
		// The From address is kept as written (the email service matches its pre-approved sender); it only has to
		// pass the rule of every other address.
		c.EmailFromAddress = e.must("EMAIL_FROM_ADDRESS")
		if _, ok := mailAddress(c.EmailFromAddress); c.EmailFromAddress != "" && !ok {
			e.errs = append(e.errs, badAddress("EMAIL_FROM_ADDRESS"))
		}
		c.WebURL = e.must("REWARDS_WEB_URL")
	} else {
		c.WebURL = e.str("REWARDS_WEB_URL")
	}
	e.secureURL("REWARDS_WEB_URL", c.WebURL)
	if strings.ContainsAny(c.WebURL, "?#") {
		// A link is this base plus a path, so a query or a fragment would swallow the path.
		e.errs = append(e.errs, errors.New("REWARDS_WEB_URL must not carry a query or a fragment"))
	}
	c.EmailDebug = e.addressList("EMAIL_DEBUG_RECIPIENTS", e.str("EMAIL_DEBUG_RECIPIENTS"))

	// Decode-only tokens are for local runs: the server listens on 127.0.0.1 only, and every upstream and the
	// evidence storage must be loopback. The database may be elsewhere (a run that debugs against Stage data), over
	// TLS as any remote database is (databaseDSN): startup warns then (warnDecodeOnly).
	if !c.Auth.ValidatorEnabled {
		c.ListenHost = "127.0.0.1"
		upstreams := upstreamURLs(c)
		for _, name := range slices.Sorted(maps.Keys(upstreams)) {
			if u := upstreams[name]; u != "" && !httpsec.IsLoopbackURL(u) {
				e.errs = append(e.errs, fmt.Errorf("AUTH_TOKEN_VALIDATOR_ENABLED=false is allowed only when every upstream and the evidence storage are loopback; %s is not", name))
			}
		}
	}
	e.environmentRules(c)
	if len(e.errs) > 0 {
		return nil, errors.Join(e.errs...)
	}
	return c, nil
}

// environment reads REWARDS_ENVIRONMENT. It is required, and it is one of the four names exactly as written in
// environments (lower case: "Production" is refused, as a typo that reads as production must not run as anything
// else). A missing or unknown value is an error that names the values allowed, and returns "", which turns off the
// rules that depend on the environment: the one error is enough.
func (e *envReader) environment() string {
	allowed := strings.Join(environments, ", ")
	v := e.str("REWARDS_ENVIRONMENT")
	switch {
	case slices.Contains(environments, v):
		return v
	case v == "":
		e.errs = append(e.errs, fmt.Errorf("REWARDS_ENVIRONMENT is required: one of %s", allowed))
	default:
		e.errs = append(e.errs, fmt.Errorf("REWARDS_ENVIRONMENT must be one of %s, in lower case, got %q", allowed, v))
	}
	return ""
}

// upstreamURLs is every upstream the service calls, by the variable that sets it: transaction-service, HR Entity,
// the token endpoints, the email service and the evidence storage ("" when unset). HR_ENTITY_TOKEN_URL is listed only
// when it is set apart from OAUTH2_TOKEN_URL: by default it is the same URL, which is checked once, under the
// variable that was set. Two checks read it: the loopback rule of decode-only tokens and the production-host check
// (environmentRules), so a new upstream goes here and both cover it.
func upstreamURLs(c *Config) map[string]string {
	urls := map[string]string{
		"TRANSACTION_SERVICE_BASE_URL": c.TransactionService.BaseURL,
		"HR_ENTITY_BASE_URL":           c.HR.BaseURL,
		"OAUTH2_TOKEN_URL":             c.OAuth2TokenURL,
		"EMAIL_BASE_URL":               c.Email.BaseURL,
		"EVIDENCE_ACCOUNT_URL":         c.Evidence.AccountURL,
	}
	if c.HR.TokenURL != c.OAuth2TokenURL {
		urls["HR_ENTITY_TOKEN_URL"] = c.HR.TokenURL
	}
	return urls
}

// environmentRules applies what REWARDS_ENVIRONMENT enforces, once every other setting is read (the security review
// that found nothing tied a deployment to its environment):
//
//   - dev and stage: with email configured (EMAIL_BASE_URL), EMAIL_DEBUG_RECIPIENTS is required. Without it a test
//     system emails the real employees and mailing lists. The error says how to fix it either way.
//   - production: EMAIL_DEBUG_RECIPIENTS is refused, set with or without email: it would send every real employee's
//     email to the debug addresses instead. With email configured, REWARDS_PEOPLE_OPS_EMAIL is required: without it
//     no email reaches People Operations and emails name no contact (elsewhere startup only warns,
//     warnMissingRecipients). A set but malformed address is reported once, by optionalAddress.
//   - local: neither email rule. A local run talks to the fakes (cmd/fakes), which send nothing.
//   - every environment but local: AUTH_TOKEN_VALIDATOR_ENABLED=false is refused. Unchecked tokens are for a
//     developer's machine; elsewhere the loopback rule alone would let the service start where nothing reaches it,
//     an outage with no clear cause, and this names the actual mistake.
//   - every environment but production: when REWARDS_PRODUCTION_HOSTS is set, an upstream on a listed host stops
//     startup (upstreamURLs, the hosts compared without the port, case-insensitively and exactly; the error names
//     the variable, never the URL), and so does a database on one. Unset, startup warns (warnNoProductionHosts).
//     Production ignores the setting, and a malformed value there does not stop it.
//
// The debug list is read as set: a blank value is unset, as addressList reads it, and a value addressList refused
// is still set, so it is reported once, by addressList, and not also as missing. An unknown environment applies no
// rule: environment has reported it.
func (e *envReader) environmentRules(c *Config) {
	if c.Environment != "" && c.Environment != envLocal && !c.Auth.ValidatorEnabled {
		e.errs = append(e.errs, fmt.Errorf("REWARDS_ENVIRONMENT=%s requires AUTH_TOKEN_VALIDATOR_ENABLED=true: "+
			"decoding tokens without a signature check is for local runs only", c.Environment))
	}
	debugSet := e.str("EMAIL_DEBUG_RECIPIENTS") != ""
	switch c.Environment {
	case envLocal:
	case envDev, envStage:
		if c.Email.BaseURL != "" && !debugSet {
			e.errs = append(e.errs, fmt.Errorf("REWARDS_ENVIRONMENT=%s sends email (EMAIL_BASE_URL is set) but EMAIL_DEBUG_RECIPIENTS is not: "+
				"set EMAIL_DEBUG_RECIPIENTS to the testers' addresses, or unset EMAIL_BASE_URL to turn email off", c.Environment))
		}
	case envProduction:
		if debugSet {
			e.errs = append(e.errs, errors.New("REWARDS_ENVIRONMENT=production refuses EMAIL_DEBUG_RECIPIENTS: "+
				"it would send every employee's email to the debug addresses; unset it"))
		}
		if c.Email.BaseURL != "" && e.str("REWARDS_PEOPLE_OPS_EMAIL") == "" {
			e.errs = append(e.errs, errors.New("REWARDS_ENVIRONMENT=production sends email (EMAIL_BASE_URL is set) but REWARDS_PEOPLE_OPS_EMAIL is not: "+
				"set it to People Operations' mailing list, or no email reaches People Operations and emails name no contact"))
		}
		return
	default:
		return
	}
	c.ProductionHosts = e.hostList("REWARDS_PRODUCTION_HOSTS", e.str("REWARDS_PRODUCTION_HOSTS"))
	upstreams := upstreamURLs(c)
	for _, name := range slices.Sorted(maps.Keys(upstreams)) {
		u, err := url.Parse(upstreams[name])
		if upstreams[name] == "" || err != nil {
			continue // unset, or secureURL has reported it
		}
		if slices.Contains(c.ProductionHosts, strings.ToLower(u.Hostname())) {
			e.errs = append(e.errs, productionHostHit(c.Environment, name))
		}
	}
	// The database is checked the same way, by the host databaseDSN parsed (DB_HOST, or DATABASE_URL's address; none
	// for a Unix socket), and named by its variable, never by the DSN, which holds the password: a component that is
	// not production on the production database is the worst case the marker exists for. It is not in upstreamURLs,
	// so the decode-only loopback rule leaves it out: a local run may use a Stage database (warnDecodeOnly).
	if c.DB.Host != "" && slices.Contains(c.ProductionHosts, strings.ToLower(c.DB.Host)) {
		e.errs = append(e.errs, productionHostHit(c.Environment, c.DB.Setting))
	}
}

// productionHostHit is the error for a setting that points at a host of REWARDS_PRODUCTION_HOSTS. It names the
// variable and never its value: a URL or a DSN can carry more than the host.
func productionHostHit(environment, name string) error {
	return fmt.Errorf("REWARDS_ENVIRONMENT=%s, but %s points at a production host (one listed in REWARDS_PRODUCTION_HOSTS)", environment, name)
}

// hostNameRe is a host name as REWARDS_PRODUCTION_HOSTS takes it, lower-cased: dot-separated labels of letters,
// digits, hyphens and underscores, with no empty label, so a scheme, a port, a path, a user or a trailing dot is refused.
var hostNameRe = regexp.MustCompile(`^[a-z0-9_-]+(?:\.[a-z0-9_-]+)*$`)

// hostList reads a comma-separated list of host names (REWARDS_PRODUCTION_HOSTS) and returns them lower-cased, in
// order, without repeats, empty items dropped. An IP address is taken too, an IPv6 one without brackets, as
// url.URL.Hostname gives it. Each is compared with an upstream's host exactly, so anything a host name cannot hold
// is refused, naming the variable and the item's position. A value that is set but holds no host (",") stops startup
// too: it would turn the check off silently.
func (e *envReader) hostList(name, value string) []string {
	if strings.TrimSpace(value) != "" && len(splitComma(value)) == 0 {
		e.errs = append(e.errs, fmt.Errorf("%s is set but holds no host; unset it, or list production's upstream hosts", name))
		return nil
	}
	var out []string
	for i, item := range splitComma(value) {
		host := strings.ToLower(item)
		if _, err := netip.ParseAddr(host); err != nil && !hostNameRe.MatchString(host) {
			e.errs = append(e.errs, fmt.Errorf("%s must be comma-separated host names, with no scheme, port or path; item %d is not", name, i+1))
			continue
		}
		if !slices.Contains(out, host) {
			out = append(out, host)
		}
	}
	return out
}

// warnMissingRecipients says at startup what the recipient settings leave without a mailbox: People Operations
// with no address (which also turns off the catalog-change notices, the security review's check on Catalog Managers), and each House that has an approver group but no address (its claims then go to the People
// Operations address, and to nobody when that is unset too). It also names each House that has an address but no
// approver group: People Operations decides that House's claims, so the address is never used. It says nothing
// while email is off: nothing is queued then, and newEmail has said so once. None of it stops startup.
func warnMissingRecipients(cfg *Config) {
	if cfg.Email.BaseURL == "" {
		return
	}
	if cfg.PeopleOpsEmail == "" {
		slog.Warn("REWARDS_PEOPLE_OPS_EMAIL is not set: no email reaches People Operations, so catalog-change notices are off, and emails name no contact")
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.Access.HouseGroups)) {
		if cfg.HouseApproverEmails[id] != "" {
			continue
		}
		if cfg.PeopleOpsEmail == "" {
			slog.Warn("a House has an approver group but no address in REWARDS_HOUSE_APPROVER_EMAILS, and REWARDS_PEOPLE_OPS_EMAIL is not set either: nobody is emailed about its claims", "houseId", id)
		} else {
			slog.Warn("a House has an approver group but no address in REWARDS_HOUSE_APPROVER_EMAILS: its claims go to the People Operations address", "houseId", id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.HouseApproverEmails)) {
		if _, grouped := cfg.Access.HouseGroups[id]; !grouped {
			slog.Warn("REWARDS_HOUSE_APPROVER_EMAILS has an address for a House with no approver group in REWARDS_HOUSE_APPROVER_GROUPS: it is never used", "houseId", id)
		}
	}
}

// dbSettings is what the startup log says about the database: its host and name, whether that is this machine, the TLS
// mode ("off", "on", or "custom-ca" with DB_CA_CERT), and whether DB_TLS=false cleared a tls= that DATABASE_URL
// asked for. Setting is the variable the host came from, DATABASE_URL or DB_HOST, which the production-host check
// (environmentRules) and the DB_TLS=false rule (databaseDSN) name. None of it is secret.
type dbSettings struct {
	Host          string
	Setting       string
	Name          string
	Loopback      bool
	TLS           string
	TLSOverridden bool
}

// databaseDSN builds the go-sql-driver DSN from DATABASE_URL, or from the
// DB_* variables, and forces the session settings the service relies on.
// DB_TLS=false is allowed only for a database on this machine (localhost, a
// loopback address or a Unix socket), in every environment, local included:
// for any other host it is an error that names the variable and the host,
// never the DSN, which holds the password.
func databaseDSN(e *envReader) (string, dbSettings) {
	var mc *mysql.Config
	setting := "DB_HOST"
	if raw := e.str("DATABASE_URL"); raw != "" {
		setting = "DATABASE_URL"
		parsed, err := mysql.ParseDSN(raw)
		if err != nil {
			e.errs = append(e.errs, fmt.Errorf("DATABASE_URL is not a valid go-sql-driver DSN: %w", err))
			return "", dbSettings{}
		}
		mc = parsed
	} else {
		mc = mysql.NewConfig()
		mc.Net = "tcp"
		mc.Addr = net.JoinHostPort(e.dbHostSetting(), e.port("DB_PORT", "3306")) // brackets an IPv6 address
		mc.User = e.must("DB_USER")
		mc.Passwd = e.must("DB_PASSWORD")
		mc.DBName = e.must("DB_NAME")
	}
	mc.ParseTime = true
	mc.Loc = time.UTC
	if mc.Params == nil {
		mc.Params = map[string]string{}
	}
	mc.Params["time_zone"] = "'+00:00'"
	mc.Params["transaction_isolation"] = "'READ-COMMITTED'"
	mc.Params["sql_mode"] = sqlMode
	db := dbSettings{Host: dbHost(mc), Setting: setting, Name: mc.DBName, TLS: "off"}
	db.Loopback = mc.Net == "unix" || httpsec.IsLoopbackHost(db.Host)
	if e.boolOn("DB_TLS") {
		if pem := e.str("DB_CA_CERT"); pem != "" {
			name, err := dbconn.TrustCA(pem)
			if err != nil {
				e.errs = append(e.errs, err)
			}
			mc.TLSConfig = name
			db.TLS = "custom-ca"
		} else {
			mc.TLSConfig = "true"
			db.TLS = "on"
		}
	} else {
		db.TLSOverridden = mc.TLSConfig != "" && mc.TLSConfig != "false"
		mc.TLSConfig = ""
		// A host of "" with no socket is a DB_HOST that is missing or malformed, which has its own error.
		if !db.Loopback && db.Host != "" {
			e.errs = append(e.errs, fmt.Errorf("DB_TLS=false is allowed only for a database on this machine (localhost, a loopback address or a Unix socket); "+
				"the host of %s is %s: unset DB_TLS to connect over TLS", setting, db.Host))
		}
	}
	return mc.FormatDSN(), db
}

// dbHostSetting is DB_HOST without one pair of surrounding brackets, so ::1 and [::1] are the same host. A value that
// still holds a colon and is not an IP address carries a port, which belongs in DB_PORT: it stops startup, and the
// host is returned empty, as a missing one is, so the checks that read the host do not report it again.
func (e *envReader) dbHostSetting() string {
	h := e.must("DB_HOST")
	if len(h) > 1 && h[0] == '[' && h[len(h)-1] == ']' {
		h = h[1 : len(h)-1]
	}
	if _, err := netip.ParseAddr(h); err != nil && strings.Contains(h, ":") {
		e.errs = append(e.errs, fmt.Errorf("DB_HOST must be a host name or IP address, without a port (set DB_PORT)"))
		return ""
	}
	return h
}

// dbHost is the database's host name or address, without the port ("" for a Unix socket).
func dbHost(mc *mysql.Config) string {
	if mc.Net == "unix" {
		return ""
	}
	if host, _, err := net.SplitHostPort(mc.Addr); err == nil {
		return host
	}
	return mc.Addr
}

// loadDotEnv reads KEY=VALUE lines from path for local runs. A missing file
// is fine, and a variable already set in the environment always wins.
func loadDotEnv(path string) error {
	f, err := os.Open(path) // #nosec G304 -- fixed local file name chosen by main
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = unquoteDotEnv(strings.TrimSpace(value))
		if _, set := os.LookupEnv(key); set {
			continue
		}
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return sc.Err()
}

// unquoteDotEnv removes exactly one pair of matching outer quotes ("..." or
// '...') and keeps everything inside, so a password that ends in a quote
// survives. An unmatched quote, or a lone quote character, stays as is.
func unquoteDotEnv(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}
