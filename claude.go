package agent

import "reflect"

const (
	ClaudeContentBlockTypeText               = "text"
	ClaudeContentBlockTypeImage              = "image"
	ClaudeContentBlockTypeToolUse            = "tool_use"
	ClaudeContentBlockTypeToolResult         = "tool_result"
	ClaudeContentBlockTypeThinking           = "thinking"
	ClaudeContentBlockTypeUnsupportedContent = "unsupported_content"
	NonClaudeMessageRoleDeveloper            = "developer"
	NonClaudeMessageRoleSystem               = "system"
	NonClaudeMessageRoleTool                 = "tool"
)

type ClaudeContentBlockType string
type NonClaudeMessageRole string

// IsClaudeStyleMessages reports whether v is a list of Claude-format messages.
//
// A non-empty []ClaudeMessage always is. Decoded JSON ([]any, []map[string]any
// and similar) is analysed structurally: it is Claude-format when a message
// carries a block only Claude uses (tool_result, image with a source object,
// tool_use with a string id) and no earlier message has a role Claude lacks.
// Plain text conversations are ambiguous and report false.
func IsClaudeStyleMessages(v any) bool {
	if typed, ok := v.([]ClaudeMessage); ok {
		return len(typed) > 0
	}
	messages, _ := looseList(v)
	for _, m := range messages {
		msg, ok := looseRecord(m)
		if !ok {
			continue
		}
		role, hasRole := msg["role"]
		// Claude messages have no top-level "type"; Responses items do.
		if _, hasType := msg["type"]; !hasRole || hasType {
			continue
		}
		switch role {
		case NonClaudeMessageRoleSystem, NonClaudeMessageRoleDeveloper, NonClaudeMessageRoleTool:
			return false
		}
		blocks, _ := looseList(msg["content"])
		for _, b := range blocks {
			if isClaudeSpecificBlock(b) {
				return true
			}
		}
	}
	return false
}

func isClaudeSpecificBlock(v any) bool {
	block, ok := looseRecord(v)
	if !ok {
		return false
	}
	switch block["type"] {
	case ClaudeContentBlockTypeToolResult:
		return true
	case ClaudeContentBlockTypeImage:
		_, ok := looseRecord(block["source"])
		return ok
	case ClaudeContentBlockTypeToolUse:
		_, ok := block["id"].(string)
		return ok
	}
	return false
}

// looseList views any slice as []any.
func looseList(v any) ([]any, bool) {
	if list, ok := v.([]any); ok {
		return list, true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return nil, false
	}
	out := make([]any, rv.Len())
	for i := range out {
		out[i] = rv.Index(i).Interface()
	}
	return out, true
}

// looseRecord views any non-nil string-keyed map as map[string]any.
func looseRecord(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, m != nil
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Map || rv.IsNil() || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	out := make(map[string]any, rv.Len())
	for iter := rv.MapRange(); iter.Next(); {
		out[iter.Key().String()] = iter.Value().Interface()
	}
	return out, true
}
