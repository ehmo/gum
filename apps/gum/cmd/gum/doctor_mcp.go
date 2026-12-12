package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// doctorMCP reports which MCP clients have a gum server entry in the config
// file that client actually reads. It never starts a client or a server and
// makes no network call. A missing registration is a hint, not a failure,
// because gum is fully usable from the CLI without any MCP client.
func doctorMCP() doctorCheckResult {
	home, err := os.UserHomeDir()
	if err != nil {
		return doctorCheckResult{Name: "mcp", OK: true, Summary: "skipped: cannot resolve home directory", Hint: err.Error()}
	}
	cwd, _ := os.Getwd()
	return doctorMCPAt(home, cwd)
}

func doctorMCPAt(home, work string) doctorCheckResult {
	type location struct {
		client string
		path   string
		toml   bool
	}
	locations := []location{
		{"claude (user)", filepath.Join(home, ".claude.json"), false},
		{"cursor", filepath.Join(home, ".cursor", "mcp.json"), false},
		{"gemini", filepath.Join(home, ".gemini", "settings.json"), false},
		{"codex", filepath.Join(home, ".codex", "config.toml"), true},
	}
	if work != "" {
		locations = append(locations, location{"claude (project)", filepath.Join(work, ".mcp.json"), false})
	}
	var registered []string
	for _, loc := range locations {
		if mcpConfigHasGum(loc.path, loc.toml) {
			registered = append(registered, loc.client)
		}
	}
	if len(registered) > 0 {
		return doctorCheckResult{Name: "mcp", OK: true, Summary: "gum MCP server registered for: " + strings.Join(registered, ", ")}
	}
	hint := "run `gum setup --target claude --yes` (or --target all), then restart the MCP client"
	// Older gum versions wrote Claude's user config to a file Claude Code never
	// reads; call that out so the stale file is not mistaken for a working setup.
	if mcpConfigHasGum(filepath.Join(home, ".claude", "mcp.json"), false) {
		hint = "~/.claude/mcp.json is not read by Claude Code; rerun `gum setup --target claude --yes` to write ~/.claude.json"
	}
	return doctorCheckResult{Name: "mcp", OK: true, Summary: "gum is not registered with any MCP client", Hint: hint}
}

func mcpConfigHasGum(path string, isTOML bool) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if isTOML {
		return strings.Contains(string(data), "[mcp_servers.gum]")
	}
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return false
	}
	_, ok := doc.MCPServers["gum"]
	return ok
}
