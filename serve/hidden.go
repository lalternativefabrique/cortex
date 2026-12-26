package serve

import (
	"context"
	"strings"

	"github.com/lalternativefabrique/cortex/tools"
)

// hiddenRefused keeps an assistant out of the dot-files of the folder it
// reads: keys, tokens and settings live there, never what a person asks
// about.
type hiddenRefused struct {
	root string
	next tools.Approver
}

func (h hiddenRefused) Approve(ctx context.Context, req tools.Request) (tools.Decision, error) {
	if path, ok := strings.CutPrefix(req.Scope, "read:"); ok && isHidden(h.root, path) {
		return tools.Deny, nil
	}
	if h.next == nil {
		return tools.Allow, nil
	}
	return h.next.Approve(ctx, req)
}

func isHidden(root, path string) bool {
	return tools.IsHidden(root, path)
}
