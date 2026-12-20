# Multica + Omnigent 0.26 Fusion Kit

**One commander orchestrating 100s–1,000s of continuous coding agents** with multi-model collaboration, isolated cloud sandboxes, hard runtime budgets, and team management.

## Architecture

- **Command & Collaboration Plane (`multica`)**: Projects, Issue Kanban, `SKIP LOCKED` priority queue, Squad multi-agent teams, parallel Autopilot scheduler (`ScopeConcurrency` + deterministic jitter), PR review flow, 6 IM channels (Slack / Feishu / DingTalk / WeCom / Telegram / Weixin), dual-principal RBAC, and task-scoped `mat_...` tokens.
- **Governed Execution Engine (`omnigent` 0.26 — zero core patches)**: 13+ cloud sandboxes (`agent_sandbox` K8s Warm Pool / Modal / E2B / Daytona), OS sandbox (`bwrap`/`seatbelt`) + L7 MITM secretless credential proxy, multi-model routing (`sys_advise_models` / `polly` cross-vendor review), active runtime CEL policies & hard USD `cost_budget`, and MCP Gateway.
- **Unified Model Gateway (`litellm`, extracted from `gene-agent`)**: Logical aliases (`fusion-fast` / `fusion-default` / `fusion-pro` / `fusion-codex` / `fusion-gemini` / `fusion-deepseek`) with per-provider RPM/TPM caps and fallback chains.

```text
Commander (Web / Desktop / Mobile / Feishu / Slack / WeCom / Telegram)
   │
   ▼
Multica Control Plane (Go + Postgres 17 + Redis 7)
   ├── Parallel Autopilot Scheduler (MULTICA_SCHEDULER_SCOPE_CONCURRENCY)
   ├── Sharded Remote Proxy Daemons (pkg/agent/omnigent.go -> /v1/sessions + SSE)
   │       ▲                                         │
   │       │ /w/{slug}/mcp (mat_ token)              ▼
   │   Omnigent MCP Gateway ◄── Nginx Consistent-Hash Router (session_id / host_id)
   │                                                 │
   │                                                 ▼
   │                            Omnigent 0.26 Multi-Replica Execution Plane
   │                              ├── Hard USD cost_budget + CEL policies
   │                              ├── Approval Bridge (/approve & /deny via Supplement)
   │                              ├── Managed Sandbox Warm Pool + Archive-on-Complete Reaper
   │                              └── Polly Multi-Model Sub-Agent Fan-Out
   │                                                 │
   └─────────────────────────────────────────────────▼
                                         LiteLLM Multi-Model Gateway
```

---

## Quickstart

### 1. Local Fusion Verification (Against Local Omnigent 0.26)

```bash
# Terminal 1: Start Omnigent 0.26 server (zero source changes)
cd ../omnigent
omnigent server --host 127.0.0.1 --port 6767

# Terminal 2: Verify wire compatibility & launch Multica remote proxy daemon
cd ../multica
./deploy/omnigent-fusion/scripts/start-local-fusion.sh
```

### 2. Multi-Replica Docker Compose Stack

```bash
cd deploy/omnigent-fusion
docker compose -f docker-compose.fusion.yml up -d
```

### 3. Run the Built-In Load Test & Wire Checker

```bash
cd server

# Mock high-concurrency benchmark (1,000 simultaneous virtual agents, 2,000 tasks)
go run ./cmd/omnigent-loadtest --mode mock --concurrency 1000 --total 2000 --turn-ms 20 --max-cost-usd 2.5 --archive=true

# Live wire verification against a real Omnigent 0.26 server
go run ./cmd/omnigent-loadtest --mode live --endpoint http://127.0.0.1:6767 --max-cost-usd 2.5
```

---

## Configuration Reference

### Daemon Environment Variables (Process-Only Security Boundary)

Endpoint and credentials are read **exclusively** from the daemon process environment (never from `agent.custom_env`) to prevent SSRF or secret exfiltration.

| Variable | Description | Default |
|---|---|---|
| `MULTICA_OMNIGENT_ENDPOINT` | Omnigent 0.26 base URL (enables `omnigent` runtime when set) | *(unset)* |
| `MULTICA_OMNIGENT_CLIENT_ID` / `_SECRET` | OAuth2 `client_credentials` credentials (`POST /oauth/token`, cached & auto-refreshed) | *(unset)* |
| `MULTICA_OMNIGENT_TOKEN` | Static Bearer token fallback | *(unset)* |
| `MULTICA_OMNIGENT_AGENT_ID` / `_NAME` | Default Omnigent agent ID or display name (resolved via `GET /v1/agents`) | first registered agent |
| `MULTICA_OMNIGENT_MODEL` | Default model override or `agent:<name>@<model>` selector | *(unset)* |
| `MULTICA_OMNIGENT_HOST_TYPE` | `external` or `managed` (cloud sandbox) | `external` |
| `MULTICA_OMNIGENT_HOST_ID` | Optional pinned host ID; for `managed`, auto-minted when server supports sticky routing | *(auto)* |
| `MULTICA_OMNIGENT_SANDBOX_PROVIDER` | Managed provider (e.g. `agent_sandbox`, `modal`, `e2b`, `daytona`) | *(server default)* |
| `MULTICA_OMNIGENT_MAX_COST_USD` | Hard USD spend ceiling per session (enforced via `cost_budget`; clamps per-agent overrides) | `0` (disabled) |
| `MULTICA_OMNIGENT_ASK_THRESHOLDS_USD` | Comma-separated soft approval USD checkpoints (e.g. `1.0,2.5`) | *(unset)* |
| `MULTICA_OMNIGENT_CEL_POLICY` | Runtime CEL guard expression (`event.type == "tool_call" && event.data.name == ...`) | *(unset)* |
| `MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE` | Call `PATCH /v1/sessions/{id}` `{"archived": true}` on completion for instant sandbox reaping | `false` |
| `MULTICA_OMNIGENT_SHARD` | Logical shard label attached to Omnigent session labels | *(unset)* |
| `MULTICA_MAX_CONCURRENT_TASKS` | Concurrent remote tasks per proxy daemon shard | `20` (recommend `100–250` per shard) |

### Multica Control Plane Scheduler Tuning

| Variable | Description | Default |
|---|---|---|
| `MULTICA_SCHEDULER_SCOPE_CONCURRENCY` | Parallel worker count per tick across Autopilot scopes (1–128) | `8` |
| `MULTICA_SCHEDULER_SCOPE_JITTER_MS` | Deterministic hash-based stagger window (ms) smoothing cron bursts | `0` |

### Per-Agent Selectors & Live Approval Commands

- **Agent / Model Selector (`agent.model`)**:
  - `agent:coder-polly` — select Omnigent agent by name
  - `agent:coder-polly@fusion-pro` — select agent AND override its LLM model
  - `ag_<id>@<model>` — select by durable agent ID AND override model
  - `<model>` — keep default agent and override its model
- **Per-Agent `custom_args`**: `--agent=<name>`, `--agent-id=<id>`, `--model=<id>`, `--host-type=managed`, `--sandbox-provider=<p>`, `--max-cost-usd=<usd>` (clamped by daemon ceiling), `--ask-thresholds-usd=1.0,2.0`, `--cel-policy=<expr>`, `--archive-on-complete`.
- **Mid-Run Steering & Approval Commands (via Multica follow-up / Supplement)**:
  - `/approve [elicitation_id]` — accept pending Omnigent ASK gate (`POST /elicitations/{id}/resolve`)
  - `/deny [elicitation_id]` — decline pending ASK gate
  - `/cancel [elicitation_id]` — cancel pending ASK gate
  - Any other text — delivered as a live mid-turn steering message (`POST /v1/sessions/{id}/events`).

---

## Verification & Benchmark Results

Verified on Apple Silicon macOS (`go1.27.5`, `-race`) against both the **real local Omnigent `0.26.0.dev0` server** and high-concurrency mock load tests:

1. **Live Omnigent `0.26.0.dev0` Wire Verification (`--mode live`)**:
   - `GET /v1/info` → `version=0.26.0.dev0`, `request_managed_sandbox_host_id=true`
   - `GET /v1/agents` → discovered 16 registered agents
   - `POST /v1/sessions` → created session with `multica.*` labels
   - `POST /v1/sessions/{id}/policies` → attached & validated real `cost_budget` (`max=$2.50`) + `cel_policy` (compiled by real `celpy`)
   - `GET /v1/sessions/{id}/stream` → HTTP `200 text/event-stream`
   - `POST /v1/sessions/{id}/events` (`interrupt`) → HTTP `202`
   - `PATCH /v1/sessions/{id}` (`model_override` + `archived=true`) → HTTP `200`
2. **1,000-Concurrent-Agent Load Benchmark (`--mode mock --concurrency 1000 --total 2000 --turn-ms 20`)**:
   - **Succeeded / Failed**: `2000 / 0` (100% success)
   - **Throughput**: `12,805.6 tasks/sec`
   - **Latency P50 / P95 / P99**: `55.4ms / 128.2ms / 134.3ms`
   - **Policies Attached / Sessions Archived**: `2000 / 2000`
   - **Tracked Spend**: `$17.0000` (`170,000,000,000` ticks, exact)
   - **Heap Footprint**: `69.82 MiB`
3. **Scaling Playbook (`10 → 1,000+` Agents)**:
   - Run 4–10 sharded remote Multica Daemons (`MULTICA_MAX_CONCURRENT_TASKS=100–250` each) to avoid single-runtime DB lock contention.
   - Enable `MULTICA_OMNIGENT_ARCHIVE_ON_COMPLETE=true` + Omnigent `warm_pool` + `stop_on_archive: true` so batch tasks release cloud pods immediately instead of idling 30 minutes.
   - Place `nginx-omnigent-hash.conf` in front of multi-replica Omnigent servers so runner WS tunnels and SSE streams stick to the owning replica.
   - Keep `apps/collab` strictly for human live doc editing; agents write via REST / MCP only.
