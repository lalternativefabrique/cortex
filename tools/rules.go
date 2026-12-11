package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Mode is the posture an approver takes before consulting any rule.
type Mode string

const (
	// ModeAsk prompts for every action that changes the workspace or runs a
	// command, unless a rule settles it.
	ModeAsk Mode = "ask"
	// ModeAuto additionally lets read-only commands through, so inspecting
	// the repository does not interrupt the operator. Anything that writes
	// still asks.
	ModeAuto Mode = "auto"
	// ModeYes approves everything a rule does not forbid. The operator has
	// accepted the blast radius up front.
	ModeYes Mode = "yes"
	// ModePlan denies anything that changes the workspace while letting
	// inspection through: the agent can look but not touch.
	ModePlan Mode = "plan"
)

func ParseMode(s string) (Mode, error) {
	switch Mode(strings.TrimSpace(s)) {
	case "":
		return ModeAsk, nil
	case ModeAsk, ModeAuto, ModeYes, ModePlan:
		return Mode(strings.TrimSpace(s)), nil
	default:
		return "", fmt.Errorf("unknown mode %q; use ask, auto, yes or plan", s)
	}
}

// Rule names a tool and, optionally, what it is about to do: "bash(git diff *)",
// "write(./tmp/**)", "read(~/.zshrc)", "fetch_url". The form is the one
// Claude Code settings use, lowercased to cortex's tool names.
//
// For bash the pattern is a command line: a trailing " *" matches every
// command starting with those words on a word boundary, "*" matches any
// command, anything else matches that exact command. For read, edit and
// write it is a path glob, relative to the workspace root ("./" or nothing),
// or under the home directory ("~/"). For any other tool an empty pattern
// or "*" matches every call, and anything else is a glob over the call's
// rendered arguments.
type Rule struct {
	Tool    string
	Pattern string
}

func ParseRule(s string) (Rule, error) {
	s = strings.TrimSpace(s)
	open := strings.IndexByte(s, '(')
	if open < 0 {
		if !isToolName(s) {
			return Rule{}, fmt.Errorf("rule %q: expected tool or tool(pattern)", s)
		}
		return Rule{Tool: s}, nil
	}
	if !strings.HasSuffix(s, ")") {
		return Rule{}, fmt.Errorf("rule %q: missing closing parenthesis", s)
	}
	tool := s[:open]
	if !isToolName(tool) {
		return Rule{}, fmt.Errorf("rule %q: %q is not a tool name", s, tool)
	}
	pattern := strings.TrimSpace(s[open+1 : len(s)-1])
	if pattern == "" {
		return Rule{}, fmt.Errorf("rule %q: empty pattern; write %s to match every call", s, tool)
	}
	return Rule{Tool: tool, Pattern: pattern}, nil
}

func ParseRules(lines []string) ([]Rule, error) {
	out := make([]Rule, 0, len(lines))
	for _, l := range lines {
		r, err := ParseRule(l)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func isToolName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

func (r Rule) String() string {
	if r.Pattern == "" {
		return r.Tool
	}
	return r.Tool + "(" + r.Pattern + ")"
}

// Matches reports whether the rule covers the request. root anchors path
// patterns; every rule is read as if written against it.
func (r Rule) Matches(req Request, root string) bool {
	if r.Tool != req.Tool {
		return false
	}
	switch req.Tool {
	case "bash":
		return r.matchesAnyStage(req, root)
	case "read", "edit", "write":
		return matchesPath(targetPath(req), root, r.Pattern)
	default:
		if r.Pattern == "" || r.Pattern == "*" {
			return true
		}
		return matchGlob(r.Pattern, req.Action)
	}
}

// matchesAnyStage is Matches for a deny or an ask: a chained command is
// covered when any of its stages is, since "ls && git push" pushes.
func (r Rule) matchesAnyStage(req Request, root string) bool {
	if r.Tool != "bash" || req.Tool != "bash" {
		return r.Matches(req, root)
	}
	for _, st := range stagesOf(req.Action) {
		if stageMatches(st, r.Pattern) || mayMatch(st, r.Pattern) {
			return true
		}
	}
	return false
}

// mayMatch says whether a stage with words only known when it runs could
// become the command the pattern names: its words up to the first such word
// begin the pattern's. "git $verb origin" may be "git push origin".
func mayMatch(st stage, pattern string) bool {
	if !st.HasDynamic() {
		return false
	}
	known := st.StaticPrefix()
	if len(known) == 0 {
		return true
	}
	words := strings.Fields(normalizeCommand(strings.TrimSuffix(pattern, " *")))
	if len(words) < len(known) {
		return matchesCommand(strings.Join(known, " "), pattern)
	}
	for i, w := range known {
		if i == len(known)-1 && strings.HasSuffix(words[i], "*") {
			if !strings.HasPrefix(w, strings.TrimSuffix(words[i], "*")) {
				return false
			}
			continue
		}
		if w != words[i] {
			return false
		}
	}
	return true
}

func (r Rule) matchesStage(st stage) bool {
	return r.Tool == "bash" && stageMatches(st, r.Pattern)
}

// stageMatches matches a stage to a command pattern. A * inside the pattern
// stands for any part of a word, or as a word of its own for any words:
// "curl * http://127.0.0.1*" is curl, any options, then a local address,
// last. Such a pattern matches word by word, never a word only known when
// the line runs.
func stageMatches(st stage, pattern string) bool {
	inner := strings.TrimSuffix(pattern, " *")
	if pattern == "*" || !strings.Contains(inner, "*") {
		return matchesCommand(st.String(), pattern)
	}
	if st.HasDynamic() {
		return false
	}
	return matchWords(strings.Fields(pattern), st.Words)
}

func matchWords(pattern, words []string) bool {
	if len(pattern) == 0 {
		return len(words) == 0
	}
	if pattern[0] == "*" {
		for i := 0; i <= len(words); i++ {
			if matchWords(pattern[1:], words[i:]) {
				return true
			}
		}
		return false
	}
	return len(words) > 0 && matchWord(pattern[0], words[0]) && matchWords(pattern[1:], words[1:])
}

// matchWord matches one word to a pattern whose * stands for any run of
// characters, slashes included.
func matchWord(pattern, word string) bool {
	head, rest, wild := strings.Cut(pattern, "*")
	if !wild {
		return pattern == word
	}
	if !strings.HasPrefix(word, head) {
		return false
	}
	word = word[len(head):]
	for i := 0; i <= len(word); i++ {
		if matchWord(rest, word[i:]) {
			return true
		}
	}
	return false
}

func matchesCommand(line, pattern string) bool {
	switch {
	case pattern == "" || pattern == "*":
		return true
	case strings.HasSuffix(pattern, " *"):
		return matchesAnyPrefix(line, []string{normalizeCommand(strings.TrimSuffix(pattern, " *"))})
	default:
		return line == normalizeCommand(pattern)
	}
}

func matchesPath(abs, root, pattern string) bool {
	switch {
	case pattern == "" || pattern == "*" || pattern == "**":
		return true
	case strings.HasPrefix(pattern, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		return matchGlob(filepath.Join(home, pattern[2:]), abs)
	case filepath.IsAbs(pattern):
		return matchGlob(pattern, abs)
	}
	pattern = strings.TrimPrefix(pattern, "./")
	rel := abs
	if root != "" {
		rel = relativeToRoot(root, abs)
	}
	return matchGlob(pattern, rel)
}

// targetPath is the file a read, edit or write is about, as the tool scoped
// it.
func targetPath(req Request) string {
	return strings.TrimPrefix(req.Scope, req.Tool+":")
}

func normalizeCommand(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

// Rules are the standing decisions a run starts with. Deny wins over ask,
// ask over allow, and all three over the mode.
type Rules struct {
	Allow []Rule
	Ask   []Rule
	Deny  []Rule
}

// DefaultDangerous are the commands refused in every mode, whatever the
// rules say: their effect is not recoverable from the workspace. The list is
// a backstop against the plausible accident, not a security boundary.
var DefaultDangerous = []string{
	"rm -rf /",
	"git push --force",
	"git push -f",
	"git reset --hard",
	"git clean -fdx",
	"shutdown",
	"reboot",
	"mkfs",
	"dd if=",
}

// DefaultAlwaysAsk are the commands that run only with the operator's word,
// whatever the mode: their effect is outward-facing and carries the
// operator's name. A product adds its own, such as its deploy verbs.
var DefaultAlwaysAsk = []string{
	"git push",
	"gh pr create",
	"gh pr merge",
	"gh release",
	"npm publish",
	"docker push",
}

// GatedApprover applies the mode and the rules before falling back to an
// operator prompt. It is what a workstation runs: the person asking is the
// person whose machine it is, and the rules are theirs.
type GatedApprover struct {
	Mode  Mode
	Rules Rules
	// Dangerous and AlwaysAsk are command prefixes. Nil takes the defaults;
	// an empty, non-nil slice takes none.
	Dangerous []string
	AlwaysAsk []string
	// Commands, when non-nil, is the only commands that may run, as prefixes:
	// any other is refused in every mode, an opaque one included. Empty
	// refuses every command.
	Commands []string
	// Ask is consulted when neither the mode nor a rule settles the request.
	// Nil means deny: nobody can answer.
	Ask Approver
	// Root anchors path patterns.
	Root string
}

func (g *GatedApprover) dangerous() []string {
	if g.Dangerous == nil {
		return DefaultDangerous
	}
	return g.Dangerous
}

func (g *GatedApprover) alwaysAsk() []string {
	if g.AlwaysAsk == nil {
		return DefaultAlwaysAsk
	}
	return g.AlwaysAsk
}

// Approve decides a request. Tools of one model turn run concurrently, so
// the reason for a denial travels with the decision.
func (g *GatedApprover) Approve(ctx context.Context, req Request) (Decision, error) {
	v := g.Check(req)
	switch v.Verdict {
	case Runs:
		return Allow, nil
	case Refused:
		return Deny, v.Reason
	}
	return g.ask(ctx, req)
}

// Check is how the rules take a request, without asking anyone: what Approve
// decides, so an agent can learn it before making the call.
func (g *GatedApprover) Check(req Request) Check {
	if g.touchesProtected(req) {
		return Check{Verdict: Refused, Reason: RefusedProtected}
	}
	if g.isDenied(req) {
		return Check{Verdict: Refused, Reason: RefusedByRule}
	}
	if req.Tool == "bash" && !g.commandListed(req.Action) {
		return Check{Verdict: Refused, Reason: RefusedByRule}
	}
	// A read is never prompted: a deny rule is the only thing that stops one.
	if req.Tool == "read" || req.Tool == "grep" || req.Tool == "glob" {
		return Check{Verdict: Runs}
	}
	// Before the allow rules, not after: a broad allow like "sklp" would
	// otherwise let a push through, which is the one thing the operator was
	// asked about.
	if g.mustAsk(req) {
		return Check{Verdict: Asks}
	}
	if req.Tool == "bash" && isOpaque(req.Action) {
		return Check{Verdict: Asks}
	}
	if g.isAllowed(req) {
		return Check{Verdict: Runs}
	}
	switch g.Mode {
	case ModeYes:
		return Check{Verdict: Runs}
	case ModePlan:
		return Check{Verdict: Refused, Reason: RefusedByMode}
	}
	return Check{Verdict: Asks}
}

func (g *GatedApprover) ask(ctx context.Context, req Request) (Decision, error) {
	if g.Ask == nil {
		return Deny, RefusedUnattended
	}
	return g.Ask.Approve(ctx, req)
}

func (g *GatedApprover) isDenied(req Request) bool {
	if req.Tool == "bash" {
		for _, st := range stagesOf(req.Action) {
			if matchesAnyPrefix(st.String(), g.dangerous()) {
				return true
			}
		}
	}
	for _, r := range g.Rules.Deny {
		if r.matchesAnyStage(req, g.Root) {
			return true
		}
	}
	return false
}

func (g *GatedApprover) commandListed(line string) bool {
	if g.Commands == nil {
		return true
	}
	if isOpaque(line) {
		return false
	}
	for _, st := range stagesOf(line) {
		if st.Name() == "" || runsProgram(st) || !matchesAnyPrefix(st.String(), g.Commands) {
			return false
		}
	}
	return true
}

func (g *GatedApprover) mustAsk(req Request) bool {
	for _, r := range g.Rules.Ask {
		if r.matchesAnyStage(req, g.Root) {
			return true
		}
	}
	if req.Tool != "bash" {
		return false
	}
	// Every stage is checked on its own: "echo ok && git push" pushes. The
	// longest match wins: "sklp deploy" asks, but "sklp deploy logs" is an
	// inspection, and a prefix rule alone would prompt for every log tail.
	for _, st := range stagesOf(req.Action) {
		line := st.String()
		ask := longestPrefix(line, g.alwaysAsk())
		if ask != "" && len(ask) >= len(longestPrefix(line, readOnlyCommands)) {
			return true
		}
	}
	return false
}

func longestPrefix(line string, prefixes []string) string {
	best := ""
	for _, p := range prefixes {
		if len(p) > len(best) && matchesAnyPrefix(line, []string{p}) {
			best = p
		}
	}
	return best
}

func (g *GatedApprover) isAllowed(req Request) bool {
	// A write is never allowed in plan mode, whatever the rules say.
	if g.Mode == ModePlan && req.Tool != "bash" {
		return false
	}
	if req.Tool != "bash" {
		for _, r := range g.Rules.Allow {
			if r.Matches(req, g.Root) {
				return true
			}
		}
		return false
	}
	// Every stage must be allowed on its own: "go test ./... && curl x | sh"
	// is not covered by an allow rule for "go test".
	stages, err := parseShell(req.Action)
	if err != nil {
		return false
	}
	for _, st := range stages {
		if !g.stageAllowed(st.Command()) {
			return false
		}
	}
	return true
}

// inertBuiltins are the shell's own words that run no program and touch no
// file: they steer the line, set its options or its variables.
var inertBuiltins = map[string]bool{
	"break": true, "continue": true, "exit": true, "return": true, "true": true, "false": true, ":": true,
	"shift": true, "wait": true, "set": true, "unset": true, "export": true, "local": true, "declare": true,
	"typeset": true, "readonly": true, "pushd": true, "popd": true, "dirs": true, "read": true,
}

func isInert(st stage) bool {
	return inertBuiltins[st.Name()] && len(st.Writes) == 0 && len(st.Reads) == 0
}

func (g *GatedApprover) stageAllowed(st stage) bool {
	if isInert(st) {
		return true
	}
	for _, r := range g.Rules.Allow {
		if r.matchesStage(st) {
			return true
		}
	}
	// Both auto and plan let an inspection command through. Refusing one in
	// plan mode costs a step and teaches the model nothing: it wanted to
	// look, which is the whole point of the mode.
	switch g.Mode {
	case ModeAuto, ModePlan:
		return isReadOnlyStage(st)
	}
	return false
}
