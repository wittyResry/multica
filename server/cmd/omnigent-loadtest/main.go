// Command omnigent-loadtest benchmarks and verifies the Multica -> Omnigent 0.26
// execution bridge in two modes:
//
//   - mock: runs an in-process mock Omnigent 0.26 SSE server and drives N
//     concurrent agent executions through pkg/agent ("omnigent"), reporting
//     throughput, P50/P95/P99 latencies, cost ticks, and error counts.
//   - live: runs a wire-compatibility smoke test against a real Omnigent 0.26
//     server (/v1/info, /v1/agents, POST /v1/sessions, PATCH model_override,
//     POST /policies [cost_budget + cel_policy], GET /stream SSE handshake,
//     POST /events interrupt, PATCH archived=true).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

func main() {
	mode := flag.String("mode", "mock", "execution mode: mock | live")
	endpoint := flag.String("endpoint", "", "Omnigent 0.26 base URL (required in live mode)")
	token := flag.String("token", "", "optional Bearer token for live mode")
	agentID := flag.String("agent-id", "", "optional Omnigent agent_id override for live mode")
	concurrency := flag.Int("concurrency", 200, "number of concurrent virtual agents (mock mode)")
	total := flag.Int("total", 1000, "total agent tasks to execute (mock mode)")
	turnMS := flag.Int("turn-ms", 25, "simulated LLM turn latency in ms (mock mode)")
	maxCostUSD := flag.Float64("max-cost-usd", 2.0, "max_cost_usd policy attached per session")
	archive := flag.Bool("archive", true, "archive session on completion (batch sandbox reclamation)")
	flag.Parse()

	switch strings.ToLower(strings.TrimSpace(*mode)) {
	case "mock":
		if err := runMockLoadTest(*concurrency, *total, time.Duration(*turnMS)*time.Millisecond, *maxCostUSD, *archive); err != nil {
			fmt.Fprintf(os.Stderr, "mock loadtest failed: %v\n", err)
			os.Exit(1)
		}
	case "live":
		if strings.TrimSpace(*endpoint) == "" {
			fmt.Fprintln(os.Stderr, "--endpoint is required in live mode")
			os.Exit(2)
		}
		if err := runLiveWireCheck(*endpoint, *token, *agentID, *maxCostUSD); err != nil {
			fmt.Fprintf(os.Stderr, "live wire check failed: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown --mode %q (want mock or live)\n", *mode)
		os.Exit(2)
	}
}

func runMockLoadTest(concurrency, total int, turnDelay time.Duration, maxCostUSD float64, archive bool) error {
	if concurrency < 1 {
		concurrency = 1
	}
	if total < 1 {
		total = 1
	}

	var seq atomic.Int64
	var policyCount atomic.Int64
	var archiveCount atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/info":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":                         "0.26.0-mock",
				"request_managed_sandbox_host_id": true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
			id := fmt.Sprintf("conv_lt_%d", seq.Add(1))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        id,
				"agent_id":  "ag_loadtest",
				"status":    "idle",
				"llm_model": "claude-sonnet-4-6",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/policies"):
			policyCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pol_ok"})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/sessions/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if arch, ok := body["archived"].(bool); ok && arch {
				archiveCount.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "idle"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/stream"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()
			if turnDelay > 0 {
				t := time.NewTimer(turnDelay)
				select {
				case <-r.Context().Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","delta":"completed loadtest task"}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"id":"resp","status":"completed","model":"claude-sonnet-4-6","usage":{"input_tokens":1200,"output_tokens":350,"cost_usd":0.0085}}}`)
			flusher.Flush()
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events"):
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": true})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sessions/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "conv_lt", "status": "idle"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	_ = os.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)
	_ = os.Setenv("MULTICA_OMNIGENT_AGENT_ID", "ag_loadtest")
	_ = os.Setenv("MULTICA_OMNIGENT_HOST_TYPE", "managed")
	if maxCostUSD > 0 {
		_ = os.Setenv("MULTICA_OMNIGENT_MAX_COST_USD", fmt.Sprintf("%.2f", maxCostUSD))
	}
	if archive {
		_ = os.Setenv("MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE", "true")
	} else {
		_ = os.Setenv("MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE", "false")
	}

	quietLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend, err := agent.New("omnigent", agent.Config{Logger: quietLogger})
	if err != nil {
		return err
	}

	var (
		wg         sync.WaitGroup
		latMu      sync.Mutex
		latencies  = make([]time.Duration, 0, total)
		succeeded  atomic.Int64
		failed     atomic.Int64
		totalTicks atomic.Int64
		peakActive atomic.Int64
		active     atomic.Int64
	)

	jobs := make(chan int, total)
	for i := 0; i < total; i++ {
		jobs <- i
	}
	close(jobs)

	startAll := time.Now()
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				cur := active.Add(1)
				for {
					prev := peakActive.Load()
					if cur <= prev || peakActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				t0 := time.Now()
				sess, err := backend.Execute(context.Background(), fmt.Sprintf("loadtest-job-%d", idx), agent.ExecOptions{
					MulticaWorkspaceID: "ws-loadtest",
				})
				if err != nil {
					failed.Add(1)
					active.Add(-1)
					continue
				}
				for range sess.Messages {
				}
				res := <-sess.Result
				elapsed := time.Since(t0)
				active.Add(-1)

				if res.Status == "completed" {
					succeeded.Add(1)
					for _, u := range res.Usage {
						totalTicks.Add(u.CostUSDTicks)
					}
					latMu.Lock()
					latencies = append(latencies, elapsed)
					latMu.Unlock()
				} else {
					failed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	wall := time.Since(startAll)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	pct := func(p float64) time.Duration {
		if len(latencies) == 0 {
			return 0
		}
		idx := int(float64(len(latencies)-1) * p)
		return latencies[idx]
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	throughput := float64(succeeded.Load()) / wall.Seconds()
	totalUSD := float64(totalTicks.Load()) / float64(agent.CostUSDTicksPerUSD)

	fmt.Printf("=== Multica -> Omnigent Fusion Load Test ===\n")
	fmt.Printf("Total Tasks:        %d (concurrency=%d, peak_active=%d, simulated_turn=%s)\n",
		total, concurrency, peakActive.Load(), turnDelay)
	fmt.Printf("Succeeded / Failed: %d / %d\n", succeeded.Load(), failed.Load())
	fmt.Printf("Wall Time:          %s\n", wall.Round(time.Millisecond))
	fmt.Printf("Throughput:         %.1f tasks/sec\n", throughput)
	fmt.Printf("Latency P50/P95/P99:%s / %s / %s\n",
		pct(0.50).Round(time.Microsecond), pct(0.95).Round(time.Microsecond), pct(0.99).Round(time.Microsecond))
	fmt.Printf("Policies Attached:  %d\n", policyCount.Load())
	fmt.Printf("Sessions Archived:  %d\n", archiveCount.Load())
	fmt.Printf("Tracked Spend:      $%.4f (%d ticks)\n", totalUSD, totalTicks.Load())
	fmt.Printf("Heap Alloc:         %.2f MiB (Goroutines: %d)\n", float64(mem.HeapAlloc)/(1024*1024), runtime.NumGoroutine())

	if failed.Load() > 0 {
		return fmt.Errorf("%d/%d tasks failed", failed.Load(), total)
	}
	return nil
}

// runLiveWireCheck verifies real HTTP/JSON/SSE wire compatibility against a live
// Omnigent 0.26 server without requiring an external LLM API key.
func runLiveWireCheck(endpoint, token, agentID string, maxCostUSD float64) error {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Probe /v1/info using our real ProbeOmnigentServer function.
	info, err := agent.ProbeOmnigentServer(ctx, endpoint)
	if err != nil {
		return fmt.Errorf("step 1 (GET /v1/info): %w", err)
	}
	fmt.Printf("[OK] 1. GET /v1/info -> version=%s request_managed_sandbox_host_id=%v\n",
		info.Version, info.RequestManagedSandboxHostID)

	client := &http.Client{Timeout: 15 * time.Second}
	doReq := func(method, path string, body any) (int, []byte, error) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint+path, r)
		if err != nil {
			return 0, nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return resp.StatusCode, raw, err
	}

	// 2. Discover agents via GET /v1/agents if agentID not provided.
	if agentID == "" {
		code, raw, err := doReq(http.MethodGet, "/v1/agents?limit=20", nil)
		if err != nil || code < 200 || code >= 300 {
			return fmt.Errorf("step 2 (GET /v1/agents): HTTP %d err=%v body=%s", code, err, string(raw))
		}
		var list struct {
			Data []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return fmt.Errorf("step 2 decode /v1/agents: %w", err)
		}
		if len(list.Data) == 0 {
			return fmt.Errorf("step 2: no agents registered on %s (pass --agent-id or register an agent first)", endpoint)
		}
		agentID = list.Data[0].ID
		fmt.Printf("[OK] 2. GET /v1/agents -> found %d agent(s), selected %s (%s)\n",
			len(list.Data), list.Data[0].Name, agentID)
	}

	// 3. Create session via POST /v1/sessions.
	code, raw, err := doReq(http.MethodPost, "/v1/sessions", map[string]any{
		"agent_id": agentID,
		"title":    "multica-fusion-wire-check",
		"labels": map[string]string{
			"multica.managed": "true",
			"multica.check":   "live-wire",
		},
	})
	if err != nil || code < 200 || code >= 300 {
		return fmt.Errorf("step 3 (POST /v1/sessions): HTTP %d err=%v body=%s", code, err, string(raw))
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		return fmt.Errorf("step 3 decode session: err=%v body=%s", err, string(raw))
	}
	sid := created.ID
	fmt.Printf("[OK] 3. POST /v1/sessions -> session_id=%s\n", sid)

	// 4. Attach real cost_budget policy via POST /v1/sessions/{id}/policies.
	code, raw, err = doReq(http.MethodPost, "/v1/sessions/"+sid+"/policies", map[string]any{
		"name":    "multica_cost_budget",
		"type":    "python",
		"handler": "omnigent.policies.builtins.cost.cost_budget",
		"factory_params": map[string]any{
			"max_cost_usd":       maxCostUSD,
			"ask_thresholds_usd": []float64{maxCostUSD * 0.5},
		},
	})
	if err != nil || code < 200 || code >= 300 {
		return fmt.Errorf("step 4a (POST /policies cost_budget): HTTP %d err=%v body=%s", code, err, string(raw))
	}
	fmt.Printf("[OK] 4a. POST /v1/sessions/%s/policies (cost_budget max=$%.2f)\n", sid, maxCostUSD)

	// 4b. Attach real CEL policy via POST /v1/sessions/{id}/policies.
	code, raw, err = doReq(http.MethodPost, "/v1/sessions/"+sid+"/policies", map[string]any{
		"name":    "multica_cel_policy",
		"type":    "python",
		"handler": "omnigent.policies.builtins.cel.cel_policy",
		"factory_params": map[string]any{
			"expression": `event.type == "tool_call" && event.data.name == "dangerous_op" ? {"result": "ASK", "reason": "Requires human approval"} : {"result": "ALLOW"}`,
		},
	})
	if err != nil || code < 200 || code >= 300 {
		return fmt.Errorf("step 4b (POST /policies cel_policy): HTTP %d err=%v body=%s", code, err, string(raw))
	}
	fmt.Printf("[OK] 4b. POST /v1/sessions/%s/policies (cel_policy validated by real celpy)\n", sid)

	// 5. Verify SSE handshake on GET /v1/sessions/{id}/stream.
	streamCtx, streamCancel := context.WithTimeout(ctx, 3*time.Second)
	defer streamCancel()
	sReq, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, endpoint+"/v1/sessions/"+sid+"/stream", nil)
	sReq.Header.Set("Accept", "text/event-stream")
	if token != "" {
		sReq.Header.Set("Authorization", "Bearer "+token)
	}
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		return fmt.Errorf("step 5 (GET /stream): %w", err)
	}
	ct := sResp.Header.Get("Content-Type")
	sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK || !strings.Contains(ct, "text/event-stream") {
		return fmt.Errorf("step 5 (GET /stream): HTTP %d content-type=%q", sResp.StatusCode, ct)
	}
	fmt.Printf("[OK] 5. GET /v1/sessions/%s/stream -> HTTP 200 (%s)\n", sid, ct)

	// 6. Verify interrupt control event on POST /v1/sessions/{id}/events.
	code, raw, err = doReq(http.MethodPost, "/v1/sessions/"+sid+"/events", map[string]any{
		"type": "interrupt",
		"data": map[string]any{},
	})
	if err != nil || code < 200 || code >= 300 {
		return fmt.Errorf("step 6 (POST /events interrupt): HTTP %d err=%v body=%s", code, err, string(raw))
	}
	fmt.Printf("[OK] 6. POST /v1/sessions/%s/events (interrupt) -> HTTP %d\n", sid, code)

	// 7. Verify model_override + archive via PATCH /v1/sessions/{id}.
	code, raw, err = doReq(http.MethodPatch, "/v1/sessions/"+sid, map[string]any{
		"model_override": "claude-sonnet-4-6",
	})
	if err != nil || code < 200 || code >= 300 {
		return fmt.Errorf("step 7a (PATCH model_override): HTTP %d err=%v body=%s", code, err, string(raw))
	}
	code, raw, err = doReq(http.MethodPatch, "/v1/sessions/"+sid, map[string]any{
		"archived": true,
	})
	if err != nil || code < 200 || code >= 300 {
		return fmt.Errorf("step 7b (PATCH archived=true): HTTP %d err=%v body=%s", code, err, string(raw))
	}
	fmt.Printf("[OK] 7. PATCH /v1/sessions/%s (model_override + archived=true)\n", sid)
	fmt.Println("=== ALL LIVE OMNIGENT 0.26 WIRE CHECKS PASSED ===")
	return nil
}
