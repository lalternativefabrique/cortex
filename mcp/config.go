package mcp

import (
	"context"
	"fmt"
	"github.com/lalternativefabrique/cortex/appdir"
	"os"
	"path/filepath"

	"github.com/lalternativefabrique/cortex/agent"
	"gopkg.in/yaml.v3"
)

// Config is the on-disk list of servers to launch.
type Config struct {
	Servers []ServerConfig `yaml:"servers"`
}

// LoadConfig reads the user's server list and, when trustRepo is set, merges
// the workspace's. A repository's list launches commands, so opening an
// untrusted one must not read it.
//
// Both files are optional.
func LoadConfig(root string, trustRepo bool) (Config, error) {
	var merged Config

	if path, err := userConfigPath(); err == nil {
		c, err := readConfig(path)
		if err != nil {
			return merged, err
		}
		merged.Servers = append(merged.Servers, c.Servers...)
	}

	if !trustRepo {
		return merged, nil
	}
	repo, err := readConfig(filepath.Join(root, ".ai", "mcp.yaml"))
	if err != nil {
		return merged, err
	}
	merged.Servers = append(merged.Servers, repo.Servers...)
	return merged, nil
}

func userConfigPath() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, appdir.Name(), "mcp.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", appdir.Name(), "mcp.yaml"), nil
}

// ReadConfigFile reads one server list, for a host whose configuration names
// the file: unlike a user's optional list, a missing one is an error.
func ReadConfigFile(path string) (Config, error) {
	if _, err := os.Stat(path); err != nil {
		return Config{}, fmt.Errorf("mcp config: %w", err)
	}
	return readConfig(path)
}

func readConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return c, fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("parse %s: %w", path, err)
	}
	for i, s := range c.Servers {
		if s.Name == "" {
			return c, fmt.Errorf("%s: server %d has no name", path, i+1)
		}
		if s.Command == "" && s.URL == "" {
			return c, fmt.Errorf("%s: server %q has neither a command nor a url", path, s.Name)
		}
		if s.Command != "" && s.URL != "" {
			return c, fmt.Errorf("%s: server %q has both a command and a url", path, s.Name)
		}
	}
	return c, nil
}

// Session holds every connected server for the life of a run.
type Session struct {
	clients  []*Client
	deferred []agent.Toolset
}

// Start connects to each configured server and collects their tools.
//
// A server that fails to start is reported and skipped rather than aborting
// the run: losing one optional capability is a smaller loss than refusing to
// work at all, and the operator can see what happened.
func Start(ctx context.Context, cfg Config, onError func(error)) (*Session, []agent.Tool, error) {
	s := &Session{}
	var tools []agent.Tool

	// The repo config and the operator's own can both name the same server
	// — a workspace declaring what it needs is not expected to know what
	// the operator already has globally. The first one wins rather than
	// starting the same subprocess, and its tools, twice.
	seen := map[string]bool{}
	for _, sc := range cfg.Servers {
		if seen[sc.Name] {
			continue
		}
		seen[sc.Name] = true

		client, err := Connect(ctx, sc)
		if err != nil {
			if onError != nil {
				onError(err)
			}
			continue
		}
		found, err := client.ListTools(ctx)
		if err != nil {
			if onError != nil {
				onError(err)
			}
			client.Close()
			continue
		}
		s.clients = append(s.clients, client)
		if sc.Deferred {
			s.deferred = append(s.deferred, agent.Toolset{
				Name: sc.Name, Summary: sc.Summary, Instructions: client.instructions, Tools: found,
			})
			continue
		}
		tools = append(tools, found...)
	}
	return s, tools, nil
}

// Close shuts down every server.
func (s *Session) Close() {
	for _, c := range s.clients {
		c.Close()
	}
}

// Servers lists the names of the connected servers.
func (s *Session) Servers() []string {
	names := make([]string, 0, len(s.clients))
	for _, c := range s.clients {
		names = append(names, c.Name())
	}
	return names
}

// Deferred lists the servers whose tools wait for load_tools.
func (s *Session) Deferred() []agent.Toolset { return s.deferred }

// Instructions gathers what each connected server said about using its tools,
// in the order they were configured, skipping those that said nothing and
// the deferred ones, whose instructions come with their tools.
func (s *Session) Instructions() []string {
	var said []string
	for _, c := range s.clients {
		if c.instructions != "" && !c.cfg.deferred {
			said = append(said, c.instructions)
		}
	}
	return said
}
