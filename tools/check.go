package tools

import "fmt"

// Verdict is how the rules take a request.
type Verdict string

const (
	Runs    Verdict = "runs without asking"
	Asks    Verdict = "waits for the person"
	Refused Verdict = "refused"
)

// Check is a verdict and, for a refusal, why.
type Check struct {
	Verdict Verdict
	Reason  Refusal
}

// RefusedNested is the refusal of a command nested in another, with how to
// run it instead.
func RefusedNested(what string) Refusal {
	return Refusal(fmt.Sprintf("this command nests a command in another (%s), which the person cannot read: "+
		"split it, run each command on its own call and use its output in the next one; "+
		"write files with the write or edit tool, never with > or a heredoc; give a commit message as git commit -m '…', one -m per paragraph; "+
		"a short chain of plain commands such as cd dir && go test ./... is fine", what))
}
