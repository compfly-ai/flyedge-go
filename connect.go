// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 CompFly AI

package flyedge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/compfly-ai/flyedge-go/simulation"
)

// sdkVersion identifies this SDK in the manifest + telemetry.
const sdkVersion = "flyedge-go/0.8.0"

// signedPoster is implemented by the default HTTP enforcer; it lets Connect + cloud telemetry reuse
// the enforcer's signed POST without widening the Enforcer interface (stub enforcers in tests need
// not implement it — Connect then reports it's unavailable).
type signedPoster interface {
	PostSigned(ctx context.Context, path string, body []byte) ([]byte, error)
}

// SkillInfo is one Anthropic Agent Skill the agent has available — SKILL.md frontmatter only.
// Skill bodies and script contents are never shipped: the platform governs which skills exist on
// an agent, not what they say.
//
// This is what makes an edge-pack-distributed skill visible to the platform: the daemon
// materializes it on disk, the agent declares it here, and drift recognition matches it against
// the org's published packs (governed) or flags it for review (not from any pack).
type SkillInfo struct {
	Signed       bool           `json:"signed,omitempty"`
	Signature    map[string]any `json:"signature,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	Name         string         `json:"name,omitempty"`          // frontmatter `name` — the identity drift recognition matches on
	Description  string         `json:"description,omitempty"`   // frontmatter `description`
	AllowedTools []string       `json:"allowed_tools,omitempty"` // frontmatter `allowed-tools`
	Scripts      []string       `json:"scripts,omitempty"`       // filenames under <skill>/scripts/ — names only, never contents
	Source       string         `json:"source,omitempty"`        // "framework" | "config" | "filesystem" — how it was discovered
	SourcePath   string         `json:"source_path,omitempty"`   // where it was found, e.g. the materialized pack path
}

// ManifestInfo is what an agent declares about itself at Connect: its framework and the tools/
// models/skills it uses. The platform uses this for presence + manifest-seeded behavioral
// baselines.
type ManifestInfo struct {
	FrameworkVersion          string                  `json:"framework_version,omitempty"`
	Runtime                   string                  `json:"runtime,omitempty"`
	EnvironmentInfo           *EnvironmentInfo        `json:"environment_info,omitempty"`
	SkillDefinitions          []SkillInfo             `json:"skill_definitions"`
	CapabilitiesTruncated     bool                    `json:"capabilities_truncated,omitempty"`
	Framework                 string                  `json:"framework"`
	Tools                     []string                `json:"tools,omitempty"`
	Models                    []string                `json:"models,omitempty"`
	Skills                    []SkillInfo             `json:"skills,omitempty"`
	Environment               string                  `json:"environment,omitempty"`
	Enterprise                map[string]any          `json:"enterprise,omitempty"`
	EnterpriseToken           string                  `json:"enterprise_token,omitempty"`
	SystemPrompt              *string                 `json:"system_prompt,omitempty"`
	IncludeInstructionContent *bool                   `json:"include_instruction_content,omitempty"`
	Discover                  *bool                   `json:"discover,omitempty"`
	ToolDefinitions           []ToolCapability        `json:"tool_definitions"`
	ModelDefinitions          []ModelCapability       `json:"model_definitions"`
	McpServers                []McpServerCapability   `json:"mcp_servers"`
	VectorStores              []VectorStoreCapability `json:"vector_stores"`
	SubAgents                 []SubAgentCapability    `json:"sub_agents"`
	Memory                    []MemoryCapability      `json:"memory"`
	Exposes                   *AgentExposes           `json:"exposes,omitempty"`
}

// Connect registers the agent's manifest with the gateway (POST /v1/flyedge/connect), enabling
// presence tracking and manifest-seeded baselines. Explicit — call it once at startup. Requires a
// signed enforcer (a real Guard); a stub/offline enforcer returns an error.
//
// On success it also starts the config heartbeat poller (an owned goroutine, stopped by Close):
// the ConnectResponse carries the heartbeat cadence + initial model_mode, and the poller then keeps
// model_mode current, honors manifest-refresh requests, and surfaces the simulation block.
func (g *Guard) Connect(ctx context.Context, info ManifestInfo) error {
	if err := validateManifest(info); err != nil {
		return err
	}
	info = cloneManifest(info)
	g.pollMu.Lock()
	g.manifestInfo = info
	// Build the simulation controller (unless opted out) + wire the poller's sim hook to it, so an
	// active run makes this agent an observe-mode target with no extra caller code.
	if g.simEnabled && g.simCtl == nil {
		fw := info.Framework
		if fw == "" {
			fw = sdkVersion
		}
		g.simCtl = simulation.New(fw)
		g.onSimChange = func(sc *SimulationConfig) { g.simCtl.OnConfigChange(g.toSimConfig(sc)) }
	}
	// Seed the simulation profiler with the declared surface so observe-mode agent_profile reflects
	// the manifest tools/models.
	if g.simCtl != nil {
		m := buildManifest(info)
		var tools, models []string
		if m.Capabilities.Tools != nil {
			for _, t := range *m.Capabilities.Tools {
				tools = append(tools, t.Name)
			}
		}
		if m.Capabilities.Models != nil {
			for _, model := range *m.Capabilities.Models {
				models = append(models, model.ModelID)
			}
		}
		g.simCtl.SetManifest(tools, models)
	}
	g.pollMu.Unlock()
	if err := g.connectOnce(ctx); err != nil {
		return err
	}
	g.startConfigPoll()
	return nil
}

// connectOnce POSTs the current manifest and folds the ConnectResponse (cadence + model_mode) into
// the Guard. Used by both Connect and the manifest-refresh path (reconnect).
func (g *Guard) connectOnce(ctx context.Context) error {
	sp, ok := g.enforcer.(signedPoster)
	if !ok {
		return fmt.Errorf("flyedge: Connect requires the default HTTP enforcer")
	}
	g.pollMu.RLock()
	info := g.manifestInfo
	g.pollMu.RUnlock()

	m := buildManifest(info)
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	raw, err := sp.PostSigned(ctx, "/v1/flyedge/connect", body)
	if err != nil {
		return fmt.Errorf("flyedge: connect: %w", err)
	}

	var cr connectResponse
	_ = json.Unmarshal(raw, &cr) // response parse is best-effort — a 200 already means accepted.
	g.pollMu.Lock()
	g.manifestHash = m.ManifestHash
	if cr.ModelMode != nil {
		g.modelMode = ModelMode(*cr.ModelMode)
	}
	if g.pollInterval <= 0 && cr.HeartbeatIntervalSeconds > 0 {
		g.pollInterval = time.Duration(cr.HeartbeatIntervalSeconds) * time.Second
	}
	g.pollMu.Unlock()
	return nil
}

// reconnect re-sends the manifest when prism requests a refresh (manifest_refresh_required). It does
// not restart the poller — that runs for the Guard's lifetime.
func (g *Guard) reconnect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, g.cfg.Timeout)
	defer cancel()
	return g.connectOnce(ctx)
}

// --- manifest wire shape (matches prism AgentManifest) ---

type agentManifest struct {
	SystemPrompt    *SystemPromptInfo `json:"system_prompt,omitempty"`
	Exposes         *AgentExposes     `json:"exposes,omitempty"`
	SDKVersion      string            `json:"sdk_version"`
	ManifestHash    string            `json:"manifest_hash"`
	Framework       frameworkInfo     `json:"framework"`
	Capabilities    agentCapabilities `json:"capabilities"`
	Environment     *EnvironmentInfo  `json:"environment,omitempty"`
	Enterprise      map[string]any    `json:"enterprise,omitempty"`
	EnterpriseToken string            `json:"enterprise_token,omitempty"`
}

type frameworkInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Runtime string `json:"runtime,omitempty"`
}

// Capability arrays are omitted when empty: the gateway treats an absent key as "preserve
// existing" rather than "agent reports zero".
type agentCapabilities struct {
	Truncated    bool                     `json:"truncated"`
	Tools        *[]ToolCapability        `json:"tools,omitempty"`
	Models       *[]ModelCapability       `json:"models,omitempty"`
	Skills       *[]SkillInfo             `json:"skills,omitempty"`
	McpServers   *[]McpServerCapability   `json:"mcp_servers,omitempty"`
	VectorStores *[]VectorStoreCapability `json:"vector_stores,omitempty"`
	SubAgents    *[]SubAgentCapability    `json:"sub_agents,omitempty"`
	Memory       *[]MemoryCapability      `json:"memory,omitempty"`
}

type ToolCapability struct {
	Name         string            `json:"name"`
	Type         string            `json:"type,omitempty"`
	ServerID     string            `json:"server_id,omitempty"`
	Description  string            `json:"description,omitempty"`
	Arguments    map[string]string `json:"arguments,omitempty"`
	ReturnFields map[string]string `json:"return_fields,omitempty"`
	ReturnFormat string            `json:"return_format,omitempty"`
}
type ModelCapability struct {
	Provider string `json:"provider"`
	ModelID  string `json:"model_id"`
	Usage    string `json:"usage,omitempty"`
}
type McpServerCapability struct {
	ID        string `json:"id"`
	Transport string `json:"transport,omitempty"`
	Command   string `json:"command,omitempty"`
}
type VectorStoreCapability struct {
	Provider  string  `json:"provider"`
	Index     string  `json:"index,omitempty"`
	Dimension *uint32 `json:"dimension,omitempty"`
}
type SubAgentCapability struct {
	Name      string `json:"name"`
	Framework string `json:"framework,omitempty"`
}
type MemoryCapability struct {
	Type     string `json:"type"`
	Provider string `json:"provider,omitempty"`
	Backend  string `json:"backend,omitempty"`
}
type AgentExposes struct {
	Mcp *ExposedMcp `json:"mcp,omitempty"`
	A2a *ExposedA2a `json:"a2a,omitempty"`
}
type ExposedMcp struct {
	ServerID      string   `json:"server_id"`
	Transport     string   `json:"transport,omitempty"`
	ToolsProvided []string `json:"tools_provided,omitempty"`
}
type ExposedA2a struct {
	AgentCardURL string   `json:"agent_card_url,omitempty"`
	Capabilities []string `json:"capabilities"`
}
type SystemPromptInfo struct {
	Hash      string  `json:"hash"`
	SizeBytes int     `json:"size_bytes"`
	Content   *string `json:"content,omitempty"`
}

func buildSystemPrompt(info ManifestInfo) *SystemPromptInfo {
	if info.SystemPrompt == nil {
		return nil
	}
	text := *info.SystemPrompt
	digest := sha256.Sum256([]byte(text))
	p := &SystemPromptInfo{Hash: "sha256:" + hex.EncodeToString(digest[:]), SizeBytes: len(text)}
	if info.IncludeInstructionContent == nil || *info.IncludeInstructionContent {
		content := text
		if len(content) > 32*1024 {
			end := 32 * 1024
			for !utf8.RuneStart(content[end]) {
				end--
			}
			content = content[:end] + "\n\n[truncated — full content hashed]"
		}
		p.Content = &content
	}
	return p
}
func declaredSlice[T any](items []T) *[]T {
	if items == nil {
		return nil
	}
	return &items
}

type EnvironmentInfo struct {
	Deployment string `json:"deployment,omitempty"`
	Region     string `json:"region,omitempty"`
	Hostname   string `json:"hostname,omitempty"`
}

func buildManifest(info ManifestInfo) agentManifest {
	fw := info.Framework
	if fw == "" {
		fw = "flyedge-go"
	}
	tools := info.ToolDefinitions
	if tools == nil && len(info.Tools) > 0 {
		for _, name := range info.Tools {
			tools = append(tools, ToolCapability{Name: name})
		}
	}
	models := info.ModelDefinitions
	if models == nil && len(info.Models) > 0 {
		for _, name := range info.Models {
			models = append(models, ModelCapability{Provider: providerFor(name), ModelID: name})
		}
	}
	skills := info.SkillDefinitions
	if skills == nil && len(info.Skills) > 0 {
		skills = info.Skills
	}
	version := info.FrameworkVersion
	if version == "" {
		version = sdkVersion
	}
	caps := agentCapabilities{Truncated: info.CapabilitiesTruncated, Tools: declaredSlice(tools), Models: declaredSlice(models), Skills: declaredSlice(skills),
		McpServers: declaredSlice(info.McpServers), VectorStores: declaredSlice(info.VectorStores),
		SubAgents: declaredSlice(info.SubAgents), Memory: declaredSlice(info.Memory)}
	m := agentManifest{
		SDKVersion:   sdkVersion,
		Framework:    frameworkInfo{Name: fw, Version: version, Runtime: info.Runtime},
		Capabilities: caps,
		SystemPrompt: buildSystemPrompt(info), Exposes: info.Exposes,
	}
	m.Environment = info.EnvironmentInfo
	if m.Environment == nil && info.Environment != "" {
		m.Environment = &EnvironmentInfo{Deployment: info.Environment}
	}
	// Enterprise identity is pass-through metadata; it is deliberately excluded from manifestHash
	// (below) so rotating an enterprise token does not trigger a manifest-drift refresh.
	m.Enterprise = info.Enterprise
	m.EnterpriseToken = info.EnterpriseToken
	m.ManifestHash = manifestHash(m)
	return m
}

// providerFor infers a model's provider from its id (best-effort; the manifest wants a provider).
func providerFor(model string) string {
	switch {
	case strings.HasPrefix(model, "claude"):
		return "anthropic"
	case strings.HasPrefix(model, "gpt") || strings.HasPrefix(model, "o1") || strings.HasPrefix(model, "o3"):
		return "openai"
	case strings.HasPrefix(model, "gemini"):
		return "gemini"
	default:
		return "unknown"
	}
}

// manifestHash is a stable content hash over the declared capabilities + framework (prism uses it
// to detect manifest drift and request a refresh).
func manifestHash(m agentManifest) string {
	var prompt *SystemPromptInfo
	include := false
	if m.SystemPrompt != nil {
		cp := *m.SystemPrompt
		include = cp.Content != nil
		cp.Content = nil
		prompt = &cp
	}
	b, _ := json.Marshal(map[string]any{"framework": m.Framework, "capabilities": m.Capabilities,
		"system_prompt": prompt, "include_instruction_content": include, "exposes": m.Exposes, "environment": m.Environment})
	digest := sha256.Sum256(b)
	return hex.EncodeToString(digest[:])
}

// RefreshManifest publishes accumulated declarations without restarting the heartbeat.
func (g *Guard) RefreshManifest(ctx context.Context) error { return g.connectOnce(ctx) }
