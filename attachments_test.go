package flyedge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type mediaSigner struct{}

func (mediaSigner) DID() string                                       { return "did:test:media" }
func (mediaSigner) KeyID() string                                     { return "test" }
func (mediaSigner) Sign([]byte, time.Time) (map[string]string, error) { return nil, nil }

type mediaChecker struct {
	requests []CheckRequest
	decision Decision
	err      error
}

func (m *mediaChecker) Check(_ context.Context, r CheckRequest) (Decision, error) {
	m.requests = append(m.requests, r)
	return m.decision, m.err
}

type mediaProvider struct {
	body  string
	calls int
	reply string
}

func (m *mediaProvider) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	m.body = string(b)
	m.calls++
	reply := m.reply
	if reply == "" {
		reply = `{}`
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply))}, nil
}

func mediaGuard(t *testing.T, checker *mediaChecker, mode FailMode) *Guard {
	t.Helper()
	g, err := New(Config{FailMode: mode}, WithSigner(mediaSigner{}), WithEnforcer(checker))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return g
}

const mediaBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":[{"type":"text","text":"Read this"},{"type":"image_url","image_url":{"url":"data:image/png;base64,c3ludGhldGlj"}}]}]}`

func TestMediaTransportSendsAttachmentsAndPreservesProviderInput(t *testing.T) {
	rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"decoded"}`}}}
	g := mediaGuard(t, rec, FailOpen)
	base := &mediaProvider{}
	req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", strings.NewReader(mediaBody))
	_, err := g.WrapRoundTripper(base).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if base.body != mediaBody {
		t.Fatal("provider body was changed")
	}
	if len(rec.requests) != 1 {
		t.Fatalf("checks=%d", len(rec.requests))
	}
	payload := rec.requests[0].Content
	if len(payload.Attachments) == 0 {
		t.Fatal("inline media not sent")
	}
	if strings.Contains(payload.Full, "c3ludGhldGlj") {
		t.Fatal("binary leaked into policy text")
	}
}

func TestMediaAvailabilityAndExplicitDeny(t *testing.T) {
	for _, mode := range []FailMode{FailOpen, FailClosed} {
		for _, reason := range []string{"transport", "unconfirmed", "deny", "decoded"} {
			rec := &mediaChecker{decision: Decision{Action: ActionAllow}}
			switch reason {
			case "transport":
				rec.err = errors.New("503 unavailable")
			case "deny":
				rec.decision = Decision{Action: ActionDeny, Reason: "fixture-deny"}
			case "decoded":
				rec.decision.Detail = map[string]any{"intent_metadata_json": `{"nontext_status":"decoded"}`}
			}
			g := mediaGuard(t, rec, mode)
			dec, err := g.Check(context.Background(), CheckRequest{Content: Content{Full: "caption", Attachments: []Attachment{{ID: "a", MediaType: "image/png", DataBase64: "c3ludGhldGlj"}}}})
			wantDeny := reason == "deny" || (reason != "decoded" && mode == FailClosed)
			if (err != nil) != wantDeny || (dec.Action == ActionDeny) != wantDeny {
				t.Fatalf("%s/%s unexpected verdict: %+v %v", mode, reason, dec, err)
			}
			if reason == "decoded" && dec.NontextStatus != "decoded" {
				t.Fatal("decoder acknowledgment missing")
			}
		}
	}
}

func TestMediaFailureNeverRetriesTextOnly(t *testing.T) {
	ack := func(status string) map[string]any {
		return map[string]any{"intent_metadata_json": `{"nontext_status":"` + status + `"}`}
	}
	cases := map[string]struct {
		decision Decision
		err      error
		denyOpen bool // verdict under FailOpen; FailClosed denies every case but skipped_no_controls
	}{
		"transport":           {decision: Decision{Action: ActionAllow}, err: errors.New("503 unavailable")},
		"unacknowledged":      {decision: Decision{Action: ActionAllow, Detail: ack("uninspected")}},
		"uninspected deny":    {decision: Decision{Action: ActionDeny, Reason: "nontext_uninspected"}, denyOpen: true},
		"limit deny":          {decision: Decision{Action: ActionDeny, Reason: "nontext_limit_exceeded"}, denyOpen: true},
		"skipped_no_controls": {decision: Decision{Action: ActionAllow, Detail: ack("skipped_no_controls")}},
	}
	for _, mode := range []FailMode{FailOpen, FailClosed} {
		for name, c := range cases {
			rec := &mediaChecker{decision: c.decision, err: c.err}
			g := mediaGuard(t, rec, mode)
			base := &mediaProvider{}
			req, _ := http.NewRequest("POST", "https://api.openai.com/v1/chat/completions", strings.NewReader(mediaBody))
			resp, err := g.WrapRoundTripper(base).RoundTrip(req)
			if resp != nil {
				resp.Body.Close()
			}
			wantDeny := c.denyOpen || (mode == FailClosed && name != "skipped_no_controls")
			var denied *DenyError
			if errors.As(err, &denied) != wantDeny || (base.calls == 0) != wantDeny {
				t.Errorf("mode=%s %s: provider calls=%d err=%v, want deny=%v", mode, name, base.calls, err, wantDeny)
			}
			if len(rec.requests) != 1 || len(rec.requests[0].Content.Attachments) != 1 {
				t.Errorf("mode=%s %s: want one check carrying the attachment, got %d checks", mode, name, len(rec.requests))
			}
		}
	}
	rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: ack("skipped_no_controls")}}
	dec, err := mediaGuard(t, rec, FailClosed).Check(context.Background(), CheckRequest{Content: Content{Full: "caption", Attachments: []Attachment{{ID: "a", MediaType: "image/png", DataBase64: "c3ludGhldGlj"}}}})
	if err != nil || dec.Action != ActionAllow || dec.NontextStatus != "skipped_no_controls" {
		t.Fatalf("skipped_no_controls must allow and keep its status: %+v %v", dec, err)
	}
}

func TestMediaShapeLimitsAndNoLocalResolution(t *testing.T) {
	items := ExtractAttachments(map[string]any{"input": []any{map[string]any{"type": "input_file", "file_data": "data:application/pdf;base64,cGRm"}}})
	if len(items) != 1 || items[0].MediaType != "application/pdf" {
		t.Fatal(items)
	}
	remote := ExtractAttachments(map[string]any{"type": "image_url", "image_url": "https://example.invalid/a.png"})
	if len(remote) != 1 || remote[0].MediaType != "unresolved" || remote[0].DataBase64 != "" {
		t.Fatal("reference resolved")
	}
	big := ExtractAttachments(map[string]any{"type": "input_file", "file_data": "data:application/pdf;base64," + strings.Repeat("A", mediaTransportLimit)})
	if len(big) != 1 || big[0].DataBase64 != "" || big[0].Oversize == nil {
		t.Fatal("transport limit did not strip binary")
	}
	if len(ExtractAttachments(`base64 text c3ludGhldGlj`)) != 0 {
		t.Fatal("ordinary text decoded")
	}
}

func zeroPDFBase64(size int) string {
	return strings.Repeat("A", size/3*4) + []string{"", "AA==", "AAA="}[size%3]
}

func pdfAttachments(t *testing.T, sizes ...int) []Attachment {
	t.Helper()
	var blocks []any
	for _, size := range sizes {
		blocks = append(blocks, map[string]any{"type": "input_file", "file_data": "data:application/pdf;base64," + zeroPDFBase64(size)})
	}
	items := ExtractAttachments([]any{map[string]any{"role": "user", "content": blocks}})
	body, _ := json.Marshal(CheckRequest{Content: Content{Full: "read these", Attachments: items}})
	if len(body) >= 40<<20 {
		t.Fatalf("check body %d bytes, over Prism's 40 MiB limit", len(body))
	}
	return items
}

func TestFilesUpTo25MiBReachPEAsBytes(t *testing.T) {
	for _, sizes := range [][]int{{12 << 20}, {25 << 20}, {2621440, 2621440, 2621440, 2621440, 2621440, 2621440, 2621440, 2621440, 2621440, 2621440}} {
		items := pdfAttachments(t, sizes...)
		if len(items) != len(sizes) {
			t.Fatalf("%d attachments for %d files", len(items), len(sizes))
		}
		for i, item := range items {
			if item.DataBase64 != zeroPDFBase64(sizes[i]) || item.Oversize != nil {
				t.Fatalf("file %d of %d bytes was not sent as bytes", i, sizes[i])
			}
		}
	}
}

func TestFilesPastTheWireBudgetGoAsFileMarkersPEAccepts(t *testing.T) {
	marker := func(item Attachment) string {
		raw, _ := json.Marshal(item)
		return string(raw)
	}
	items := pdfAttachments(t, 25<<20, 10<<20, 3)
	if len(items) != 3 || items[0].DataBase64 != zeroPDFBase64(25<<20) || items[2].DataBase64 != "AAAA" {
		t.Fatal("the files that fit must keep their bytes")
	}
	if got := marker(items[1]); got != `{"id":"attachment-2","media_type":"application/pdf","data_base64":"","oversize":{"observed_bytes":10485760,"scope":"file"}}` {
		t.Fatal(got)
	}
	items = pdfAttachments(t, 30<<20)
	if got := marker(items[0]); len(items) != 1 || got != `{"id":"attachment-1","media_type":"application/pdf","data_base64":"","oversize":{"observed_bytes":31457280,"scope":"file"}}` {
		t.Fatal(got)
	}
	sizes := make([]int, maxAttachments+1)
	for i := range sizes {
		sizes[i] = 3
	}
	items = pdfAttachments(t, sizes...)
	// PE's validator requires exactly this shape for a count marker.
	if got := marker(items[0]); len(items) != 1 || got != `{"id":"attachment-count","media_type":"unresolved","data_base64":"","oversize":{"limit_attachments":10,"observed_attachments":11,"scope":"attachment_count"}}` {
		t.Fatal(got)
	}
}

func TestToolMediaSentAsAttachmentNotText(t *testing.T) {
	rec := &mediaChecker{decision: Decision{Action: ActionAllow}}
	g := mediaGuard(t, rec, FailOpen)
	input := map[string]any{"image": map[string]any{"type": "image", "source": map[string]any{"media_type": "image/png", "data": "c3ludGhldGlj"}}, "query": "summarize"}
	_, err := g.CheckToolCall(context.Background(), "test", "example", input)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.requests[0].Content.Full, "c3ludGhldGlj") || strings.Contains(rec.requests[0].Operation.ToolArgsJSON, "c3ludGhldGlj") || len(rec.requests[0].Content.Attachments) != 1 {
		t.Fatal("tool media must leave the text view and travel as one attachment")
	}
	if input["image"].(map[string]any)["source"].(map[string]any)["data"] != "c3ludGhldGlj" {
		t.Fatal("original input mutated")
	}
}

func TestSerializedToolMediaDoesNotEnterAuditText(t *testing.T) {
	value := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"c3ludGhldGlj"}}`
	rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"decoded"}`}}}
	g := mediaGuard(t, rec, FailOpen)
	_, err := g.CheckToolCall(context.Background(), "fixture", "image_tool", value)
	if err != nil {
		t.Fatal(err)
	}
	request := rec.requests[len(rec.requests)-1]
	if strings.Contains(request.Content.Full, "c3ludGhldGlj") || strings.Contains(request.Operation.ToolArgsJSON, "c3ludGhldGlj") {
		t.Fatal("encoded source entered text")
	}
	if len(request.Content.Attachments) == 0 {
		t.Fatal("serialized tool media not sent")
	}
}

func TestPlainTextEncodedInputKeepsExistingRoute(t *testing.T) {
	rec := &mediaChecker{decision: Decision{Action: ActionAllow}}
	g := mediaGuard(t, rec, FailOpen)
	text := "Inspect this encoded text: c3ludGhldGlj data:image/png;base64,c3ludGhldGlj"
	_, err := g.Check(context.Background(), CheckRequest{Content: Content{Full: text}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.requests[0].Content.Full != text || len(rec.requests[0].Content.Attachments) != 0 {
		t.Fatal("ordinary text route changed")
	}
}

func TestToolDocumentTextStaysVisibleToPolicy(t *testing.T) {
	rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"decoded"}`}}}
	g := mediaGuard(t, rec, FailOpen)
	input := map[string]any{
		"plain":  map[string]any{"type": "document", "text": "sensitive content"},
		"source": map[string]any{"type": "document", "source": map[string]any{"type": "text", "media_type": "text/plain", "data": "quarterly figures"}},
		"image":  map[string]any{"type": "image", "caption": "scanned form", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "c3ludGhldGlj"}},
	}
	if _, err := g.CheckToolCall(context.Background(), "s", "files", input); err != nil {
		t.Fatal(err)
	}
	r := rec.requests[0]
	for _, s := range []string{r.Content.Full, r.Operation.ToolArgsJSON} {
		for _, want := range []string{"sensitive content", "quarterly figures", "scanned form"} {
			if !strings.Contains(s, want) {
				t.Fatalf("text %q hidden from policy: %s", want, s)
			}
		}
		if strings.Contains(s, "c3ludGhldGlj") {
			t.Fatalf("image bytes entered policy text")
		}
	}
	if len(r.Content.Attachments) != 1 {
		t.Fatalf("attachments=%d", len(r.Content.Attachments))
	}
}

func TestTypedToolInputMediaInspected(t *testing.T) {
	type source struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	}
	type block struct {
		Type   string `json:"type"`
		Source source `json:"source"`
	}
	type args struct {
		Query  string  `json:"query"`
		Blocks []block `json:"blocks"`
		Count  int64   `json:"count"`
	}
	in := args{Query: "summarize", Blocks: []block{{Type: "image", Source: source{"base64", "image/png", "c3ludGhldGlj"}}}, Count: 9007199254740993}
	for _, input := range []any{
		in,
		map[string]any{"query": in.Query, "blocks": in.Blocks, "count": in.Count},
		[]any{in.Query, in.Blocks, in.Count},
		map[string]any{"nested": []any{map[string][]args{"arguments": {in}}}},
	} {
		original, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"decoded"}`}}}
		g := mediaGuard(t, rec, FailOpen)
		if _, err := g.CheckToolCall(context.Background(), "s", "files", input); err != nil {
			t.Fatal(err)
		}
		r := rec.requests[0]
		if strings.Contains(r.Content.Full, "c3ludGhldGlj") || strings.Contains(r.Operation.ToolArgsJSON, "c3ludGhldGlj") {
			t.Fatalf("typed input bytes entered policy text")
		}
		if !strings.Contains(r.Content.Full, "summarize") || !strings.Contains(r.Content.Full, "9007199254740993") {
			t.Fatalf("typed input text changed: %s", r.Content.Full)
		}
		if len(r.Content.Attachments) != 1 {
			t.Fatalf("attachments=%d", len(r.Content.Attachments))
		}
		after, err := json.Marshal(input)
		if err != nil || string(after) != string(original) {
			t.Fatal("original tool input mutated")
		}
	}
}

func TestMediaAcknowledgmentAcceptsNoControlsSkip(t *testing.T) {
	for status, want := range map[string]bool{"decoded": true, "skipped_no_controls": true, "uninspected": false, "skipped_disabled": false, "skipped_oversize": true, "skipped_unsupported": true} {
		dec := Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"` + status + `"}`}}
		if _, ok := mediaAcknowledgment(dec); ok != want {
			t.Errorf("%s acknowledged=%v, want %v", status, ok, want)
		}
	}
}

func TestWithoutAttachmentsKeepsTextAndSendsNoMedia(t *testing.T) {
	value := map[string]any{"caption": "chart", "image": map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,c3ludGhldGlj"}}}
	full := ""
	for _, without := range []bool{false, true} {
		rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"decoded"}`}}}
		opts := []Option{WithSigner(mediaSigner{}), WithEnforcer(rec)}
		if without {
			opts = append(opts, WithoutAttachments())
		}
		g, err := New(Config{FailMode: FailClosed}, opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { g.Close() })
		if _, err := g.CheckToolResponse(context.Background(), "s", "render", value); err != nil {
			t.Fatal(err)
		}
		sent := rec.requests[len(rec.requests)-1].Content
		if got := len(sent.Attachments); got != map[bool]int{false: 1, true: 0}[without] {
			t.Fatalf("without=%v: attachments=%d", without, got)
		}
		if without && sent.Full != full {
			t.Fatalf("text view changed:\n%s\n%s", full, sent.Full)
		}
		full = sent.Full
	}
}

const (
	docxType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	xlsxType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
)

func attachmentPairs(items []Attachment) [][2]string {
	var out [][2]string
	for _, item := range items {
		out = append(out, [2]string{item.MediaType, item.DataBase64})
	}
	return out
}

func TestAnyInlineFileTypeReachesPEWithItsDeclaredType(t *testing.T) {
	openAI := `{"model":"gpt-4o-mini","input":[{"role":"user","content":[` +
		`{"type":"input_text","text":"summarize the files"},` +
		`{"type":"input_file","filename":"plan.docx","file_data":"data:` + docxType + `;base64,ZG9jeA=="},` +
		`{"type":"input_file","filename":"budget.xlsx","file_data":"data:` + xlsxType + `;base64,eGxzeA=="},` +
		`{"type":"input_file","file_data":"data:text/csv;charset=utf-8;base64,YSxi"},` +
		`{"type":"input_file","file_data":"data:Application/ZIP;base64,emlw"},` +
		`{"type":"input_image","image_url":"data:image/png;base64,cG5n"}]}]}`
	anthropic := `{"model":"claude","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"summarize the files"},` +
		`{"type":"document","source":{"type":"base64","media_type":"` + docxType + `","data":"ZG9jeA=="}},` +
		`{"type":"document","source":{"type":"base64","media_type":"` + xlsxType + `","data":"eGxzeA=="}},` +
		`{"type":"document","source":{"type":"base64","media_type":"","data":"Ymlu"}},` +
		`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"deny"}},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"anBn"}}]}]}`
	cases := []struct {
		url, body, reply string
		want             [][2]string
	}{
		{"https://api.openai.com/v1/responses", openAI, `{"output":[]}`, [][2]string{{docxType, "ZG9jeA=="}, {xlsxType, "eGxzeA=="}, {"text/csv", "YSxi"}, {"application/zip", "emlw"}, {"image/png", "cG5n"}}},
		{"https://api.anthropic.com/v1/messages", anthropic, "", [][2]string{{docxType, "ZG9jeA=="}, {xlsxType, "eGxzeA=="}, {"application/octet-stream", "Ymlu"}, {"image/jpeg", "anBn"}}},
	}
	for _, c := range cases {
		rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"skipped_unsupported"}`}}}
		g := mediaGuard(t, rec, FailClosed)
		base := &mediaProvider{reply: c.reply}
		req, _ := http.NewRequest("POST", c.url, strings.NewReader(c.body))
		resp, err := g.WrapRoundTripper(base).RoundTrip(req)
		if err != nil {
			t.Fatalf("%s: skipped_unsupported must allow: %v", c.url, err)
		}
		resp.Body.Close()
		if base.body != c.body {
			t.Fatalf("%s: provider body was changed", c.url)
		}
		sent := rec.requests[0]
		got := attachmentPairs(sent.Content.Attachments)
		if len(got) != len(c.want) {
			t.Fatalf("%s: attachments %v, want %v", c.url, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%s: attachments %v, want %v", c.url, got, c.want)
			}
		}
		if !strings.Contains(sent.Content.Full, "summarize the files") {
			t.Fatalf("%s: text hidden from policy: %s", c.url, sent.Content.Full)
		}
		for _, b := range []string{"ZG9jeA", "eGxzeA", "YSxi", "emlw", "cG5n", "Ymlu", "anBn"} {
			if strings.Contains(sent.Content.Full, b) {
				t.Fatalf("%s: %s entered policy text: %s", c.url, b, sent.Content.Full)
			}
		}
	}
}

func TestUndeclaredOrOverlongTypesGoAsOctetStream(t *testing.T) {
	long := "application/" + strings.Repeat("x", 140)
	items := ExtractAttachments([]any{
		map[string]any{"type": "input_file", "file_data": "data:;base64,Ymlu"},
		map[string]any{"type": "input_file", "file_data": "data:" + long + ";base64,Ymlu"},
		map[string]any{"inline_data": map[string]any{"mime_type": long, "data": "Ymlu"}},
	})
	if len(items) != 3 {
		t.Fatal(items)
	}
	for _, item := range items {
		if item.MediaType != "application/octet-stream" || item.DataBase64 != "Ymlu" {
			t.Fatal(items)
		}
	}
}

func TestInlineFileBytesLeaveNonJSONText(t *testing.T) {
	text := "tool said {'type': 'document', 'source': {'type': 'base64', 'media_type': '" + docxType + "', 'data': 'ZG9jeA=='}} and data:application/zip;base64,emlw"
	got := mediaAuditText(text)
	if strings.Contains(got, "ZG9jeA") || strings.Contains(got, "emlw") || !strings.Contains(got, "tool said") {
		t.Fatal(got)
	}
	plain := "{'type': 'text', 'media_type': 'text/plain', 'data': 'quarterly figures'}"
	if mediaAuditText(plain) != plain {
		t.Fatal("text source hidden from policy")
	}
}

func TestOfficeFilesMixedWithImagesKeepTheMarkerRules(t *testing.T) {
	file := func(mime string, size int) any {
		return map[string]any{"type": "input_file", "file_data": "data:" + mime + ";base64," + zeroPDFBase64(size)}
	}
	items := ExtractAttachments([]any{file(docxType, 25<<20), file(xlsxType, 10<<20), file("image/png", 3)})
	body, _ := json.Marshal(CheckRequest{Content: Content{Full: "read these", Attachments: items}})
	if len(body) >= 40<<20 {
		t.Fatalf("check body %d bytes, over Prism's 40 MiB limit", len(body))
	}
	if len(items) != 3 || items[0].MediaType != docxType || items[0].DataBase64 != zeroPDFBase64(25<<20) || items[2].MediaType != "image/png" || items[2].DataBase64 != "AAAA" {
		t.Fatal("the files that fit must keep their bytes and types")
	}
	if raw, _ := json.Marshal(items[1]); string(raw) != `{"id":"attachment-2","media_type":"`+xlsxType+`","data_base64":"","oversize":{"observed_bytes":10485760,"scope":"file"}}` {
		t.Fatal(string(raw))
	}
	var blocks []any
	for i := 0; i <= maxAttachments; i++ {
		blocks = append(blocks, file([]string{docxType, xlsxType, "image/png"}[i%3], 3))
	}
	items = ExtractAttachments(blocks)
	if raw, _ := json.Marshal(items); len(items) != 1 || string(raw) != `[{"id":"attachment-count","media_type":"unresolved","data_base64":"","oversize":{"limit_attachments":10,"observed_attachments":11,"scope":"attachment_count"}}]` {
		t.Fatal(string(raw))
	}
}

func TestFileBlocksWithoutADataURLKeepTheirBytes(t *testing.T) {
	cases := []struct {
		block any
		want  string
	}{
		{map[string]any{"type": "file", "base64": "ZG9jeC1D", "mime_type": docxType, "filename": "plan.docx"}, docxType},
		{map[string]any{"type": "file", "base64": "ZG9jeC1D", "mimeType": docxType}, docxType},
		{map[string]any{"type": "file", "base64": "ZG9jeC1D", "mediaType": xlsxType}, xlsxType},
		{map[string]any{"type": "file", "base64": "ZG9jeC1D", "mime_type": ""}, "application/octet-stream"},
		{map[string]any{"type": "file", "base64": "ZG9jeC1D", "filename": "opaque.bin"}, "application/octet-stream"},
		{map[string]any{"type": "image", "base64": "ZG9jeC1D", "mime_type": "image/png"}, "image/png"},
		{map[string]any{"type": "input_file", "file_data": "ZG9jeC1D"}, "application/octet-stream"},
		{map[string]any{"type": "file", "file": map[string]any{"filename": "opaque.bin", "file_data": "ZG9jeC1D"}}, "application/octet-stream"},
		{map[string]any{"inlineData": map[string]any{"data": "ZG9jeC1D"}}, "application/octet-stream"},
		{map[string]any{"type": "document", "source": map[string]any{"type": "base64", "data": "ZG9jeC1D"}}, "application/octet-stream"},
	}
	for _, c := range cases {
		rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"skipped_unsupported"}`}}}
		g := mediaGuard(t, rec, FailClosed)
		input := map[string]any{"query": "summarize the files", "files": []any{c.block}}
		if _, err := g.CheckToolCall(context.Background(), "s", "files", input); err != nil {
			t.Fatalf("%v: %v", c.block, err)
		}
		r := rec.requests[0]
		if got := attachmentPairs(r.Content.Attachments); len(got) != 1 || got[0] != [2]string{c.want, "ZG9jeC1D"} {
			t.Fatalf("%v: attachments %v", c.block, got)
		}
		for _, text := range []string{r.Content.Full, r.Operation.ToolArgsJSON} {
			if strings.Contains(text, "ZG9jeC1D") || !strings.Contains(text, "summarize the files") {
				t.Fatalf("%v: text view %s", c.block, text)
			}
		}
	}
	mixed := []any{
		map[string]any{"type": "text", "text": "Check these files"},
		map[string]any{"type": "input_file", "filename": "a.docx", "file_data": "data:" + docxType + ";base64,ZG9jeC1O"},
		map[string]any{"inline_data": map[string]any{"mime_type": xlsxType, "data": "eGxzeC1P"}},
		map[string]any{"type": "file", "filename": "opaque.bin", "base64": "dW5rbm93bi1Q"},
	}
	got := attachmentPairs(ExtractAttachments(mixed))
	want := [][2]string{{docxType, "ZG9jeC1O"}, {xlsxType, "eGxzeC1P"}, {"application/octet-stream", "dW5rbm93bi1Q"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("mixed attachments %v", got)
	}
	if items := ExtractAttachments(map[string]any{"type": "file", "base64": "policy-restricted text"}); len(items) != 1 || items[0].MediaType != "unresolved" || items[0].DataBase64 != "" {
		t.Fatalf("ordinary text sent as file bytes: %v", items)
	}
}

// Tool arguments may arrive as a Go value or as serialized JSON. Past the parse budget the
// serialized form used to lose its file entirely, so PE could not apply the oversize rule.
func TestOversizedToolFileGetsSameMarkerAsValueOrSerializedJSON(t *testing.T) {
	data := base64.StdEncoding.EncodeToString(make([]byte, 30<<20))
	args := map[string]any{"content": []any{map[string]any{
		"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + data}}}}
	raw, _ := json.Marshal(args)
	for name, value := range map[string]any{"value": args, "serialized": string(raw)} {
		t.Run(name, func(t *testing.T) {
			rec := &mediaChecker{decision: Decision{Action: ActionDeny, Reason: "nontext_limit_exceeded"}}
			g := mediaGuard(t, rec, FailClosed)
			dec, err := g.CheckToolCall(context.Background(), "s", "upload", value)
			if err == nil || dec.Action != ActionDeny {
				t.Fatalf("want deny, got %v %v", dec.Action, err)
			}
			c := rec.requests[0].Content
			if strings.Contains(c.Full, data[:64]) {
				t.Fatal("file bytes leaked into policy text")
			}
			if len(c.Attachments) != 1 || c.Attachments[0].MediaType != "image/png" ||
				c.Attachments[0].Oversize["observed_bytes"] != decodedSize(data) {
				t.Fatalf("want one image/png oversize marker, got %+v", c.Attachments)
			}
		})
	}
}

func TestSerializedToolArgsKeepLargeNumbersExact(t *testing.T) {
	const id = "9007199254740993" // above 2^53, so a float64 would round it
	raw := `{"record_id":` + id + `,"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}`
	rec := &mediaChecker{decision: Decision{Action: ActionAllow, Detail: map[string]any{"intent_metadata_json": `{"nontext_status":"decoded"}`}}}
	g := mediaGuard(t, rec, FailClosed)
	if _, err := g.CheckToolCall(context.Background(), "s", "upload", raw); err != nil {
		t.Fatal(err)
	}
	c := rec.requests[0].Content
	if !strings.Contains(c.Full, `"record_id":`+id) {
		t.Fatalf("policy text lost the exact id: %s", c.Full)
	}
	if len(c.Attachments) != 1 {
		t.Fatalf("want the file as an attachment, got %d", len(c.Attachments))
	}
}
