package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// omnigentBackend implements Backend by delegating execution to a remote
// Omnigent 0.26+ control plane over its canonical /v1/sessions + SSE protocol.
//
// Why this exists:
//   - Multica acts as the team command center (projects, priority SKIP LOCKED
//     queue, Squads, Autopilots, PR reviews, IM channels, dual-principal RBAC).
//   - Omnigent acts as the governed execution engine (cloud sandboxes, OS
//     isolation + L7 secretless egress proxy, multi-model routing, cross-vendor
//     polly sub-agents, hard USD cost_budget & CEL policies, MCP Gateway).
//
// Wire protocol (Omnigent v0.26):
//
//	GET    /v1/info                                           -> server probe
//	POST   /oauth/token                                       -> client_credentials JWT
//	GET    /v1/agents                                         -> resolve agent name -> id
//	POST   /v1/sessions                                       -> create session
//	PATCH  /v1/sessions/{id}                                  -> model_override / archive
//	POST   /v1/sessions/{id}/policies                         -> attach cost_budget / CEL
//	GET    /v1/sessions/{id}/stream                           -> live SSE stream (opened BEFORE posting turn)
//	POST   /v1/sessions/{id}/events                           -> post user message / supplement / interrupt
//	POST   /v1/sessions/{id}/elicitations/{eid}/resolve       -> resolve ASK approval gate
//	GET    /v1/sessions/{id}                                  -> snapshot usage/cost reconciliation
type omnigentBackend struct {
	cfg Config
}

type omnigentHTTPStatusError struct {
	code    int
	message string
}

func (e *omnigentHTTPStatusError) Error() string { return e.message }

// omnigentRunOptions merges process-level defaults with safe per-agent overrides
// parsed from ExecOptions.Model, ExecOptions.ExtraArgs, and ExecOptions.CustomArgs.
// Endpoint and credentials can NEVER be overridden by agent options.
type omnigentRunOptions struct {
	agentID           string
	agentName         string
	modelOverride     string
	hostID            string
	hostType          string
	sandboxProvider   string
	maxCostUSD        float64
	askThresholdsUSD  []float64
	celPolicy         string
	archiveOnComplete bool
}

// parseOmnigentModelSpec interprets ExecOptions.Model for the omnigent backend:
//   - "agent:<name>"               -> select Omnigent registered agent by name
//   - "agent:<name>@<model>"       -> select agent by name AND override its LLM model
//   - "ag_<id>"                    -> select Omnigent registered agent by ID
//   - "ag_<id>@<model>"            -> select agent by ID AND override its LLM model
//   - "<llm-model-id>"             -> keep default agent and set model_override
func parseOmnigentModelSpec(spec string) (agentID, agentName, modelOverride string) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", ""
	}
	if strings.HasPrefix(spec, "agent:") {
		rest := strings.TrimPrefix(spec, "agent:")
		name, mod, hasAt := strings.Cut(rest, "@")
		name = strings.TrimSpace(name)
		if hasAt {
			return "", name, strings.TrimSpace(mod)
		}
		return "", name, ""
	}
	if strings.HasPrefix(spec, "ag_") {
		id, mod, hasAt := strings.Cut(spec, "@")
		id = strings.TrimSpace(id)
		if hasAt {
			return id, "", strings.TrimSpace(mod)
		}
		return id, "", ""
	}
	return "", "", spec
}

func resolveOmnigentRunOptions(base omnigentEndpointConfig, opts ExecOptions) (omnigentRunOptions, error) {
	ro := omnigentRunOptions{
		agentID:           base.defaultAgentID,
		agentName:         base.defaultAgentName,
		modelOverride:     base.defaultModel,
		hostID:            base.defaultHostID,
		hostType:          base.defaultHostType,
		sandboxProvider:   base.sandboxProvider,
		maxCostUSD:        base.maxCostUSD,
		askThresholdsUSD:  append([]float64(nil), base.askThresholdsUSD...),
		celPolicy:         base.celPolicy,
		archiveOnComplete: base.archiveOnComplete,
	}

	if aid, aname, mod := parseOmnigentModelSpec(opts.Model); aid != "" || aname != "" || mod != "" {
		if aid != "" {
			ro.agentID = aid
			ro.agentName = ""
		}
		if aname != "" {
			ro.agentName = aname
			ro.agentID = ""
		}
		if mod != "" {
			ro.modelOverride = mod
		}
	}

	// Process daemon-wide ExtraArgs then per-agent CustomArgs (later wins).
	allArgs := make([]string, 0, len(opts.ExtraArgs)+len(opts.CustomArgs))
	allArgs = append(allArgs, opts.ExtraArgs...)
	allArgs = append(allArgs, opts.CustomArgs...)

	for i := 0; i < len(allArgs); i++ {
		arg := strings.TrimSpace(allArgs[i])
		if arg == "" {
			continue
		}
		key, val, hasEq := strings.Cut(arg, "=")
		nextVal := func() (string, error) {
			if hasEq {
				return strings.TrimSpace(val), nil
			}
			if i+1 >= len(allArgs) {
				return "", fmt.Errorf("omnigent backend: flag %s requires a value", key)
			}
			i++
			return strings.TrimSpace(allArgs[i]), nil
		}

		switch key {
		case "--agent-id":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			ro.agentID = v
			ro.agentName = ""
		case "--agent", "--agent-name":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			ro.agentName = v
			ro.agentID = ""
		case "--model", "--model-override":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			ro.modelOverride = v
		case "--host-id":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			ro.hostID = v
		case "--host-type":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			v = strings.ToLower(v)
			if v != "external" && v != "managed" {
				return ro, fmt.Errorf("omnigent backend: invalid --host-type %q", v)
			}
			ro.hostType = v
		case "--sandbox-provider":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			ro.sandboxProvider = v
		case "--max-cost-usd":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f <= 0 {
				return ro, fmt.Errorf("omnigent backend: invalid --max-cost-usd %q", v)
			}
			// Per-agent CustomArgs can tighten or set a budget, never raise above
			// a daemon-wide hard ceiling when one is configured.
			if base.maxCostUSD > 0 && f > base.maxCostUSD {
				f = base.maxCostUSD
			}
			ro.maxCostUSD = f
		case "--ask-thresholds-usd":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			parsed, err := parseFloatCSV(v)
			if err != nil {
				return ro, fmt.Errorf("omnigent backend: invalid --ask-thresholds-usd %q: %w", v, err)
			}
			ro.askThresholdsUSD = parsed
		case "--cel-policy":
			v, err := nextVal()
			if err != nil {
				return ro, err
			}
			ro.celPolicy = v
		case "--archive-on-complete":
			if hasEq {
				b, err := strconv.ParseBool(strings.TrimSpace(val))
				if err != nil {
					return ro, fmt.Errorf("omnigent backend: invalid --archive-on-complete %q", val)
				}
				ro.archiveOnComplete = b
			} else {
				ro.archiveOnComplete = true
			}
		case "--no-archive-on-complete":
			ro.archiveOnComplete = false
		}
	}

	return ro, nil
}

// omnigentAgentSummary represents one agent row returned by GET /v1/agents.
type omnigentAgentSummary struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Harness string `json:"harness"`
}

// omnigentAgentListResponse mirrors GET /v1/agents pagination.
type omnigentAgentListResponse struct {
	Data    []omnigentAgentSummary `json:"data"`
	HasMore bool                   `json:"has_more"`
	LastID  string                 `json:"last_id"`
}

// omnigentHost represents one connected runner host returned by GET /v1/hosts.
type omnigentHost struct {
	HostID              string         `json:"host_id"`
	Name                string         `json:"name"`
	Status              string         `json:"status"`
	SandboxProvider     string         `json:"sandbox_provider,omitempty"`
	ConfiguredHarnesses map[string]any `json:"configured_harnesses,omitempty"`
}

type omnigentHostListResponse struct {
	Hosts []omnigentHost `json:"hosts"`
}

func isOmnigentHostOnline(h omnigentHost) bool {
	return strings.TrimSpace(h.HostID) != "" && strings.EqualFold(strings.TrimSpace(h.Status), "online")
}

// omnigentHarnessStatusOnHost checks whether a host's configured_harnesses
// readiness map allows launching an agent with the given harness.
//
// Custom agent bundles may have an empty/null harness, and older/mock servers
// or custom `acp:<slug>` harnesses may not appear in configured_harnesses; in
// those cases we treat the harness as ready so valid custom agents are never
// hidden. Only an explicit non-true readiness entry (false, "binary-missing",
// "needs-auth", etc.) marks the harness unavailable.
func omnigentHarnessStatusOnHost(host omnigentHost, harness string) (bool, string) {
	h := strings.TrimSpace(harness)
	if h == "" || len(host.ConfiguredHarnesses) == 0 {
		return true, ""
	}
	raw, exists := host.ConfiguredHarnesses[h]
	if !exists {
		return true, ""
	}
	switch v := raw.(type) {
	case bool:
		if v {
			return true, ""
		}
		return false, "not configured"
	case string:
		reason := strings.TrimSpace(v)
		if reason == "" {
			reason = "not configured"
		}
		return false, reason
	default:
		return false, fmt.Sprintf("%v", v)
	}
}

// selectCandidateExternalHosts filters hosts to online external hosts suitable
// for executing external-mode sessions. When preferredHostID is set, only that
// host is returned (if online). Otherwise, non-sandbox external hosts are
// preferred over sandbox-backed hosts.
func selectCandidateExternalHosts(hosts []omnigentHost, preferredHostID string) []omnigentHost {
	preferredHostID = strings.TrimSpace(preferredHostID)
	var external, fallback []omnigentHost
	for _, h := range hosts {
		if !isOmnigentHostOnline(h) {
			continue
		}
		if preferredHostID != "" {
			if strings.TrimSpace(h.HostID) == preferredHostID {
				return []omnigentHost{h}
			}
			continue
		}
		if strings.TrimSpace(h.SandboxProvider) == "" {
			external = append(external, h)
		} else {
			fallback = append(fallback, h)
		}
	}
	if len(external) > 0 {
		return external
	}
	return fallback
}

func firstReadyHostForHarness(hosts []omnigentHost, harness string) (omnigentHost, bool, string) {
	var lastReason string
	for _, h := range hosts {
		ready, reason := omnigentHarnessStatusOnHost(h, harness)
		if ready {
			return h, true, ""
		}
		if reason != "" {
			lastReason = reason
		}
	}
	return omnigentHost{}, false, lastReason
}

type omnigentCreateSessionRequest struct {
	AgentID         string            `json:"agent_id"`
	Title           string            `json:"title,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	Workspace       string            `json:"workspace,omitempty"`
	HostID          string            `json:"host_id,omitempty"`
	HostType        string            `json:"host_type,omitempty"`
	SandboxProvider string            `json:"sandbox_provider,omitempty"`
}

type omnigentSessionSnapshot struct {
	ID            string                            `json:"id"`
	AgentID       string                            `json:"agent_id"`
	AgentName     string                            `json:"agent_name,omitempty"`
	Status        string                            `json:"status"`
	HostID        string                            `json:"host_id,omitempty"`
	LLMModel      string                            `json:"llm_model,omitempty"`
	ModelOverride string                            `json:"model_override,omitempty"`
	TotalCostUSD  *float64                          `json:"total_cost_usd,omitempty"`
	UsageByModel  map[string]omnigentWireModelUsage `json:"usage_by_model,omitempty"`
	Items         []map[string]any                  `json:"items,omitempty"`
}

type omnigentEventInput struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

type omnigentPostEventAck struct {
	Queued   bool   `json:"queued"`
	Rejected bool   `json:"rejected,omitempty"`
	Reason   string `json:"reason,omitempty"`
	ItemID   string `json:"item_id,omitempty"`
}

type omnigentCreatePolicyRequest struct {
	Name          string         `json:"name"`
	Type          string         `json:"type"`
	Handler       string         `json:"handler"`
	FactoryParams map[string]any `json:"factory_params,omitempty"`
}

// omnigentTaskPrompt builds the prompt sent to Omnigent without ever leaking
// credentials (TaskToken stays out of model-visible text; non-secret Multica
// coordinates guide the agent to use its mounted Multica MCP tools).
func omnigentTaskPrompt(prompt string, env map[string]string, opts ExecOptions) string {
	var parts []string
	if strings.TrimSpace(opts.SystemPrompt) != "" {
		parts = append(parts, strings.TrimSpace(opts.SystemPrompt))
	}
	var meta []string
	if opts.MulticaWorkspaceID != "" {
		meta = append(meta, "workspace_id="+opts.MulticaWorkspaceID)
	}
	if taskID := env["MULTICA_TASK_ID"]; taskID != "" {
		meta = append(meta, "task_id="+taskID)
	}
	if agentName := env["MULTICA_AGENT_NAME"]; agentName != "" {
		meta = append(meta, "agent_name="+agentName)
	}
	if opts.MulticaServerURL != "" {
		meta = append(meta, "multica_server_url="+opts.MulticaServerURL)
	}
	if len(meta) > 0 {
		parts = append(parts, fmt.Sprintf(
			"[Multica Orchestration Context]\n%s\nUse the mounted Multica MCP tools (when configured in the MCP Gateway) to read issue context, post progress updates, or create follow-up issues.",
			strings.Join(meta, ", "),
		))
	}
	parts = append(parts, prompt)
	return strings.Join(parts, "\n\n")
}

// parseOmnigentApprovalCommand recognizes human approval shortcuts delivered
// via Session.Supplement:
//
//	/approve [elicitation_id]  -> action "accept"
//	/deny    [elicitation_id]  -> action "decline"
//	/cancel  [elicitation_id]  -> action "cancel"
func parseOmnigentApprovalCommand(text string) (action, targetID string, ok bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", "", false
	}
	switch strings.ToLower(fields[0]) {
	case "/approve", "/accept":
		action = "accept"
	case "/deny", "/decline", "/reject":
		action = "decline"
	case "/cancel":
		action = "cancel"
	default:
		return "", "", false
	}
	if len(fields) > 1 {
		targetID = strings.TrimSpace(fields[1])
	}
	return action, targetID, true
}

func normalizeOmnigentSessionID(raw string) string {
	raw = strings.TrimSpace(raw)
	return strings.TrimPrefix(raw, "omnigent:")
}

func omnigentSessionPath(sessionID, suffix string) string {
	return "/v1/sessions/" + url.PathEscape(sessionID) + suffix
}

func (b *omnigentBackend) Execute(ctx context.Context, prompt string, opts ExecOptions) (*Session, error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("omnigent backend: prompt must not be empty")
	}
	cfg, err := resolveOmnigentConfig()
	if err != nil {
		return nil, err
	}
	runOpts, err := resolveOmnigentRunOptions(cfg, opts)
	if err != nil {
		return nil, err
	}
	logger := b.cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	runCtx, cancel := runContext(ctx, opts.Timeout)
	if err := runCtx.Err(); err != nil {
		cancel()
		return nil, err
	}

	// 1. Resolve or create the Omnigent session.
	var sessionSnap omnigentSessionSnapshot
	isResume := false
	if resumeID := normalizeOmnigentSessionID(opts.ResumeSessionID); resumeID != "" {
		if err := b.doJSON(runCtx, cfg, http.MethodGet, omnigentSessionPath(resumeID, ""), nil, &sessionSnap); err != nil {
			var statusErr *omnigentHTTPStatusError
			if errors.As(err, &statusErr) && statusErr.code == http.StatusNotFound {
				// Return a failed session with ResumeRejected=true so Multica's
				// daemon cleanly falls back to a fresh session.
				cancel()
				return omnigentRejectedResumeSession(resumeID, err), nil
			}
			cancel()
			return nil, fmt.Errorf("omnigent backend: resume session %s: %w", resumeID, err)
		}
		isResume = true
	} else {
		var (
			candidateHosts []omnigentHost
			hostsSupported bool
		)
		if runOpts.hostType == "external" {
			hosts, supported, hostsErr := b.listHosts(runCtx, cfg)
			if hostsErr != nil {
				logger.Warn("omnigent host discovery failed; continuing without host auto-selection", "error", hostsErr)
			} else if supported {
				hostsSupported = true
				candidateHosts = selectCandidateExternalHosts(hosts, runOpts.hostID)
			}
		}

		resolvedAgent, err := b.resolveAgent(runCtx, cfg, runOpts, candidateHosts, hostsSupported)
		if err != nil {
			cancel()
			return nil, err
		}
		agentID := resolvedAgent.ID
		hostID := runOpts.hostID
		if runOpts.hostType == "managed" && hostID == "" {
			if info, probeErr := probeOmnigentServerCached(runCtx, cfg.endpoint); probeErr == nil && info.RequestManagedSandboxHostID {
				// Client-minted host_id enables consistent-hash routing from the very first request.
				hostID = strings.ReplaceAll(uuid.NewString(), "-", "")
			}
		} else if runOpts.hostType == "external" && hostID == "" && hostsSupported {
			if len(candidateHosts) == 0 {
				cancel()
				return nil, fmt.Errorf(
					"omnigent backend: no online external host available on %s (start `omnigent host` or set %s)",
					cfg.endpoint, omnigentEnvHostID,
				)
			}
			matchedHost, ok, reason := firstReadyHostForHarness(candidateHosts, resolvedAgent.Harness)
			if !ok {
				cancel()
				agentLabel := resolvedAgent.Name
				if agentLabel == "" {
					agentLabel = resolvedAgent.ID
				}
				return nil, fmt.Errorf(
					"omnigent backend: agent %q (harness %q) is not ready on any online host (%s)",
					agentLabel, resolvedAgent.Harness, reason,
				)
			}
			hostID = matchedHost.HostID
		}

		labels := map[string]string{
			"multica.managed": "true",
		}
		if b.cfg.TaskID != "" {
			labels["multica.task_id"] = b.cfg.TaskID
		}
		if b.cfg.RuntimeID != "" {
			labels["multica.runtime_id"] = b.cfg.RuntimeID
		}
		if opts.MulticaWorkspaceID != "" {
			labels["multica.workspace_id"] = opts.MulticaWorkspaceID
		}
		if cfg.shardLabel != "" {
			labels["multica.shard"] = cfg.shardLabel
		}

		createReq := omnigentCreateSessionRequest{
			AgentID:         agentID,
			Title:           strings.TrimSpace(opts.ThreadName),
			Labels:          labels,
			ReasoningEffort: strings.TrimSpace(opts.ThinkingLevel),
			HostID:          hostID,
			HostType:        runOpts.hostType,
			SandboxProvider: runOpts.sandboxProvider,
		}
		if runOpts.hostType == "external" && strings.TrimSpace(opts.Cwd) != "" {
			createReq.Workspace = strings.TrimSpace(opts.Cwd)
		}
		if err := b.doJSON(runCtx, cfg, http.MethodPost, "/v1/sessions", createReq, &sessionSnap); err != nil {
			cancel()
			return nil, fmt.Errorf("omnigent backend: create session: %w", err)
		}
	}

	sessionID := sessionSnap.ID
	if sessionID == "" {
		cancel()
		return nil, fmt.Errorf("omnigent backend: server returned empty session id")
	}

	// 2. Apply per-session model override when requested.
	if runOpts.modelOverride != "" && runOpts.modelOverride != sessionSnap.ModelOverride {
		patchBody := map[string]any{"model_override": runOpts.modelOverride}
		if err := b.doJSON(runCtx, cfg, http.MethodPatch, omnigentSessionPath(sessionID, ""), patchBody, nil); err != nil {
			logger.Warn("omnigent model_override patch failed; continuing with agent default", "session_id", sessionID, "model", runOpts.modelOverride, "error", err)
		}
	}

	// 3. Attach runtime governance policies (hard USD cost_budget + optional CEL)
	// on freshly created sessions. On resume, policies already persist on the session.
	if !isResume {
		if err := b.attachSessionPolicies(runCtx, cfg, sessionID, runOpts); err != nil {
			cancel()
			return nil, fmt.Errorf("omnigent backend: attach governance policies: %w", err)
		}
	}

	// 4. Open SSE stream BEFORE posting the turn event so zero events are missed
	// (Omnigent's /stream endpoint intentionally does not buffer past events).
	streamResp, err := b.openEventStream(runCtx, cfg, sessionID)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("omnigent backend: open SSE stream: %w", err)
	}

	// 5. Post the prompt message event to kick off execution.
	fullPrompt := omnigentTaskPrompt(prompt, b.cfg.Env, opts)
	var ack omnigentPostEventAck
	if err := b.postMessageEvent(runCtx, cfg, sessionID, fullPrompt, &ack); err != nil {
		streamResp.Body.Close()
		cancel()
		return nil, fmt.Errorf("omnigent backend: post prompt event: %w", err)
	}
	if ack.Rejected {
		streamResp.Body.Close()
		cancel()
		reason := ack.Reason
		if reason == "" {
			reason = "omnigent rejected prompt event"
		}
		return nil, fmt.Errorf("omnigent backend: %s", reason)
	}

	logger.Info("omnigent session turn started",
		"session_id", sessionID,
		"agent_id", sessionSnap.AgentID,
		"host_type", runOpts.hostType,
		"resume", isResume,
		"max_cost_usd", runOpts.maxCostUSD,
	)

	msgCh := make(chan Message, 256)
	resCh := make(chan Result, 1)
	tracker := newOmnigentElicitationTracker()
	var terminalObserved atomic.Bool
	var supplementReady atomic.Bool
	supplementReady.Store(true)

	// Emit early session ID so Multica can pin resume pointers immediately.
	trySend(msgCh, Message{Type: MessageStatus, Status: "running", SessionID: "omnigent:" + sessionID})

	// Live mid-run steering + human approval resolution.
	supplementFn := func(sCtx context.Context, text string) error {
		if !supplementReady.Load() || terminalObserved.Load() {
			return fmt.Errorf("%w: omnigent session %s", ErrSupplementTurnEnded, sessionID)
		}
		if action, explicitID, isCmd := parseOmnigentApprovalCommand(text); isCmd {
			targetID, ok := tracker.ResolveTarget(explicitID)
			if !ok {
				return fmt.Errorf("omnigent backend: no pending approval elicitation to %s", action)
			}
			body := map[string]any{"action": action}
			path := omnigentSessionPath(sessionID, "/elicitations/"+url.PathEscape(targetID)+"/resolve")
			if err := b.doJSON(sCtx, cfg, http.MethodPost, path, body, nil); err != nil {
				return fmt.Errorf("omnigent backend: resolve elicitation %s: %w", targetID, err)
			}
			tracker.Remove(targetID)
			return nil
		}
		var supAck omnigentPostEventAck
		if err := b.postMessageEvent(sCtx, cfg, sessionID, text, &supAck); err != nil {
			return fmt.Errorf("omnigent backend: send supplement: %w", err)
		}
		if supAck.Rejected {
			return fmt.Errorf("omnigent backend: supplement rejected: %s", supAck.Reason)
		}
		return nil
	}

	go func() {
		defer close(msgCh)
		defer close(resCh)
		defer cancel()
		defer supplementReady.Store(false)

		startTime := time.Now()
		initialModel := runOpts.modelOverride
		if initialModel == "" {
			initialModel = sessionSnap.LLMModel
		}
		state := newOmnigentStreamState("omnigent:"+sessionID, initialModel, tracker, opts.OnUsage)

		// Close SSE body immediately when runCtx is cancelled so ReadString unblocks.
		stopCloser := context.AfterFunc(runCtx, func() {
			_ = streamResp.Body.Close()
		})
		defer stopCloser()
		defer streamResp.Body.Close()

		reader := bufio.NewReaderSize(streamResp.Body, 64*1024)
		for {
			frame, readErr := readOmnigentSSEFrame(reader)
			if readErr != nil {
				if runCtx.Err() != nil {
					if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
						state.finalStatus = "timeout"
						state.finalError = "omnigent execution timed out"
						if opts.Timeout > 0 {
							state.finalError = fmt.Sprintf("omnigent execution timed out after %s", opts.Timeout)
						}
					} else {
						state.finalStatus = "aborted"
						state.finalError = "omnigent execution cancelled"
					}
					if intErr := b.interruptSession(cfg, sessionID); intErr != nil {
						logger.Warn("omnigent interrupt failed", "session_id", sessionID, "error", intErr)
					}
				} else if !errors.Is(readErr, io.EOF) && !state.terminal {
					state.finalStatus = "failed"
					state.finalError = fmt.Sprintf("omnigent SSE stream error: %v", readErr)
				}
				break
			}
			if frame.Data == "[DONE]" {
				break
			}
			if done := state.handleEvent(frame.Data, msgCh); done {
				terminalObserved.Store(true)
				break
			}
		}

		supplementReady.Store(false)

		// Reconcile final subtree usage/cost (including spawned sub-agents) and
		// fallback output from the authoritative session snapshot.
		b.reconcileSnapshot(cfg, sessionID, state, logger)

		// Phase 3 batch sandbox reclamation: archive completed automated sessions
		// so Omnigent's managed_sandbox_reaper releases cloud pods immediately.
		if runOpts.archiveOnComplete && state.finalStatus == "completed" {
			if archErr := b.archiveSession(cfg, sessionID); archErr != nil {
				logger.Warn("omnigent archive-on-complete failed", "session_id", sessionID, "error", archErr)
			}
		}

		resCh <- Result{
			Status:     state.finalStatus,
			Output:     state.finalOutput(),
			Error:      state.finalError,
			DurationMs: time.Since(startTime).Milliseconds(),
			SessionID:  "omnigent:" + sessionID,
			Usage:      state.cloneUsage(),
		}
	}()

	return &Session{
		CleanupRequired:  true,
		Supplement:       supplementFn,
		SupplementReady:  supplementReady.Load,
		TerminalObserved: terminalObserved.Load,
		Messages:         msgCh,
		Result:           resCh,
	}, nil
}

func omnigentRejectedResumeSession(sessionID string, err error) *Session {
	msgCh := make(chan Message)
	resCh := make(chan Result, 1)
	resCh <- Result{
		Status:         "failed",
		Error:          err.Error(),
		SessionID:      "omnigent:" + sessionID,
		ResumeRejected: true,
	}
	close(msgCh)
	close(resCh)
	return &Session{
		Messages:         msgCh,
		Result:           resCh,
		TerminalObserved: func() bool { return true },
	}
}

func (b *omnigentBackend) listAgents(ctx context.Context, cfg omnigentEndpointConfig) ([]omnigentAgentSummary, error) {
	cursor := ""
	var all []omnigentAgentSummary
	for page := 0; page < 20; page++ {
		path := "/v1/agents?limit=100"
		if cursor != "" {
			path += "&after=" + url.QueryEscape(cursor)
		}
		var list omnigentAgentListResponse
		if err := b.doJSON(ctx, cfg, http.MethodGet, path, nil, &list); err != nil {
			return nil, fmt.Errorf("omnigent backend: list agents: %w", err)
		}
		all = append(all, list.Data...)
		if !list.HasMore || list.LastID == "" || list.LastID == cursor {
			break
		}
		cursor = list.LastID
	}
	return all, nil
}

// listHosts queries GET /v1/hosts on the Omnigent control plane.
// Returns (nil, false, nil) when the server does not expose /v1/hosts (404/405),
// preserving compatibility with older/mock servers.
func (b *omnigentBackend) listHosts(ctx context.Context, cfg omnigentEndpointConfig) ([]omnigentHost, bool, error) {
	var resp omnigentHostListResponse
	if err := b.doJSON(ctx, cfg, http.MethodGet, "/v1/hosts", nil, &resp); err != nil {
		var statusErr *omnigentHTTPStatusError
		if errors.As(err, &statusErr) && (statusErr.code == http.StatusNotFound || statusErr.code == http.StatusMethodNotAllowed) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("omnigent backend: list hosts: %w", err)
	}
	return resp.Hosts, true, nil
}

func (b *omnigentBackend) resolveAgentID(ctx context.Context, cfg omnigentEndpointConfig, runOpts omnigentRunOptions) (string, error) {
	resolved, err := b.resolveAgent(ctx, cfg, runOpts, nil, false)
	if err != nil {
		return "", err
	}
	return resolved.ID, nil
}

func (b *omnigentBackend) resolveAgent(
	ctx context.Context,
	cfg omnigentEndpointConfig,
	runOpts omnigentRunOptions,
	candidateHosts []omnigentHost,
	filterByHosts bool,
) (omnigentAgentSummary, error) {
	if runOpts.agentID != "" {
		// When host auto-selection is active and multiple hosts exist (or a host
		// reports readiness), opportunistically look up the agent's harness without
		// failing if /v1/agents is unavailable on minimal/mock servers.
		if filterByHosts && runOpts.hostID == "" && len(candidateHosts) > 0 {
			if agents, err := b.listAgents(ctx, cfg); err == nil {
				for _, a := range agents {
					if a.ID == runOpts.agentID {
						return a, nil
					}
				}
			}
		}
		return omnigentAgentSummary{ID: runOpts.agentID}, nil
	}

	agents, err := b.listAgents(ctx, cfg)
	if err != nil {
		return omnigentAgentSummary{}, err
	}

	targetName := runOpts.agentName
	if targetName != "" {
		for _, a := range agents {
			if a.Name == targetName && a.ID != "" {
				return a, nil
			}
		}
		return omnigentAgentSummary{}, fmt.Errorf("omnigent backend: agent %q not found on %s", targetName, cfg.endpoint)
	}

	// No explicit agent requested: when external host readiness is available,
	// pick the first agent whose harness is ready on an eligible online host
	// rather than blindly picking a server-seeded agent whose CLI is missing.
	if filterByHosts && len(candidateHosts) > 0 {
		for _, a := range agents {
			if a.ID == "" {
				continue
			}
			if _, ok, _ := firstReadyHostForHarness(candidateHosts, a.Harness); ok {
				return a, nil
			}
		}
		return omnigentAgentSummary{}, fmt.Errorf(
			"omnigent backend: no runnable agent available on online hosts at %s (configure a harness on the host or set %s)",
			cfg.endpoint, omnigentEnvAgentName,
		)
	}

	for _, a := range agents {
		if a.ID != "" {
			return a, nil
		}
	}
	return omnigentAgentSummary{}, fmt.Errorf("omnigent backend: no agents registered on %s (set %s or %s)", cfg.endpoint, omnigentEnvAgentID, omnigentEnvAgentName)
}

func (b *omnigentBackend) attachSessionPolicies(ctx context.Context, cfg omnigentEndpointConfig, sessionID string, runOpts omnigentRunOptions) error {
	if runOpts.maxCostUSD > 0 || len(runOpts.askThresholdsUSD) > 0 {
		params := map[string]any{}
		if runOpts.maxCostUSD > 0 {
			params["max_cost_usd"] = runOpts.maxCostUSD
		}
		if len(runOpts.askThresholdsUSD) > 0 {
			params["ask_thresholds_usd"] = runOpts.askThresholdsUSD
		}
		req := omnigentCreatePolicyRequest{
			Name:          "multica_cost_budget",
			Type:          "python",
			Handler:       "omnigent.policies.builtins.cost.cost_budget",
			FactoryParams: params,
		}
		if err := b.doJSON(ctx, cfg, http.MethodPost, omnigentSessionPath(sessionID, "/policies"), req, nil); err != nil {
			return fmt.Errorf("attach cost_budget policy: %w", err)
		}
	}
	if runOpts.celPolicy != "" {
		req := omnigentCreatePolicyRequest{
			Name:    "multica_cel_policy",
			Type:    "python",
			Handler: "omnigent.policies.builtins.cel.cel_policy",
			FactoryParams: map[string]any{
				"expression": runOpts.celPolicy,
			},
		}
		if err := b.doJSON(ctx, cfg, http.MethodPost, omnigentSessionPath(sessionID, "/policies"), req, nil); err != nil {
			return fmt.Errorf("attach cel_policy: %w", err)
		}
	}
	return nil
}

func (b *omnigentBackend) openEventStream(ctx context.Context, cfg omnigentEndpointConfig, sessionID string) (*http.Response, error) {
	doOpen := func(forceRefresh bool) (*http.Response, error) {
		tok, err := resolveOmnigentBearerToken(ctx, cfg, forceRefresh)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.endpoint+omnigentSessionPath(sessionID, "/stream"), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Cache-Control", "no-cache")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return omnigentStreamHTTPClient.Do(req)
	}

	var (
		resp *http.Response
		err  error
	)
	// GET /stream is read-only and idempotent; retry transient transport dial
	// errors briefly to ride out burst SYN-queue spikes when hundreds of agents
	// start simultaneously.
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 50 * time.Millisecond
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, ctx.Err()
			case <-t.C:
			}
		}
		resp, err = doOpen(false)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && cfg.clientID != "" && cfg.clientSecret != "" {
		resp.Body.Close()
		resp, err = doOpen(true)
		if err != nil {
			return nil, err
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return nil, &omnigentHTTPStatusError{
			code:    resp.StatusCode,
			message: fmt.Sprintf("GET /stream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw))),
		}
	}
	return resp, nil
}

func (b *omnigentBackend) postMessageEvent(ctx context.Context, cfg omnigentEndpointConfig, sessionID, text string, out *omnigentPostEventAck) error {
	ev := omnigentEventInput{
		Type: "message",
		Data: map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "input_text", "text": text},
			},
		},
	}
	return b.doJSON(ctx, cfg, http.MethodPost, omnigentSessionPath(sessionID, "/events"), ev, out)
}

func (b *omnigentBackend) interruptSession(cfg omnigentEndpointConfig, sessionID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ev := omnigentEventInput{
		Type: "interrupt",
		Data: map[string]any{},
	}
	return b.doJSON(ctx, cfg, http.MethodPost, omnigentSessionPath(sessionID, "/events"), ev, nil)
}

func (b *omnigentBackend) archiveSession(cfg omnigentEndpointConfig, sessionID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return b.doJSON(ctx, cfg, http.MethodPatch, omnigentSessionPath(sessionID, ""), map[string]any{"archived": true}, nil)
}

func (b *omnigentBackend) reconcileSnapshot(cfg omnigentEndpointConfig, sessionID string, state *omnigentStreamState, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var snap omnigentSessionSnapshot
	if err := b.doJSON(ctx, cfg, http.MethodGet, omnigentSessionPath(sessionID, ""), nil, &snap); err != nil {
		logger.Debug("omnigent snapshot reconciliation skipped", "session_id", sessionID, "error", err)
		return
	}
	if len(snap.UsageByModel) > 0 {
		state.applyModelUsageMap(snap.UsageByModel)
	} else if snap.TotalCostUSD != nil && *snap.TotalCostUSD > 0 {
		model := snap.ModelOverride
		if model == "" {
			model = snap.LLMModel
		}
		if model == "" {
			model = state.activeModel
		}
		if model == "" {
			model = "omnigent"
		}
		cur := state.usage[model]
		cur.CostUSDTicks = usdToTicks(*snap.TotalCostUSD)
		state.usage[model] = cur
		state.emitUsage()
	}
	if state.finalOutput() == "" && len(snap.Items) > 0 {
		for i := len(snap.Items) - 1; i >= 0; i-- {
			item := snap.Items[i]
			if itemType, _ := item["type"].(string); itemType == "message" {
				if role, _ := item["role"].(string); role == "assistant" {
					if txt := extractOutputTextFromItem(item); txt != "" {
						state.fallbackAnswer = txt
						break
					}
				}
			}
		}
	}
}

func (b *omnigentBackend) doJSON(ctx context.Context, cfg omnigentEndpointConfig, method, path string, body any, out any) error {
	var encoded []byte
	if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("omnigent backend: encode request: %w", err)
		}
	}

	attempt := func(forceRefresh bool) (int, []byte, error) {
		tok, err := resolveOmnigentBearerToken(ctx, cfg, forceRefresh)
		if err != nil {
			return 0, nil, err
		}
		var reader io.Reader
		if encoded != nil {
			reader = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, cfg.endpoint+path, reader)
		if err != nil {
			return 0, nil, fmt.Errorf("omnigent backend: build request: %w", err)
		}
		if encoded != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := omnigentHTTPClient.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("omnigent backend: %s %s: %w", method, path, err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return resp.StatusCode, nil, fmt.Errorf("omnigent backend: read %s %s: %w", method, path, err)
		}
		return resp.StatusCode, raw, nil
	}

	code, raw, err := attempt(false)
	if err != nil {
		return err
	}
	if code == http.StatusUnauthorized && cfg.clientID != "" && cfg.clientSecret != "" {
		code, raw, err = attempt(true)
		if err != nil {
			return err
		}
	}
	if code < 200 || code >= 300 {
		return &omnigentHTTPStatusError{
			code:    code,
			message: fmt.Sprintf("omnigent backend: %s %s: HTTP %d: %s", method, path, code, strings.TrimSpace(string(raw))),
		}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("omnigent backend: decode %s %s: %w", method, path, err)
	}
	return nil
}

// discoverOmnigentCatalog queries GET /v1/agents (and GET /v1/hosts for
// external-host mode) on the configured Omnigent server and surfaces runnable
// registered agents as selectable `agent:<name>` entries in Multica's model
// picker. Agents whose harness is reported unavailable on all eligible online
// external hosts (e.g. `binary-missing`, `needs-auth`, `false`) are filtered
// out so users only see runnable options. Degrades cleanly to an empty catalog
// if the server is not configured or temporarily unreachable.
func discoverOmnigentCatalog(ctx context.Context) Catalog {
	cfg, err := resolveOmnigentConfig()
	if err != nil {
		return Catalog{Models: []Model{}}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	b := &omnigentBackend{}
	agents, err := b.listAgents(probeCtx, cfg)
	if err != nil {
		return Catalog{Models: []Model{}}
	}

	var (
		candidateHosts []omnigentHost
		filterByHosts  bool
	)
	if cfg.defaultHostType != "managed" {
		if hosts, supported, hostsErr := b.listHosts(probeCtx, cfg); hostsErr == nil && supported {
			filterByHosts = true
			candidateHosts = selectCandidateExternalHosts(hosts, cfg.defaultHostID)
			if len(candidateHosts) == 0 {
				return Catalog{Models: []Model{}}
			}
		}
	}

	models := make([]Model, 0, len(agents))
	defaultIdx := -1
	for _, a := range agents {
		if strings.TrimSpace(a.Name) == "" {
			continue
		}
		if filterByHosts {
			if _, ok, _ := firstReadyHostForHarness(candidateHosts, a.Harness); !ok {
				continue
			}
		}
		label := a.Name
		if a.Harness != "" {
			label = fmt.Sprintf("%s (%s)", a.Name, a.Harness)
		}
		if (cfg.defaultAgentID != "" && a.ID == cfg.defaultAgentID) ||
			(cfg.defaultAgentName != "" && a.Name == cfg.defaultAgentName) {
			defaultIdx = len(models)
		}
		models = append(models, Model{
			ID:       "agent:" + a.Name,
			Label:    label,
			Provider: "omnigent",
		})
	}
	if len(models) > 0 {
		if defaultIdx < 0 {
			defaultIdx = 0
		}
		models[defaultIdx].Default = true
	}
	return Catalog{Models: models}
}

// Compile-time interface check.
var _ Backend = (*omnigentBackend)(nil)

// Avoid unused import warning if sync is only used in omnigent_auth.go/omnigent_sse.go.
var _ sync.Locker
