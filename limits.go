package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// keychainServiceFor returns the keychain service name Claude Code uses for a
// given CLAUDE_CONFIG_DIR: the default (~/.claude) is the bare name; any other
// config dir gets a "-<sha256(absPath)[:8]>" suffix (e.g. work / claude-ts).
func keychainServiceFor(configDir string) string {
	base := "Claude Code-credentials"
	home, _ := os.UserHomeDir()
	if configDir == "" || configDir == filepath.Join(home, ".claude") {
		return base
	}
	sum := sha256.Sum256([]byte(configDir))
	return base + "-" + hex.EncodeToString(sum[:])[:8]
}

// Real subscription usage from Claude's own endpoint (what `/usage` shows):
// GET https://api.anthropic.com/api/oauth/usage → per-window utilization.
// The OAuth token is read from the local keychain (personal) or a config-dir
// credentials file (work). Token is used only against Anthropic's own API and
// never logged.

type limitWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    any     `json:"resets_at"`
}

type usageResp struct {
	FiveHour limitWindow `json:"five_hour"`
	SevenDay limitWindow `json:"seven_day"`
}

func parseOAuthToken(b []byte) string {
	// shape: {"claudeAiOauth":{"accessToken":"..."}} or flat {"accessToken":"..."}
	var top map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil {
		return ""
	}
	if raw, ok := top["claudeAiOauth"]; ok {
		var o map[string]any
		if json.Unmarshal(raw, &o) == nil {
			if t, ok := o["accessToken"].(string); ok {
				return t
			}
		}
	}
	var flat map[string]any
	if json.Unmarshal(b, &flat) == nil {
		if t, ok := flat["accessToken"].(string); ok {
			return t
		}
	}
	return ""
}

// readOAuthToken tries a config-dir credentials file first (work account uses
// CLAUDE_CONFIG_DIR), then the login keychain (personal default).
func readOAuthToken(configDir, keychainService string) string {
	if configDir != "" {
		if b, err := os.ReadFile(filepath.Join(configDir, ".credentials.json")); err == nil {
			if t := parseOAuthToken(b); t != "" {
				return t
			}
		}
	}
	if keychainService != "" {
		if out, err := exec.Command("security", "find-generic-password", "-w", "-s", keychainService).Output(); err == nil {
			if t := parseOAuthToken(out); t != "" {
				return t
			}
		}
	}
	return ""
}

func fetchUsageLimits(token string) *usageResp {
	if token == "" {
		return nil
	}
	req, err := http.NewRequest("GET", "https://api.anthropic.com/api/oauth/usage?at_wall=1&skip_spend=1", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("User-Agent", "claude-wall")
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	var u usageResp
	if json.NewDecoder(resp.Body).Decode(&u) != nil {
		return nil
	}
	return &u
}

// cache so we hit the API (and the keychain / agy CLI) at most once per
// account per TTL, deduplicating concurrent misses so parallel clients don't
// stampede.
type limitsCall struct {
	done chan struct{}
	val  *usageResp
}

type limitsCache struct {
	mu       sync.Mutex
	at       map[string]time.Time
	data     map[string]*usageResp
	inflight map[string]*limitsCall
}

var limitsC = &limitsCache{
	at:       map[string]time.Time{},
	data:     map[string]*usageResp{},
	inflight: map[string]*limitsCall{},
}

func (c *limitsCache) getOrFetch(account string, fetch func() *usageResp) *usageResp {
	c.mu.Lock()
	if t, ok := c.at[account]; ok && time.Since(t) < 60*time.Second {
		u := c.data[account]
		c.mu.Unlock()
		return u
	}
	if call, ok := c.inflight[account]; ok {
		c.mu.Unlock()
		<-call.done
		return call.val
	}
	call := &limitsCall{done: make(chan struct{})}
	c.inflight[account] = call
	c.mu.Unlock()

	u := fetch()

	c.mu.Lock()
	c.at[account] = time.Now()
	c.data[account] = u
	delete(c.inflight, account)
	call.val = u
	close(call.done)
	c.mu.Unlock()
	return u
}

func (c *limitsCache) get(account, configDir, keychain string) *usageResp {
	return c.getOrFetch(account, func() *usageResp {
		return fetchUsageLimits(readOAuthToken(configDir, keychain))
	})
}

func (c *limitsCache) invalidate() {
	c.mu.Lock()
	c.at = map[string]time.Time{}
	c.mu.Unlock()
}

// ── Google Gemini (Antigravity / Cloud Code Assist) subscription usage ──────
// Reads OAuth credentials from ~/.pi/agent/auth.json ("antigravity" entry),
// refreshing the access token in memory when expired, and queries Google's
// Cloud Code Assist quota endpoints for 5-hour and weekly utilization.

const (
	geminiCloudCodeEndpoint = "https://cloudcode-pa.googleapis.com"
	geminiOAuthTokenURL     = "https://oauth2.googleapis.com/token"
)

type geminiAuthEntry struct {
	Access    string  `json:"access"`
	Refresh   string  `json:"refresh"`
	Expires   float64 `json:"expires"` // unix milliseconds
	ProjectID string  `json:"projectId"`
}

var geminiTokCache struct {
	mu      sync.Mutex
	access  string
	expires int64 // unix milliseconds
}

var piAgyB64Re = regexp.MustCompile(`Buffer\.from\(\s*((?:"[^"]*"\s*\+?\s*)+),\s*"base64"`)

// geminiClientCreds resolves the OAuth client ID & secret for token refresh
// from ANTIGRAVITY_CLIENT_ID/SECRET env vars, falling back to the locally
// installed pi-agy extension if present. No credentials are embedded in source.
func geminiClientCreds() (string, string) {
	id := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLIENT_ID"))
	sec := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLIENT_SECRET"))
	if id != "" && sec != "" {
		return id, sec
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return id, sec
	}
	b, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "npm", "node_modules", "pi-agy", "src", "auth", "oauth.ts"))
	if err != nil {
		return id, sec
	}
	matches := piAgyB64Re.FindAllSubmatch(b, 2)
	decodeExpr := func(expr []byte) string {
		parts := regexp.MustCompile(`"([^"]*)"`).FindAllSubmatch(expr, -1)
		var joined strings.Builder
		for _, p := range parts {
			joined.Write(p[1])
		}
		if raw, err := base64.StdEncoding.DecodeString(joined.String()); err == nil {
			return string(raw)
		}
		return ""
	}
	if len(matches) >= 1 && id == "" {
		id = decodeExpr(matches[0][1])
	}
	if len(matches) >= 2 && sec == "" {
		sec = decodeExpr(matches[1][1])
	}
	return id, sec
}

func readGeminiAuth() *geminiAuthEntry {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "auth.json"))
	if err != nil {
		return nil
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(b, &all) != nil {
		return nil
	}
	raw, ok := all["antigravity"]
	if !ok {
		return nil
	}
	var entry geminiAuthEntry
	if json.Unmarshal(raw, &entry) != nil {
		return nil
	}
	if entry.Access == "" && entry.Refresh == "" {
		return nil
	}
	return &entry
}

func refreshGeminiToken(refreshToken string) (string, int64) {
	if refreshToken == "" {
		return "", 0
	}
	clientID, clientSecret := geminiClientCreds()
	if clientID == "" || clientSecret == "" {
		return "", 0
	}
	form := url.Values{
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, err := http.NewRequest("POST", geminiOAuthTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", 0
	}
	var d struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.NewDecoder(resp.Body).Decode(&d) != nil || d.AccessToken == "" {
		return "", 0
	}
	exp := time.Now().UnixMilli() + d.ExpiresIn*1000
	return d.AccessToken, exp
}

func getGeminiToken(entry *geminiAuthEntry, forceRefresh bool) string {
	if entry == nil {
		return ""
	}
	now := time.Now().UnixMilli()
	const skewMs = 2 * 60 * 1000

	geminiTokCache.mu.Lock()
	token := entry.Access
	expires := int64(entry.Expires)
	if geminiTokCache.access != "" && geminiTokCache.expires > expires {
		token = geminiTokCache.access
		expires = geminiTokCache.expires
	}
	geminiTokCache.mu.Unlock()

	if !forceRefresh && token != "" && (expires == 0 || now < expires-skewMs) {
		return token
	}
	if entry.Refresh != "" {
		if newTok, newExp := refreshGeminiToken(entry.Refresh); newTok != "" {
			geminiTokCache.mu.Lock()
			geminiTokCache.access = newTok
			geminiTokCache.expires = newExp
			geminiTokCache.mu.Unlock()
			return newTok
		}
	}
	return token
}

func geminiUserAgent() string {
	return "antigravity/1.15.8 " + runtime.GOOS + "/" + runtime.GOARCH
}

func geminiPostJSON(path, token string, body any) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest("POST", geminiCloudCodeEndpoint+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", geminiUserAgent())
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes(), nil
}

func fractionToUtilization(rem float64) float64 {
	if math.IsNaN(rem) || math.IsInf(rem, 0) {
		return 0
	}
	if rem < 0 {
		rem = 0
	}
	if rem > 1 {
		rem = 1
	}
	return math.Round((1-rem)*1000) / 10
}

type geminiQuotaSummaryResp struct {
	Groups []struct {
		DisplayName string `json:"displayName"`
		Buckets     []struct {
			BucketID          string   `json:"bucketId"`
			Window            string   `json:"window"`
			ResetTime         string   `json:"resetTime"`
			RemainingFraction *float64 `json:"remainingFraction"`
		} `json:"buckets"`
	} `json:"groups"`
}

type geminiUserQuotaResp struct {
	Buckets []struct {
		ModelID           string   `json:"modelId"`
		ResetTime         string   `json:"resetTime"`
		RemainingFraction *float64 `json:"remainingFraction"`
	} `json:"buckets"`
}

// parseGeminiUsage combines aggregate 5h/weekly buckets (from
// retrieveUserQuotaSummary) with per-model 5h buckets (from retrieveUserQuota)
// into the same usageResp shape used for Claude accounts.
func parseGeminiUsage(summaryBody, quotaBody []byte) *usageResp {
	var out usageResp
	var gotAny bool
	var has5h, hasWeek bool

	if len(summaryBody) > 0 {
		var s geminiQuotaSummaryResp
		if json.Unmarshal(summaryBody, &s) == nil {
			for _, g := range s.Groups {
				for _, b := range g.Buckets {
					if b.RemainingFraction == nil {
						continue
					}
					u := fractionToUtilization(*b.RemainingFraction)
					win := strings.ToLower(b.Window)
					switch {
					case win == "5h" || strings.Contains(b.BucketID, "5h"):
						if !has5h || u > out.FiveHour.Utilization {
							out.FiveHour.Utilization = u
							if b.ResetTime != "" {
								out.FiveHour.ResetsAt = b.ResetTime
							}
						}
						has5h = true
						gotAny = true
					case win == "weekly" || strings.Contains(b.BucketID, "weekly"):
						if !hasWeek || u > out.SevenDay.Utilization {
							out.SevenDay.Utilization = u
							if b.ResetTime != "" {
								out.SevenDay.ResetsAt = b.ResetTime
							}
						}
						hasWeek = true
						gotAny = true
					}
				}
			}
		}
	}

	if len(quotaBody) > 0 {
		var q geminiUserQuotaResp
		if json.Unmarshal(quotaBody, &q) == nil {
			for _, b := range q.Buckets {
				if b.RemainingFraction == nil || strings.HasPrefix(b.ModelID, "chat_") {
					continue
				}
				u := fractionToUtilization(*b.RemainingFraction)
				if !has5h || u > out.FiveHour.Utilization {
					out.FiveHour.Utilization = u
					if b.ResetTime != "" && u > 0 {
						out.FiveHour.ResetsAt = b.ResetTime
					}
				} else if u > 0 && out.FiveHour.ResetsAt == nil && b.ResetTime != "" {
					out.FiveHour.ResetsAt = b.ResetTime
				}
				has5h = true
				gotAny = true
			}
		}
	}

	if !gotAny {
		return nil
	}
	return &out
}

// agyBin locates the Antigravity CLI binary even when the server was launched
// from Finder (minimal PATH without ~/.local/bin).
func agyBin() string {
	if p, err := exec.LookPath("agy"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, cand := range []string{
		filepath.Join(home, ".local", "bin", "agy"),
		"/opt/homebrew/bin/agy",
		"/usr/local/bin/agy",
	} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	return ""
}

type agyUsageCLIResp struct {
	Command struct {
		Data struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					ID                string   `json:"id"`
					Window            string   `json:"window"`
					ResetTime         string   `json:"reset_time"`
					RemainingFraction *float64 `json:"remaining_fraction"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// parseAgyCLIUsage extracts the worst 5-hour and weekly utilization across all
// model groups returned by `agy usage --json` (both Gemini Models and Claude/GPT).
func parseAgyCLIUsage(body []byte) *usageResp {
	if i := bytes.IndexByte(body, '{'); i > 0 {
		body = body[i:]
	}
	var resp agyUsageCLIResp
	if json.Unmarshal(body, &resp) != nil {
		return nil
	}
	var out usageResp
	var gotAny, has5h, hasWeek bool
	for _, g := range resp.Command.Data.Groups {
		for _, b := range g.Buckets {
			if b.RemainingFraction == nil {
				continue
			}
			u := fractionToUtilization(*b.RemainingFraction)
			win := strings.ToLower(b.Window)
			switch {
			case win == "5h" || strings.Contains(b.ID, "5h"):
				if !has5h || u > out.FiveHour.Utilization {
					out.FiveHour.Utilization = u
					if b.ResetTime != "" && u > 0 {
						out.FiveHour.ResetsAt = b.ResetTime
					}
				}
				has5h = true
				gotAny = true
			case win == "weekly" || strings.Contains(b.ID, "weekly"):
				if !hasWeek || u > out.SevenDay.Utilization {
					out.SevenDay.Utilization = u
					if b.ResetTime != "" && u > 0 {
						out.SevenDay.ResetsAt = b.ResetTime
					}
				}
				hasWeek = true
				gotAny = true
			}
		}
	}
	if !gotAny {
		return nil
	}
	return &out
}

func fetchAgyCLIUsageLimits() *usageResp {
	bin := agyBin()
	if bin == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "usage", "--json").Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	return parseAgyCLIUsage(out)
}

func fetchGeminiUsageLimits() *usageResp {
	// Prefer the official `agy usage --json` CLI: it returns the current
	// Gemini Models (Gemini 4 etc.) + Claude/GPT quota groups using agy's own
	// auth, whereas the legacy v1internal endpoint with the pi-agy client omits
	// the Gemini Models group.
	if u := fetchAgyCLIUsageLimits(); u != nil {
		return u
	}

	entry := readGeminiAuth()
	if entry == nil {
		return nil
	}
	token := getGeminiToken(entry, false)
	if token == "" {
		return nil
	}
	projectID := entry.ProjectID
	if projectID == "" {
		projectID = "aicode-consumers"
	}

	fetchBoth := func(tok string) (int, []byte, int, []byte) {
		var wg sync.WaitGroup
		var sCode, qCode int
		var sBody, qBody []byte
		wg.Add(2)
		go func() {
			defer wg.Done()
			sCode, sBody, _ = geminiPostJSON("/v1internal:retrieveUserQuotaSummary", tok, map[string]any{})
		}()
		go func() {
			defer wg.Done()
			qCode, qBody, _ = geminiPostJSON("/v1internal:retrieveUserQuota", tok, map[string]any{"project": projectID})
		}()
		wg.Wait()
		return sCode, sBody, qCode, qBody
	}

	sCode, sBody, qCode, qBody := fetchBoth(token)
	if (sCode == 401 || qCode == 401) && entry.Refresh != "" {
		if refreshed := getGeminiToken(entry, true); refreshed != "" && refreshed != token {
			sCode, sBody, qCode, qBody = fetchBoth(refreshed)
		}
	}

	if sCode != 200 {
		sBody = nil
	}
	if qCode != 200 {
		qBody = nil
	}
	return parseGeminiUsage(sBody, qBody)
}

func handleLimits(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Query().Get("force") == "1" {
		limitsC.invalidate() // manual refresh bypasses the 60s cache
	}

	out := map[string]interface{}{}
	var mu sync.Mutex
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		if u := limitsC.get("personal", "", "Claude Code-credentials"); u != nil {
			mu.Lock()
			out["personal"] = u
			mu.Unlock()
		}
	}()

	home, _ := os.UserHomeDir()
	workDir := filepath.Join(home, ".claude-ts")
	if fi, err := os.Stat(workDir); err == nil && fi.IsDir() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// work account: credentials file, else the config-dir-namespaced keychain item
			if u := limitsC.get("work", workDir, keychainServiceFor(workDir)); u != nil {
				mu.Lock()
				out["work"] = u
				mu.Unlock()
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if u := limitsC.getOrFetch("gemini", fetchGeminiUsageLimits); u != nil {
			mu.Lock()
			out["gemini"] = u
			mu.Unlock()
		}
	}()

	wg.Wait()
	json.NewEncoder(w).Encode(out)
}
