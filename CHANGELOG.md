# Changelog

## 0.11.4

- Align rich manifest declarations and discovery with Prism, including prompt and tool artifacts and Gemini JSON-schema tools, for agents using platform invocation.
- Preserve large numbers in serialized tool arguments and retain oversized tool files while reporting their inspection status.

- Negotiate invocation recovery v2: retain running handlers, cumulative output and unacknowledged results across socket reconnects without executing a redelivered invocation twice. Preserve v1 behavior with older brokers and keep original deadlines and cancellation.

- Send inline files of every type as `content.attachments` with the declared type (lowercased; missing, empty or over 128 characters becomes `application/octet-stream`), not only images and PDFs. LangChain-style `file`/`image` blocks with a `base64` field and raw base64 in OpenAI `file_data` now send their bytes instead of an `unresolved` marker. The text view omits the bytes of any inline file. The Responses transport now sends its `input` files as attachments and omits their bytes from the text view; a remote URL or file ID there is an `unresolved` reference, as on Chat Completions. `skipped_unsupported` is accepted as an acknowledgment.
- Always send inline images and PDFs as `content.attachments`. Policy Enforcer decides from the agent's controls whether to inspect them and acknowledges a skip as `skipped_no_controls`. The per-agent `nontext_payload` setting and the `X-Agent-Payload-Revision` acknowledgment are removed, along with `WithAttachments` and `NontextPayloadAllowed`. A request with attachments is no longer retried text-only after a media failure; the failure follows FailMode. `WithoutAttachments()` builds a Guard that never sends attachments, for a host that inspects media through a separate Guard.
- A check answered with `indeterminate`, an empty decision or a decision this client does not know now follows FailMode, as in the Rust client: fail-closed denies with the server's reason (default `indeterminate`), fail-open allows with `fail_open`. Before, any such answer became an allow, and with a media acknowledgement it also passed the attachment check. The enforce client reports it as `*enforce.UndecidedError`.

## 0.11.3

- Request usage in streamed OpenAI Chat Completions during admitted invocations, preserving explicit caller options and leaving calls outside invocations unchanged.
- Automatically recover dropped invocation sockets within the authorized lease on recovery-capable brokers, with bounded retries and no replay of interrupted work.
- Send the turn's W3C `traceparent` on proxied model calls, so Prism records their pre- and post-LLM checks under the same turn as the SDK's own checks. A caller's own `traceparent` is kept when no turn trace is set.
- Report the SDK version from the module version the agent was built with, instead of a fixed `flyedge-go/0.8.0`. Builds without a released version report `flyedge-go/devel`.

## 0.11.2

- Fix scenario mock completion: `required_matches: 0` permits an optional mock to be used once without marking evidence incomplete. Required occurrences and unexpected-call rejection are unchanged.
- Send reverse-invocation WebSocket Pings every 10 seconds instead of 30, while retaining the independent 30-second Pong timeout. This provides margin before a gateway idle timeout; it does not replay interrupted invocations.

## 0.10.0

- Recognize Google and Anthropic Vertex generation routes in `WrapRoundTripper`, including URL-derived model IDs, signed proxy forwarding, and publisher-specific response/SSE inspection.

## 0.9.0

- Add explicit canonical scenario tool mocks and separate requested, mocked and executed evidence, with scoped reverse-invocation completion snapshots. See [canonical scenario integration](docs/CANONICAL_SCENARIOS.md).
- Preserve scenario evidence when simulation telemetry credentials renew.

Optional inspection of text in images and PDFs sent by your agents. Enable it per agent to include supported attachments in policy checks. Inspection is disabled by default and may add latency.

- Reuses the existing agent configuration refresh and shared SDK policy boundaries.
- Keeps ordinary text checks independent and enforces explicit policy blocks.
- Includes inspection status and file/page context in audit records without storing attachment bytes.
- Reports the feature version in agent connection metadata.

Native validation covers Microsoft Agent Framework with OpenAI Chat Completions. Azure AI Foundry Agent Service/Responses paths require separate transport qualification and are not certified by that test.
