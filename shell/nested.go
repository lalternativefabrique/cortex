package shell

import (
	"slices"
	"strings"
)

// Nested names what, outside single quotes, nests a command in another or
// hands one to another program to run: a command or process substitution,
// backticks, a heredoc, eval, or a shell given -c. Such a line is not one a
// person reads at a glance; the agent can run its parts one at a time.
func Nested(line string) (string, bool) {
	var quote rune
	escaped := false
	runes := []rune(line)
	for i, c := range runes {
		at := func(s string) bool { return strings.HasPrefix(string(runes[i:]), s) }
		switch {
		case escaped:
			escaped = false
		case c == '\\' && quote != '\'':
			escaped = true
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case c == '`':
			return "backticks", true
		case at("$("):
			return "$(…)", true
		case quote == '"':
			if c == '"' {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case at("<(") || at(">("):
			return "a process substitution", true
		case at("<<"):
			return "a heredoc", true
		}
	}
	for _, part := range strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(";&|\n", r) }) {
		words := strings.Fields(part)
		for len(words) > 0 && strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "-") {
			words = words[1:]
		}
		if len(words) == 0 {
			continue
		}
		program := words[0][strings.LastIndex(words[0], "/")+1:]
		if program == "eval" {
			return "eval", true
		}
		if slices.Contains([]string{"sh", "bash", "zsh", "dash", "ksh"}, program) && slices.Contains(words[1:], "-c") {
			return program + " -c", true
		}
	}
	return "", false
}
