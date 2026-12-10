package shell

import (
	"strings"
	"testing"
)

func TestParseShellReadsWordsRedirectionsAndStages(t *testing.T) {
	stages, err := Parse(`grep -n "func add" main.go 2>/dev/null | sort -o out ; echo 'a b' >> log && cat < in`)
	if err != nil {
		t.Fatal(err)
	}
	if len(stages) != 4 {
		t.Fatalf("got %d stages: %+v", len(stages), stages)
	}
	if got := stages[0].String(); got != "grep -n func add main.go" || stages[0].Writes[0] != "/dev/null" {
		t.Errorf("stage 0 = %q writes %v", got, stages[0].Writes)
	}
	if got := stages[2].String(); got != "echo a b" || stages[2].Writes[0] != "log" {
		t.Errorf("stage 2 = %q writes %v", got, stages[2].Writes)
	}
	if stages[3].Reads[0] != "in" {
		t.Errorf("stage 3 reads %v", stages[3].Reads)
	}
}

func TestParseShellRefusesWhatItCannotSeeThrough(t *testing.T) {
	for _, line := range []string{
		"while true; do ls", "if true; then ls", "ls; done", "fi",
		"if true; then ls; fi x", "echo 'open",
		"'rm' -rf x", "r\\m -rf x", "\"git push\" origin", "r* -rf x",
		"$CMD -rf x", "$(echo rm) -rf x", "${TOOL:-rm} x",
		"PATH=/tmp/evil ls", "LD_PRELOAD=./x ls", "GIT_SSH_COMMAND=x git fetch", "GOFLAGS=-toolexec=./x go vet",
		"export PATH=/tmp/evil", "ls > $out", "coproc ls",
		"ls ;; rm x", "&& ls", "ls |", "ls > ",
	} {
		if _, err := Parse(line); err == nil {
			t.Errorf("%q parsed, want opaque", line)
		}
	}
}

func TestParseShellReadsEveryCommandANestedLineRuns(t *testing.T) {
	for line, want := range map[string]string{
		"echo $(id)":                                 "id ; echo $(id)",
		"echo `id`":                                  "id ; echo `id`",
		`echo "$X" ${Y}`:                             `echo "$X" ${Y}`,
		"cat <<EOF\nx $(whoami)\nEOF":                "whoami ; cat",
		"cat <<< x":                                  "cat",
		"diff <(ls a) <(ls b)":                       "ls a ; ls b ; diff <(ls a) <(ls b)",
		"(cd /; ls)":                                 "cd / ; ls",
		"{ ls; pwd; }":                               "ls ; pwd",
		"case $x in a) ls;; *) rm y;; esac":          "ls ; rm y",
		"for f in $(ls); do wc -l $f; done":          "ls ; wc -l $f",
		"ls # && rm -rf /":                           "ls",
		"ls \\\n -la":                                "ls -la",
		"f() { git push; }; f":                       "git push",
		"bash -c 'go test ./... && rm x'":            "go test ./... ; rm x",
		"sh -ec \"ls; pwd\"":                         "ls ; pwd",
		"timeout 60 git push origin":                 "git push origin",
		"env A=1 B=2 go test ./...":                  "A=1 B=2 go test ./...",
		"nice -n 10 make":                            "make",
		"find . -name x | xargs -0 rm -f":            "find . -name x ; rm -f <stdin>",
		`git commit -m "$(cat <<'EOF'\nfix\nEOF\n)"`: `cat ; git commit -m "$(cat <<'EOF'\nfix\nEOF\n)"`,
		"[[ -f x ]] && cat x":                        "cat x",
		"X=$(git rev-parse HEAD); echo $X":           "git rev-parse HEAD ; X=$(git rev-parse HEAD) ; echo $X",
		"echo {a,b}":                                 "echo {a,b}",
		"/usr/bin/git -C ../x --no-pager push":       "git push",
		"git -C $repo status":                        "git status",
		"./bin/tool x":                               "./bin/tool x",
	} {
		stages, err := Parse(line)
		if err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		var got []string
		for _, st := range stages {
			got = append(got, st.String())
		}
		if strings.Join(got, " ; ") != want {
			t.Errorf("%q read as %q, want %q", line, strings.Join(got, " ; "), want)
		}
	}
}

func TestParseShellKeepsHarmlessAssignmentsAndQuotedArguments(t *testing.T) {
	stages, err := Parse(`GOWORK=off CGO_ENABLED=0 go test -run 'TestX|TestY' ./... 2>&1`)
	if err != nil {
		t.Fatal(err)
	}
	if got := stages[0].Command().String(); got != "go test -run TestX|TestY ./..." {
		t.Errorf("got %q", got)
	}
	if strings.Join(stages[0].Writes, ",") != "" {
		t.Errorf("2>&1 is a duplication, not a write: %v", stages[0].Writes)
	}
}

func TestParseShellReadsTheCommandsOfIfAndLoops(t *testing.T) {
	for line, want := range map[string]string{
		`until grep -q "stack ready" job.log 2>/dev/null; do sleep 2; done; grep -E ready job.log | tail -40`: "grep -q stack ready job.log|sleep 2|grep -E ready job.log|tail -40",
		"if ! git diff --quiet; then git status; else echo clean; fi":                                         "git diff --quiet|git status|echo clean",
		"for f in a.go b.go; do gofmt -l x; done":                                                             "gofmt -l x",
		"while true\ndo\n  sleep 1\ndone":                                                                     "true|sleep 1",
		"if a; then while b; do c; done; elif d; then e; fi":                                                  "a|b|c|d|e",
	} {
		stages, err := Parse(line)
		if err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		var got []string
		for _, st := range stages {
			got = append(got, st.String())
		}
		if strings.Join(got, "|") != want {
			t.Errorf("%q = %q, want %q", line, strings.Join(got, "|"), want)
		}
	}
}

func TestParseShellMarksWhatRunsInsideALoop(t *testing.T) {
	stages, err := Parse("until grep -q ready job.log; do sleep 2; done; tail job.log")
	if err != nil {
		t.Fatal(err)
	}
	if !stages[0].Nested || !stages[1].Nested || stages[2].Nested {
		t.Fatalf("nested = %v %v %v", stages[0].Nested, stages[1].Nested, stages[2].Nested)
	}
}

func TestParseShellKeepsTheRedirectionOfALoop(t *testing.T) {
	stages, err := Parse("while true; do date; done > out.log")
	if err != nil {
		t.Fatal(err)
	}
	if last := stages[len(stages)-1]; len(last.Writes) != 1 || last.Writes[0] != "out.log" {
		t.Fatalf("the loop's write was lost: %+v", stages)
	}
}

func TestParseShellReadsAVariableTheLineSetBefore(t *testing.T) {
	for line, want := range map[string]string{
		"S=/tmp/x; cat $S/a > ${S}/b":         "cat /tmp/x/a",
		"export D=/repo && cd \"$D\" && ls":   "export D=/repo ; cd /repo ; ls",
		"S=/a; for S in x; do ls $S; done":    "ls $S",
		"S=/a; if true; then S=/b; fi; ls $S": "true ; ls $S",
		"T=$(mktemp); ls $T":                  "mktemp ; ls $T",
	} {
		stages, err := Parse(line)
		if err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		var got []string
		for _, st := range stages {
			if c := st.Command(); len(c.Words) > 0 {
				got = append(got, c.String())
			}
		}
		if strings.Join(got, " ; ") != want {
			t.Errorf("%q read as %q, want %q", line, strings.Join(got, " ; "), want)
		}
	}
	stages, _ := Parse("S=/tmp/x; cat a > $S/b")
	if last := stages[len(stages)-1]; len(last.Writes) != 1 || last.Writes[0] != "/tmp/x/b" {
		t.Errorf("writes %v", last.Writes)
	}
}

func TestParseShellSeesTheTestCommandAndHarmlessSettings(t *testing.T) {
	for _, line := range []string{
		`[ "$(git branch --show-current)" = main ] && echo ok`,
		`[[ -n "$f" ]] || ls`,
		"CARGO_TARGET_DIR=/tmp/t cargo build",
		"GOFLAGS=-mod=mod go mod tidy",
		"GIT_EDITOR=true git rebase --continue",
		"tr '\\0' '\\n' < /proc/$p/environ",
		"command grep -rn x .",
	} {
		if _, err := Parse(line); err != nil {
			t.Errorf("%q: %v", line, err)
		}
	}
	for _, line := range []string{"GIT_EDITOR=vim git commit", "GOFLAGS=-toolexec=x go vet", "CARGO_BUILD_RUSTC_WRAPPER=x cargo build", "ls [a-z]* > $out"} {
		if _, err := Parse(line); err == nil {
			t.Errorf("%q parsed, want opaque", line)
		}
	}
}
