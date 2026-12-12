package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ehmo/gum/internal/agents"
)

func TestDoctorMCPAt(t *testing.T) {
	write := func(t *testing.T, path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("not_registered", func(t *testing.T) {
		got := doctorMCPAt(t.TempDir(), t.TempDir())
		if !got.OK || !strings.Contains(got.Summary, "not registered") || got.Hint == "" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("claude_user", func(t *testing.T) {
		home := t.TempDir()
		write(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"gum":{"command":"/x/gum"}}}`)
		got := doctorMCPAt(home, t.TempDir())
		if !got.OK || !strings.Contains(got.Summary, "claude (user)") {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("codex_and_project", func(t *testing.T) {
		home, work := t.TempDir(), t.TempDir()
		write(t, filepath.Join(home, ".codex", "config.toml"), "[mcp_servers.gum]\ncommand = \"gum\"\n")
		write(t, filepath.Join(work, ".mcp.json"), `{"mcpServers":{"gum":{}}}`)
		got := doctorMCPAt(home, work)
		if !strings.Contains(got.Summary, "codex") || !strings.Contains(got.Summary, "claude (project)") {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("stale_legacy_file", func(t *testing.T) {
		home := t.TempDir()
		write(t, filepath.Join(home, ".claude", "mcp.json"), `{"mcpServers":{"gum":{"command":"gum"}}}`)
		got := doctorMCPAt(home, t.TempDir())
		if !strings.Contains(got.Hint, "~/.claude.json") {
			t.Fatalf("hint should point at the stale file: %+v", got)
		}
	})
	t.Run("malformed_json_is_not_registered", func(t *testing.T) {
		home := t.TempDir()
		write(t, filepath.Join(home, ".claude.json"), `{`)
		if got := doctorMCPAt(home, ""); !strings.Contains(got.Summary, "not registered") {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestSetupNextSteps(t *testing.T) {
	joined := func(steps []string) string { return strings.Join(steps, "\n") }

	missing := joined(setupNextSteps(false, agents.TargetClaude))
	for _, want := range []string{"OAuth desktop client", "use-oauth-client", "gum login", "gum doctor", "claude mcp list"} {
		if !strings.Contains(missing, want) {
			t.Errorf("unauthenticated steps missing %q:\n%s", want, missing)
		}
	}
	ready := joined(setupNextSteps(true, agents.TargetCodex))
	if strings.Contains(ready, "use-oauth-client") || strings.Contains(ready, "gum login") {
		t.Errorf("authenticated steps still ask for login:\n%s", ready)
	}
	if !strings.Contains(ready, "gum doctor") || strings.Contains(ready, "claude mcp list") {
		t.Errorf("authenticated codex steps wrong:\n%s", ready)
	}
}

func TestResolveGumBinaryIsAbsolute(t *testing.T) {
	got := resolveGumBinary()
	if got == "" || !filepath.IsAbs(got) {
		t.Fatalf("resolveGumBinary() = %q, want an absolute path", got)
	}
}
