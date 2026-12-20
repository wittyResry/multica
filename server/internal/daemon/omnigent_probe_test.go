package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeOmnigentRuntimeAndInlineBrief(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/info" {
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

	t.Setenv("MULTICA_OMNIGENT_ENDPOINT", srv.URL)
	t.Setenv("MULTICA_OMNIGENT_MODEL", "agent:polly")

	// Verify probeAgentCLIs discovers omnigent without any local CLI binary.
	discovered := probeAgentCLIs()
	entry, ok := discovered["omnigent"]
	if !ok {
		t.Fatalf("expected probeAgentCLIs to advertise omnigent when MULTICA_OMNIGENT_ENDPOINT is set")
	}
	if entry.Model != "agent:polly" {
		t.Fatalf("entry.Model = %q, want agent:polly", entry.Model)
	}

	// Verify probeBuiltinRuntime queries /v1/info and records version cleanly.
	d := &Daemon{
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		agentVersions: map[string]string{},
	}
	res := d.probeBuiltinRuntime(context.Background(), "omnigent", entry)
	if res.verdict != builtinProbeOK {
		t.Fatalf("verdict = %v, reason = %q, want builtinProbeOK", res.verdict, res.reason)
	}
	if res.version != "0.26.0.dev0" {
		t.Fatalf("version = %q, want 0.26.0.dev0", res.version)
	}

	// Verify remote Omnigent runs receive the Multica runtime brief inline.
	if !providerNeedsInlineSystemPrompt("omnigent") {
		t.Fatalf("expected providerNeedsInlineSystemPrompt(omnigent) == true")
	}
}
