package serve

import (
	"github.com/lalternativefabrique/cortex/agent"
	"github.com/lalternativefabrique/cortex/tools"
)

func gated(a tools.Approver, t agent.Tool) agent.Tool {
	if a == nil {
		return t
	}
	return tools.Gate(t, a, t.Name())
}

// gateActions asks a before each MCP tool that is not read only, as
// mcp:<server>.
func gateActions(a tools.Approver, ts []agent.Tool) []agent.Tool {
	if a == nil {
		return ts
	}
	out := make([]agent.Tool, len(ts))
	for i, t := range ts {
		out[i] = t
		if r, ok := t.(interface{ ReadOnly() bool }); ok && r.ReadOnly() {
			continue
		}
		action := t.Name()
		if s, ok := t.(interface{ Server() string }); ok {
			action = "mcp:" + s.Server()
		}
		out[i] = tools.Gate(t, a, action)
	}
	return out
}
