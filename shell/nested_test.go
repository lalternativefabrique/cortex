package shell

import "testing"

func TestANestedLineIsNamedAndAPlainOneIsNot(t *testing.T) {
	for line, want := range map[string]string{
		"git commit -m \"$(cat <<'EOF'\nfix\nEOF\n)\"": "$(…)",
		"echo `date`":                           "backticks",
		"cat <<EOF > a.go\nx\nEOF":              "a heredoc",
		"diff <(ls a) <(ls b)":                  "a process substitution",
		"eval $CMD":                             "eval",
		"bash -c 'go test ./...'":               "bash -c",
		"X=1 /usr/bin/sh -c 'ls'":               "sh -c",
		"for p in 1 2; do echo $(cat $p); done": "$(…)",
	} {
		if got, nested := Nested(line); !nested || got != want {
			t.Errorf("%q: %q %v, want %q", line, got, nested, want)
		}
	}
	for _, line := range []string{
		"cd apps/core && go test ./...",
		"git log --oneline -5 | head -3",
		"grep -n '$(' main.go",
		"grep -rn 'echo `' .",
		"go test ./... 2>&1 | tail -20",
		"git commit -m 'feat: x' -m 'Body.'",
		"echo \"$HOME\"",
		"for f in a.go b.go; do cat -n \"$f\"; done",
		"bash scripts/new-migration.sh name",
	} {
		if got, nested := Nested(line); nested {
			t.Errorf("%q named %q", line, got)
		}
	}
}
