package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	omnigentEnvEndpoint          = "MULTICA_OMNIGENT_ENDPOINT"
	omnigentEnvToken             = "MULTICA_OMNIGENT_TOKEN"
	omnigentEnvClientID          = "MULTICA_OMNIGENT_CLIENT_ID"
	omnigentEnvClientSecret      = "MULTICA_OMNIGENT_CLIENT_SECRET"
	omnigentEnvAgentID           = "MULTICA_OMNIGENT_AGENT_ID"
	omnigentEnvAgentName         = "MULTICA_OMNIGENT_AGENT_NAME"
	omnigentEnvModel             = "MULTICA_OMNIGENT_MODEL"
	omnigentEnvHostID            = "MULTICA_OMNIGENT_HOST_ID"
	omnigentEnvHostType          = "MULTICA_OMNIGENT_HOST_TYPE"
	omnigentEnvSandboxProvider   = "MULTICA_OMNIGENT_SANDBOX_PROVIDER"
	omnigentEnvMaxCostUSD        = "MULTICA_OMNIGENT_MAX_COST_USD"
	omnigentEnvAskThresholdsUSD  = "MULTICA_OMNIGENT_ASK_THRESHOLDS_USD"
	omnigentEnvCELPolicy         = "MULTICA_OMNIGENT_CEL_POLICY"
	omnigentEnvArchiveOnComplete = "MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE"
	omnigentEnvShardLabel        = "MULTICA_OMNIGENT_SHARD"
)

// omnigentEndpointConfig captures process-level configuration for connecting to
// an Omnigent 0.26+ server. Endpoint and authentication credentials are ALWAYS
// resolved exclusively from the daemon's own process environment (never from
// cfg.Env / agent.custom_env) so workspace members who can edit an agent cannot
// redirect requests to an attacker URL or exfiltrate daemon credentials.
type omnigentEndpointConfig struct {
	endpoint          string
	staticToken       string
	clientID          string
	clientSecret      string
	defaultAgentID    string
	defaultAgentName  string
	defaultModel      string
	defaultHostID     string
	defaultHostType   string
	sandboxProvider   string
	maxCostUSD        float64
	askThresholdsUSD  []float64
	celPolicy         string
	archiveOnComplete bool
	shardLabel        string
}

func resolveOmnigentConfig() (omnigentEndpointConfig, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(os.Getenv(omnigentEnvEndpoint)), "/")
	if endpoint == "" {
		return omnigentEndpointConfig{}, fmt.Errorf(
			"omnigent backend: %s is not set; configure the Omnigent server URL to enable the omnigent runtime",
			omnigentEnvEndpoint,
		)
	}
	u, err := url.ParseRequestURI(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return omnigentEndpointConfig{}, fmt.Errorf("omnigent backend: invalid %s %q", omnigentEnvEndpoint, endpoint)
	}

	cfg := omnigentEndpointConfig{
		endpoint:         endpoint,
		staticToken:      strings.TrimSpace(os.Getenv(omnigentEnvToken)),
		clientID:         strings.TrimSpace(os.Getenv(omnigentEnvClientID)),
		clientSecret:     strings.TrimSpace(os.Getenv(omnigentEnvClientSecret)),
		defaultAgentID:   strings.TrimSpace(os.Getenv(omnigentEnvAgentID)),
		defaultAgentName: strings.TrimSpace(os.Getenv(omnigentEnvAgentName)),
		defaultModel:     strings.TrimSpace(os.Getenv(omnigentEnvModel)),
		defaultHostID:    strings.TrimSpace(os.Getenv(omnigentEnvHostID)),
		defaultHostType:  strings.ToLower(strings.TrimSpace(os.Getenv(omnigentEnvHostType))),
		sandboxProvider:  strings.TrimSpace(os.Getenv(omnigentEnvSandboxProvider)),
		celPolicy:        strings.TrimSpace(os.Getenv(omnigentEnvCELPolicy)),
		shardLabel:       strings.TrimSpace(os.Getenv(omnigentEnvShardLabel)),
	}
	if cfg.defaultHostType == "" {
		cfg.defaultHostType = "external"
	}
	if cfg.defaultHostType != "external" && cfg.defaultHostType != "managed" {
		return omnigentEndpointConfig{}, fmt.Errorf("omnigent backend: invalid %s %q (must be external or managed)", omnigentEnvHostType, cfg.defaultHostType)
	}

	if raw := strings.TrimSpace(os.Getenv(omnigentEnvMaxCostUSD)); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || v <= 0 {
			return omnigentEndpointConfig{}, fmt.Errorf("omnigent backend: invalid %s %q (must be a positive USD float)", omnigentEnvMaxCostUSD, raw)
		}
		cfg.maxCostUSD = v
	}
	if raw := strings.TrimSpace(os.Getenv(omnigentEnvAskThresholdsUSD)); raw != "" {
		parsed, err := parseFloatCSV(raw)
		if err != nil {
			return omnigentEndpointConfig{}, fmt.Errorf("omnigent backend: invalid %s %q: %w", omnigentEnvAskThresholdsUSD, raw, err)
		}
		cfg.askThresholdsUSD = parsed
	}
	if raw := strings.TrimSpace(os.Getenv(omnigentEnvArchiveOnComplete)); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return omnigentEndpointConfig{}, fmt.Errorf("omnigent backend: invalid %s %q: %w", omnigentEnvArchiveOnComplete, raw, err)
		}
		cfg.archiveOnComplete = b
	}
	return cfg, nil
}

func parseFloatCSV(raw string) ([]float64, error) {
	parts := strings.Split(raw, ",")
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("expected positive float, got %q", p)
		}
		out = append(out, v)
	}
	return out, nil
}

// omnigentHTTPClient handles bounded control-plane requests (create session,
// post event, policy attach, snapshot, interrupt, archive).
// Tuned with a high MaxIdleConnsPerHost pool so hundreds of concurrent agent
// dispatches reuse persistent keep-alive connections instead of exhausting
// ephemeral ports / listen backlogs (DefaultTransport only keeps 2 per host).
// Exported package var so tests can substitute custom transports.
var omnigentHTTPClient = &http.Client{
	Timeout: 60 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 128,
		MaxConnsPerHost:     128,
		IdleConnTimeout:     90 * time.Second,
	},
}

// omnigentStreamHTTPClient handles long-lived SSE streams with no overall
// request timeout (bounded instead by the per-execution context).
var omnigentStreamHTTPClient = &http.Client{
	Transport: &http.Transport{
		MaxIdleConns:        2048,
		MaxIdleConnsPerHost: 1024,
		IdleConnTimeout:     90 * time.Second,
	},
}

// omnigentTokenCache caches OAuth2 client_credentials tokens across concurrent
// tasks targeting the same (endpoint, clientID) tuple so 500 concurrent agent
// dispatches don't hammer POST /oauth/token.
type omnigentCachedToken struct {
	accessToken string
	expiresAt   time.Time
}

var (
	omnigentTokenMu    sync.Mutex
	omnigentTokenStore = map[string]omnigentCachedToken{}
)

type omnigentOAuthTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
}

func omnigentTokenKey(cfg omnigentEndpointConfig) string {
	return cfg.endpoint + "|" + cfg.clientID
}

// resolveOmnigentBearerToken returns a bearer token for Omnigent API calls.
// Precedence: OAuth2 client_credentials (if clientID+clientSecret configured)
// -> static MULTICA_OMNIGENT_TOKEN -> empty (unauthenticated local server).
func resolveOmnigentBearerToken(ctx context.Context, cfg omnigentEndpointConfig, forceRefresh bool) (string, error) {
	if cfg.clientID != "" && cfg.clientSecret != "" {
		key := omnigentTokenKey(cfg)
		now := time.Now()
		if !forceRefresh {
			omnigentTokenMu.Lock()
			cached, ok := omnigentTokenStore[key]
			omnigentTokenMu.Unlock()
			if ok && cached.accessToken != "" && now.Add(60*time.Second).Before(cached.expiresAt) {
				return cached.accessToken, nil
			}
		}

		form := url.Values{}
		form.Set("grant_type", "client_credentials")
		form.Set("client_id", cfg.clientID)
		form.Set("client_secret", cfg.clientSecret)

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.endpoint+"/oauth/token", strings.NewReader(form.Encode()))
		if err != nil {
			return "", fmt.Errorf("omnigent auth: build token request: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := omnigentHTTPClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("omnigent auth: token request failed: %w", err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", fmt.Errorf("omnigent auth: read token response: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("omnigent auth: POST /oauth/token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var tok omnigentOAuthTokenResponse
		if err := json.Unmarshal(raw, &tok); err != nil {
			return "", fmt.Errorf("omnigent auth: decode token response: %w", err)
		}
		if strings.TrimSpace(tok.AccessToken) == "" {
			return "", fmt.Errorf("omnigent auth: empty access_token in /oauth/token response")
		}
		ttl := time.Duration(tok.ExpiresIn) * time.Second
		if ttl <= 0 {
			ttl = 30 * time.Minute
		}
		omnigentTokenMu.Lock()
		omnigentTokenStore[key] = omnigentCachedToken{
			accessToken: tok.AccessToken,
			expiresAt:   now.Add(ttl),
		}
		omnigentTokenMu.Unlock()
		return tok.AccessToken, nil
	}
	return cfg.staticToken, nil
}

// resetOmnigentTokenCache clears cached OAuth2 tokens (primarily for tests).
func resetOmnigentTokenCache() {
	omnigentTokenMu.Lock()
	defer omnigentTokenMu.Unlock()
	omnigentTokenStore = map[string]omnigentCachedToken{}
}

// OmnigentServerInfo captures server metadata returned by GET /v1/info.
// Omnigent 0.26 reports `server_version`; `version` is kept as a fallback for
// older/mock servers.
type OmnigentServerInfo struct {
	ServerVersion               string `json:"server_version"`
	Version                     string `json:"version"`
	RequestManagedSandboxHostID bool   `json:"request_managed_sandbox_host_id"`
}

type omnigentCachedInfo struct {
	info      OmnigentServerInfo
	expiresAt time.Time
}

var (
	omnigentInfoMu    sync.Mutex
	omnigentInfoCache = map[string]omnigentCachedInfo{}
)

// probeOmnigentServerCached caches GET /v1/info per endpoint for 5 minutes so
// 1,000 concurrent managed-sandbox launches do not issue 1,000 redundant probes.
func probeOmnigentServerCached(ctx context.Context, endpoint string) (OmnigentServerInfo, error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	now := time.Now()
	omnigentInfoMu.Lock()
	if cached, ok := omnigentInfoCache[endpoint]; ok && now.Before(cached.expiresAt) {
		omnigentInfoMu.Unlock()
		return cached.info, nil
	}
	omnigentInfoMu.Unlock()

	info, err := ProbeOmnigentServer(ctx, endpoint)
	if err != nil {
		return OmnigentServerInfo{}, err
	}
	omnigentInfoMu.Lock()
	omnigentInfoCache[endpoint] = omnigentCachedInfo{
		info:      info,
		expiresAt: now.Add(5 * time.Minute),
	}
	omnigentInfoMu.Unlock()
	return info, nil
}

// ProbeOmnigentServer verifies that an Omnigent server is reachable at endpoint
// via GET /v1/info and, when credentials are configured, validates that auth
// succeeds. It is the omnigent equivalent of CLI --version detection.
func ProbeOmnigentServer(ctx context.Context, endpoint string) (OmnigentServerInfo, error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		return OmnigentServerInfo{}, fmt.Errorf("omnigent backend: empty endpoint")
	}
	if _, err := url.ParseRequestURI(endpoint); err != nil {
		return OmnigentServerInfo{}, fmt.Errorf("omnigent backend: invalid endpoint %q: %w", endpoint, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/v1/info", nil)
	if err != nil {
		return OmnigentServerInfo{}, fmt.Errorf("omnigent backend: build /v1/info request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := omnigentHTTPClient.Do(req)
	if err != nil {
		return OmnigentServerInfo{}, fmt.Errorf("omnigent backend: server unreachable: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return OmnigentServerInfo{}, fmt.Errorf("omnigent backend: read /v1/info response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return OmnigentServerInfo{}, fmt.Errorf("omnigent backend: GET /v1/info HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var info OmnigentServerInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return OmnigentServerInfo{}, fmt.Errorf("omnigent backend: decode /v1/info response: %w", err)
	}
	if strings.TrimSpace(info.Version) == "" && strings.TrimSpace(info.ServerVersion) != "" {
		info.Version = strings.TrimSpace(info.ServerVersion)
	}
	if strings.TrimSpace(info.Version) == "" {
		info.Version = "unknown"
	}
	return info, nil
}
