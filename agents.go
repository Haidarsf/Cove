package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// `cove agents`: connects coding agents (omp, Claude Code) to `cove mcp` and gives them the guidance
// to use it. Both live in the agents' *user* settings, so they apply in every project: agents only
// read project context files up to a repository's root, never Cove's folder.

const (
	agentMCPName     = "cove"
	agentBlockStart  = "<!-- >>> cove >>> -->"
	agentBlockEnd    = "<!-- <<< cove <<< -->"
	agentBackupSufix = ".bak-cove"
)

// agentGuidance is the block added to each agent's user context file.
func agentGuidance() string {
	return agentBlockStart + "\n" +
		"<!-- Added by `cove agents setup`; `cove agents remove` takes it out. -->\n" +
		"## Cove code graphs\n\n" +
		"Local sites served by Cove (`<site>.test`) have code graphs: every class, function and module of a site's own code, " +
		"with the calls, imports and inheritance between them.\n" +
		"- Before grepping a site for architecture, \"where is X used\" or \"what depends on Y\", use the `cove` MCP tools: " +
		"`graph_query` (a question), `graph_explain` (one symbol), `graph_path` (how A reaches B), `graph_affected` (impact of a change).\n" +
		"- They use the site you are working in; pass `project` for another site, or `all` for every site.\n" +
		"- `graph_list` shows which graphs exist and whether they are stale; after big changes `graph_rebuild` refreshes one. " +
		"`vault_search` and `vault_read` read the generated wiki pages.\n" +
		"- Graphs cover a site's own code only (no vendor/, node_modules/, WordPress core or wordpress.org plugins). Read the files for exact code.\n" +
		agentBlockEnd
}

// upsertAgentBlock puts block at the end of text, or replaces the existing Cove block in place.
func upsertAgentBlock(text, block string) string {
	if s, e := strings.Index(text, agentBlockStart), strings.Index(text, agentBlockEnd); s >= 0 && e > s {
		return text[:s] + block + text[e+len(agentBlockEnd):]
	}
	switch {
	case text == "":
		return block + "\n"
	case strings.HasSuffix(text, "\n\n"):
		return text + block + "\n"
	case strings.HasSuffix(text, "\n"):
		return text + "\n" + block + "\n"
	}
	return text + "\n\n" + block + "\n"
}

// removeAgentBlock takes the Cove block (and the blank line before it) out of text.
func removeAgentBlock(text string) string {
	s, e := strings.Index(text, agentBlockStart), strings.Index(text, agentBlockEnd)
	if s < 0 || e < s {
		return text
	}
	before, after := text[:s], strings.TrimPrefix(text[e+len(agentBlockEnd):], "\n")
	if after == "" {
		before = strings.TrimRight(before, "\n")
		if before != "" {
			before += "\n"
		}
	}
	return before + after
}

func guidanceState(path string) string {
	b, err := os.ReadFile(path)
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	switch {
	case err != nil || !strings.Contains(text, agentBlockStart):
		return "missing"
	case strings.Contains(text, agentGuidance()):
		return "ok"
	}
	return "differs"
}

// writeGuidance adds or refreshes the block in path, backing up an existing file first (backup is ""
// when there was nothing to back up). remove takes the block out instead.
func writeGuidance(path string, remove bool) (changed bool, backup string, err error) {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, "", err
	}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	next := upsertAgentBlock(text, agentGuidance())
	if remove {
		next = removeAgentBlock(text)
	}
	if next == text {
		return false, "", nil
	}
	if len(b) > 0 {
		backup = path + agentBackupSufix
		os.WriteFile(backup, b, 0o644)
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	return true, backup, os.WriteFile(path, []byte(next), 0o644)
}

// coveExe is the cove.exe agents should start: the installed one, else this binary.
func coveExe() string {
	if p := filepath.Join(binDir(), "cove.exe"); fileExists(p) {
		return p
	}
	exe, _ := os.Executable()
	return exe
}

// servesMCP reports whether exe answers an MCP initialize (an older Cove has no `cove mcp`).
func servesMCP(exe string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := hidden(exec.CommandContext(ctx, exe, "mcp"))
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	line, _ := bufio.NewReader(strings.NewReader(string(out))).ReadString('\n')
	var m struct {
		Result struct {
			ServerInfo struct{ Name string } `json:"serverInfo"`
		} `json:"result"`
	}
	return json.Unmarshal([]byte(line), &m) == nil && m.Result.ServerInfo.Name == "cove"
}

// mcpEntryState compares a registered server entry with `<coveExe> mcp`.
func mcpEntryState(entry map[string]any) string {
	if entry == nil {
		return "missing"
	}
	cmd, _ := entry["command"].(string)
	args, _ := entry["args"].([]any)
	if strings.EqualFold(filepath.Clean(cmd), filepath.Clean(coveExe())) && len(args) == 1 && args[0] == "mcp" {
		return "ok"
	}
	return "differs"
}

func readJSONMap(path string) (map[string]any, error) {
	m := map[string]any{}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return m, nil
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(string(b), "\xef\xbb\xbf")), &m); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return m, nil
}

func serversOf(m map[string]any) map[string]any {
	s, _ := m["mcpServers"].(map[string]any)
	return s
}

// ---------------------------------------------------------------------------------- the agents

// AgentStatus is one coding agent as `cove agents` and the dashboard show it.
type AgentStatus struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	MCP       string `json:"mcp"`      // ok | differs | missing
	Guidance  string `json:"guidance"` // ok | differs | missing
	MCPFile   string `json:"mcp_file"`
	Context   string `json:"context_file"`
}

func (a AgentStatus) Connected() bool { return a.MCP == "ok" && a.Guidance == "ok" }

func userHome() string { h, _ := os.UserHomeDir(); return h }

func ompAgentDir() string { return filepath.Join(userHome(), ".omp", "agent") }

func ompInstalled() bool {
	if _, err := exec.LookPath("omp"); err == nil {
		return true
	}
	return fileExists(filepath.Join(userHome(), ".bun", "bin", "omp.exe")) || fileExists(ompAgentDir())
}

func claudeExe() string {
	if p, err := exec.LookPath("claude"); err == nil {
		return p
	}
	if p := filepath.Join(userHome(), ".local", "bin", "claude.exe"); fileExists(p) {
		return p
	}
	return ""
}

func ompStatus() AgentStatus {
	a := AgentStatus{ID: "omp", Name: "omp", Installed: ompInstalled(),
		MCPFile: filepath.Join(ompAgentDir(), "mcp.json"), Context: filepath.Join(ompAgentDir(), "AGENTS.md")}
	m, _ := readJSONMap(a.MCPFile)
	entry, _ := serversOf(m)[agentMCPName].(map[string]any)
	a.MCP, a.Guidance = mcpEntryState(entry), guidanceState(a.Context)
	return a
}

// claudeStatus reads Claude Code's user-scope servers from ~/.claude.json (read only: changes go
// through `claude mcp`).
func claudeStatus() AgentStatus {
	a := AgentStatus{ID: "claude", Name: "Claude Code", Installed: claudeExe() != "",
		MCPFile: filepath.Join(userHome(), ".claude.json"), Context: filepath.Join(userHome(), ".claude", "CLAUDE.md")}
	m, _ := readJSONMap(a.MCPFile)
	entry, _ := serversOf(m)[agentMCPName].(map[string]any)
	a.MCP, a.Guidance = mcpEntryState(entry), guidanceState(a.Context)
	return a
}

func agentStatuses() []AgentStatus { return []AgentStatus{ompStatus(), claudeStatus()} }

// connectAgent registers `cove mcp` with one agent and writes its guidance block; remove undoes both.
func connectAgent(a AgentStatus, remove bool, w io.Writer) error {
	switch a.ID {
	case "omp":
		m, err := readJSONMap(a.MCPFile)
		if err != nil {
			return err
		}
		servers := serversOf(m)
		want := !remove && a.MCP != "ok"
		drop := remove && a.MCP != "missing"
		if want || drop {
			if servers == nil {
				servers = map[string]any{}
				m["mcpServers"] = servers
			}
			if want {
				servers[agentMCPName] = map[string]any{"type": "stdio", "command": coveExe(), "args": []string{"mcp"}}
			} else {
				delete(servers, agentMCPName)
			}
			if b, err := os.ReadFile(a.MCPFile); err == nil {
				os.WriteFile(a.MCPFile+agentBackupSufix, b, 0o644)
			}
			b, _ := json.MarshalIndent(m, "", "  ")
			os.MkdirAll(filepath.Dir(a.MCPFile), 0o755)
			if err := os.WriteFile(a.MCPFile, append(b, '\n'), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(w, "  %s MCP server %q in %s\n", map[bool]string{true: "removed", false: "registered"}[remove], agentMCPName, a.MCPFile)
		}
	case "claude":
		exe := claudeExe()
		if exe == "" {
			return errors.New("Claude Code is not installed")
		}
		run := func(args ...string) error {
			out, err := hidden(exec.Command(exe, args...)).CombinedOutput()
			if err != nil {
				return fmt.Errorf("claude %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return nil
		}
		if a.MCP != "missing" && (remove || a.MCP == "differs") {
			if err := run("mcp", "remove", "--scope", "user", agentMCPName); err != nil {
				return err
			}
			if remove {
				fmt.Fprintf(w, "  removed MCP server %q from Claude Code (user scope)\n", agentMCPName)
			}
		}
		if !remove && a.MCP != "ok" {
			if err := run("mcp", "add", "--scope", "user", agentMCPName, "--", coveExe(), "mcp"); err != nil {
				return err
			}
			fmt.Fprintf(w, "  registered MCP server %q with Claude Code (user scope)\n", agentMCPName)
		}
	}
	changed, backup, err := writeGuidance(a.Context, remove)
	if err != nil {
		return err
	}
	if changed {
		verb, note := "guidance block in", " (new file)"
		if remove {
			verb, note = "removed the guidance block from", ""
		}
		if backup != "" {
			note = " (backup " + backup + ")"
		}
		fmt.Fprintf(w, "  %s %s%s\n", verb, a.Context, note)
	}
	return nil
}

// setupAgents connects (or with remove, disconnects) every installed agent.
func setupAgents(remove bool, w io.Writer) error {
	var failed []string
	for _, a := range agentStatuses() {
		if !a.Installed {
			fmt.Fprintf(w, "– %s: not installed, skipped\n", a.Name)
			continue
		}
		fmt.Fprintf(w, "→ %s\n", a.Name)
		if err := connectAgent(a, remove, w); err != nil {
			failed = append(failed, a.Name)
			fmt.Fprintf(w, "  ✗ %v\n", err)
			continue
		}
		if remove {
			fmt.Fprintf(w, "  ✓ disconnected\n")
		} else {
			fmt.Fprintf(w, "  ✓ connected: restart %s to load the tools\n", a.Name)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("could not update %s", strings.Join(failed, ", "))
	}
	return nil
}

// ---------------------------------------------------------------------------------- CLI

// cmdAgents: `cove agents` (status), `cove agents setup [--yes]`, `cove agents remove [--yes]`.
func cmdAgents(args []string) error {
	action := ""
	yes := false
	for _, a := range args {
		switch a {
		case "--yes", "-y":
			yes = true
		case "setup", "connect", "remove", "disconnect":
			action = a
		default:
			return fmt.Errorf("usage: cove agents [setup|remove] [--yes]")
		}
	}
	statuses := agentStatuses()
	if action == "" {
		fmt.Println()
		for _, a := range statuses {
			switch {
			case !a.Installed:
				fmt.Printf("  %s○%s %-12s %snot installed%s\n", cDim, cReset, a.Name, cDim, cReset)
			case a.Connected():
				fmt.Printf("  %s●%s %-12s connected  %s(MCP server + guidance)%s\n", cGreen, cReset, a.Name, cDim, cReset)
			default:
				fmt.Printf("  %s◐%s %-12s MCP server %s, guidance %s\n", cYellow, cReset, a.Name, a.MCP, a.Guidance)
			}
		}
		if !servesMCP(coveExe()) {
			fmt.Printf("\n  %s! %s has no `cove mcp` yet: update Cove (cove update, or build and copy the new cove.exe)%s\n", cYellow, coveExe(), cReset)
		}
		fmt.Printf("\n  %s`cove agents setup` connects them, `cove agents remove` undoes it%s\n\n", cDim, cReset)
		return nil
	}
	remove := action == "remove" || action == "disconnect"
	if !yes {
		fmt.Println()
		for _, a := range statuses {
			if !a.Installed {
				continue
			}
			verb := "register `" + coveExe() + " mcp` as MCP server \"cove\" (" + a.MCPFile + ") and add a guidance block to " + a.Context
			if remove {
				verb = "remove the \"cove\" MCP server and the guidance block from " + a.Context
			}
			fmt.Printf("  %s: %s\n", a.Name, verb)
		}
		fmt.Print("\nContinue? Files are backed up with a " + agentBackupSufix + " suffix. [y/N] ")
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(answer)), "y") {
			return nil
		}
	}
	if err := setupAgents(remove, os.Stdout); err != nil {
		return err
	}
	if !remove && !servesMCP(coveExe()) {
		fmt.Printf("%s! %s has no `cove mcp` yet: update Cove, then restart the agents%s\n", cYellow, coveExe(), cReset)
	}
	return nil
}
