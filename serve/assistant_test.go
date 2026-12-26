package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lalternativefabrique/cortex/agent"
	"github.com/lalternativefabrique/cortex/mcp"
)

func TestAnAssistantGetsLightFileToolsAndNoShell(t *testing.T) {
	s, err := New(Config{Root: t.TempDir(), Instructions: "You help a person with their day."})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tool := range s.tools {
		got[tool.Name()] = true
	}
	for _, want := range []string{"read", "grep", "glob", "write"} {
		if !got[want] {
			t.Errorf("%s is missing", want)
		}
	}
	for _, refused := range []string{"edit", "bash"} {
		if got[refused] {
			t.Errorf("an assistant was given %s", refused)
		}
	}
}

func TestAnAssistantIsPromptedByItsInstructionsAndItsServers(t *testing.T) {
	lalter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"protocolVersion":"2024-11-05","instructions":"Draft a mail with messag_draft."}}`))
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"tools":[]}}`))
		}
	}))
	defer lalter.Close()

	s, err := New(Config{
		Root:         t.TempDir(),
		Instructions: "You help a person with their day.",
		MCP:          mcp.Config{Servers: []mcp.ServerConfig{{Name: "lalter", URL: lalter.URL}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	prompt := s.system("", false)
	if !strings.HasPrefix(prompt, "You help a person with their day.") {
		t.Fatalf("the assistant's instructions do not lead the prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Draft a mail with messag_draft.") {
		t.Fatal("the server's instructions were dropped")
	}
	if strings.Contains(prompt, "coding agent") {
		t.Fatal("an assistant was told it is a coding agent")
	}
}

func TestAnAssistantReadsNoHiddenFile(t *testing.T) {
	files := t.TempDir()
	if err := os.MkdirAll(filepath.Join(files, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, ".ssh", "id_ed25519"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "bulletin.txt"), []byte("salaire"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Root: t.TempDir(), Files: files, Instructions: "You help a person with their day."})
	if err != nil {
		t.Fatal(err)
	}
	read := func(path string) string {
		for _, tool := range s.tools {
			if tool.Name() == "read" {
				res, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"`+path+`"}`))
				if err != nil {
					t.Fatal(err)
				}
				return res.Content
			}
		}
		t.Fatal("no read tool")
		return ""
	}
	if got := read(".ssh/id_ed25519"); strings.Contains(got, "secret") {
		t.Fatal("a hidden file was read")
	}
	if got := read("bulletin.txt"); !strings.Contains(got, "salaire") {
		t.Fatalf("a plain file was not read: %s", got)
	}
}

func TestAnAssistantReachesNoHiddenFileThroughALinkOrASearch(t *testing.T) {
	files := t.TempDir()
	for path, body := range map[string]string{".private/key.txt": "hidden-words", "notes/plain.txt": "plain-words"} {
		full := filepath.Join(files, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"folder": ".private", "file.txt": ".private/key.txt", "ours": "notes"} {
		if err := os.Symlink(filepath.Join(files, to), filepath.Join(files, link)); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(Config{Root: t.TempDir(), Files: files, Instructions: "You help a person with their day."})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(name, args string) string {
		for _, tool := range s.tools {
			if tool.Name() == name {
				res, err := tool.Execute(context.Background(), json.RawMessage(args))
				if err != nil {
					t.Fatal(err)
				}
				return res.Content
			}
		}
		t.Fatalf("no %s tool", name)
		return ""
	}
	for _, withRipgrep := range []bool{true, false} {
		if !withRipgrep {
			t.Setenv("PATH", t.TempDir())
		}
		for _, call := range [][2]string{
			{"read", `{"path":"folder/key.txt"}`},
			{"read", `{"path":"file.txt"}`},
			{"grep", `{"pattern":"hidden-w","path":"folder"}`},
			{"grep", `{"pattern":"hidden-w","path":"file.txt"}`},
			{"grep", `{"pattern":"hidden-w"}`},
		} {
			if got := ask(call[0], call[1]); strings.Contains(got, "hidden-words") {
				t.Errorf("ripgrep %v: %s %s reached a hidden file: %s", withRipgrep, call[0], call[1], got)
			}
		}
		if got := ask("grep", `{"pattern":"plain-w"}`); !strings.Contains(got, "plain-words") {
			t.Errorf("ripgrep %v: a plain file was not found: %s", withRipgrep, got)
		}
	}
	if got := ask("glob", `{"pattern":"**/*"}`); strings.Contains(got, ".private") || !strings.Contains(got, "notes/plain.txt") {
		t.Errorf("glob listed %s", got)
	}
	if got := ask("read", `{"path":"ours/plain.txt"}`); !strings.Contains(got, "plain-words") {
		t.Errorf("a link to a plain folder was refused: %s", got)
	}
}

func TestAHostToolIsOffered(t *testing.T) {
	s, err := New(Config{Root: t.TempDir(), Instructions: "x", Tools: []agent.Tool{newReadAttachment(nil, []Attachment{{Name: "a"}})}})
	if err != nil {
		t.Fatal(err)
	}
	if !named(s.tools, readAttachmentName) {
		t.Errorf("tools %v", toolNames(s.tools))
	}
}
