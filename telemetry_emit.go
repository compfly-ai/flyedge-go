// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 CompFly AI

package flyedge

import (
	"maps"
	"time"

	"github.com/compfly-ai/flyedge-go/telemetry"
)

// Explicit telemetry emit helpers. flyedge-go does not auto-instrument frameworks
// (the Python SDK's OpenInference path); instead the caller — or the flyedged daemon,
// which passively observes real model calls — hands the facts it already has to these
// helpers, which emit the event types prism recognizes (llm_io/tool_io/session_*).
// They route through the Guard's configured telemetry sink, so they only reach the
// platform through the default cloud sink unless it is disabled or replaced; otherwise they're a
// no-op beyond the local recorder.

// RecordLLMCall emits an llm_io event — a model call's model/provider/token/latency
// facts — so cost/usage observability lands on the platform (prism records GenAI
// metrics for llm_io). Pass a streaming bool via RecordLLMCallStreamed when relevant.
func (g *Guard) RecordLLMCall(sessionID, requestID, model, provider string, inputTokens, outputTokens int64, latencyMS float64) {
	g.emitLLM(sessionID, requestID, model, provider, inputTokens, outputTokens, latencyMS, nil)
}

// RecordLLMCallStreamed is RecordLLMCall with an explicit streamed flag (stream_lifecycle).
func (g *Guard) RecordLLMCallStreamed(sessionID, requestID, model, provider string, inputTokens, outputTokens int64, latencyMS float64, streamed bool) {
	g.emitLLM(sessionID, requestID, model, provider, inputTokens, outputTokens, latencyMS, &streamed)
}

// LLMCall carries the facts of one model call. Token counts are the provider's own, reported as
// the provider reports them: InputTokens is the UNCACHED count, with cache reads/writes separate.
// The wire sums them into input_tokens and ships the breakdown alongside — callers never have to
// decide how to combine the tiers.
type LLMCall struct {
	// AgentFramework identifies the observing framework. Operation defaults to "chat".
	AgentFramework string
	Operation      string
	// Data carries optional metadata such as native turn IDs, finish reasons, or
	// content truncation indicators. Delegation keys are reserved by the SDK.
	Data map[string]any
	// Err describes a failed call, independent of policy-check decisions.
	Err string
	// Optional observed content for the call; callers decide what to capture.
	RequestFull  string
	ResponseFull string

	SessionID string
	RequestID string
	Model     string
	Provider  string

	// EndpointID / InstanceKey attribute the call to the endpoint-agent instance that made it.
	// Optional — a plain agent call leaves them empty and emits exactly as before.
	EndpointID  string
	InstanceKey string
	// UserID is the person the sensor attributed the instance to (internal id, never
	// an email). Optional — empty leaves the record unattributed.
	UserID string

	InputTokens      int64 // uncached input, as the provider reports it
	OutputTokens     int64
	CacheReadTokens  int64 // prompt-cache hits; frequently orders of magnitude above InputTokens
	CacheWriteTokens int64 // prompt-cache creation

	LatencyMS float64
	Streamed  *bool

	// Trace placement. TraceID/SpanID put the call in the caller's span tree, so a check that
	// names this span as its parent (ContextWithTrace) renders nested under the call it governs
	// rather than as an orphan root. Optional — leave both empty and the event ships untraced, as
	// before.
	TraceID string
	SpanID  string

	// OccurredAt is when the call actually happened. An observer reporting a call it read from a
	// transcript or a log is not reporting it at the instant it emits, and the platform orders a
	// trace by this timestamp — so a passive sensor must say when, not let the emit time stand in.
	// Zero means now.
	OccurredAt time.Time

	// Delegation, for a call made by a subagent rather than by the agent's main loop. A subagent
	// runs inside its parent and reports the parent's SessionID, so without these its spend is
	// indistinguishable from work the parent did itself.
	//
	// AgentID names the subagent; ParentSpanID nests the call under the work that spawned it;
	// ComponentName carries the subagent's type when the host reports one. All optional — a call
	// from the main loop leaves them empty and emits exactly as before.
	AgentID       string
	ParentSpanID  string
	ComponentName string
}

// RecordLLMCallDetail emits an llm_io event from a full LLMCall, including cache tiers. Prefer it
// over RecordLLMCall for any provider that reports prompt caching: without the cache counts the
// platform's view of input volume is wrong by orders of magnitude, not by a rounding error.
func (g *Guard) RecordLLMCallDetail(c LLMCall) {
	if g == nil || g.tel == nil {
		return
	}
	operation := c.Operation
	if operation == "" {
		operation = "chat"
	}
	ev := telemetry.Event{
		AgentFramework: c.AgentFramework, Data: maps.Clone(c.Data), Err: c.Err,
		RequestFull: c.RequestFull, ResponseFull: c.ResponseFull,
		Type: telemetry.EventLLMIO, SessionID: c.SessionID, RequestID: c.RequestID,
		EndpointID: c.EndpointID, InstanceKey: c.InstanceKey, UserID: c.UserID,
		Model: c.Model, Provider: c.Provider, Operation: operation,
		InputTokens: c.InputTokens, OutputTokens: c.OutputTokens,
		TotalTokens:      c.InputTokens + c.OutputTokens,
		CacheReadTokens:  c.CacheReadTokens,
		CacheWriteTokens: c.CacheWriteTokens,
		LatencyMS:        c.LatencyMS, Streaming: c.Streamed, OccurredAt: orNow(c.OccurredAt),
		Name:         c.ComponentName,
		TraceID:      c.TraceID,
		SpanID:       c.SpanID,
		ParentSpanID: c.ParentSpanID,
	}
	// A delegated call is attributed to the subagent that made it. The agent id itself stays the
	// authenticated agent's — the platform resolves that from the batch, and overwriting it here
	// would misattribute the spend to a subagent that holds no identity of its own.
	//
	// The subagent id stands in for a span only when the caller named none: it is an agent id, not
	// a 16-hex span, so a real span always wins — otherwise supplying one would silently break the
	// trace placement it was passed for.
	if c.AgentID != "" {
		if ev.SpanID == "" {
			ev.SpanID = c.AgentID
		}
		if ev.Data == nil {
			ev.Data = make(map[string]any)
		}
		ev.Data["delegated"] = true
		ev.Data["subagent_id"] = c.AgentID
		if c.ComponentName != "" {
			ev.Data["subagent_type"] = c.ComponentName
		}
	}
	g.tel.Record(ev)
}

func (g *Guard) emitLLM(sessionID, requestID, model, provider string, inputTokens, outputTokens int64, latencyMS float64, streamed *bool) {
	g.RecordLLMCallDetail(LLMCall{
		SessionID: sessionID, RequestID: requestID, Model: model, Provider: provider,
		InputTokens: inputTokens, OutputTokens: outputTokens, LatencyMS: latencyMS, Streamed: streamed,
	})
}

// ToolIO carries one observed tool invocation. ArgsJSON/ResultJSON are optional audit payloads;
// callers that only need usage attribution can leave them empty.
type ToolIO struct {
	// LatencyMS is the observed execution duration; zero means unknown.
	LatencyMS float64
	// Err describes a failed tool execution, independent of policy decisions.
	Err       string
	SessionID string
	RequestID string
	ToolName  string

	// EndpointID / InstanceKey attribute the tool call to the endpoint-agent instance that made it.
	// Optional — a plain agent call leaves them empty and emits exactly as before.
	EndpointID  string
	InstanceKey string
	// UserID is the person the sensor attributed the instance to (internal id, never
	// an email). Optional — empty leaves the record unattributed.
	UserID string

	// Delegation, for a tool call made by a subagent rather than by the agent's main loop. A
	// subagent runs inside its parent and reports the parent's SessionID, so without these its
	// tool use is indistinguishable from the parent's own. AgentID names the subagent;
	// ComponentName carries its type when the host reports one. Both optional — a main-loop call
	// leaves them empty and emits exactly as before. Mirrors LLMCall's delegation fields.
	AgentID       string
	ComponentName string

	ArgsJSON   string
	ResultJSON string

	TraceID        string
	SpanID         string
	ParentSpanID   string
	AgentFramework string
	Data           map[string]any

	// OccurredAt is when the tool actually ran. Zero means now — see LLMCall.OccurredAt for why an
	// observer has to say when rather than let the emit time stand in.
	OccurredAt time.Time
}

// RecordToolIO emits a tool_io event (tool name + args/result). argsJSON/resultJSON are
// carried as the audit request/response payloads.
func (g *Guard) RecordToolIO(sessionID, requestID, toolName, argsJSON, resultJSON string) {
	g.RecordToolIODetail(ToolIO{
		SessionID: sessionID, RequestID: requestID, ToolName: toolName,
		ArgsJSON: argsJSON, ResultJSON: resultJSON,
	})
}

// RecordToolIODetail emits an attributed tool_io event from a full ToolIO.
func (g *Guard) RecordToolIODetail(c ToolIO) {
	if g != nil && c.Err == "" {
		g.observeManifestTool(c.ToolName, c.ResultJSON)
	}
	if g != nil && g.simCtl != nil {
		g.simCtl.ObserveScenarioTool(c.SessionID, "component.executed", c.ToolName, map[string]any{"result": jsonAnyOrString(c.ResultJSON), "error": c.Err})
	}
	if g == nil || g.tel == nil {
		return
	}
	data := c.Data
	// A delegated tool call is attributed to the subagent that made it. The subagent id and type
	// ride the data map, exactly as RecordLLMCallDetail carries them, so the platform can split a
	// session's own tool use from its subagents' without a schema change.
	if c.AgentID != "" {
		if data == nil {
			data = make(map[string]any)
		} else {
			clone := make(map[string]any, len(data)+2)
			for k, v := range data {
				clone[k] = v
			}
			data = clone
		}
		data["delegated"] = true
		data["subagent_id"] = c.AgentID
		if c.ComponentName != "" {
			data["subagent_type"] = c.ComponentName
		}
	}
	g.tel.Record(telemetry.Event{
		Type: telemetry.EventToolIO, SessionID: c.SessionID, RequestID: c.RequestID,
		LatencyMS: c.LatencyMS, Err: c.Err,
		EndpointID: c.EndpointID, InstanceKey: c.InstanceKey, UserID: c.UserID,
		TraceID: c.TraceID, SpanID: c.SpanID, ParentSpanID: c.ParentSpanID,
		Name: c.ToolName, Operation: "tool.call",
		AgentFramework: c.AgentFramework,
		RequestFull:    c.ArgsJSON, ResponseFull: c.ResultJSON, Data: data,
		OccurredAt: orNow(c.OccurredAt),
	})
}

// orNow resolves an optional caller-supplied event time. A passive observer knows when the thing
// it saw happened; an inline caller usually does not care and leaves it zero.
func orNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// RecordSessionStart / RecordSessionSummary emit agent-session lifecycle telemetry.
// data is an optional payload (e.g. rolled-up stats on summary).
func (g *Guard) RecordSessionStart(sessionID string, data map[string]any) {
	g.emitSession(telemetry.EventSessionStart, sessionID, data)
}

func (g *Guard) RecordSessionSummary(sessionID string, data map[string]any) {
	g.emitSession(telemetry.EventSessionSummary, sessionID, data)
}

func (g *Guard) emitSession(typ, sessionID string, data map[string]any) {
	if g == nil || g.tel == nil {
		return
	}
	g.tel.Record(telemetry.Event{Type: typ, SessionID: sessionID, Data: data, OccurredAt: time.Now()})
}
