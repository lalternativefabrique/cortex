package tools

import (
	"path/filepath"
	"strings"
)

// IsHidden reports whether path is a dot-file of root or lies in a
// dot-folder of it, under its own name or under the one its links lead to.
func IsHidden(root, path string) bool {
	return dottedUnder(root, path) || dottedUnder(resolveSymlinks(root), resolveSymlinks(path))
}

func dottedUnder(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return true
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.HasPrefix(part, ".") && part != "." && part != ".." {
			return true
		}
	}
	return false
}
