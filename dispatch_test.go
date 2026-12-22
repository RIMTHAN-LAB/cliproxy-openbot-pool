package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/RIMTHAN-LAB/cliproxy-openbot-pool/pool"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func call(t *testing.T, d *dispatcher, method string, request any) envelope {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var out envelope
	if err := json.Unmarshal(d.handle(method, raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRegisterDeclaresCapabilitiesAndReadsStrategy(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	out := call(t, d, "plugin.register", map[string]any{"config_yaml": []byte("strategy: spread\n")})
	if !out.OK {
		t.Fatalf("register failed: %+v", out.Error)
	}
	var reg registration
	if err := json.Unmarshal(out.Result, &reg); err != nil {
		t.Fatal(err)
	}
	if !reg.Capabilities.Scheduler || !reg.Capabilities.UsagePlugin || !reg.Capabilities.ManagementAPI {
		t.Fatalf("capabilities = %+v", reg.Capabilities)
	}
	if d.pool.Strategy() != pool.Spread {
		t.Fatalf("strategy = %q, want spread", d.pool.Strategy())
	}
}

func TestReconfigureKeepsStrategySetThroughManagementUntilConfigChanges(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	call(t, d, "plugin.register", map[string]any{"config_yaml": []byte("strategy: fillFirst\n")})
	call(t, d, "management.handle", pluginapi.ManagementRequest{Method: http.MethodPut, Path: strategyPath, Body: []byte(`{"strategy":"spread"}`)})

	call(t, d, "plugin.reconfigure", map[string]any{"config_yaml": []byte("strategy: fillFirst\n")})
	if d.pool.Strategy() != pool.Spread {
		t.Fatalf("an unchanged config reset the strategy to %q", d.pool.Strategy())
	}
	call(t, d, "plugin.reconfigure", map[string]any{"config_yaml": []byte("strategy: spread\n")})
	call(t, d, "plugin.reconfigure", map[string]any{"config_yaml": []byte("strategy: fillFirst\n")})
	if d.pool.Strategy() != pool.FillFirst {
		t.Fatalf("a changed config did not apply: %q", d.pool.Strategy())
	}
}

func TestRegisterRejectsUnknownStrategy(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	if out := call(t, d, "plugin.register", map[string]any{"config_yaml": []byte("strategy: random\n")}); out.OK {
		t.Fatal("unknown strategy accepted")
	}
}

func TestPickUsesSessionHeaderAndCandidates(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	call(t, d, "management.handle", pluginapi.ManagementRequest{Method: http.MethodPut, Path: strategyPath, Body: []byte(`{"strategy":"spread"}`)})
	req := pluginapi.SchedulerPickRequest{
		Provider:   "claude",
		Options:    pluginapi.SchedulerOptions{Headers: map[string][]string{"X-Claude-Code-Session-Id": {"s1"}}},
		Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "a", Provider: "claude"}, {ID: "b", Provider: "claude"}},
	}
	first := pickResponse(t, call(t, d, "scheduler.pick", req))
	for i := 0; i < 3; i++ {
		if got := pickResponse(t, call(t, d, "scheduler.pick", req)); got.AuthID != first.AuthID || !got.Handled {
			t.Fatalf("session moved from %q to %+v", first.AuthID, got)
		}
	}
}

func TestSessionKeyReadsHeadersInAnyCase(t *testing.T) {
	tests := map[string]http.Header{
		"claude code":    {"x-claude-code-session-id": {"c1"}},
		"codex":          {"session_id": {"c1"}},
		"older codex":    {"conversation_id": {"c1"}},
		"canonical form": {"Session-Id": {"c1"}},
	}
	for name, headers := range tests {
		if got := sessionKey(headers); got != "c1" {
			t.Errorf("%s: session key = %q, want c1", name, got)
		}
	}
}

// Mixed routes, such as openai-compatibility, send an empty route provider.
func TestPickOnMixedRouteMarksCurrentUnderCandidateProvider(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	req := pluginapi.SchedulerPickRequest{
		Providers:  []string{"fakeup"},
		Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "a", Provider: "fakeup"}},
	}
	pickResponse(t, call(t, d, "scheduler.pick", req))

	out := call(t, d, "management.handle", pluginapi.ManagementRequest{Method: http.MethodGet, Path: statePath})
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(out.Result, &resp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resp.Body), `"provider":"fakeup","usable":true,"current":true`) {
		t.Fatalf("state = %s", resp.Body)
	}
}

func TestPickWithoutCandidatesIsNotHandled(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	if got := pickResponse(t, call(t, d, "scheduler.pick", pluginapi.SchedulerPickRequest{Provider: "codex"})); got.Handled {
		t.Fatalf("pick = %+v, want not handled", got)
	}
}

func TestUsageRecordUpdatesPoolState(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	headers := http.Header{}
	headers.Set("X-Codex-Primary-Used-Percent", "40")
	headers.Set("X-Codex-Primary-Window-Minutes", "300")
	if out := call(t, d, "usage.handle", pluginapi.UsageRecord{AuthID: "a", Provider: "codex", ResponseHeaders: headers}); !out.OK {
		t.Fatalf("usage.handle failed: %+v", out.Error)
	}

	out := call(t, d, "management.handle", pluginapi.ManagementRequest{Method: http.MethodGet, Path: statePath})
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(out.Result, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(resp.Body), `"usedPercent":40`) {
		t.Fatalf("state = %d %s", resp.StatusCode, resp.Body)
	}
}

func TestOnlyAUsageLimitBenchesTheAccount(t *testing.T) {
	bodies := map[string]bool{
		`{"error":{"type":"rate_limit_error","code":"turn_rate_limit_exceeded","message":"Codex is at capacity, please try again later"}}`: false,
		`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`:                                            true,
		``: true,
	}
	for body, benched := range bodies {
		d := newDispatcher(pool.New(nil))
		call(t, d, "usage.handle", pluginapi.UsageRecord{
			AuthID: "a", Provider: "codex", Failed: true,
			Failure: pluginapi.UsageFailure{StatusCode: http.StatusTooManyRequests, Body: body},
		})
		if usable := d.pool.State().Accounts[0].Usable; usable == benched {
			t.Errorf("after %q the account is usable: %v", body, usable)
		}
	}
}

func TestManagementRegistersStateAndStrategyRoutes(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	out := call(t, d, "management.register", pluginapi.ManagementRegistrationRequest{BasePath: "/v0/management"})
	var resp struct {
		Routes []pluginapi.ManagementRoute `json:"routes"`
	}
	if err := json.Unmarshal(out.Result, &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, route := range resp.Routes {
		got[route.Method+" "+route.Path] = true
	}
	if !got["GET "+statePath] || !got["PUT "+strategyPath] || len(got) != 2 {
		t.Fatalf("routes = %v", got)
	}
}

func TestManagementRejectsBadStrategyAndUnknownRoute(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	for _, req := range []pluginapi.ManagementRequest{
		{Method: http.MethodPut, Path: strategyPath, Body: []byte(`{"strategy":"random"}`)},
		{Method: http.MethodPut, Path: strategyPath, Body: []byte(`not json`)},
	} {
		if status := managementStatus(t, call(t, d, "management.handle", req)); status != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", req.Body, status)
		}
	}
	if status := managementStatus(t, call(t, d, "management.handle", pluginapi.ManagementRequest{Method: http.MethodDelete, Path: statePath})); status != http.StatusNotFound {
		t.Fatalf("unknown route status %d, want 404", status)
	}
}

func TestUnknownMethodReturnsAnError(t *testing.T) {
	d := newDispatcher(pool.New(nil))
	if out := call(t, d, "executor.execute", map[string]any{}); out.OK || out.Error.Code != "unknown_method" {
		t.Fatalf("out = %+v", out)
	}
}

func pickResponse(t *testing.T, out envelope) pluginapi.SchedulerPickResponse {
	t.Helper()
	var resp pluginapi.SchedulerPickResponse
	if err := json.Unmarshal(out.Result, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func managementStatus(t *testing.T, out envelope) int {
	t.Helper()
	var resp pluginapi.ManagementResponse
	if err := json.Unmarshal(out.Result, &resp); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}
