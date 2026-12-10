package tools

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
