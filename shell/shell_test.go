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
		"echo $(id)", "echo `id`", "echo ${X}", "echo $X", `echo "$X"`,
		"cat <<EOF\nx\nEOF", "cat <<< x", "diff <(ls) <(ls)",
		"(cd /; ls)", "{ ls; }", "echo {a,b}",
		"case x in a) ls;; esac", "while true; do ls", "if true; then ls", "ls; done", "fi",
		"for 'f' in a; do ls; done", "for f of a; do ls; done", "for f in $(ls); do ls; done",
		"if true; then ls; fi x", "select f in a; do ls; done",
		"ls # && rm -rf /", "ls \\\n rm x", "echo 'open",
		"'rm' -rf x", "r\\m -rf x", "\"git push\" origin",
		"PATH=/tmp/evil ls", "LD_PRELOAD=./x ls", "GIT_SSH_COMMAND=x git fetch", "GOFLAGS=-toolexec=./x go vet",
		"ls ;; rm x", "&& ls", "ls |", "ls > ", "echo \r",
	} {
		if _, err := Parse(line); err == nil {
			t.Errorf("%q parsed, want opaque", line)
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

func TestAnAssignmentWithAQuotedValueIsStillAnAssignment(t *testing.T) {
	stages, err := Parse(`DB_URL='postgres://app:app@127.0.0.1:5432/app?sslmode=disable' OTHER="a b" go test -count=1 ./...`)
	if err != nil {
		t.Fatal(err)
	}
	if got := stages[0].Command().String(); got != "go test -count=1 ./..." {
		t.Fatalf("got %q", got)
	}
	for _, line := range []string{`'DB'=x go test`, `PATH='/tmp/evil' ls`, `X=a'b'c`} {
		st, err := Parse(line)
		if line == `X=a'b'c` {
			if err != nil || len(st[0].Command().Words) != 0 {
				t.Errorf("%q: %v %+v", line, err, st)
			}
			continue
		}
		if err == nil {
			t.Errorf("%q parsed, want opaque", line)
		}
	}
}
