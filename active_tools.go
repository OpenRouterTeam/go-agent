package agent

// filterToolsByActiveNames reproduces upstream callModel's `activeTools`
// narrowing (packages/agent/src/inner-loop/call-model.ts):
//
//	const activeSet = activeTools ? new Set(activeTools) : undefined;
//	const activeFilteredTools = activeSet
//	  ? tools?.filter((t) => isServerTool(t) || activeSet.has(t.function.name))
//	  : tools;
//	const filteredTools = activeFilteredTools?.length ? activeFilteredTools : undefined;
//
// Semantics:
//   - activeTools == nil: no filter (upstream `activeTools` omitted).
//   - activeTools non-nil (even empty): only client tools whose ToolName is
//     listed survive; an empty slice therefore drops every client tool.
//   - Server tools always survive — activeTools is a client-name list;
//     tool-set snapshots omit server ids from it.
//   - Unknown names in activeTools are silently ignored; duplicates are
//     irrelevant. Construction order of tools is preserved.
//   - An empty result (filtered to nothing, or tools empty/nil to begin
//     with) collapses to nil so the request omits `tools` entirely and the
//     engine's tool-execution machinery stays disabled.
//
// The result must replace the tool list everywhere downstream — API
// conversion AND execution registration — so the model can neither see nor
// call a filtered tool. Upstream never errors here.
func filterToolsByActiveNames(tools []Tool, activeTools []string) []Tool {
	filtered := tools
	if activeTools != nil {
		active := make(map[string]struct{}, len(activeTools))
		for _, n := range activeTools {
			active[n] = struct{}{}
		}
		filtered = make([]Tool, 0, len(tools))
		for _, t := range tools {
			if t == nil {
				continue
			}
			if IsServerTool(t) {
				filtered = append(filtered, t)
				continue
			}
			if _, ok := active[t.ToolName()]; ok {
				filtered = append(filtered, t)
			}
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}
