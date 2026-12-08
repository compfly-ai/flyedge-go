package flyedge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Prism and PE accept a 40 MiB check and PE keeps 1 MiB of it for the rest of the request.
// 25 MiB of files is about 33.3 MiB as base64.
const mediaTransportLimit = (40 << 20) - (1 << 20)
const maxAttachments = 10

var mediaURLPattern = regexp.MustCompile(`(?i)data:[^;,\s"']*(?:;[^;,\s"']*)*;base64,[A-Za-z0-9+/=\r\n\t ]+`)
var mediaMIMEPattern = regexp.MustCompile(`(?i)["'](?:media_type|mime_type|mimeType)["']\s*:\s*["']([^"']*)["']`)
var mediaFieldPattern = regexp.MustCompile(`(["'](?:data|base64|file_data)["']\s*:\s*)["'][A-Za-z0-9+/=\r\n\t ]+["']`)

func mediaAuditText(text string) string {
	// JSON is scrubbed by structure, so only inline file bytes go; other fields named data stay.
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) == nil && !dec.More() {
			var out bytes.Buffer
			enc := json.NewEncoder(&out)
			enc.SetEscapeHTML(false)
			if enc.Encode(policyValue(v, 0)) == nil {
				return strings.TrimSuffix(out.String(), "\n")
			}
		}
	}
	text = mediaURLPattern.ReplaceAllString(text, "[inline media omitted]")
	for _, m := range mediaMIMEPattern.FindAllStringSubmatch(text, -1) {
		// Anthropic text sources declare text/plain and carry readable text, not file bytes.
		if !strings.EqualFold(m[1], "text/plain") {
			return mediaFieldPattern.ReplaceAllString(text, `${1}"[inline media omitted]"`)
		}
	}
	return text
}

// attachmentType keeps the declared type of every file. PE inspects images and PDFs and applies
// each control's oversize action to the rest, so the SDK never drops a file for its type.
func attachmentType(mime string) string {
	mime, _, _ = strings.Cut(mime, ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime == "" || len(mime) > 128 {
		return "application/octet-stream"
	}
	return mime
}

// inlineSource reports whether an Anthropic-style source carries file bytes. A text, URL or file
// source is policy text or a reference, not an attachment.
func inlineSource(src map[string]any) bool {
	if typ, ok := src["type"].(string); ok {
		return typ == "base64"
	}
	_, declared := src["media_type"].(string)
	return declared
}

// fileMIME reads the type a LangChain-style file block declares under any of its aliases.
func fileMIME(block map[string]any) string {
	for _, key := range []string{"mime_type", "mimeType", "mediaType"} {
		if mime, ok := block[key].(string); ok {
			return mime
		}
	}
	return ""
}

// encodedFile accepts only a base64 shape, so ordinary text in a file-shaped field stays text.
func encodedFile(data string) bool {
	symbols, padding := 0, 0
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case c == '=' && padding < 2:
			padding++
		case padding == 0 && (c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/'):
			symbols++
		default:
			return false
		}
	}
	n := symbols + padding
	return symbols > 0 && n%4 != 1 && (padding == 0 || n%4 == 0)
}

// ExtractAttachments normalizes recognized inline provider content, without URL fetches or file reads.
// Callers must check per-agent permission first. Traversal and encoded transport size are bounded.
func ExtractAttachments(value any) []Attachment {
	var items []Attachment
	nodes, size := 0, 0
	incomplete, overCount := false, false
	add := func(mime, data string) {
		if mime != "unresolved" {
			mime = attachmentType(mime)
		}
		if len(items) >= maxAttachments {
			overCount = true
			return
		}
		id := fmt.Sprintf("attachment-%d", len(items)+1)
		if size+len(data)+len(mime)+100 > mediaTransportLimit {
			// A file that does not fit goes as its own size, so PE still applies each control's
			// limit and oversize action to it; the files that fit keep their bytes.
			size += len(mime) + 100
			items = append(items, Attachment{ID: id, MediaType: mime, Oversize: map[string]any{"scope": "file", "observed_bytes": decodedSize(data)}})
			return
		}
		size += len(data) + len(mime) + 100
		items = append(items, Attachment{ID: id, MediaType: mime, DataBase64: data})
	}
	url := func(value any) {
		if m, ok := value.(map[string]any); ok {
			value = m["url"]
		}
		s, _ := value.(string)
		// A comma ends a data URL header, so ";base64," after one is inside the payload.
		if at := strings.Index(s, ";base64,"); strings.HasPrefix(s, "data:") && at >= 5 && !strings.Contains(s[:at], ",") {
			add(s[5:at], s[at+8:])
			return
		}
		add("unresolved", "")
	}
	// OpenAI file_data is normally a data URL; raw base64 there is still a file of unknown type.
	fileData := func(value any) {
		if s, ok := value.(string); ok && encodedFile(s) {
			add("", s)
			return
		}
		url(value)
	}
	var walk func(any, int)
	walk = func(v any, depth int) {
		if overCount {
			return
		}
		nodes++
		if depth > 32 || nodes > 10000 {
			incomplete = true
			return
		}
		switch x := v.(type) {
		case []any:
			for _, child := range x {
				walk(child, depth+1)
			}
		case map[string]any:
			typ, _ := x["type"].(string)
			switch typ {
			case "image_url", "input_image":
				url(x["image_url"])
				return
			case "input_file":
				fileData(x["file_data"])
				return
			case "file":
				if f, ok := x["file"].(map[string]any); ok {
					fileData(f["file_data"])
				} else if data, ok := x["base64"].(string); ok && encodedFile(data) {
					add(fileMIME(x), data)
				} else {
					add("unresolved", "")
				}
				return
			case "image", "document":
				if src, ok := x["source"].(map[string]any); ok {
					if !inlineSource(src) {
						return
					}
					mime, _ := src["media_type"].(string)
					data, _ := src["data"].(string)
					add(mime, data)
				} else if data, ok := x["base64"].(string); ok && encodedFile(data) {
					add(fileMIME(x), data)
				} else if x["type"] == "image" {
					add("unresolved", "")
				}
				return
			}
			for _, key := range []string{"inlineData", "inline_data"} {
				if src, ok := x[key].(map[string]any); ok {
					mime, _ := src["mimeType"].(string)
					if mime == "" {
						mime, _ = src["mime_type"].(string)
					}
					data, _ := src["data"].(string)
					add(mime, data)
					return
				}
			}
			for _, child := range x {
				walk(child, depth+1)
			}
		}
	}
	walk(value, 0)
	if overCount {
		return []Attachment{{ID: "attachment-count", MediaType: "unresolved", Oversize: map[string]any{"scope": "attachment_count", "observed_attachments": len(items) + 1, "limit_attachments": maxAttachments}}}
	}
	if incomplete {
		items = append(items, Attachment{ID: "incomplete", MediaType: "unresolved"})
	}
	return items
}

func decodedSize(data string) int {
	symbols := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '=', '\r', '\n', '\t', ' ':
		default:
			symbols++
		}
	}
	return symbols * 3 / 4
}

// policyValue creates a text-only inspection view; original provider/tool objects remain untouched.
func policyValue(v any, depth int) any {
	if depth > 32 {
		return "[inspection depth exceeded]"
	}
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, child := range x {
			out[k] = policyValue(child, depth+1)
		}
		omitMediaBytes(x, out)
		return out
	case []any:
		out := make([]any, len(x))
		for i, child := range x {
			out[i] = policyValue(child, depth+1)
		}
		return out
	case string:
		return mediaAuditText(x)
	default:
		return v
	}
}

// omitMediaBytes replaces only the bytes of a recognized inline file block in out, the policy copy of
// in. Its text, references and sibling fields stay visible to policy; a text document is left whole.
// Data URIs in strings are already removed by mediaAuditText.
func omitMediaBytes(in, out map[string]any) {
	const omitted = "[inline media omitted]"
	omit := func(parent any, key string) {
		if m, ok := parent.(map[string]any); ok {
			if _, isString := m[key].(string); isString {
				m[key] = omitted
			}
		}
	}
	switch in["type"] {
	case "image", "document":
		if src, ok := in["source"].(map[string]any); ok && inlineSource(src) {
			omit(out["source"], "data")
		}
	case "input_file":
		omit(out, "file_data")
	case "file":
		omit(out["file"], "file_data")
	}
	switch in["type"] {
	case "image", "document", "file":
		if data, ok := in["base64"].(string); ok && encodedFile(data) {
			omit(out, "base64")
		}
	}
	for _, key := range []string{"inlineData", "inline_data"} {
		if _, ok := in[key].(map[string]any); ok {
			omit(out[key], "data")
		}
	}
}

// jsonValue gives a typed Go value (a struct, typed map or slice) the decoded-JSON shape the media
// walkers read, so its inline files are found and kept out of policy text like any other input.
func jsonValue(v any) any {
	switch v.(type) {
	case nil, string, bool, float64, json.Number:
		return v
	}
	// Even generic maps and slices may contain typed values at any depth.
	// Normalize the complete JSON tree and retain exact numbers for policy text.
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out any
	if dec.Decode(&out) != nil {
		return v
	}
	return out
}

// AttachmentText returns the policy/audit text view with inline file bytes omitted.
// It accepts structured values or JSON-encoded tool results; it never fetches files.
func AttachmentText(value any) string {
	value = jsonValue(value)
	if encoded, ok := value.(string); ok && len(encoded) <= mediaTransportLimit {
		var decoded any
		if json.Unmarshal([]byte(encoded), &decoded) == nil {
			value = decoded
		}
	}
	return jsonString(policyValue(value, 0))
}

func (g *Guard) mediaContent(value any) Content {
	value = jsonValue(value)
	// Parse serialized JSON at any size, as the text scrubber does, so an oversized file
	// still reaches PE as a size marker instead of disappearing with the scrubbed bytes.
	if encoded, ok := value.(string); ok {
		// UseNumber, as jsonValue does, so an ID above 2^53 is not rounded in the policy text.
		dec := json.NewDecoder(strings.NewReader(encoded))
		dec.UseNumber()
		var decoded, rest any
		if dec.Decode(&decoded) == nil && dec.Decode(&rest) == io.EOF {
			value = decoded
		}
	}
	content := Content{Full: jsonString(policyValue(value, 0))}
	if !g.noAttachments {
		content.Attachments = ExtractAttachments(value)
	}
	return content
}

func mediaAcknowledgment(dec Decision) (string, bool) {
	var metadata struct {
		Status string `json:"nontext_status"`
	}
	if encoded, ok := dec.Detail["intent_metadata_json"].(string); ok {
		_ = json.Unmarshal([]byte(encoded), &metadata)
	}
	// skipped_no_controls: no control at this stage reads attachment content. skipped_oversize and
	// skipped_unsupported: the controls that do let files over their size limit, or of a type PE
	// does not read, through uninspected (fail_open).
	switch metadata.Status {
	case "decoded", "skipped_no_controls", "skipped_oversize", "skipped_unsupported":
		return metadata.Status, true
	}
	return metadata.Status, false
}
