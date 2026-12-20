package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
)

// omnigentSSEFrame represents one decoded Server-Sent Event frame from
// GET /v1/sessions/{session_id}/stream.
type omnigentSSEFrame struct {
	Event string
	Data  string
	ID    string
}

// readOmnigentSSEFrame reads the next SSE frame from r. Unlike bufio.Scanner,
// bufio.Reader has no 64 KiB token limit, so large tool outputs or snapshots
// never truncate the stream. Returns io.EOF cleanly when the stream ends.
func readOmnigentSSEFrame(r *bufio.Reader) (omnigentSSEFrame, error) {
	var frame omnigentSSEFrame
	var dataLines []string
	hasContent := false

	for {
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return omnigentSSEFrame{}, err
		}
		trimmed := strings.TrimRight(line, "\r\n")

		if trimmed == "" {
			if hasContent {
				frame.Data = strings.Join(dataLines, "\n")
				return frame, nil
			}
			if err == io.EOF {
				return omnigentSSEFrame{}, io.EOF
			}
			continue
		}

		// SSE comment line (e.g. ": keep-alive")
		if strings.HasPrefix(trimmed, ":") {
			if err == io.EOF {
				if hasContent {
					frame.Data = strings.Join(dataLines, "\n")
					return frame, nil
				}
				return omnigentSSEFrame{}, io.EOF
			}
			continue
		}

		field, value, found := strings.Cut(trimmed, ":")
		if found && strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "event":
			frame.Event = value
			hasContent = true
		case "data":
			dataLines = append(dataLines, value)
			hasContent = true
		case "id":
			frame.ID = value
			hasContent = true
		}

		if err == io.EOF {
			if hasContent {
				frame.Data = strings.Join(dataLines, "\n")
				return frame, nil
			}
			return omnigentSSEFrame{}, io.EOF
		}
	}
}

// Wire structs matching omnigent/server/schemas.py (v0.26).
type omnigentWireUsage struct {
	InputTokens              int64    `json:"input_tokens"`
	OutputTokens             int64    `json:"output_tokens"`
	TotalTokens              int64    `json:"total_tokens"`
	CacheReadInputTokens     int64    `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64    `json:"cache_creation_input_tokens"`
	Model                    string   `json:"model,omitempty"`
	CostUSD                  *float64 `json:"cost_usd,omitempty"`
}

type omnigentWireModelUsage struct {
	InputTokens              *int64   `json:"input_tokens,omitempty"`
	OutputTokens             *int64   `json:"output_tokens,omitempty"`
	TotalTokens              *int64   `json:"total_tokens,omitempty"`
	CacheReadInputTokens     *int64   `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens *int64   `json:"cache_creation_input_tokens,omitempty"`
	TotalCostUSD             *float64 `json:"total_cost_usd,omitempty"`
}

type omnigentWireErrorDetail struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

type omnigentWireIncompleteDetails struct {
	Reason string `json:"reason,omitempty"`
}

type omnigentWireResponseObject struct {
	ID                string                         `json:"id,omitempty"`
	Status            string                         `json:"status,omitempty"`
	Model             string                         `json:"model,omitempty"`
	Output            []map[string]any               `json:"output,omitempty"`
	Usage             *omnigentWireUsage             `json:"usage,omitempty"`
	Error             *omnigentWireErrorDetail       `json:"error,omitempty"`
	IncompleteDetails *omnigentWireIncompleteDetails `json:"incomplete_details,omitempty"`
}

type omnigentWireElicitationParams struct {
	Message string         `json:"message,omitempty"`
	Mode    string         `json:"mode,omitempty"`
	Meta    map[string]any `json:"_meta,omitempty"`
}

type omnigentWireStreamEvent struct {
	Type           string                          `json:"type"`
	Delta          string                          `json:"delta,omitempty"`
	CallID         string                          `json:"call_id,omitempty"`
	Item           map[string]any                  `json:"item,omitempty"`
	Status         string                          `json:"status,omitempty"`
	Model          string                          `json:"model,omitempty"`
	Reason         string                          `json:"reason,omitempty"`
	Phase          string                          `json:"phase,omitempty"`
	Error          *omnigentWireErrorDetail        `json:"error,omitempty"`
	Response       *omnigentWireResponseObject     `json:"response,omitempty"`
	TotalCostUSD   *float64                        `json:"total_cost_usd,omitempty"`
	UsageByModel   map[string]omnigentWireModelUsage `json:"usage_by_model,omitempty"`
	ElicitationID  string                          `json:"elicitation_id,omitempty"`
	Action         string                          `json:"action,omitempty"`
	Params         *omnigentWireElicitationParams  `json:"params,omitempty"`
	ConversationID string                          `json:"conversation_id,omitempty"`
}

// omnigentElicitationTracker tracks currently outstanding approval prompts so
// human replies like "/approve" or "/deny" can resolve the latest (or named)
// elicitation without requiring users to copy long IDs.
type omnigentElicitationTracker struct {
	mu      sync.Mutex
	order   []string
	pending map[string]string // elicitation_id -> human summary
}

func newOmnigentElicitationTracker() *omnigentElicitationTracker {
	return &omnigentElicitationTracker{
		pending: make(map[string]string),
	}
}

func (t *omnigentElicitationTracker) Add(id, summary string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.pending[id]; !exists {
		t.order = append(t.order, id)
	}
	t.pending[id] = summary
}

func (t *omnigentElicitationTracker) Remove(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pending, id)
	filtered := t.order[:0]
	for _, existing := range t.order {
		if existing != id {
			filtered = append(filtered, existing)
		}
	}
	t.order = filtered
}

func (t *omnigentElicitationTracker) ResolveTarget(explicitID string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if explicitID != "" {
		if _, ok := t.pending[explicitID]; ok {
			return explicitID, true
		}
		// Allow explicit ID even if arrived out of order.
		return explicitID, true
	}
	if len(t.order) == 0 {
		return "", false
	}
	return t.order[len(t.order)-1], true
}

// omnigentStreamState folds Omnigent 0.26 SSE events into Multica Messages,
// cumulative TokenUsage, and terminal turn outcomes.
type omnigentStreamState struct {
	sessionID       string
	activeModel     string
	output          strings.Builder
	fallbackAnswer  string
	usage           map[string]TokenUsage
	usageHasSubtree bool
	seenToolCalls   map[string]string // call_id -> tool name
	elicitations    *omnigentElicitationTracker
	onUsage         func(map[string]TokenUsage)

	turnStarted bool
	terminal    bool
	finalStatus string
	finalError  string
}

func newOmnigentStreamState(sessionID, initialModel string, tracker *omnigentElicitationTracker, onUsage func(map[string]TokenUsage)) *omnigentStreamState {
	return &omnigentStreamState{
		sessionID:     sessionID,
		activeModel:   initialModel,
		usage:         make(map[string]TokenUsage),
		seenToolCalls: make(map[string]string),
		elicitations:  tracker,
		onUsage:       onUsage,
		finalStatus:   "completed",
	}
}

func usdToTicks(usd float64) int64 {
	if usd <= 0 {
		return 0
	}
	return int64(math.Round(usd * float64(CostUSDTicksPerUSD)))
}

func (s *omnigentStreamState) cloneUsage() map[string]TokenUsage {
	if len(s.usage) == 0 {
		return nil
	}
	out := make(map[string]TokenUsage, len(s.usage))
	for k, v := range s.usage {
		out[k] = v
	}
	return out
}

func (s *omnigentStreamState) emitUsage() {
	if s.onUsage == nil || len(s.usage) == 0 {
		return
	}
	s.onUsage(s.cloneUsage())
}

func (s *omnigentStreamState) applyModelUsageMap(m map[string]omnigentWireModelUsage) {
	if len(m) == 0 {
		return
	}
	s.usageHasSubtree = true
	for model, u := range m {
		if model == "" {
			model = s.activeModel
		}
		if model == "" {
			model = "omnigent"
		}
		tu := TokenUsage{}
		if u.InputTokens != nil {
			tu.InputTokens = *u.InputTokens
		}
		if u.OutputTokens != nil {
			tu.OutputTokens = *u.OutputTokens
		}
		if u.CacheReadInputTokens != nil {
			tu.CacheReadTokens = *u.CacheReadInputTokens
		}
		if u.CacheCreationInputTokens != nil {
			tu.CacheWriteTokens = *u.CacheCreationInputTokens
		}
		if u.TotalCostUSD != nil {
			tu.CostUSDTicks = usdToTicks(*u.TotalCostUSD)
		}
		s.usage[model] = tu
	}
	s.emitUsage()
}

func (s *omnigentStreamState) applyResponseUsage(resp *omnigentWireResponseObject) {
	if resp == nil || resp.Usage == nil || s.usageHasSubtree {
		return
	}
	model := strings.TrimSpace(resp.Usage.Model)
	if model == "" {
		model = strings.TrimSpace(s.activeModel)
	}
	if model == "" {
		model = strings.TrimSpace(resp.Model)
	}
	if model == "" {
		model = "omnigent"
	}
	cur := s.usage[model]
	cur.InputTokens += resp.Usage.InputTokens
	cur.OutputTokens += resp.Usage.OutputTokens
	cur.CacheReadTokens += resp.Usage.CacheReadInputTokens
	cur.CacheWriteTokens += resp.Usage.CacheCreationInputTokens
	if resp.Usage.CostUSD != nil {
		cur.CostUSDTicks += usdToTicks(*resp.Usage.CostUSD)
	}
	s.usage[model] = cur
	s.emitUsage()
}

func extractOutputTextFromItem(item map[string]any) string {
	rawContent, ok := item["content"]
	if !ok {
		return ""
	}
	list, ok := rawContent.([]any)
	if !ok {
		if s, ok := rawContent.(string); ok {
			return s
		}
		return ""
	}
	var b strings.Builder
	for _, entry := range list {
		block, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		t, _ := block["type"].(string)
		if t == "output_text" || t == "text" {
			if txt, ok := block["text"].(string); ok {
				b.WriteString(txt)
			}
		}
	}
	return b.String()
}

func extractOutputTextFromResponse(resp *omnigentWireResponseObject) string {
	if resp == nil {
		return ""
	}
	var b strings.Builder
	for _, item := range resp.Output {
		if itemType, _ := item["type"].(string); itemType == "message" {
			if txt := extractOutputTextFromItem(item); txt != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(txt)
			}
		}
	}
	return b.String()
}

// handleEvent processes one parsed SSE event JSON payload and emits zero or
// more Multica Messages to msgCh. Returns true when a terminal turn boundary
// has been observed.
func (s *omnigentStreamState) handleEvent(rawJSON string, msgCh chan<- Message) bool {
	if rawJSON == "" || rawJSON == "[DONE]" {
		return false
	}
	var ev omnigentWireStreamEvent
	if err := json.Unmarshal([]byte(rawJSON), &ev); err != nil {
		return false
	}

	switch ev.Type {
	case "response.created", "response.queued", "response.in_progress":
		s.turnStarted = true
		if ev.Response != nil && ev.Response.Model != "" && s.activeModel == "" {
			s.activeModel = ev.Response.Model
		}
		trySend(msgCh, Message{Type: MessageStatus, Status: "running", SessionID: s.sessionID})

	case "session.model":
		if ev.Model != "" {
			s.activeModel = ev.Model
		}

	case "response.output_text.delta":
		s.turnStarted = true
		if ev.Delta != "" {
			s.output.WriteString(ev.Delta)
			trySend(msgCh, Message{Type: MessageText, Content: ev.Delta})
		}

	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		s.turnStarted = true
		if ev.Delta != "" {
			trySend(msgCh, Message{Type: MessageThinking, Content: ev.Delta})
		}

	case "response.function_call_output.delta":
		s.turnStarted = true
		if ev.Delta != "" {
			toolName := s.seenToolCalls[ev.CallID]
			trySend(msgCh, Message{
				Type:   MessageToolResult,
				Tool:   toolName,
				CallID: ev.CallID,
				Output: ev.Delta,
			})
		}

	case "response.output_item.done":
		s.turnStarted = true
		if ev.Item == nil {
			return false
		}
		itemType, _ := ev.Item["type"].(string)
		switch itemType {
		case "function_call":
			name, _ := ev.Item["name"].(string)
			callID, _ := ev.Item["call_id"].(string)
			if callID == "" {
				callID, _ = ev.Item["id"].(string)
			}
			var inputMap map[string]any
			switch args := ev.Item["arguments"].(type) {
			case string:
				_ = json.Unmarshal([]byte(args), &inputMap)
			case map[string]any:
				inputMap = args
			}
			if callID != "" && name != "" {
				s.seenToolCalls[callID] = name
			}
			trySend(msgCh, Message{
				Type:   MessageToolUse,
				Tool:   name,
				CallID: callID,
				Input:  inputMap,
			})
		case "function_call_output":
			callID, _ := ev.Item["call_id"].(string)
			toolName := s.seenToolCalls[callID]
			if toolName == "" {
				toolName, _ = ev.Item["name"].(string)
			}
			var outStr string
			switch rawOut := ev.Item["output"].(type) {
			case string:
				outStr = rawOut
			default:
				if b, err := json.Marshal(rawOut); err == nil {
					outStr = string(b)
				}
			}
			trySend(msgCh, Message{
				Type:   MessageToolResult,
				Tool:   toolName,
				CallID: callID,
				Output: outStr,
			})
		case "message":
			role, _ := ev.Item["role"].(string)
			if role == "" || role == "assistant" {
				if txt := extractOutputTextFromItem(ev.Item); txt != "" {
					s.fallbackAnswer = txt
				}
			}
		}

	case "session.usage":
		if len(ev.UsageByModel) > 0 {
			s.applyModelUsageMap(ev.UsageByModel)
		} else if ev.TotalCostUSD != nil {
			model := s.activeModel
			if model == "" {
				model = "omnigent"
			}
			cur := s.usage[model]
			cur.CostUSDTicks = usdToTicks(*ev.TotalCostUSD)
			s.usage[model] = cur
			s.emitUsage()
		}

	case "response.elicitation_request":
		s.turnStarted = true
		summary := "Approval required"
		if ev.Params != nil && strings.TrimSpace(ev.Params.Message) != "" {
			summary = strings.TrimSpace(ev.Params.Message)
		}
		if ev.ElicitationID != "" {
			s.elicitations.Add(ev.ElicitationID, summary)
		}
		notice := fmt.Sprintf(
			"[Omnigent Approval Required] id=%s: %s\nReply with `/approve %s` or `/deny %s` (or `/approve` for latest).",
			ev.ElicitationID, summary, ev.ElicitationID, ev.ElicitationID,
		)
		trySend(msgCh, Message{Type: MessageNotice, Content: notice})
		trySend(msgCh, Message{Type: MessageStatus, Status: "waiting", SessionID: s.sessionID})

	case "response.elicitation_resolved":
		if ev.ElicitationID != "" {
			s.elicitations.Remove(ev.ElicitationID)
		}
		action := ev.Action
		if action == "" {
			action = "cleared"
		}
		trySend(msgCh, Message{
			Type:    MessageNotice,
			Content: fmt.Sprintf("[Omnigent Approval %s] id=%s", action, ev.ElicitationID),
		})

	case "response.policy_denied":
		reason := ev.Reason
		if reason == "" {
			reason = "Blocked by Omnigent policy"
		}
		phase := ""
		if ev.Phase != "" {
			phase = " (" + ev.Phase + ")"
		}
		trySend(msgCh, Message{
			Type:    MessageNotice,
			Content: fmt.Sprintf("[Omnigent Policy Denied%s] %s", phase, reason),
		})

	case "response.completed":
		s.applyResponseUsage(ev.Response)
		if txt := extractOutputTextFromResponse(ev.Response); txt != "" {
			s.fallbackAnswer = txt
		}
		s.terminal = true
		s.finalStatus = "completed"
		return true

	case "response.failed":
		s.applyResponseUsage(ev.Response)
		s.terminal = true
		s.finalStatus = "failed"
		if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
			s.finalError = ev.Response.Error.Message
		} else if ev.Error != nil && ev.Error.Message != "" {
			s.finalError = ev.Error.Message
		} else {
			s.finalError = "omnigent turn failed"
		}
		trySend(msgCh, Message{Type: MessageError, Content: s.finalError})
		return true

	case "response.cancelled":
		s.applyResponseUsage(ev.Response)
		s.terminal = true
		s.finalStatus = "cancelled"
		s.finalError = "omnigent turn cancelled"
		return true

	case "response.incomplete":
		s.applyResponseUsage(ev.Response)
		reason := ""
		if ev.Response != nil && ev.Response.IncompleteDetails != nil {
			reason = ev.Response.IncompleteDetails.Reason
		}
		s.terminal = true
		if reason == "user_interrupt" {
			s.finalStatus = "aborted"
			s.finalError = "omnigent turn interrupted"
		} else {
			s.finalStatus = "failed"
			if reason != "" {
				s.finalError = fmt.Sprintf("omnigent turn incomplete: %s", reason)
			} else {
				s.finalError = "omnigent turn incomplete"
			}
		}
		return true

	case "session.interrupted":
		s.terminal = true
		s.finalStatus = "aborted"
		s.finalError = "omnigent session interrupted"
		return true

	case "session.status":
		switch ev.Status {
		case "launching", "running", "waiting":
			s.turnStarted = true
			trySend(msgCh, Message{Type: MessageStatus, Status: ev.Status, SessionID: s.sessionID})
		case "failed":
			s.terminal = true
			s.finalStatus = "failed"
			if ev.Error != nil && ev.Error.Message != "" {
				s.finalError = ev.Error.Message
			} else {
				s.finalError = "omnigent session entered failed state"
			}
			trySend(msgCh, Message{Type: MessageError, Content: s.finalError})
			return true
		case "idle":
			// Native TUI harnesses sometimes settle via session.status=idle
			// after mirroring external_conversation_item without emitting
			// response.completed. Treat idle after turnStarted as terminal.
			if s.turnStarted {
				s.terminal = true
				s.finalStatus = "completed"
				return true
			}
		}
	}
	return false
}

func (s *omnigentStreamState) finalOutput() string {
	if s.output.Len() > 0 {
		return s.output.String()
	}
	return s.fallbackAnswer
}
