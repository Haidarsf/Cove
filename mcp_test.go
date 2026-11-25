package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mcpSession runs cmdMCP over the given request lines and returns the responses by id.
func mcpSession(t *testing.T, lines ...string) map[string]map[string]any {
	t.Helper()
	var out bytes.Buffer
	cmdMCP(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out)
	got := map[string]map[string]any{}
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("not JSON on stdout: %q", l)
		}
		got[string(mustJSON(m["id"]))] = m
	}
	return got
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func toolText(t *testing.T, m map[string]any) (string, bool) {
	t.Helper()
	r, _ := m["result"].(map[string]any)
	content, _ := r["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content: %v", m)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	isErr, _ := r["isError"].(bool)
	return text, isErr
}

func TestMCPProtocol(t *testing.T) {
	home := t.TempDir()
	t.Setenv("COVE_HOME", home)
	os.MkdirAll(filepath.Join(home, "vault", "shop"), 0o755)
	os.WriteFile(filepath.Join(home, "vault", "shop", "Community_0.md"), []byte("# Community 0\r\n- **Cart** (12 connections)\r\n- checkout flow\r\n"), 0o644)
	os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"tld":"test"}`), 0o644)

	got := mcpSession(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vault_search","arguments":{"query":"cart checkout"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"vault_read","arguments":{"path":"shop/Community_0.md","limit":2}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"vault_read","arguments":{"path":"../config.json"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"resources/list"}`,
		`not json`,
	)
	if len(got) != 8 { // 7 requests with ids + the parse error; the notification gets no answer
		t.Fatalf("want 8 responses, got %d: %v", len(got), got)
	}
	init := got["1"]["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" || init["serverInfo"].(map[string]any)["name"] != "cove" {
		t.Fatalf("initialize: %v", init)
	}
	if tools := got["2"]["result"].(map[string]any)["tools"].([]any); len(tools) != 8 {
		t.Fatalf("want 8 tools, got %d", len(tools))
	}
	if text, isErr := toolText(t, got["3"]); isErr || !strings.HasPrefix(text, "shop/Community_0.md") {
		t.Fatalf("vault_search: %q", text)
	}
	if text, _ := toolText(t, got["4"]); strings.Contains(text, "\r") || !strings.Contains(text, "lines 1-2 of") || !strings.Contains(text, "**Cart**") {
		t.Fatalf("vault_read: %q", text)
	}
	if _, isErr := toolText(t, got["5"]); !isErr {
		t.Fatal("vault_read outside the vault must fail")
	}
	if text, isErr := toolText(t, got["6"]); !isErr || !strings.Contains(text, "unknown tool") {
		t.Fatalf("unknown tool: %q", text)
	}
	if e, _ := got["7"]["error"].(map[string]any); e["code"] != float64(-32601) {
		t.Fatalf("unknown method: %v", got["7"])
	}
	if e, _ := got["null"]["error"].(map[string]any); e["code"] != float64(-32700) {
		t.Fatalf("parse error: %v", got["null"])
	}
}
