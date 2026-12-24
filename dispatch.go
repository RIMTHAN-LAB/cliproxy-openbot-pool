package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/RIMTHAN-LAB/cliproxy-openbot-pool/pool"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	version      = "0.1.2"
	statePath    = "/v0/management/openbot-pool"
	strategyPath = "/v0/management/openbot-pool/strategy"
)

// sessionHeaders carry the client's session: Claude Code, then Codex (older
// Codex builds send conversation_id).
var sessionHeaders = []string{"X-Claude-Code-Session-Id", "Session_id", "Session-Id", "Conversation_id"}

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type registration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  capabilities       `json:"capabilities"`
}

type capabilities struct {
	Scheduler     bool `json:"scheduler"`
	UsagePlugin   bool `json:"usage_plugin"`
	ManagementAPI bool `json:"management_api"`
}

type dispatcher struct {
	pool *pool.Pool

	mu             sync.Mutex
	configStrategy string // last strategy read from config, so a reload keeps a management change
}

func newDispatcher(p *pool.Pool) *dispatcher {
	return &dispatcher{pool: p}
}

// handle runs one host call and returns the JSON envelope.
func (d *dispatcher) handle(method string, request []byte) []byte {
	result, err := d.route(method, request)
	if err != nil {
		return errorEnvelope("plugin_error", err.Error())
	}
	if result == nil {
		return errorEnvelope("unknown_method", "unknown method: "+method)
	}
	return result
}

func (d *dispatcher) route(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := d.configure(request); err != nil {
			return nil, err
		}
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodSchedulerPick:
		return d.pick(request)
	case pluginabi.MethodUsageHandle:
		return d.usage(request)
	case pluginabi.MethodManagementRegister:
		return okEnvelope(map[string]any{"routes": []pluginapi.ManagementRoute{
			{Method: http.MethodGet, Path: statePath, Description: "Pool accounts, usage windows and strategy."},
			{Method: http.MethodPut, Path: strategyPath, Description: `Set the strategy: {"strategy":"fillFirst"|"spread"}.`},
		}})
	case pluginabi.MethodManagementHandle:
		return d.management(request)
	case pluginabi.MethodPluginQuiesce, pluginabi.MethodPluginShutdown:
		return okEnvelope(struct{}{})
	default:
		return nil, nil
	}
}

func (d *dispatcher) configure(request []byte) error {
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if len(request) > 0 {
		if err := json.Unmarshal(request, &req); err != nil {
			return err
		}
	}
	var cfg struct {
		Strategy string `yaml:"strategy"`
	}
	if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
		return fmt.Errorf("read plugin config: %w", err)
	}
	strategy := strings.TrimSpace(cfg.Strategy)
	if strategy == "" {
		strategy = pool.FillFirst
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if strategy == d.configStrategy {
		return nil
	}
	if err := d.pool.SetStrategy(strategy); err != nil {
		return err
	}
	d.configStrategy = strategy
	return nil
}

func (d *dispatcher) pick(request []byte) ([]byte, error) {
	var req pluginapi.SchedulerPickRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(req.Candidates))
	for _, candidate := range req.Candidates {
		ids = append(ids, candidate.ID)
	}
	authID := d.pool.Pick(pickProvider(req), sessionKey(req.Options.Headers), ids)
	return okEnvelope(pluginapi.SchedulerPickResponse{AuthID: authID, Handled: authID != ""})
}

// pickProvider is the route provider, or the candidates' shared provider on
// mixed routes, where the host sends an empty one.
func pickProvider(req pluginapi.SchedulerPickRequest) string {
	if req.Provider != "" || len(req.Candidates) == 0 {
		return req.Provider
	}
	provider := req.Candidates[0].Provider
	for _, candidate := range req.Candidates[1:] {
		if candidate.Provider != provider {
			return ""
		}
	}
	return provider
}

func sessionKey(headers http.Header) string {
	for _, name := range sessionHeaders {
		if value := pool.Header(headers, name); value != "" {
			return value
		}
	}
	return ""
}

func (d *dispatcher) usage(request []byte) ([]byte, error) {
	var record pluginapi.UsageRecord
	if err := json.Unmarshal(request, &record); err != nil {
		return nil, err
	}
	failed := record.Failed && !busyModel(record.Failure)
	d.pool.Observe(record.AuthID, record.Provider, record.ResponseHeaders, failed, record.Failure.StatusCode)
	return okEnvelope(struct{}{})
}

// busyModel reports a 429 that means one Codex model is at capacity. The
// account has room left, so it must not be benched.
func busyModel(failure pluginapi.UsageFailure) bool {
	return strings.Contains(failure.Body, "turn_rate_limit_exceeded")
}

func (d *dispatcher) management(request []byte) ([]byte, error) {
	var req pluginapi.ManagementRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	switch {
	case req.Method == http.MethodGet && req.Path == statePath:
		return managementJSON(http.StatusOK, d.pool.State())
	case req.Method == http.MethodPut && req.Path == strategyPath:
		var body struct {
			Strategy string `json:"strategy"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return managementJSON(http.StatusBadRequest, map[string]string{"error": "body must be JSON"})
		}
		if err := d.pool.SetStrategy(strings.TrimSpace(body.Strategy)); err != nil {
			return managementJSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return managementJSON(http.StatusOK, map[string]string{"strategy": d.pool.Strategy()})
	default:
		return managementJSON(http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func managementJSON(status int, body any) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return okEnvelope(pluginapi.ManagementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		Body:       raw,
	})
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             "openbot-pool",
			Version:          version,
			Author:           "RIMTHAN-LAB",
			GitHubRepository: "https://github.com/RIMTHAN-LAB/cliproxy-openbot-pool",
			ConfigFields: []pluginapi.ConfigField{{
				Name:        "strategy",
				Type:        pluginapi.ConfigFieldTypeEnum,
				Default:     pool.FillFirst,
				EnumValues:  []string{pool.FillFirst, pool.Spread},
				Description: "fillFirst uses one account until it nears a limit; spread shares agents across accounts.",
			}},
		},
		Capabilities: capabilities{Scheduler: true, UsagePlugin: true, ManagementAPI: true},
	}
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}
