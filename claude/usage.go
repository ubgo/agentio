package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ubgo/agentio"
)

// Wire kinds of /api/oauth/usage limits[].kind.
const (
	kindSession      = "session"
	kindWeeklyAll    = "weekly_all"
	kindWeeklyScoped = "weekly_scoped"
	groupSession     = "session"
	groupWeekly      = "weekly"
)

// Display labels for kinds whose label the payload does not carry.
const (
	labelSession      = "Current session"
	labelWeeklyAll    = "All models"
	labelScopedFallbk = "Scoped"
	labelOpus         = "Opus"
	labelSonnet       = "Sonnet"
	labelExtraUsage   = "Extra usage"
	vendorKindExtra   = "extra_usage"
)

// Window lengths of the Claude kinds: the session window is five hours,
// the weekly ones seven days (claude.ai /usage wording).
const (
	sessionLength = 5 * time.Hour
	weeklyLength  = 7 * 24 * time.Hour
)

// ErrNoLimits means a usage body parsed but carried no limit data in
// either shape; never mistaken for "0% used".
var ErrNoLimits = errors.New("claude: usage response has no limits")

// ErrNoOrganization means a profile body carried no organization.
var ErrNoOrganization = errors.New("claude: profile response has no organization")

// ErrProbeHeaders means a probe answered without usable rate-limit headers.
var ErrProbeHeaders = errors.New("claude: probe response has no usable rate-limit headers")

// Usage is the rich usage result: the neutral usage plus the decoded
// extra_usage object and the wire rows.
type Usage struct {
	agentio.Usage
	Extra  ExtraUsage
	Limits []Limit
}

// Neutral returns the embedded neutral usage. cost: Pure.
func (u Usage) Neutral() agentio.Usage { return u.Usage }

// ExtraUsage is pay-as-you-go overage beyond the plan.
type ExtraUsage struct {
	IsEnabled   bool            `json:"is_enabled"`
	Utilization *float64        `json:"utilization"`
	Unknown     agentio.Unknown `json:"-"`
}

// Limit is one row of limits[] in /api/oauth/usage, in the wire shape.
type Limit struct {
	Kind     string     `json:"kind"`
	Group    string     `json:"group"`
	Percent  float64    `json:"percent"`
	Severity string     `json:"severity"`
	ResetsAt *time.Time `json:"resets_at"`
	Scope    *Scope     `json:"scope"`
	IsActive bool       `json:"is_active"`
}

// Scope narrows a weekly_scoped limit to one model or surface.
type Scope struct {
	Model   *ScopeRef       `json:"model"`
	Surface json.RawMessage `json:"surface"`
}

// ScopeRef names the model a scoped limit applies to.
type ScopeRef struct {
	ID          *string `json:"id"`
	DisplayName *string `json:"display_name"`
}

// Label is the claude.ai wording of a limit row; unknown kinds fall back to
// their raw wire value. cost: Pure.
func (l Limit) Label() string {
	switch l.Kind {
	case kindSession:
		return labelSession
	case kindWeeklyAll:
		return labelWeeklyAll
	case kindWeeklyScoped:
		if n := l.scopeName(); n != "" {
			return n
		}
		return labelScopedFallbk
	}
	return l.Kind
}

func (l Limit) scopeName() string {
	if l.Scope != nil && l.Scope.Model != nil && l.Scope.Model.DisplayName != nil {
		return *l.Scope.Model.DisplayName
	}
	return ""
}

// length maps a wire kind to its window length; 0 when unknown.
func (l Limit) length() time.Duration {
	switch l.Kind {
	case kindSession:
		return sessionLength
	case kindWeeklyAll, kindWeeklyScoped:
		return weeklyLength
	}
	switch l.Group {
	case groupSession:
		return sessionLength
	case groupWeekly:
		return weeklyLength
	}
	return 0
}

func (l Limit) window() agentio.Window {
	return agentio.Window{Length: l.length(), Scope: l.scopeName(), Label: l.Label(), Percent: l.Percent, ResetsAt: l.ResetsAt, VendorKind: l.Kind}
}

// wireUsage is the subset of /api/oauth/usage read: the current limits
// list, or the legacy per-window objects when limits is absent.
type wireUsage struct {
	Limits         []Limit         `json:"limits"`
	ExtraUsage     json.RawMessage `json:"extra_usage"`
	FiveHour       *wireWindow     `json:"five_hour"`
	SevenDay       *wireWindow     `json:"seven_day"`
	SevenDayOpus   *wireWindow     `json:"seven_day_opus"`
	SevenDaySonnet *wireWindow     `json:"seven_day_sonnet"`
}

type wireWindow struct {
	Utilization float64    `json:"utilization"`
	ResetsAt    *time.Time `json:"resets_at"`
}

// ParseUsage decodes a usage body (network or cached). A nil error always
// comes with at least one window. Source and ObservedAt are left for the
// caller. cost: Pure.
func ParseUsage(body []byte) (Usage, error) {
	var w wireUsage
	if err := json.Unmarshal(body, &w); err != nil {
		return Usage{}, fmt.Errorf("claude: decode usage: %w", err)
	}
	limits := w.Limits
	if len(limits) == 0 {
		limits = legacyLimits(w)
	}
	if len(limits) == 0 {
		return Usage{}, ErrNoLimits
	}
	u := Usage{Usage: agentio.Usage{Agent: ID, Billing: agentio.BillingSubscription, Raw: agentio.Raw(bytes.Clone(body))}, Limits: limits}
	for _, l := range limits {
		u.Windows = append(u.Windows, l.window())
	}
	if len(w.ExtraUsage) > 0 && string(w.ExtraUsage) != jsonNull {
		extra, err := parseExtra(w.ExtraUsage)
		if err != nil {
			return Usage{}, err
		}
		u.Extra = extra
		if extra.IsEnabled && extra.Utilization != nil {
			u.Windows = append(u.Windows, agentio.Window{Label: labelExtraUsage, Percent: *extra.Utilization, VendorKind: vendorKindExtra, Kind: agentio.WindowExtra})
		}
	}
	return u, nil
}

func parseExtra(b []byte) (ExtraUsage, error) {
	type plain ExtraUsage
	var v plain
	unknown, _, err := decodeLenient(vendorKindExtra, b, reflect.TypeFor[plain](), func(d []byte) error { return json.Unmarshal(d, &v) })
	if err != nil {
		return ExtraUsage{}, err
	}
	e := ExtraUsage(v)
	e.Unknown = unknown
	return e, nil
}

// ExtraUsageOf decodes the extra_usage object from a neutral usage's Raw
// body. cost: Pure.
func ExtraUsageOf(u agentio.Usage) (ExtraUsage, error) {
	var w wireUsage
	if err := json.Unmarshal(u.Raw, &w); err != nil {
		return ExtraUsage{}, fmt.Errorf("claude: decode usage: %w", err)
	}
	if len(w.ExtraUsage) == 0 || string(w.ExtraUsage) == jsonNull {
		return ExtraUsage{}, nil
	}
	return parseExtra(w.ExtraUsage)
}

func legacyLimits(w wireUsage) []Limit {
	var out []Limit
	add := func(win *wireWindow, kind, group, model string) {
		if win == nil {
			return
		}
		l := Limit{Kind: kind, Group: group, Percent: win.Utilization, ResetsAt: win.ResetsAt}
		if model != "" {
			name := model
			l.Scope = &Scope{Model: &ScopeRef{DisplayName: &name}}
		}
		out = append(out, l)
	}
	add(w.FiveHour, kindSession, groupSession, "")
	add(w.SevenDay, kindWeeklyAll, groupWeekly, "")
	add(w.SevenDayOpus, kindWeeklyScoped, groupWeekly, labelOpus)
	add(w.SevenDaySonnet, kindWeeklyScoped, groupWeekly, labelSonnet)
	return out
}

// tierMultiplier pulls "20x" out of "default_claude_max_20x".
func tierMultiplier() *regexp.Regexp { return regexp.MustCompile(`_(\d+x)$`) }

// orgTypePrefix is stripped from organization_type ("claude_max" → "max").
const orgTypePrefix = "claude_"

// PlanLabel renders the plan the way claude.ai does, e.g. "Max (20x)"; an
// empty subscription yields "". cost: Pure.
func PlanLabel(subscriptionType, rateLimitTier string) string {
	subscriptionType = strings.TrimPrefix(subscriptionType, orgTypePrefix)
	if subscriptionType == "" {
		return ""
	}
	name := strings.ToUpper(subscriptionType[:1]) + subscriptionType[1:]
	if m := tierMultiplier().FindStringSubmatch(rateLimitTier); m != nil {
		return name + " (" + m[1] + ")"
	}
	return name
}

type wireProfile struct {
	Organization *struct {
		OrganizationType      string     `json:"organization_type"`
		RateLimitTier         string     `json:"rate_limit_tier"`
		BillingType           string     `json:"billing_type"`
		SubscriptionStatus    string     `json:"subscription_status"`
		SubscriptionCreatedAt *time.Time `json:"subscription_created_at"`
	} `json:"organization"`
}

// ParseProfile decodes /api/oauth/profile into a Subscription; personal
// fields are not decoded. cost: Pure.
func ParseProfile(body []byte) (agentio.Subscription, error) {
	var w wireProfile
	if err := json.Unmarshal(body, &w); err != nil {
		return agentio.Subscription{}, fmt.Errorf("claude: decode profile: %w", err)
	}
	if w.Organization == nil {
		return agentio.Subscription{}, ErrNoOrganization
	}
	o := w.Organization
	return agentio.Subscription{
		Plan: PlanLabel(o.OrganizationType, o.RateLimitTier), Status: o.SubscriptionStatus,
		BillingType: o.BillingType, StartedAt: o.SubscriptionCreatedAt,
	}, nil
}

// Probe header names (verified on the real API 2026-10-16, agx probe.go;
// the per-model 7d_oi window on 2026-11-20). Every window of the answer
// comes as anthropic-ratelimit-unified-<window>-utilization (a fraction
// 0..1), -reset (unix seconds) and -status; <window> is a length and a
// unit (5h, 7d), plus _<scope> for a window that applies to one model
// only (7d_oi, seen when the probe asks with Fable 5.2).
const (
	hdrPrefix         = "anthropic-ratelimit-unified-"
	hdrUtilization    = "-utilization"
	hdrReset          = "-reset"
	hdrStatus         = "-status"
	hdrRepresentative = hdrPrefix + "representative-claim"
	probeInfix5h      = "5h"
	probeInfix7d      = "7d"
	// probeIDOverage is the header window of Extra usage
	// (anthropic-ratelimit-unified-overage-utilization/-reset/-status).
	probeIDOverage     = "overage"
	percentPerFraction = 100
	// scopeSep separates a window's length from its scope (7d_oi).
	scopeSep = "_"
)

// claimNumbers are the words of a window length's count in a
// representative-claim ("five_hour", "seven_day"): the claim names a
// window by words, the headers by digits. cost: Pure.
func claimNumbers() map[string]string {
	return map[string]string{"1": "one", "2": "two", "3": "three", "4": "four", "5": "five", "6": "six", "7": "seven",
		"8": "eight", "9": "nine", "10": "ten", "12": "twelve", "14": "fourteen", "24": "twenty_four", "28": "twenty_eight", "30": "thirty"}
}

// claimUnits are the words of a window length's unit. cost: Pure.
func claimUnits() map[string]string { return map[string]string{"h": "hour", "d": "day"} }

// unitLength is the length of one window unit. cost: Pure.
func unitLength() map[string]time.Duration {
	return map[string]time.Duration{"h": time.Hour, "d": 24 * time.Hour}
}

// probeWindowID splits a header window name: its length ("7d" → 7 days;
// 0 when the unit is unknown), its scope ("oi" in "7d_oi"; "" = every
// model) and the length part ("7d").
func probeWindowID(id string) (time.Duration, string, string) {
	lengthPart, scope, _ := strings.Cut(id, scopeSep)
	n := len(lengthPart)
	if n < 2 {
		return 0, scope, lengthPart
	}
	count, err := strconv.Atoi(lengthPart[:n-1])
	unit, ok := unitLength()[lengthPart[n-1:]]
	if err != nil || !ok || count <= 0 {
		return 0, scope, lengthPart
	}
	return time.Duration(count) * unit, scope, lengthPart
}

// claimOf is the representative-claim wording of a header window name:
// "5h" → "five_hour", "7d_oi" → "seven_day_oi"; "" when the length has
// no known wording.
func claimOf(id string) string {
	_, scope, lengthPart := probeWindowID(id)
	if len(lengthPart) < 2 {
		return ""
	}
	num, okN := claimNumbers()[lengthPart[:len(lengthPart)-1]]
	unit, okU := claimUnits()[lengthPart[len(lengthPart)-1:]]
	if !okN || !okU {
		return ""
	}
	if scope == "" {
		return num + "_" + unit
	}
	return num + "_" + unit + scopeSep + scope
}

// probeWindowIDs are the window names of h: every header
// anthropic-ratelimit-unified-<window>-utilization or -reset, 5h and 7d
// first, then the rest by name.
func probeWindowIDs(h http.Header) []string {
	seen := map[string]bool{}
	for key := range h {
		k := strings.ToLower(key)
		if !strings.HasPrefix(k, hdrPrefix) {
			continue
		}
		rest := strings.TrimPrefix(k, hdrPrefix)
		for _, suffix := range []string{hdrUtilization, hdrReset} {
			if id, ok := strings.CutSuffix(rest, suffix); ok && id != "" && !strings.Contains(id, "-") {
				seen[id] = true
			}
		}
	}
	ids := []string{}
	for _, id := range []string{probeInfix5h, probeInfix7d} {
		if seen[id] {
			ids = append(ids, id)
			delete(seen, id)
		}
	}
	var rest []string
	for id := range seen {
		rest = append(rest, id)
	}
	sort.Strings(rest)
	return append(ids, rest...)
}

// ParseProbeHeaders maps the anthropic-ratelimit-unified-* headers onto
// the neutral usage: one window per <window> name, known or not (5h,
// 7d, a per-model 7d_oi, any future one), each with its ID, length,
// scope, percent, reset, Status and Binding (the representative-claim).
// The overage window is Extra usage: labelled "Extra usage" with vendor
// kind extra_usage like the usage endpoint's, and Kind
// agentio.WindowExtra, so it never counts as a plan limit.
// The 5h and 7d windows must come whole; an unknown window that lacks
// its utilization or reset is skipped rather than failing the probe. No
// plan window at all (none, or only Extra usage) is ErrProbeHeaders.
// cost: Pure.
func ParseProbeHeaders(h http.Header) (agentio.Usage, error) {
	claim := strings.ToLower(strings.TrimSpace(h.Get(hdrRepresentative)))
	u := agentio.Usage{Agent: ID, Billing: agentio.BillingSubscription, Source: agentio.UsageProbe}
	known := map[string]bool{probeInfix5h: true, probeInfix7d: true}
	for _, id := range probeWindowIDs(h) {
		base := hdrPrefix + id
		utilRaw, resetRaw := h.Get(base+hdrUtilization), h.Get(base+hdrReset)
		if utilRaw == "" || resetRaw == "" {
			if known[id] {
				return agentio.Usage{}, fmt.Errorf("%w: %s pair incomplete", ErrProbeHeaders, base)
			}
			continue
		}
		util, err := strconv.ParseFloat(utilRaw, 64)
		if err != nil || util < 0 || math.IsNaN(util) || math.IsInf(util, 0) {
			if !known[id] {
				continue
			}
			return agentio.Usage{}, fmt.Errorf("%w: %s is not a fraction", ErrProbeHeaders, base+hdrUtilization)
		}
		secs, err := strconv.ParseInt(resetRaw, 10, 64)
		if err != nil || secs <= 0 {
			if !known[id] {
				continue
			}
			return agentio.Usage{}, fmt.Errorf("%w: %s is not a unix time", ErrProbeHeaders, base+hdrReset)
		}
		reset := time.Unix(secs, 0).UTC()
		u.Windows = append(u.Windows, probeWindow(id, util*percentPerFraction, &reset, h.Get(base+hdrStatus), claim))
	}
	// Extra usage alone says nothing about the plan: an answer without a
	// plan window would read as 0% used, so it fails like no window.
	if !slices.ContainsFunc(u.Windows, agentio.Window.Plan) {
		return agentio.Usage{}, fmt.Errorf("%w: %s missing", ErrProbeHeaders, strings.Join([]string{hdrPrefix + probeInfix5h + hdrUtilization, hdrPrefix + probeInfix7d + hdrUtilization}, ", "))
	}
	return u, nil
}

// probeWindow is one header window as a neutral window. 5h and 7d keep
// the usage endpoint's kinds and labels (session, weekly_all); a scoped
// window is weekly_scoped (or its own name when it is not a week) with
// the scope as its label's detail.
func probeWindow(id string, percent float64, reset *time.Time, status, claim string) agentio.Window {
	length, scope, _ := probeWindowID(id)
	w := agentio.Window{Length: length, Scope: scope, Percent: percent, ResetsAt: reset, ID: id, Status: strings.ToLower(strings.TrimSpace(status)),
		Binding: claim != "" && (claim == id || claim == claimOf(id))}
	switch {
	case id == probeInfix5h:
		w.VendorKind, w.Label = kindSession, labelSession
	case id == probeInfix7d:
		w.VendorKind, w.Label = kindWeeklyAll, labelWeeklyAll
	case id == probeIDOverage:
		// Extra usage: the same label and vendor kind as the usage
		// endpoint's extra_usage window, marked as spending beyond the
		// plan so it never counts as a plan limit.
		w.VendorKind, w.Label, w.Kind = vendorKindExtra, labelExtraUsage, agentio.WindowExtra
	case scope != "" && length == weeklyLength:
		w.VendorKind, w.Label = kindWeeklyScoped, labelScopedFallbk+" ("+scope+")"
	default:
		w.VendorKind, w.Label = id, id
	}
	return w
}

// scopeErrorCode is error.details.error_code on a 403 whose token is valid
// but lacks the profile scope (agx real sample 2026-11-01).
const scopeErrorCode = "oauth_scope_insufficient"

func scopeInsufficient(body []byte) bool {
	var w struct {
		Error struct {
			Details struct {
				ErrorCode string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &w) == nil && w.Error.Details.ErrorCode == scopeErrorCode
}

// snippet trims an error body to one line at a rune boundary.
func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > snippetMax {
		cut := snippetMax
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut] + "…"
	}
	return s
}

// redactedMark replaces a token wherever an error body repeats it.
const redactedMark = "[redacted]"

func redactIn(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, redactedMark)
}

// get performs one authenticated GET and maps failures onto the root
// sentinels: 401/403 → ErrUnauthorized, scope 403 → ErrScopeLimited,
// 429 → ErrRateLimited. No retry (invariant 7). The token never appears in
// an error.
func (a *Agent) get(ctx context.Context, path string, tok agentio.Token) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("claude: build request: %w", err)
	}
	req.Header.Set(headerAuthorization, bearerPrefix+tok.Reveal())
	req.Header.Set(oauthBetaHeader, oauthBetaValue)
	req.Header.Set(headerAccept, mimeJSON)
	req.Header.Set(headerUserAgent, userAgent)
	client, err := a.httpClient(path)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("claude: request %s: %w", path, err)
	}
	// The body is fully read (bounded) below; closing only releases the connection.
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("claude: read response: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusForbidden && scopeInsufficient(body):
		return nil, fmt.Errorf("%w: use a home login, not a `claude setup-token` token, for account reads", agentio.ErrScopeLimited)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w (HTTP %d%s)", agentio.ErrUnauthorized, resp.StatusCode, apiMessage(body, tok.Reveal()))
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, agentio.RateLimitError(resp.Header, a.now())
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("claude: unexpected HTTP %d: %s", resp.StatusCode, snippet([]byte(redactIn(string(body), tok.Reveal()))))
	}
	return body, nil
}

func apiMessage(body []byte, token string) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error.Message == "" {
		return ""
	}
	return ": " + snippet([]byte(redactIn(e.Error.Message, token)))
}

// httpClient is Host.HTTP. A nil Host.HTTP is ErrUnsupported naming the
// call (what), never a private default client: building a real client here
// would be hidden network access (no hidden state), and HostFromOS is the
// one place that builds one.
func (a *Agent) httpClient(what string) (*http.Client, error) {
	if a.host.HTTP == nil {
		return nil, agentio.UnsupportedError(ID, what, reasonNoHTTP)
	}
	return a.host.HTTP, nil
}

// reasonNoHTTP is the Unsupported reason for a network call on a Host
// without an HTTP client.
const reasonNoHTTP = "Host.HTTP is nil"

// now reads Host.Now; a zero time when the host has no clock.
func (a *Agent) now() time.Time {
	if a.host.Now == nil {
		return time.Time{}
	}
	return a.host.Now()
}

// usableCredential resolves the home's login and refuses expired ones
// before any request (never refreshed, invariant 1).
func (a *Agent) usableCredential(ctx context.Context, h Home) (Credential, error) {
	c, err := a.CredentialContext(ctx, h)
	if err != nil {
		return Credential{}, err
	}
	if c.Expired(a.now()) {
		return Credential{}, fmt.Errorf("%w at %s: run claude once in this home to refresh it", agentio.ErrExpired, c.ExpiresAt.Format(time.RFC3339))
	}
	return c, nil
}

// Usage fetches /api/oauth/usage for h's login once. cost: Network · Read
// (may 429; cache, never poll).
func (a *Agent) Usage(ctx context.Context, h Home) (Usage, error) {
	c, err := a.usableCredential(ctx, h)
	if err != nil {
		return Usage{}, err
	}
	body, err := a.get(ctx, usagePath, c.AccessToken)
	if err != nil {
		return Usage{}, err
	}
	u, err := ParseUsage(body)
	if err != nil {
		return Usage{}, err
	}
	u.Source, u.ObservedAt = agentio.UsageServer, a.now()
	return u, nil
}

// Subscription fetches /api/oauth/profile for h's login once.
// cost: Network · Read.
func (a *Agent) Subscription(ctx context.Context, h Home) (agentio.Subscription, error) {
	c, err := a.usableCredential(ctx, h)
	if err != nil {
		return agentio.Subscription{}, err
	}
	body, err := a.get(ctx, profilePath, c.AccessToken)
	if err != nil {
		return agentio.Subscription{}, err
	}
	s, err := ParseProfile(body)
	if err == nil {
		s.Raw = agentio.Raw(body)
	}
	return s, err
}

// CachedUsageNote is what is known about the cached reading: Claude Code
// stopped refreshing cachedUsageUtilization (observed 2026-11-17 with
// 2.1.323 to 2.1.326: a home kept a reading weeks old through daily use,
// and new homes never get one). No other file holds plan usage, so the
// live read (Usage) is the only current source.
const CachedUsageNote = "Claude Code 2.1.323 and later no longer store a usage reading on disk (an existing one is not refreshed); use live usage"

// CachedUsage reads cachedUsageUtilization from .claude.json: usage with
// no network call, Source Cache, ObservedAt = fetchedAtMs. found is false
// when the home has no cached body. cost: Disk · Read.
func (a *Agent) CachedUsage(h Home) (Usage, bool, error) {
	c, err := a.CachedUsageBody(h)
	if err != nil || c == nil || len(c.Body) == 0 {
		return Usage{}, false, err
	}
	u, err := ParseUsage(c.Body)
	if err != nil {
		return Usage{}, true, err
	}
	u.Source, u.ObservedAt = agentio.UsageCache, c.FetchedAt
	return u, true, nil
}
