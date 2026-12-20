package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOmnigentProbeServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/info" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":                         "0.26.0.dev0",
			"request_managed_sandbox_host_id": true,
		})
	}))
	defer srv.Close()

	info, err := ProbeOmnigentServer(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("ProbeOmnigentServer failed: %v", err)
	}
	if info.Version != "0.26.0.dev0" {
		t.Fatalf("version = %q, want 0.26.0.dev0", info.Version)
	}
	if !info.RequestManagedSandboxHostID {
		t.Fatalf("expected RequestManagedSandboxHostID=true")
	}

	// Unreachable endpoint should fail cleanly.
	srv.Close()
	if _, err := ProbeOmnigentServer(context.Background(), srv.URL); err == nil {
		t.Fatalf("expected error probing closed server")
	}
}

func TestOmnigentOAuthClientCredentialsCachingAndRefresh(t *testing.T) {
	resetOmnigentTokenCache()
	defer resetOmnigentTokenCache()

	var tokenCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			n := tokenCalls.Add(1)
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.Form.Get("grant_type") != "client_credentials" ||
				r.Form.Get("client_id") != "multica-bot" ||
				r.Form.Get("client_secret") != "super-secret" {
				http.Error(w, "invalid client", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("jwt-token-%d", n),
				"token_type":   "bearer",
				"expires_in":   3600,
			})
		case "/v1/agents":
			auth := r.Header.Get("Authorization")
			if auth == "Bearer jwt-token-1" {
				// Simulate expired/revoked token once to verify transparent 401 refresh.
				http.Error(w, "expired", http.StatusUnauthorized)
				return
			}
			if auth != "Bearer jwt-token-2" {
				http.Error(w, "unexpected token "+auth, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "ag_polly", "name": "polly", "harness": "claude-sdk"},
				},
				"has_more": false,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := omnigentEndpointConfig{
		endpoint:     srv.URL,
		clientID:     "multica-bot",
		clientSecret: "super-secret",
	}

	// First call fetches token #1; second call reuses cache.
	tok1, err := resolveOmnigentBearerToken(context.Background(), cfg, false)
	if err != nil || tok1 != "jwt-token-1" {
		t.Fatalf("tok1 = %q, err = %v", tok1, err)
	}
	tok1Cached, err := resolveOmnigentBearerToken(context.Background(), cfg, false)
	if err != nil || tok1Cached != "jwt-token-1" {
		t.Fatalf("tok1Cached = %q, err = %v", tok1Cached, err)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected 1 cached token call, got %d", got)
	}

	// Calling /v1/agents gets 401 on jwt-token-1, refreshes to jwt-token-2, succeeds.
	b := &omnigentBackend{}
	agentID, err := b.resolveAgentID(context.Background(), cfg, omnigentRunOptions{agentName: "polly"})
	if err != nil {
		t.Fatalf("resolveAgentID failed: %v", err)
	}
	if agentID != "ag_polly" {
		t.Fatalf("agentID = %q, want ag_polly", agentID)
	}
	if got := tokenCalls.Load(); got != 2 {
		t.Fatalf("expected 2 token calls after 401 refresh, got %d", got)
	}
}

func TestOmnigentExecuteFullLifecycleWithPoliciesAndUsage(t *testing.T) {
	resetOmnigentTokenCache()

	var (
		mu              sync.Mutex
		createdBody     map[string]any
		patchedModels   []string
		archivedCalled  bool
		attachedPols    []omnigentCreatePolicyRequest
		streamOpenedCh  = make(chan struct{})
		promptPostedCh  = make(chan string, 1)
		streamOpenFirst atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/info" && r.Header.Get("Authorization") != "Bearer test-static-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/info":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":                         "0.26.0.dev0",
				"request_managed_sandbox_host_id": true,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agents":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "ag_coder", "name": "polly", "harness": "claude-sdk"},
				},
				"has_more": false,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdBody = body
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "conv_e2e_001",
				"agent_id":   "ag_coder",
				"status":     "idle",
				"created_at": time.Now().Unix(),
				"llm_model":  "claude-sonnet-4-6",
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/sessions/conv_e2e_001":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if m, ok := body["model_override"].(string); ok {
				patchedModels = append(patchedModels, m)
			}
			if arch, ok := body["archived"].(bool); ok && arch {
				archivedCalled = true
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "conv_e2e_001", "status": "idle"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions/conv_e2e_001/policies":
			var pol omnigentCreatePolicyRequest
			_ = json.NewDecoder(r.Body).Decode(&pol)
			mu.Lock()
			attachedPols = append(attachedPols, pol)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pol_1", "name": pol.Name})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_e2e_001/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()
			select {
			case <-streamOpenedCh:
			default:
				close(streamOpenedCh)
			}

			// Wait until prompt arrives so we simulate real turn streaming.
			<-promptPostedCh
			events := []string{
				`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"claude-opus-4-6"}}`,
				`{"type":"response.reasoning_text.delta","delta":"Checking repository layout..."}`,
				`{"type":"response.output_item.done","item":{"type":"function_call","name":"Bash","call_id":"call_1","arguments":"{\"command\":\"go test ./...\"}"}}`,
				`{"type":"response.output_item.done","item":{"type":"function_call_output","call_id":"call_1","output":"PASS"}}`,
				`{"type":"response.output_text.delta","delta":"Implemented the feature "}`,
				`{"type":"response.output_text.delta","delta":"and all tests pass."}`,
				`{"type":"session.usage","conversation_id":"conv_e2e_001","total_cost_usd":0.125,"usage_by_model":{"claude-opus-4-6":{"input_tokens":4000,"output_tokens":1200,"cache_read_input_tokens":800,"total_cost_usd":0.125}}}`,
				`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"claude-opus-4-6"}}`,
			}
			for _, ev := range events {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
				flusher.Flush()
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions/conv_e2e_001/events":
			select {
			case <-streamOpenedCh:
				streamOpenFirst.Store(true)
			default:
			}
			var ev omnigentEventInput
			_ = json.NewDecoder(r.Body).Decode(&ev)
			promptPostedCh <- ev.Type
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": true, "item_id": "item_1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_e2e_001":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "conv_e2e_001",
				"agent_id":       "ag_coder",
				"status":         "idle",
				"total_cost_usd": 0.125,
				"usage_by_model": map[string]any{
					"claude-opus-4-6": map[string]any{
						"input_tokens":            4000,
						"output_tokens":           1200,
						"cache_read_input_tokens": 800,
						"total_cost_usd":          0.125,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)
	t.Setenv("MULTICA_OMNIGENT_TOKEN", "test-static-tok")
	t.Setenv("MULTICA_OMNIGENT_HOST_TYPE", "managed")
	t.Setenv("MULTICA_OMNIGENT_SANDBOX_PROVIDER", "agent_sandbox")
	t.Setenv("MULTICA_OMNIGENT_MAX_COST_USD", "5.0")
	t.Setenv("MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE", "true")
	t.Setenv("MULTICA_OMNIGENT_SHARD", "pool-a")

	var liveUsageSeen atomic.Bool
	b, err := New("omnigent", Config{
		TaskID:    "task-42",
		RuntimeID: "rt-1",
		Env: map[string]string{
			// Attempted SSRF override via agent custom_env MUST be ignored.
			"MULTICA_OMNIGENT_ENDPOINT": "http://169.254.169.254/evil",
			"MULTICA_TASK_ID":           "task-42",
		},
	})
	if err != nil {
		t.Fatalf("New(omnigent): %v", err)
	}

	sess, err := b.Execute(context.Background(), "Implement Omnigent fusion", ExecOptions{
		Model:              "agent:polly@claude-opus-4-6",
		MulticaWorkspaceID: "ws-99",
		MulticaServerURL:   "https://multica.local",
		TaskToken:          "mat_secret_must_not_enter_prompt",
		ThinkingLevel:      "high",
		CustomArgs: []string{
			"--max-cost-usd=2.5",
			"--ask-thresholds-usd=1.0,2.0",
			`--cel-policy=tool.name != "rm_rf"`,
		},
		OnUsage: func(u map[string]TokenUsage) {
			if tu, ok := u["claude-opus-4-6"]; ok && tu.CostUSDTicks == 1_250_000_000 {
				liveUsageSeen.Store(true)
			}
		},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}

	var gotThinking, gotToolUse, gotToolResult bool
	for msg := range sess.Messages {
		switch msg.Type {
		case MessageThinking:
			if strings.Contains(msg.Content, "Checking repository") {
				gotThinking = true
			}
		case MessageToolUse:
			if msg.Tool == "Bash" && msg.CallID == "call_1" {
				gotToolUse = true
			}
		case MessageToolResult:
			if msg.Tool == "Bash" && msg.Output == "PASS" {
				gotToolResult = true
			}
		}
	}
	res := <-sess.Result

	if !streamOpenFirst.Load() {
		t.Fatalf("SSE /stream MUST be opened before POST /events")
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, err = %q, want completed", res.Status, res.Error)
	}
	if res.Output != "Implemented the feature and all tests pass." {
		t.Fatalf("output = %q", res.Output)
	}
	if res.SessionID != "omnigent:conv_e2e_001" {
		t.Fatalf("sessionID = %q", res.SessionID)
	}
	if !gotThinking || !gotToolUse || !gotToolResult {
		t.Fatalf("missing streamed message kinds: thinking=%v toolUse=%v toolResult=%v", gotThinking, gotToolUse, gotToolResult)
	}
	if !liveUsageSeen.Load() {
		t.Fatalf("expected live OnUsage callback with exact CostUSDTicks")
	}
	tu := res.Usage["claude-opus-4-6"]
	if tu.InputTokens != 4000 || tu.OutputTokens != 1200 || tu.CacheReadTokens != 800 || tu.CostUSDTicks != 1_250_000_000 {
		t.Fatalf("unexpected usage: %+v", tu)
	}

	mu.Lock()
	defer mu.Unlock()
	if createdBody["host_type"] != "managed" || createdBody["sandbox_provider"] != "agent_sandbox" {
		t.Fatalf("unexpected create session host config: %+v", createdBody)
	}
	if hid, _ := createdBody["host_id"].(string); len(hid) != 32 {
		t.Fatalf("expected 32-hex client-minted host_id for managed sandbox, got %q", hid)
	}
	if len(patchedModels) != 1 || patchedModels[0] != "claude-opus-4-6" {
		t.Fatalf("expected model_override patch, got %v", patchedModels)
	}
	if len(attachedPols) != 2 {
		t.Fatalf("expected 2 attached governance policies (cost_budget + cel_policy), got %d", len(attachedPols))
	}
	if attachedPols[0].Handler != "omnigent.policies.builtins.cost.cost_budget" ||
		attachedPols[0].FactoryParams["max_cost_usd"] != 2.5 {
		t.Fatalf("unexpected cost_budget policy: %+v", attachedPols[0])
	}
	if attachedPols[1].Handler != "omnigent.policies.builtins.cel.cel_policy" {
		t.Fatalf("unexpected cel_policy: %+v", attachedPols[1])
	}
	if !archivedCalled {
		t.Fatalf("expected PATCH {archived: true} on completion for batch sandbox reclamation")
	}
}

func TestOmnigentSupplementSteeringAndApprovalBridge(t *testing.T) {
	var (
		mu             sync.Mutex
		resolvedPath   string
		resolvedAction string
		steerMessages  []string
		elicitationCh  = make(chan struct{})
		releaseTurnCh  = make(chan struct{})
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "conv_steer", "agent_id": "ag_1", "status": "idle"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_steer/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.elicitation_request","elicitation_id":"elicit_777","params":{"message":"Allow git push to main?"}}`)
			flusher.Flush()
			close(elicitationCh)
			<-releaseTurnCh
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.elicitation_resolved","elicitation_id":"elicit_777","action":"accept"}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","delta":"Approved and done."}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"id":"r1","status":"completed"}}`)
			flusher.Flush()
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions/conv_steer/events":
			var ev omnigentEventInput
			_ = json.NewDecoder(r.Body).Decode(&ev)
			if content, ok := ev.Data["content"].([]any); ok && len(content) > 0 {
				if blk, ok := content[0].(map[string]any); ok {
					if txt, _ := blk["text"].(string); strings.Contains(txt, "also update README") {
						mu.Lock()
						steerMessages = append(steerMessages, txt)
						mu.Unlock()
					}
				}
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions/conv_steer/elicitations/elicit_777/resolve":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			resolvedPath = r.URL.Path
			resolvedAction, _ = body["action"].(string)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": false})
			close(releaseTurnCh)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_steer":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "conv_steer", "status": "idle"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)
	t.Setenv("MULTICA_OMNIGENT_AGENT_ID", "ag_1")

	b := &omnigentBackend{}
	sess, err := b.Execute(context.Background(), "Deploy release", ExecOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	<-elicitationCh
	// Wait briefly until notice arrives on msgCh so tracker has registered elicit_777.
	sawNotice := false
	deadline := time.After(3 * time.Second)
	for !sawNotice {
		select {
		case msg := <-sess.Messages:
			if msg.Type == MessageNotice && strings.Contains(msg.Content, "elicit_777") {
				sawNotice = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for approval notice")
		}
	}

	if !sess.SupplementReady() {
		t.Fatalf("expected SupplementReady() == true during live turn")
	}
	if err := sess.Supplement(context.Background(), "also update README"); err != nil {
		t.Fatalf("Supplement steering failed: %v", err)
	}
	// Approve without copying the ID — should automatically resolve latest pending elicitation.
	if err := sess.Supplement(context.Background(), "/approve"); err != nil {
		t.Fatalf("Supplement /approve failed: %v", err)
	}

	for range sess.Messages {
	}
	res := <-sess.Result
	if res.Status != "completed" || res.Output != "Approved and done." {
		t.Fatalf("unexpected result: %+v", res)
	}

	mu.Lock()
	defer mu.Unlock()
	if resolvedPath != "/v1/sessions/conv_steer/elicitations/elicit_777/resolve" || resolvedAction != "accept" {
		t.Fatalf("elicitation resolution mismatch: path=%q action=%q", resolvedPath, resolvedAction)
	}
	if len(steerMessages) != 1 {
		t.Fatalf("expected 1 steering message, got %d", len(steerMessages))
	}
}

func TestOmnigentExecuteResumeAndCancel(t *testing.T) {
	var interrupted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_live":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "conv_live", "agent_id": "ag_1", "status": "idle"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_live/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions/conv_live/events":
			var ev omnigentEventInput
			_ = json.NewDecoder(r.Body).Decode(&ev)
			if ev.Type == "interrupt" {
				interrupted.Store(true)
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": ev.Type != "interrupt"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)
	t.Setenv("MULTICA_OMNIGENT_AGENT_ID", "ag_1")

	b := &omnigentBackend{}
	// 1. Missing session returns ResumeRejected=true.
	sess404, err := b.Execute(context.Background(), "continue", ExecOptions{ResumeSessionID: "omnigent:conv_missing"})
	if err != nil {
		t.Fatalf("Execute resume 404 returned err: %v", err)
	}
	res404 := <-sess404.Result
	if !res404.ResumeRejected || res404.Status != "failed" {
		t.Fatalf("expected ResumeRejected=true, got %+v", res404)
	}

	// 2. Cancelling active resumed session sends {"type": "interrupt"}.
	ctx, cancel := context.WithCancel(context.Background())
	sessLive, err := b.Execute(ctx, "long running work", ExecOptions{ResumeSessionID: "omnigent:conv_live"})
	if err != nil {
		t.Fatalf("Execute live resume: %v", err)
	}
	cancel()
	for range sessLive.Messages {
	}
	resLive := <-sessLive.Result
	if resLive.Status != "aborted" {
		t.Fatalf("expected aborted status on cancel, got %+v", resLive)
	}
	if !interrupted.Load() {
		t.Fatalf("expected POST /events with type=interrupt on cancellation")
	}
}

func TestOmnigentSecurityAndBudgetCeiling(t *testing.T) {
	base := omnigentEndpointConfig{
		endpoint:   "https://omnigent.internal",
		maxCostUSD: 3.0,
	}
	ro, err := resolveOmnigentRunOptions(base, ExecOptions{
		Model:      "agent:polly@gpt-5",
		CustomArgs: []string{"--max-cost-usd=99.0"}, // Must be clamped to daemon ceiling 3.0
	})
	if err != nil {
		t.Fatalf("resolveOmnigentRunOptions: %v", err)
	}
	if ro.agentName != "polly" || ro.modelOverride != "gpt-5" {
		t.Fatalf("unexpected model spec parse: %+v", ro)
	}
	if ro.maxCostUSD != 3.0 {
		t.Fatalf("expected daemon maxCostUSD ceiling 3.0 to clamp 99.0, got %v", ro.maxCostUSD)
	}

	// Ensure TaskToken is NEVER interpolated into model-visible prompt text.
	p := omnigentTaskPrompt("Do work", map[string]string{"MULTICA_TASK_ID": "t1"}, ExecOptions{
		TaskToken:          "mat_top_secret_token",
		MulticaWorkspaceID: "ws_1",
	})
	if strings.Contains(p, "mat_top_secret_token") {
		t.Fatalf("TaskToken leaked into omnigentTaskPrompt")
	}
}

func TestOmnigentDiscoverCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "ag_1", "name": "polly", "harness": "claude-sdk"},
				{"id": "ag_2", "name": "codex-reviewer", "harness": "codex-native"},
			},
			"has_more": false,
		})
	}))
	defer srv.Close()

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)
	cat, err := ListModels(context.Background(), "omnigent", Command{})
	if err != nil {
		t.Fatalf("ListModels(omnigent): %v", err)
	}
	if len(cat.Models) != 2 || cat.Models[0].ID != "agent:polly" || cat.Models[1].ID != "agent:codex-reviewer" {
		t.Fatalf("unexpected catalog: %+v", cat.Models)
	}
}

func TestOmnigentDiscoverCatalogFiltersUnreadyHarnesses(t *testing.T) {
	var hostsPayload []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/agents":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "ag_genie", "name": "genie", "harness": "genie"},
					{"id": "ag_jcode", "name": "jcode", "harness": "jcode"},
					{"id": "ag_agy_oauth", "name": "antigravity", "harness": "antigravity"},
					{"id": "ag_claude", "name": "claude-native-ui", "harness": "claude-native"},
					{"id": "ag_polly", "name": "polly", "harness": "claude-sdk"},
					{"id": "ag_gene", "name": "gene", "harness": nil},
				},
				"has_more": false,
			})
		case "/v1/hosts":
			_ = json.NewEncoder(w).Encode(map[string]any{"hosts": hostsPayload})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)

	// 1. With one online host, only agents whose harness is ready (or null) appear.
	hostsPayload = []map[string]any{
		{
			"host_id": "host_offline",
			"name":    "offline-box",
			"status":  "offline",
			"configured_harnesses": map[string]any{
				"genie": true,
			},
		},
		{
			"host_id": "host_local",
			"name":    "macbook.local",
			"status":  "online",
			"configured_harnesses": map[string]any{
				"genie":         "binary-missing",
				"jcode":         false,
				"antigravity":   "needs-auth",
				"claude-native": true,
				"claude-sdk":    true,
			},
		},
	}

	cat, err := ListModels(context.Background(), "omnigent", Command{})
	if err != nil {
		t.Fatalf("ListModels(omnigent): %v", err)
	}
	if len(cat.Models) != 3 {
		t.Fatalf("got %d models (%+v), want 3 runnable models", len(cat.Models), cat.Models)
	}
	wantIDs := []string{"agent:claude-native-ui", "agent:polly", "agent:gene"}
	for i, want := range wantIDs {
		if cat.Models[i].ID != want {
			t.Fatalf("model[%d].ID = %q, want %q", i, cat.Models[i].ID, want)
		}
	}
	if !cat.Models[0].Default || cat.Models[1].Default || cat.Models[2].Default {
		t.Fatalf("expected only first runnable model to be default, got %+v", cat.Models)
	}

	// 2. When no external hosts are online, catalog degrades to empty.
	hostsPayload = []map[string]any{
		{"host_id": "host_offline", "name": "offline-box", "status": "offline"},
	}
	catEmpty, err := ListModels(context.Background(), "omnigent", Command{})
	if err != nil {
		t.Fatalf("ListModels(omnigent) offline hosts: %v", err)
	}
	if len(catEmpty.Models) != 0 {
		t.Fatalf("expected empty catalog when no hosts are online, got %+v", catEmpty.Models)
	}
}

func TestOmnigentExecuteAutoSelectsRunnableAgentAndExternalHost(t *testing.T) {
	var (
		mu          sync.Mutex
		createdBody map[string]any
		hosts       []map[string]any
	)
	hosts = []map[string]any{
		{
			"host_id": "host_offline",
			"name":    "offline",
			"status":  "offline",
			"configured_harnesses": map[string]any{
				"genie": true,
			},
		},
		{
			"host_id": "host_online_1",
			"name":    "macbook.local",
			"status":  "online",
			"configured_harnesses": map[string]any{
				"genie":         "binary-missing",
				"claude-native": true,
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/hosts":
			mu.Lock()
			h := hosts
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"hosts": h})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agents":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "ag_genie", "name": "genie", "harness": "genie"},
					{"id": "ag_claude", "name": "claude-native-ui", "harness": "claude-native"},
				},
				"has_more": false,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdBody = body
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "conv_auto_1",
				"agent_id": body["agent_id"],
				"host_id":  body["host_id"],
				"status":   "idle",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_auto_1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","delta":"hello from local host"}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"id":"r1","status":"completed"}}`)
			flusher.Flush()
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions/conv_auto_1/events":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": true})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sessions/conv_auto_1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "conv_auto_1", "status": "idle"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)

	b := &omnigentBackend{}

	// 1. Unspecified model & host_id auto-picks runnable claude-native-ui + host_online_1.
	sess, err := b.Execute(context.Background(), "say hi", ExecOptions{Cwd: "/tmp/work"})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	for range sess.Messages {
	}
	res := <-sess.Result
	if res.Status != "completed" || res.Output != "hello from local host" {
		t.Fatalf("unexpected result: %+v", res)
	}
	mu.Lock()
	gotAgent, _ := createdBody["agent_id"].(string)
	gotHost, _ := createdBody["host_id"].(string)
	gotHostType, _ := createdBody["host_type"].(string)
	mu.Unlock()
	if gotAgent != "ag_claude" || gotHost != "host_online_1" || gotHostType != "external" {
		t.Fatalf("created session = agent_id:%q host_id:%q host_type:%q, want ag_claude / host_online_1 / external",
			gotAgent, gotHost, gotHostType)
	}

	// 2. Explicitly picking an unready agent returns a clear error instead of 503.
	if _, err := b.Execute(context.Background(), "say hi", ExecOptions{Model: "agent:genie"}); err == nil || !strings.Contains(err.Error(), "binary-missing") {
		t.Fatalf("expected binary-missing error for agent:genie, got %v", err)
	}

	// 3. No online hosts returns a clear error instead of creating an unbound session.
	mu.Lock()
	hosts = []map[string]any{{"host_id": "host_offline", "name": "offline", "status": "offline"}}
	mu.Unlock()
	if _, err := b.Execute(context.Background(), "say hi", ExecOptions{}); err == nil || !strings.Contains(err.Error(), "no online external host") {
		t.Fatalf("expected no online external host error, got %v", err)
	}
}

// TestOmnigentHighConcurrencyFanOut verifies 200 concurrent Omnigent executions
// complete cleanly with zero data races under `go test -race`.
func TestOmnigentHighConcurrencyFanOut(t *testing.T) {
	var seq atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			id := fmt.Sprintf("conv_fan_%d", seq.Add(1))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "agent_id": "ag_swarm", "status": "idle"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/stream"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","delta":"ok"}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"id":"r","status":"completed","model":"claude-sonnet-4-6","usage":{"input_tokens":100,"output_tokens":50,"cost_usd":0.001}}}`)
			flusher.Flush()
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events"):
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": true})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sessions/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "conv", "status": "idle"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)
	t.Setenv("MULTICA_OMNIGENT_AGENT_ID", "ag_swarm")

	const total = 200
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var totalTicks atomic.Int64

	b := &omnigentBackend{}
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sess, err := b.Execute(context.Background(), fmt.Sprintf("task-%d", idx), ExecOptions{})
			if err != nil {
				t.Errorf("task %d Execute err: %v", idx, err)
				return
			}
			for range sess.Messages {
			}
			res := <-sess.Result
			if res.Status != "completed" || res.Output != "ok" {
				t.Errorf("task %d bad result: %+v", idx, res)
				return
			}
			for _, u := range res.Usage {
				totalTicks.Add(u.CostUSDTicks)
			}
			succeeded.Add(1)
		}(i)
	}
	wg.Wait()

	if got := succeeded.Load(); got != total {
		t.Fatalf("succeeded = %d, want %d", got, total)
	}
	// 200 * $0.001 = $0.20 = 2_000_000_000 ticks
	if got := totalTicks.Load(); got != 2_000_000_000 {
		t.Fatalf("totalTicks = %d, want 2000000000", got)
	}
}
