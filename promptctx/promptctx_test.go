package promptctx

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lalternativefabrique/cortex/agent"
	"github.com/lalternativefabrique/cortex/memory"
	"github.com/lalternativefabrique/cortex/session"
)

func fixedTime(t *testing.T) time.Time {
	t.Helper()
	return time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
}

func TestSystemIncludesBaseInstructions(t *testing.T) {
	got, err := System(Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "coding agent") {
		t.Fatalf("base instructions are missing: %q", got)
	}
}

func TestSystemAppendsProjectConventions(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("Always run gofmt."), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := System(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Always run gofmt.") {
		t.Fatal("project conventions were not injected")
	}
	if !strings.Contains(got, "AGENTS.md") {
		t.Fatal("the conventions are not attributed to their file")
	}
}

func TestSystemUsesAgentsMdOverClaudeMd(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("from agents"), 0o644)
	os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("from claude"), 0o644)
	os.MkdirAll(filepath.Join(root, ".ai"), 0o755)
	os.WriteFile(filepath.Join(root, ".ai", "instructions.md"), []byte("from ai"), 0o644)

	got, err := System(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "from agents") || strings.Contains(got, "from claude") || strings.Contains(got, "from ai") {
		t.Fatalf("only AGENTS.md should be loaded: %q", got)
	}
}

func TestSystemFallsBackToClaudeMd(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("  \n"), 0o644)
	os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("from claude"), 0o644)

	got, err := System(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "from claude") || !strings.Contains(got, "--- CLAUDE.md ---") {
		t.Fatalf("CLAUDE.md should stand in for an empty AGENTS.md: %q", got)
	}
}

func TestSystemIsStableAcrossCalls(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("conventions"), 0o644)

	first, err := System(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	second, err := System(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("the system prefix varies between calls, which defeats the server's prefix cache for every run")
	}
}

func TestSystemCarriesNothingVolatile(t *testing.T) {
	got, err := System(Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// A clock, a hostname or a commit hash in the stable prefix invalidates
	// the cache on every single call.
	for _, marker := range []string{"2026", "20:", "Branch: "} {
		if strings.Contains(got, marker) {
			t.Fatalf("the stable prefix appears to contain volatile data (%q)", marker)
		}
	}
}

func TestSystemHonorsOverride(t *testing.T) {
	got, err := System(Options{Root: t.TempDir(), Override: "custom instructions"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "custom instructions") {
		t.Fatalf("override was ignored: %q", got)
	}
}

func TestSystemInjectsProjectMemory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()

	store, err := memory.NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(agent.MemoryExtraction{
		Decisions:   []string{"picked PostgreSQL"},
		Constraints: []string{"no EU hosting"},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := System(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "picked PostgreSQL") || !strings.Contains(got, "no EU hosting") {
		t.Fatalf("project memory was not injected: %q", got)
	}
	if !strings.Contains(got, "Project memory") {
		t.Fatal("the section is not labelled, so the model cannot tell it apart from the current conversation")
	}
}

func TestSystemOmitsProjectMemorySectionWhenNoneStored(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	got, err := System(Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "Project memory") {
		t.Fatalf("a memory section appeared for a project with none: %q", got)
	}
}

func TestSystemInjectsRecentSessionsWhenRequested(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()

	store, _, err := session.Create(fixedTime(t), root, "test-model", "fix the flaky test in pkg/foo")
	if err != nil {
		t.Fatal(err)
	}
	store.Close()

	got, err := System(Options{Root: root, RecentSessions: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "fix the flaky test in pkg/foo") {
		t.Fatalf("recent session summary was not injected: %q", got)
	}
}

func TestSystemOmitsRecentSessionsWhenNotRequested(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()

	store, _, err := session.Create(fixedTime(t), root, "test-model", "some earlier task")
	if err != nil {
		t.Fatal(err)
	}
	store.Close()

	got, err := System(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "some earlier task") {
		t.Fatal("recent sessions were injected despite RecentSessions being zero")
	}
}

func TestWorkspaceReportsRootAndTree(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "main.go"), []byte("package main"), 0o644)
	os.Mkdir(filepath.Join(root, "pkg"), 0o755)

	got := Workspace(root)
	if !strings.Contains(got, root) {
		t.Fatal("the workspace path is missing")
	}
	if !strings.Contains(got, "main.go") || !strings.Contains(got, "pkg/") {
		t.Fatalf("the top level listing is incomplete: %q", got)
	}
}

func TestWorkspaceReportsGitState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@example.com"},
		{"config", "user.name", "t"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	os.WriteFile(filepath.Join(root, "dirty.go"), []byte("package main"), 0o644)

	got := Workspace(root)
	if !strings.Contains(got, "Branch:") {
		t.Fatalf("branch is missing: %q", got)
	}
	if !strings.Contains(got, "dirty.go") {
		t.Fatalf("modified files are not reported: %q", got)
	}
}

func TestWorkspaceSurvivesOutsideGit(t *testing.T) {
	got := Workspace(t.TempDir())
	if got == "" {
		t.Fatal("Workspace returned nothing for a non-git directory")
	}
}

func TestGitStateReportsTheBranchAgainstItsBase(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "t")
	run("commit", "-q", "--allow-empty", "-m", "base")
	run("checkout", "-q", "-b", "feat/parse")
	os.WriteFile(filepath.Join(root, "parse.go"), []byte("package parse\n"), 0o644)
	run("add", "parse.go")
	run("commit", "-q", "-m", "feat: add the parser")
	os.WriteFile(filepath.Join(root, "dirty.go"), []byte("package parse\n"), 0o644)

	got, err := GitState{Root: root}.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Branch != "feat/parse" || got.Base != "main" {
		t.Fatalf("branch %q on base %q, want feat/parse on main", got.Branch, got.Base)
	}
	if len(got.Commits) != 1 || !strings.Contains(got.Commits[0], "feat: add the parser") {
		t.Fatalf("commits = %q", got.Commits)
	}
	if !strings.Contains(got.Status, "dirty.go") || !strings.Contains(got.Diffstat, "parse.go") {
		t.Fatalf("status %q, diffstat %q", got.Status, got.Diffstat)
	}
}

func TestGitStateRefusesADirectoryOutsideGit(t *testing.T) {
	if _, err := (GitState{Root: t.TempDir()}).State(context.Background()); err == nil {
		t.Fatal("a directory outside git reported a repository state")
	}
}

func TestSystemWarnsWhenTheInstructionsAreTooLong(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("rule\n", ConventionBudget+1)), 0o644)
	var logged strings.Builder
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))

	if _, err := System(Options{Root: root}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "AGENTS.md") || !strings.Contains(logged.String(), "lines=201") {
		t.Fatalf("a long instructions file goes unreported: %q", logged.String())
	}
}
