// Package appdir names the folders cortex keeps its settings and state in,
// after the application embedding it: ~/.config/<name>, ~/.local/state/<name>.
package appdir

import "sync/atomic"

const defaultName = "cortex"

var name atomic.Value

// SetName names the application, before cortex reads or writes anything.
func SetName(n string) {
	if n != "" {
		name.Store(n)
	}
}

// Name is the application's name, cortex unless SetName chose another.
func Name() string {
	if n, ok := name.Load().(string); ok {
		return n
	}
	return defaultName
}
