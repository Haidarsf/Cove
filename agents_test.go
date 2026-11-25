package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentBlock(t *testing.T) {
	block := agentGuidance()
	user := "# My rules\n- be brief\n"
	once := upsertAgentBlock(user, block)
	if once != user+"\n"+block+"\n" {
		t.Fatalf("added after the user's text: %q", once)
	}
	if upsertAgentBlock(once, block) != once {
		t.Fatal("adding twice changed the file")
	}
	older := strings.Replace(once, "## Cove code graphs", "## Old heading", 1)
	if got := upsertAgentBlock(older+"# after\n", block); got != user+"\n"+block+"\n# after\n" {
		t.Fatalf("stale block replaced in place: %q", got)
	}
	if got := removeAgentBlock(once); got != user {
		t.Fatalf("removed again: %q", got)
	}
	if got := removeAgentBlock(upsertAgentBlock("", block)); got != "" {
		t.Fatalf("a file holding only the block ends up empty: %q", got)
	}
}

func TestOmpConnect(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("COVE_HOME", filepath.Join(home, ".cove"))
	agent := filepath.Join(home, ".omp", "agent")
	write(t, filepath.Join(agent, "mcp.json"), `{"mcpServers":{"other":{"command":"x.exe","args":[]}}}`)
	write(t, filepath.Join(agent, "AGENTS.md"), "# Mine\n")

	a := ompStatus()
	if !a.Installed || a.MCP != "missing" || a.Guidance != "missing" {
		t.Fatalf("before: %+v", a)
	}
	if err := connectAgent(a, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if a = ompStatus(); !a.Connected() {
		t.Fatalf("after setup: %+v", a)
	}
	m, _ := readJSONMap(a.MCPFile)
	if _, ok := serversOf(m)["other"]; !ok {
		t.Fatal("the user's other MCP server was dropped")
	}
	if !fileExists(a.MCPFile+agentBackupSufix) || !fileExists(a.Context+agentBackupSufix) {
		t.Fatal("no backups")
	}
	if _, backup, _ := writeGuidance(filepath.Join(home, "new", "CLAUDE.md"), false); backup != "" {
		t.Fatalf("a file that did not exist has no backup, got %q", backup)
	}
	if err := connectAgent(a, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	a = ompStatus()
	b, _ := os.ReadFile(a.Context)
	m, _ = readJSONMap(a.MCPFile)
	if a.MCP != "missing" || a.Guidance != "missing" || string(b) != "# Mine\n" || len(serversOf(m)) != 1 {
		t.Fatalf("after remove: %+v, AGENTS.md %q, servers %v", a, b, serversOf(m))
	}
}
