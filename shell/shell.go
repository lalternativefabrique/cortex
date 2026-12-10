// Package shell reads a command line the way bash would, far enough to know
// every program it runs, at any depth, and the files its redirections write
// or read.
package shell

import (
	"errors"
	"slices"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/syntax"
)

// Stage is one simple command of a shell line: its words with the quoting
// removed, and the files its redirections write or read.
type Stage struct {
	Words []string
	// Quoted marks a word that was quoted or escaped in part.
	Quoted []bool
	// Globs marks a word the shell will expand before the command sees it.
	Globs []bool
	// Dynamic marks a word whose value is only known when the line runs: a
	// variable, a command substitution, an arithmetic expansion. Its text is
	// the word as written.
	Dynamic []bool
	Writes  []string
	Reads   []string
	// Nested marks a command inside a compound command, a function, a
	// subshell, a substitution, or a script given to a shell with -c.
	Nested bool
}

func (s Stage) String() string { return strings.Join(s.Words, " ") }

func (s Stage) Name() string {
	if len(s.Words) == 0 {
		return ""
	}
	return s.Words[0]
}

// Args are the words after the command name.
func (s Stage) Args() []string {
	if len(s.Words) == 0 {
		return nil
	}
	return s.Words[1:]
}

// IsDynamic reports whether word i is only known when the line runs.
func (s Stage) IsDynamic(i int) bool { return i < len(s.Dynamic) && s.Dynamic[i] }

// StaticPrefix is the stage's words up to its first dynamic one.
func (s Stage) StaticPrefix() []string {
	for i, d := range s.Dynamic {
		if d {
			return s.Words[:i]
		}
	}
	return s.Words
}

// HasDynamic reports a word only known when the line runs.
func (s Stage) HasDynamic() bool { return slices.Contains(s.Dynamic, true) }

var ErrOpaque = errors.New("the command's effect is not in its words")

// assignmentsThatRedirect are variables a leading assignment can use to make
// the command that follows run something else.
var assignmentsThatRedirect = []string{
	"PATH", "LD_", "DYLD_", "IFS", "HOME", "ENV", "BASH_ENV", "PS4", "CDPATH", "SHELLOPTS",
	"PERL5OPT", "PERLLIB", "PYTHON", "NODE_OPTIONS", "RUBYOPT", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS",
	"GIT_", "GOFLAGS", "GOTOOLCHAIN", "GOROOT", "GOBIN", "GOPATH", "CARGO_", "RUSTFLAGS", "NPM_CONFIG_",
	"EDITOR", "VISUAL", "PAGER", "LESSOPEN", "LESSCLOSE",
}

// harmlessSettings are variables of the families above whose value can only
// tune the command, never make it run another program.
var harmlessSettings = map[string]func(string) bool{
	"CARGO_TARGET_DIR":    func(string) bool { return true },
	"CARGO_INCREMENTAL":   func(string) bool { return true },
	"CARGO_BUILD_JOBS":    func(string) bool { return true },
	"CARGO_TERM_COLOR":    func(string) bool { return true },
	"GIT_TERMINAL_PROMPT": func(string) bool { return true },
	"GIT_EDITOR":          func(v string) bool { return v == "true" || v == ":" },
	"GIT_SEQUENCE_EDITOR": func(v string) bool { return v == "true" || v == ":" },
	"GOFLAGS": func(v string) bool {
		for _, f := range strings.Fields(v) {
			if !strings.HasPrefix(f, "-mod=") && f != "-count=1" && f != "-v" && f != "-race" {
				return false
			}
		}
		return true
	},
}

// redirects says whether assigning value to name can make a command run
// something else.
func redirects(name, value string, dynamic bool) bool {
	if ok, listed := harmlessSettings[name]; listed && !dynamic && ok(value) {
		return false
	}
	for _, prefix := range assignmentsThatRedirect {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// Parse reads a bash line into every simple command it runs: the ones
// chained with &&, ||, ;, | and &, and the ones inside if, loops, case,
// functions, subshells, groups, command and process substitutions, heredocs
// and scripts given to a shell with -c. It fails with ErrOpaque on what the
// words do not show: a command name only known when the line runs, a quoted
// or escaped or globbed command name, an assignment that redirects what a
// command runs, a redirection to a file only known when the line runs, a
// coprocess, or a syntax error.
func Parse(line string) ([]Stage, error) {
	return parse(line, false, 0)
}

const maxDepth = 8

func parse(line string, nested bool, depth int) ([]Stage, error) {
	if depth > maxDepth {
		return nil, ErrOpaque
	}
	f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(line), "")
	if err != nil {
		return nil, ErrOpaque
	}
	w := &walker{src: line, depth: depth, vars: map[string]string{}, funcs: map[string]bool{}}
	for _, st := range f.Stmts {
		if err := w.stmt(st, nested); err != nil {
			return nil, err
		}
	}
	if len(w.stages) == 0 {
		return nil, ErrOpaque
	}
	return w.stages, nil
}

type walker struct {
	src    string
	depth  int
	stages []Stage
	// vars are the variables the line set to a value written out, at its
	// top level, before the word being read.
	vars map[string]string
	// funcs are the functions the line defines; their bodies are read
	// where they are defined, so a call to one runs nothing more.
	funcs map[string]bool
}

func (w *walker) stmts(list []*syntax.Stmt, nested bool) error {
	for _, st := range list {
		if err := w.stmt(st, nested); err != nil {
			return err
		}
	}
	return nil
}

func (w *walker) stmt(s *syntax.Stmt, nested bool) error {
	var io Stage
	for _, r := range s.Redirs {
		if err := w.redirect(r, &io); err != nil {
			return err
		}
	}
	switch c := s.Cmd.(type) {
	case nil:
		return w.keep(Stage{Writes: io.Writes, Reads: io.Reads, Nested: nested})
	case *syntax.CallExpr:
		return w.call(c, io, nested)
	case *syntax.BinaryCmd:
		if err := w.stmt(c.X, nested); err != nil {
			return err
		}
		return w.stmt(c.Y, nested)
	case *syntax.Block:
		return w.compound(io, nested, func() error { return w.stmts(c.Stmts, true) })
	case *syntax.Subshell:
		return w.compound(io, nested, func() error { return w.stmts(c.Stmts, true) })
	case *syntax.IfClause:
		return w.compound(io, nested, func() error { return w.ifClause(c) })
	case *syntax.WhileClause:
		return w.compound(io, nested, func() error {
			if err := w.stmts(c.Cond, true); err != nil {
				return err
			}
			return w.stmts(c.Do, true)
		})
	case *syntax.ForClause:
		return w.compound(io, nested, func() error {
			if it, ok := c.Loop.(*syntax.WordIter); ok {
				if it.Name != nil {
					delete(w.vars, it.Name.Value)
				}
				for _, word := range it.Items {
					if err := w.substitutions(word); err != nil {
						return err
					}
				}
			}
			return w.stmts(c.Do, true)
		})
	case *syntax.CaseClause:
		return w.compound(io, nested, func() error {
			if err := w.substitutions(c.Word); err != nil {
				return err
			}
			for _, item := range c.Items {
				for _, p := range item.Patterns {
					if err := w.substitutions(p); err != nil {
						return err
					}
				}
				if err := w.stmts(item.Stmts, true); err != nil {
					return err
				}
			}
			return nil
		})
	case *syntax.FuncDecl:
		if c.Name != nil {
			w.funcs[c.Name.Value] = true
		}
		return w.compound(io, nested, func() error { return w.stmt(c.Body, true) })
	case *syntax.TimeClause:
		if c.Stmt == nil {
			return nil
		}
		return w.stmt(c.Stmt, nested)
	case *syntax.ArithmCmd, *syntax.TestClause, *syntax.LetClause:
		if err := w.substitutions(c); err != nil {
			return err
		}
		return w.compound(io, nested, func() error { return nil })
	case *syntax.DeclClause:
		return w.decl(c, io, nested)
	}
	return ErrOpaque
}

// compound walks a compound command, then keeps the files its own
// redirections touch as a stage of their own.
func (w *walker) compound(io Stage, nested bool, body func() error) error {
	if err := body(); err != nil {
		return err
	}
	if len(io.Writes) == 0 && len(io.Reads) == 0 {
		return nil
	}
	return w.keep(Stage{Writes: io.Writes, Reads: io.Reads, Nested: nested})
}

func (w *walker) ifClause(c *syntax.IfClause) error {
	for ; c != nil; c = c.Else {
		if err := w.stmts(c.Cond, true); err != nil {
			return err
		}
		if err := w.stmts(c.Then, true); err != nil {
			return err
		}
	}
	return nil
}

func (w *walker) call(c *syntax.CallExpr, io Stage, nested bool) error {
	st := Stage{Writes: io.Writes, Reads: io.Reads, Nested: nested}
	for _, a := range c.Assigns {
		if err := w.assign(a, &st, len(c.Args) > 0); err != nil {
			return err
		}
	}
	for _, word := range c.Args {
		if err := w.substitutions(word); err != nil {
			return err
		}
		w.addWord(&st, word)
	}
	if len(c.Args) == 0 {
		w.remember(c.Assigns, nested)
		if len(st.Words) == 0 && len(st.Writes) == 0 && len(st.Reads) == 0 {
			return nil
		}
		return w.keep(st)
	}
	return w.command(st)
}

// command keeps a stage that runs a program, reading through the wrappers
// that only run another program and the shells given a script with -c.
func (w *walker) command(st Stage) error {
	cmd := st.Command()
	if len(cmd.Words) == 0 {
		return w.keep(st)
	}
	if cmd.Dynamic[0] || cmd.Quoted[0] || cmd.Globs[0] || strings.ContainsAny(cmd.Words[0], " \t") {
		return ErrOpaque
	}
	st = canonical(st, len(st.Words)-len(cmd.Words))
	cmd = st.Command()
	if w.funcs[cmd.Words[0]] {
		if len(st.Writes) == 0 && len(st.Reads) == 0 {
			return nil
		}
		return w.keep(Stage{Writes: st.Writes, Reads: st.Reads, Nested: st.Nested})
	}
	if script, ok := shellScript(cmd); ok {
		inner, err := parse(script, true, w.depth+1)
		if err != nil {
			return err
		}
		for _, in := range inner {
			in.Writes = append(in.Writes, st.Writes...)
			in.Reads = append(in.Reads, st.Reads...)
			if err := w.keep(in); err != nil {
				return err
			}
		}
		return nil
	}
	if inner, ok := unwrap(cmd); ok {
		inner.Writes, inner.Reads, inner.Nested = st.Writes, st.Reads, st.Nested
		return w.command(inner)
	}
	return w.keep(st)
}

func (w *walker) keep(st Stage) error {
	for i := 0; i < len(st.Words) && isAssignment(st.Words[i], st.Quoted[i]); i++ {
		name, value, _ := strings.Cut(st.Words[i], "=")
		if redirects(name, value, st.Dynamic[i]) {
			return ErrOpaque
		}
	}
	w.stages = append(w.stages, st)
	return nil
}

// remember keeps the values a top-level assignment writes out, so a later
// $NAME in the line reads as that value; any other assignment forgets the
// name.
func (w *walker) remember(assigns []*syntax.Assign, nested bool) {
	for _, a := range assigns {
		if a.Name == nil {
			continue
		}
		delete(w.vars, a.Name.Value)
		if nested || a.Append || a.Index != nil || a.Array != nil {
			continue
		}
		value := ""
		if a.Value != nil {
			v, _, glob, dyn := w.word(a.Value)
			if dyn || glob {
				continue
			}
			value = v
		}
		w.vars[a.Name.Value] = value
	}
}

func (w *walker) assign(a *syntax.Assign, st *Stage, before bool) error {
	if a.Name == nil {
		return ErrOpaque
	}
	text, dynamic := a.Name.Value+"=", false
	if a.Value != nil {
		if err := w.substitutions(a.Value); err != nil {
			return err
		}
		v, _, _, dyn := w.word(a.Value)
		text += v
		dynamic = dyn
	}
	if a.Array != nil {
		if err := w.substitutions(a.Array); err != nil {
			return err
		}
		text += w.src[a.Array.Pos().Offset():a.Array.End().Offset()]
	}
	if a.Index != nil || a.Append && before {
		return ErrOpaque
	}
	st.Words = append(st.Words, text)
	st.Quoted = append(st.Quoted, false)
	st.Globs = append(st.Globs, false)
	st.Dynamic = append(st.Dynamic, dynamic)
	return nil
}

func (w *walker) decl(c *syntax.DeclClause, io Stage, nested bool) error {
	st := Stage{Words: []string{c.Variant.Value}, Quoted: []bool{false}, Globs: []bool{false}, Dynamic: []bool{false}, Writes: io.Writes, Reads: io.Reads, Nested: nested}
	for _, a := range c.Args {
		if a.Naked && a.Value == nil && a.Name != nil {
			st.Words = append(st.Words, a.Name.Value)
			st.Quoted, st.Globs, st.Dynamic = append(st.Quoted, false), append(st.Globs, false), append(st.Dynamic, false)
			continue
		}
		if a.Naked && a.Value != nil {
			if err := w.substitutions(a.Value); err != nil {
				return err
			}
			w.addWord(&st, a.Value)
			continue
		}
		if a.Name != nil && a.Value != nil {
			v, _, _, dyn := w.word(a.Value)
			if redirects(a.Name.Value, v, dyn) {
				return ErrOpaque
			}
		} else if a.Name != nil && redirects(a.Name.Value, "", false) {
			return ErrOpaque
		}
		var sub Stage
		if err := w.assign(a, &sub, false); err != nil {
			return err
		}
		st.Words = append(st.Words, sub.Words...)
		st.Quoted = append(st.Quoted, false)
		st.Globs = append(st.Globs, false)
		st.Dynamic = append(st.Dynamic, sub.Dynamic...)
	}
	if c.Variant.Value == "export" || c.Variant.Value == "local" || c.Variant.Value == "declare" || c.Variant.Value == "typeset" {
		var named []*syntax.Assign
		for _, a := range c.Args {
			if !a.Naked || a.Value == nil {
				named = append(named, a)
			}
		}
		w.remember(named, nested)
	}
	w.stages = append(w.stages, st)
	return nil
}

func (w *walker) addWord(st *Stage, word *syntax.Word) {
	text, quoted, glob, dynamic := w.word(word)
	st.Words = append(st.Words, text)
	st.Quoted = append(st.Quoted, quoted)
	st.Globs = append(st.Globs, glob)
	st.Dynamic = append(st.Dynamic, dynamic)
}

// word is a word's value with the quoting removed, or its text as written
// when part of it is only known when the line runs.
func (w *walker) word(word *syntax.Word) (text string, quoted, glob, dynamic bool) {
	var b strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			v := p.Value
			if strings.Contains(v, "\\") {
				quoted = true
				v = unescape(v)
			}
			if isGlob(p.Value) || braceExpands(p.Value) {
				glob = true
			}
			b.WriteString(v)
		case *syntax.SglQuoted:
			quoted = true
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			quoted = true
			for _, in := range p.Parts {
				switch q := in.(type) {
				case *syntax.Lit:
					b.WriteString(unescapeDouble(q.Value))
				case *syntax.ParamExp:
					if v, ok := w.known(q); ok {
						b.WriteString(v)
					} else {
						dynamic = true
					}
				default:
					dynamic = true
				}
			}
		case *syntax.ParamExp:
			if v, ok := w.known(p); ok {
				b.WriteString(v)
				continue
			}
			dynamic = true
		default:
			dynamic = true
		}
	}
	if dynamic {
		return w.src[word.Pos().Offset():word.End().Offset()], quoted, glob, true
	}
	return b.String(), quoted, glob, false
}

// known is the value of $NAME or ${NAME} when the line set it earlier.
func (w *walker) known(p *syntax.ParamExp) (string, bool) {
	if p.Param == nil || p.Excl || p.Length || p.Width || p.Index != nil || p.Slice != nil || p.Repl != nil || p.Names != 0 || p.Exp != nil {
		return "", false
	}
	v, ok := w.vars[p.Param.Value]
	return v, ok
}

// substitutions walks the commands a node runs while the shell expands it:
// command and process substitutions, at any depth.
func (w *walker) substitutions(node syntax.Node) error {
	var err error
	syntax.Walk(node, func(n syntax.Node) bool {
		if err != nil {
			return false
		}
		switch s := n.(type) {
		case *syntax.CmdSubst:
			err = w.stmts(s.Stmts, true)
			return false
		case *syntax.ProcSubst:
			err = w.stmts(s.Stmts, true)
			return false
		}
		return true
	})
	return err
}

func (w *walker) redirect(r *syntax.Redirect, io *Stage) error {
	if r.Hdoc != nil {
		if err := w.substitutions(r.Hdoc); err != nil {
			return err
		}
	}
	if r.Word == nil {
		return nil
	}
	if err := w.substitutions(r.Word); err != nil {
		return err
	}
	switch r.Op {
	case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		return nil
	}
	target, _, _, dynamic := w.word(r.Word)
	if dynamic && r.Op != syntax.RdrIn {
		return ErrOpaque
	}
	switch r.Op {
	case syntax.DplOut, syntax.DplIn:
		if isDigits(target) || target == "-" {
			return nil
		}
		io.Writes = append(io.Writes, target)
	case syntax.RdrIn:
		io.Reads = append(io.Reads, target)
	case syntax.RdrInOut:
		io.Reads = append(io.Reads, target)
		io.Writes = append(io.Writes, target)
	default:
		io.Writes = append(io.Writes, target)
	}
	return nil
}

var shells = []string{"sh", "bash", "zsh", "dash", "ksh"}

// shellScript is the script a shell is given with -c, when it is written
// out on the line.
func shellScript(st Stage) (string, bool) {
	if !slices.Contains(shells, baseName(st.Name())) {
		return "", false
	}
	args := st.Words[1:]
	for i, a := range args {
		switch {
		case a == "-c":
			if i+1 >= len(args) || st.Dynamic[i+2] {
				return "", false
			}
			return args[i+1], true
		case strings.HasPrefix(a, "-") && !strings.Contains(a, "c") && !st.Dynamic[i+1]:
			continue
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.HasSuffix(a, "c") && !st.Dynamic[i+1]:
			if i+1 >= len(args) || st.Dynamic[i+2] {
				return "", false
			}
			return args[i+1], true
		}
		return "", false
	}
	return "", false
}

// unwrap reads through a wrapper that only runs the program named after its
// own options: env with assignments, timeout, nice, nohup, time, stdbuf,
// xargs.
func unwrap(st Stage) (Stage, bool) {
	name := baseName(st.Name())
	skip := 0
	switch name {
	case "nohup", "time":
		skip = 1
	case "command":
		if len(st.Words) > 1 && (st.Words[1] == "-v" || st.Words[1] == "-V") {
			return Stage{}, false
		}
		skip = optionsThen(st, 1, nil)
	case "env":
		skip = 1
		for skip < len(st.Words) && !st.Dynamic[skip] && isAssignment(st.Words[skip], false) {
			skip++
		}
	case "timeout":
		skip = optionsThen(st, 1, []string{"-s", "--signal", "-k", "--kill-after"}) + 1
	case "nice":
		skip = optionsThen(st, 1, []string{"-n", "--adjustment"})
	case "stdbuf":
		skip = optionsThen(st, 1, []string{"-i", "-o", "-e"})
	case "xargs":
		skip = optionsThen(st, 1, []string{"-n", "-I", "-i", "-P", "-d", "-L", "-s", "-a", "-E", "--max-args", "--replace", "--max-procs", "--delimiter", "--arg-file"})
	default:
		return Stage{}, false
	}
	if skip <= 0 || skip >= len(st.Words) {
		return Stage{}, false
	}
	inner := Stage{
		Words:   slices.Clone(st.Words[skip:]),
		Quoted:  slices.Clone(st.Quoted[skip:]),
		Globs:   slices.Clone(st.Globs[skip:]),
		Dynamic: slices.Clone(st.Dynamic[skip:]),
	}
	if name == "env" {
		lead := Stage{Words: st.Words[1:skip], Quoted: make([]bool, skip-1), Globs: make([]bool, skip-1), Dynamic: make([]bool, skip-1)}
		inner.Words = append(lead.Words, inner.Words...)
		inner.Quoted = append(lead.Quoted, inner.Quoted...)
		inner.Globs = append(lead.Globs, inner.Globs...)
		inner.Dynamic = append(lead.Dynamic, inner.Dynamic...)
	}
	if name == "xargs" {
		inner.Words = append(inner.Words, "<stdin>")
		inner.Quoted, inner.Globs, inner.Dynamic = append(inner.Quoted, false), append(inner.Globs, false), append(inner.Dynamic, true)
	}
	return inner, true
}

// optionsThen is the index of the first word after a wrapper's options,
// from start; valued names the options that take the next word. A dynamic
// option makes it -1.
func optionsThen(st Stage, start int, valued []string) int {
	i := start
	for i < len(st.Words) {
		w := st.Words[i]
		if st.Dynamic[i] {
			return -1
		}
		if w == "--" {
			return i + 1
		}
		if !strings.HasPrefix(w, "-") || w == "-" {
			return i
		}
		if slices.Contains(valued, w) {
			i += 2
			continue
		}
		i++
	}
	return i
}

// systemDirs hold the programs a bare name finds on any PATH, so
// /usr/bin/git is git.
var systemDirs = []string{"/usr/bin/", "/bin/", "/usr/local/bin/", "/usr/sbin/", "/sbin/"}

// gitOptionsBeforeVerb are the git options that leave the verb after them
// unchanged; the number is how many words each takes.
var gitOptionsBeforeVerb = map[string]int{"-C": 2, "--no-pager": 1, "-P": 1, "--no-optional-locks": 1}

// canonical names the program of the stage, whose command starts at word at,
// the way a rule names it: a system path is its bare name, and git run in
// another directory is still git with the same verb.
func canonical(st Stage, at int) Stage {
	name := st.Words[at]
	for _, dir := range systemDirs {
		if rest, ok := strings.CutPrefix(name, dir); ok && rest != "" && !strings.Contains(rest, "/") {
			st.Words = slices.Clone(st.Words)
			st.Words[at] = rest
			name = rest
			break
		}
	}
	if name != "git" {
		return st
	}
	drop := 0
	for i := at + 1; i < len(st.Words); {
		n := gitOptionsBeforeVerb[st.Words[i]]
		if n == 0 || st.Dynamic[i] || i+n > len(st.Words) {
			break
		}
		i += n
		drop += n
	}
	if drop == 0 {
		return st
	}
	cut := func(xs []bool) []bool { return slices.Concat(xs[:at+1], xs[at+1+drop:]) }
	st.Words = slices.Concat(st.Words[:at+1], st.Words[at+1+drop:])
	st.Quoted, st.Globs, st.Dynamic = cut(st.Quoted), cut(st.Globs), cut(st.Dynamic)
	return st
}

func baseName(name string) string {
	return name[strings.LastIndex(name, "/")+1:]
}

// isGlob reports a pattern the shell expands against file names: a * or a
// ?, or a [ closed further on. A lone [ is the test command.
func isGlob(lit string) bool {
	if strings.ContainsAny(lit, "*?") {
		return true
	}
	open := strings.IndexByte(lit, '[')
	return open >= 0 && strings.IndexByte(lit[open+1:], ']') >= 0
}

func braceExpands(lit string) bool {
	open := strings.IndexByte(lit, '{')
	if open < 0 {
		return false
	}
	end := strings.IndexByte(lit[open:], '}')
	if end < 0 {
		return false
	}
	body := lit[open+1 : open+end]
	return strings.Contains(body, ",") || strings.Contains(body, "..")
}

func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unescapeDouble(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isAssignment(word string, quoted bool) bool {
	if quoted {
		return false
	}
	name, _, ok := strings.Cut(word, "=")
	if !ok || name == "" {
		return false
	}
	for i, c := range name {
		if !(c == '_' || unicode.IsLetter(c) || (i > 0 && unicode.IsDigit(c))) {
			return false
		}
	}
	return true
}

// Command is the stage with its leading assignments dropped, which is what
// the rules match.
func (s Stage) Command() Stage {
	for len(s.Words) > 0 && len(s.Quoted) > 0 && isAssignment(s.Words[0], s.Quoted[0]) {
		s.Words, s.Quoted = s.Words[1:], s.Quoted[1:]
		if len(s.Globs) > 0 {
			s.Globs = s.Globs[1:]
		}
		if len(s.Dynamic) > 0 {
			s.Dynamic = s.Dynamic[1:]
		}
	}
	return s
}
