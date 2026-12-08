// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 CompFly AI

package flyedge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/compfly-ai/flyedge-go/simulation"
)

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
	Name         string   // frontmatter `name` — the identity drift recognition matches on
	Description  string   // frontmatter `description`
	AllowedTools []string // frontmatter `allowed-tools`
	Scripts      []string // filenames under <skill>/scripts/ — names only, never contents
	Source       string   // "framework" | "config" | "filesystem" — how it was discovered
	SourcePath   string   // where it was found, e.g. the materialized pack path
}

// ManifestInfo is what an agent declares about itself at Connect: its framework and the tools/
// models/skills it uses. The platform uses this for presence + manifest-seeded behavioral
// baselines.
type ManifestInfo struct {
	Framework string      // e.g. "langchaingo", "anthropic-sdk-go"
	Tools     []string    // tool names the agent can call
	Models    []string    // model ids the agent uses
	Skills    []SkillInfo // Anthropic Agent Skills available to the agent (frontmatter only)
	// Environment is unused: still accepted so existing callers compile. The manifest's environment
	// block is detected deployment info, and dev/staging/prod is set on invocation options instead.
	Environment string

	// Enterprise is an optional enterprise-identity block (provider, tenantId, roles, groups,
	// scopes, issuer, …). prism stores it on the agent (pass-through) for enterprise governance.
	Enterprise map[string]any
	// EnterpriseToken is the optional raw enterprise identity JWT (a body credential prism carries
	// through without interpreting). Set alongside Enterprise for enterprise-authenticated agents.
	EnterpriseToken string
}

// Connect registers the agent's manifest with the gateway (POST /v1/flyedge/connect), enabling
// presence tracking and manifest-seeded baselines. Explicit — call it once at startup. Requires a
// signed enforcer (a real Guard); a stub/offline enforcer returns an error.
//
// On success it also starts the config heartbeat poller (an owned goroutine, stopped by Close):
// the ConnectResponse carries the heartbeat cadence + initial model_mode, and the poller then keeps
// model_mode current, honors manifest-refresh requests, and surfaces the simulation block.
func (g *Guard) Connect(ctx context.Context, info ManifestInfo) error {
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
		g.simCtl.SetManifest(info.Tools, info.Models)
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
	if g.pollInterval <= 0 && cr.HeartbeatIntervalSeconds > 0 {
		g.pollInterval = time.Duration(cr.HeartbeatIntervalSeconds) * time.Second
	}
	g.pollMu.Unlock()
	g.applyModelMode(cr.ModelMode, cr.ModelModeSource)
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
	SDKVersion      string            `json:"sdk_version"`
	ManifestHash    string            `json:"manifest_hash"`
	Framework       frameworkInfo     `json:"framework"`
	Capabilities    agentCapabilities `json:"capabilities"`
	Environment     *environmentInfo  `json:"environment,omitempty"`
	Enterprise      map[string]any    `json:"enterprise,omitempty"`
	EnterpriseToken string            `json:"enterprise_token,omitempty"`
}

type frameworkInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Capability arrays are omitted when empty: the gateway treats an absent key as "preserve
// existing" rather than "agent reports zero".
type agentCapabilities struct {
	Tools  []toolCapability  `json:"tools,omitempty"`
	Models []modelCapability `json:"models,omitempty"`
	Skills []skillCapability `json:"skills,omitempty"`
}

type toolCapability struct {
	Name string `json:"name"`
}

// skillCapability is the frozen wire shape prism's SkillCapability expects (snake_case). Only
// declarative metadata crosses the wire — no skill body, no script contents.
type skillCapability struct {
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
	Scripts      []string `json:"scripts,omitempty"`
	Source       string   `json:"source,omitempty"`
	SourcePath   string   `json:"source_path,omitempty"`
}

type modelCapability struct {
	Provider string `json:"provider"`
	ModelID  string `json:"model_id"`
}

// environmentInfo is where the agent runs, in prism's EnvironmentInfo shape.
type environmentInfo struct {
	Deployment string `json:"deployment,omitempty"`
	Region     string `json:"region,omitempty"`
	Hostname   string `json:"hostname,omitempty"`
}

// processEnvironment detects the platform this process runs on.
func processEnvironment() *environmentInfo {
	_, err := os.Stat("/.dockerenv")
	return detectEnvironment(os.Getenv, err == nil)
}

// detectEnvironment reads deployment platform, region, and host from well-known platform env vars.
// Keep the order and values in step with flyedge (testdata/deployment_platforms.json).
func detectEnvironment(getenv func(string) string, dockerenv bool) *environmentInfo {
	set := func(k string) bool { return getenv(k) != "" }
	// Managed platforms first: some also set the generic signals checked last
	// (Container Apps may set KUBERNETES_SERVICE_HOST, Functions sets WEBSITE_SITE_NAME).
	var deployment string
	switch {
	case set("AWS_LAMBDA_FUNCTION_NAME"):
		deployment = "aws_lambda"
	case set("ECS_CONTAINER_METADATA_URI_V4") || set("ECS_CONTAINER_METADATA_URI"):
		deployment = "aws_ecs"
	case set("K_SERVICE") && set("FUNCTION_TARGET"):
		deployment = "cloud_run_functions"
	case set("K_SERVICE"):
		deployment = "cloud_run"
	case set("CLOUD_RUN_JOB"):
		deployment = "cloud_run_job"
	case set("FUNCTIONS_WORKER_RUNTIME"):
		deployment = "azure_functions"
	case set("CONTAINER_APP_NAME"):
		deployment = "azure_container_apps"
	case set("WEBSITE_SITE_NAME"):
		deployment = "azure_app_service"
	case set("VERCEL"):
		deployment = "vercel"
	case set("KUBERNETES_SERVICE_HOST"):
		deployment = "kubernetes"
	case dockerenv:
		deployment = "docker"
	}
	// Only alongside a platform: developer shells often export AWS_REGION/AWS_DEFAULT_REGION.
	var region string
	if deployment != "" {
		for _, k := range []string{"AWS_REGION", "AWS_DEFAULT_REGION", "REGION_NAME", "VERCEL_REGION"} {
			if region = getenv(k); region != "" {
				break
			}
		}
	}
	hostname := getenv("HOSTNAME")
	if hostname == "" {
		hostname, _ = os.Hostname()
	}
	return &environmentInfo{Deployment: deployment, Region: region, Hostname: hostname}
}

func buildManifest(info ManifestInfo) agentManifest {
	fw := info.Framework
	if fw == "" {
		fw = "flyedge-go"
	}
	var caps agentCapabilities
	for _, t := range info.Tools {
		caps.Tools = append(caps.Tools, toolCapability{Name: t})
	}
	for _, m := range info.Models {
		caps.Models = append(caps.Models, modelCapability{Provider: providerFor(m), ModelID: m})
	}
	for _, s := range info.Skills {
		caps.Skills = append(caps.Skills, skillCapability{
			Name:         s.Name,
			Description:  s.Description,
			AllowedTools: s.AllowedTools,
			Scripts:      s.Scripts,
			Source:       s.Source,
			SourcePath:   s.SourcePath,
		})
	}
	m := agentManifest{
		SDKVersion:   sdkVersion,
		Framework:    frameworkInfo{Name: fw, Version: sdkVersion},
		Capabilities: caps,
		Environment:  processEnvironment(),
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
	h := struct {
		F frameworkInfo     `json:"f"`
		C agentCapabilities `json:"c"`
	}{m.Framework, m.Capabilities}
	b, _ := json.Marshal(h)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
