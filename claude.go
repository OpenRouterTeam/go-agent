package agent

import "encoding/json"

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

// IsClaudeStyleMessages reports whether v looks like a list of Claude-format
// messages, using upstream's structural analysis (claude-type-guards.ts):
// a non-empty array where no role-bearing message (without a top-level
// "type") has a system/developer/tool role, and at least one such message has
// a tool_result block, an image block with an object source, or a tool_use
// block with a string id.
//
// A statically typed, non-empty []ClaudeMessage is treated as Claude format:
// the Go type is authoritative and its zero-valued Type field would otherwise
// be indistinguishable from a top-level "type" key. Other values ([]any,
// []map[string]any, json.RawMessage, []byte, or any JSON-encodable slice) are
// normalized to generic JSON and analyzed structurally.
func IsClaudeStyleMessages(v any) bool {
	switch typed := v.(type) {
	case nil:
		return false
	case []ClaudeMessage:
		return len(typed) > 0
	case []any:
		return isClaudeStyleGeneric(typed)
	case []map[string]any:
		generic := make([]any, len(typed))
		for i, m := range typed {
			generic[i] = m
		}
		return isClaudeStyleGeneric(generic)
	case json.RawMessage:
		return isClaudeStyleJSON(typed)
	case []byte:
		return isClaudeStyleJSON(typed)
	case string:
		return false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	return isClaudeStyleJSON(b)
}

func isClaudeStyleJSON(b []byte) bool {
	var generic []any
	if err := json.Unmarshal(b, &generic); err != nil {
		return false
	}
	return isClaudeStyleGeneric(generic)
}

func isClaudeStyleGeneric(input []any) bool {
	if len(input) == 0 {
		return false
	}
	for _, entry := range input {
		msg, ok := entry.(map[string]any)
		if !ok || msg == nil {
			continue
		}
		role, hasRole := msg["role"]
		if !hasRole {
			continue
		}
		if _, hasType := msg["type"]; hasType {
			continue // Claude messages don't have a top-level "type"
		}
		if r, ok := role.(string); ok && (r == NonClaudeMessageRoleSystem || r == NonClaudeMessageRoleDeveloper || r == NonClaudeMessageRoleTool) {
			return false
		}
		if content, ok := msg["content"].([]any); ok && hasClaudeSpecificBlocks(content) {
			return true
		}
	}
	return false
}

func hasClaudeSpecificBlocks(content []any) bool {
	for _, raw := range content {
		block, ok := raw.(map[string]any)
		if !ok || block == nil {
			continue
		}
		switch block["type"] {
		case ClaudeContentBlockTypeToolResult:
			return true
		case ClaudeContentBlockTypeImage:
			if src, ok := block["source"].(map[string]any); ok && src != nil {
				return true
			}
		case ClaudeContentBlockTypeToolUse:
			if _, ok := block["id"].(string); ok {
				return true
			}
		}
	}
	return false
}
