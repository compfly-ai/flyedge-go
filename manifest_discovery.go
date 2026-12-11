package flyedge

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

func manifestText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var parts []string
	if list, ok := v.([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if s, ok := m["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}
func (info *ManifestInfo) observeModel(raw []byte) {
	if info.Discover != nil && !*info.Discover {
		return
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return
	}
	var parts []string
	for _, key := range []string{"instructions", "system", "systemInstruction", "system_instruction"} {
		v := body[key]
		if m, ok := v.(map[string]any); ok {
			v = m["parts"]
		}
		if s := manifestText(v); s != "" {
			parts = append(parts, s)
		}
	}
	if msgs, ok := body["messages"].([]any); ok {
		for _, v := range msgs {
			if m, ok := v.(map[string]any); ok && (m["role"] == "system" || m["role"] == "developer") {
				if s := manifestText(m["content"]); s != "" {
					parts = append(parts, s)
				}
			}
		}
	}
	if prompt := strings.Join(parts, "\n\n"); prompt != "" && len(prompt) <= 128*1024 {
		info.SystemPrompt = &prompt
	}
	if tools, ok := body["tools"].([]any); ok {
		for _, v := range tools {
			if tool, ok := v.(map[string]any); ok {
				funcs, found := tool["functionDeclarations"].([]any)
				if !found {
					funcs, found = tool["function_declarations"].([]any)
				}
				if found {
					for _, v := range funcs {
						if f, ok := v.(map[string]any); ok {
							info.observeTool(f)
						}
					}
				} else {
					if f, ok := tool["function"].(map[string]any); ok {
						tool = f
					}
					info.observeTool(tool)
				}
			}
		}
	}
}
func (info *ManifestInfo) seedTools() {
	if info.ToolDefinitions == nil {
		for _, name := range info.Tools {
			info.ToolDefinitions = append(info.ToolDefinitions, ToolCapability{Name: name})
		}
	}
}
func (info *ManifestInfo) observeTool(f map[string]any) {
	name, _ := f["name"].(string)
	if name == "" || len(name) > 256 {
		return
	}
	tool := ToolCapability{Name: name, Type: "function", Arguments: map[string]string{}}
	tool.Description, _ = f["description"].(string)
	if runes := []rune(tool.Description); len(runes) > 4096 {
		tool.Description = string(runes[:4096])
	}
	schema, ok := f["parameters"].(map[string]any)
	if !ok {
		schema, ok = f["parametersJsonSchema"].(map[string]any)
	}
	if !ok {
		schema, _ = f["input_schema"].(map[string]any)
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for _, key := range sortedKeys(props) {
			if len(tool.Arguments) >= 128 {
				break
			}
			if len(key) > 256 {
				continue
			}
			if p, ok := props[key].(map[string]any); ok {
				if kind, ok := p["type"].(string); ok {
					tool.Arguments[key] = strings.ToLower(kind)
				}
			}
		}
	}
	info.seedTools()
	for i := range info.ToolDefinitions {
		if info.ToolDefinitions[i].Name == name {
			old := &info.ToolDefinitions[i]
			old.Description = tool.Description
			old.Arguments = tool.Arguments
			if old.Type == "" {
				old.Type = tool.Type
			}
			return
		}
	}
	if len(info.ToolDefinitions) < 500 {
		info.ToolDefinitions = append(info.ToolDefinitions, tool)
	}
	sort.Slice(info.ToolDefinitions, func(i, j int) bool { return info.ToolDefinitions[i].Name < info.ToolDefinitions[j].Name })
}
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
func (info *ManifestInfo) observeToolResult(name, result string) {
	if info.Discover != nil && !*info.Discover || name == "" || len(name) > 256 || len(result) > 256*1024 {
		return
	}
	var value any
	if json.Unmarshal([]byte(result), &value) != nil {
		return
	}
	info.seedTools()
	index := -1
	for i := range info.ToolDefinitions {
		if info.ToolDefinitions[i].Name == name {
			index = i
			break
		}
	}
	if index < 0 {
		if len(info.ToolDefinitions) >= 500 {
			return
		}
		index = len(info.ToolDefinitions)
		info.ToolDefinitions = append(info.ToolDefinitions, ToolCapability{Name: name})
	}
	tool := &info.ToolDefinitions[index]
	tool.ReturnFormat = "scalar"
	if _, ok := value.([]any); ok {
		tool.ReturnFormat = "array"
	}
	if fields, ok := value.(map[string]any); ok {
		tool.ReturnFormat = "object"
		if tool.ReturnFields == nil {
			tool.ReturnFields = map[string]string{}
		}
		for _, key := range sortedKeys(fields) {
			if len(tool.ReturnFields) >= 128 {
				break
			}
			if len(key) > 256 {
				continue
			}
			kind := "null"
			switch v := fields[key].(type) {
			case bool:
				kind = "boolean"
			case string:
				kind = "string"
			case float64:
				kind = "number"
				if v == float64(int64(v)) {
					kind = "integer"
				}
			case []any:
				kind = "array"
			case map[string]any:
				kind = "object"
			}
			tool.ReturnFields[key] = kind
		}
	}
	sort.Slice(info.ToolDefinitions, func(i, j int) bool { return info.ToolDefinitions[i].Name < info.ToolDefinitions[j].Name })
}
func validateManifest(info ManifestInfo) error {
	b, err := json.Marshal(buildManifest(info))
	if err != nil {
		return err
	}
	if len(b) > 256*1024 || info.SystemPrompt != nil && len(*info.SystemPrompt) > 128*1024 {
		return fmt.Errorf("manifest exceeds 256 KiB or instructions exceed 128 KiB")
	}
	if len(info.ToolDefinitions) > 500 || len(info.Tools) > 500 {
		return fmt.Errorf("manifest requires at most 500 named tools")
	}
	for _, t := range info.ToolDefinitions {
		if strings.TrimSpace(t.Name) == "" {
			return fmt.Errorf("manifest requires named tools")
		}
	}
	return nil
}

// Copy nested collections so a caller or observation cannot mutate an in-flight manifest.
func cloneManifest(info ManifestInfo) ManifestInfo {
	b, _ := json.Marshal(info)
	var copy ManifestInfo
	_ = json.Unmarshal(b, &copy)
	return copy
}
func (g *Guard) observeManifestModel(raw []byte) {
	g.pollMu.Lock()
	defer g.pollMu.Unlock()
	info := cloneManifest(g.manifestInfo)
	info.observeModel(raw)
	if validateManifest(info) == nil {
		g.manifestInfo = info
	}
}
func (g *Guard) observeManifestTool(name, result string) {
	g.pollMu.Lock()
	defer g.pollMu.Unlock()
	info := cloneManifest(g.manifestInfo)
	info.observeToolResult(name, result)
	if validateManifest(info) == nil {
		g.manifestInfo = info
	}
}

// ObserveModelRequest observes provider instructions and tool declarations without I/O.
// Connect first; changes are published on the next heartbeat or RefreshManifest.
func (g *Guard) ObserveModelRequest(body map[string]any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	g.observeManifestModel(raw)
	return nil
}
