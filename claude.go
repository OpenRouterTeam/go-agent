package agent

import "encoding/json"

// Claude content block types and non-Claude roles used for Claude-format
// detection (mirrors upstream claude-constants.ts).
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

// IsClaudeStyleMessages reports whether v looks like a list of Claude
// messages, using upstream's structural detection (isClaudeStyleMessages):
//
//   - v must be a non-empty list;
//   - entries that are not objects, have no `role`, or carry a top-level
//     `type` (Responses-style items) are skipped;
//   - any message with a system/developer/tool role means "not Claude";
//   - otherwise it is Claude-style once some message's content array holds a
//     Claude-specific block: `tool_result`, `image` with an object `source`,
//     or `tool_use` with a string `id`.
//
// v may be a []ClaudeMessage or any other value (e.g. []any or
// []map[string]any), which is inspected through its JSON encoding; a value
// that cannot be encoded is not Claude-style. For a ClaudeMessage an empty
// Type/ID/Source counts as absent.
func IsClaudeStyleMessages(v any) bool {
	switch msgs := v.(type) {
	case nil:
		return false
	case []ClaudeMessage:
		return isClaudeStyleTyped(msgs)
	}
	// Normalize dynamic values (e.g. []any / []map[string]any literals with
	// nested Go types) through JSON so the structural checks see plain
	// objects and arrays, as upstream does.
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	var decoded any
	if json.Unmarshal(b, &decoded) != nil {
		return false
	}
	list, ok := decoded.([]any)
	if !ok {
		return false
	}
	return isClaudeStyleDynamic(list)
}

func isNonClaudeRole(role string) bool {
	return role == NonClaudeMessageRoleSystem || role == NonClaudeMessageRoleDeveloper || role == NonClaudeMessageRoleTool
}

func isClaudeStyleTyped(msgs []ClaudeMessage) bool {
	for _, m := range msgs {
		if m.Role == "" || m.Type != "" {
			continue
		}
		if isNonClaudeRole(m.Role) {
			return false
		}
		for _, block := range m.Content {
			switch block.Type {
			case ClaudeContentBlockTypeToolResult:
				return true
			case ClaudeContentBlockTypeImage:
				if block.Source != nil {
					return true
				}
			case ClaudeContentBlockTypeToolUse:
				if block.ID != "" {
					return true
				}
			}
		}
	}
	return false
}

func isClaudeStyleDynamic(msgs []any) bool {
	for _, entry := range msgs {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		role, hasRole := m["role"]
		if !hasRole {
			continue
		}
		if _, hasType := m["type"]; hasType {
			continue // Claude messages don't have a top-level "type"
		}
		if r, ok := role.(string); ok && isNonClaudeRole(r) {
			return false
		}
		content, ok := m["content"].([]any)
		if !ok {
			continue
		}
		for _, raw := range content {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch block["type"] {
			case ClaudeContentBlockTypeToolResult:
				return true
			case ClaudeContentBlockTypeImage:
				if _, ok := block["source"].(map[string]any); ok {
					return true
				}
			case ClaudeContentBlockTypeToolUse:
				if _, ok := block["id"].(string); ok {
					return true
				}
			}
		}
	}
	return false
}
