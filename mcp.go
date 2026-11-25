package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// `cove mcp`: a Model Context Protocol server over stdio (newline-delimited JSON-RPC 2.0) that gives
// coding agents Cove's code graphs and vault as tools. Agents start it in their working folder, so a
// tool call without a project uses the site that folder belongs to.

const mcpMaxOutput = 40000 // characters of tool output an agent gets back

type mcpRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mcpServer holds what a session needs: where the agent runs and the output stream.
type mcpServer struct {
	out  io.Writer
	mu   sync.Mutex
	site string // site of the agent's working folder, "" when it isn't inside one
}

func cmdMCP(in io.Reader, out io.Writer) int {
	s := &mcpServer{out: out}
	if wd, err := os.Getwd(); err == nil {
		if site, ok := siteForDir(wd); ok {
			s.site = site.Name
		}
	}
	r := bufio.NewReaderSize(in, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			s.handle(line)
		}
		if err != nil {
			return 0 // stdin closed: the agent is done with us
		}
	}
}

func (s *mcpServer) send(v any) {
	b, _ := json.Marshal(v)
	s.mu.Lock()
	s.out.Write(append(b, '\n'))
	s.mu.Unlock()
}

func (s *mcpServer) reply(id json.RawMessage, result any, rpcErr *mcpError) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		msg["error"] = rpcErr
	} else {
		msg["result"] = result
	}
	s.send(msg)
}

func (s *mcpServer) handle(line []byte) {
	var req mcpRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.reply(json.RawMessage("null"), nil, &mcpError{-32700, "parse error: " + err.Error()})
		return
	}
	notification := len(req.ID) == 0 || string(req.ID) == "null"
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := p.ProtocolVersion
		if version == "" {
			version = "2025-06-18"
		}
		s.reply(req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cove", "version": appVersion},
			"instructions":    s.instructions(),
		}, nil)
	case "ping":
		s.reply(req.ID, map[string]any{}, nil)
	case "tools/list":
		s.reply(req.ID, map[string]any{"tools": mcpTools()}, nil)
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			s.reply(req.ID, nil, &mcpError{-32602, "invalid params: " + err.Error()})
			return
		}
		text, err := s.call(p.Name, p.Arguments)
		if len(text) > mcpMaxOutput {
			text = text[:mcpMaxOutput] + "\n… (output cut; narrow the question or the project)"
		}
		result := map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
		if err != nil {
			result["content"] = []map[string]any{{"type": "text", "text": err.Error()}}
			result["isError"] = true
		}
		s.reply(req.ID, result, nil)
	default:
		if !notification { // notifications (initialized, cancelled) need no answer
			s.reply(req.ID, nil, &mcpError{-32601, "method not found: " + req.Method})
		}
	}
}

func (s *mcpServer) instructions() string {
	where := "The agent's folder is not inside a Cove site, so graph tools default to the merged graph of every site."
	if s.site != "" {
		where = fmt.Sprintf("The agent works in the Cove site %q: graph tools use its graph unless `project` names another site (or \"all\" for every site).", s.site)
	}
	return "Cove code graphs (graphify): every class, function and module of a site's own code as nodes, calls/imports/inheritance as edges. " +
		"Before grepping for architecture, \"where is X used\" or \"what depends on Y\", ask the graph: graph_query for a question, graph_explain for one symbol, " +
		"graph_path between two symbols, graph_affected for the impact of a change. graph_list shows which graphs exist and whether they are stale; " +
		"graph_rebuild refreshes one after big changes. vault_search and vault_read read the community wiki pages. " + where
}

// ---------------------------------------------------------------------------------- tools

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func schema(required []string, props map[string]any) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any  { return map[string]any{"type": "integer", "description": desc} }
func flag(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }

var projectProp = str(`Cove site name (see graph_list). Omit for the site the agent works in; "all" for the merged graph of every site.`)

func mcpTools() []mcpTool {
	return []mcpTool{
		{"graph_query", "Answer a question about a site's code from its graph: the relevant symbols, files and how they connect (BFS from the question's keywords).",
			schema([]string{"question"}, map[string]any{"question": str("What to find out, e.g. \"how is a payment captured\""), "project": projectProp,
				"budget": num("Output cap in tokens (default 3000)"), "dfs": flag("Depth-first instead of breadth-first")})},
		{"graph_explain", "Explain one symbol (class, function, file): what it is, where it lives and its most important connections.",
			schema([]string{"symbol"}, map[string]any{"symbol": str("Name, id or file path of the node"), "project": projectProp,
				"all": flag("List every connection, not just the 20 most connected")})},
		{"graph_path", "Shortest path between two symbols: how code in one place reaches another.",
			schema([]string{"from", "to"}, map[string]any{"from": str("Start symbol"), "to": str("End symbol"), "project": projectProp,
				"undirected": flag("Ignore edge direction")})},
		{"graph_affected", "Impact of changing a symbol: what calls, imports or inherits from it, walking the graph backwards.",
			schema([]string{"symbol"}, map[string]any{"symbol": str("Symbol about to change"), "project": projectProp, "depth": num("How many hops back (default 2)")})},
		{"graph_list", "Every Cove site and its graph: built or not, stale (and why), size, top hubs, and which site is the default for this agent.",
			schema(nil, map[string]any{})},
		{"graph_rebuild", "Rebuild a site's graph and vault pages after code changes (takes seconds to a minute or two).",
			schema(nil, map[string]any{"project": str(`Site to rebuild; omit for the agent's site, "all" for every site`)})},
		{"vault_search", "Search the graph wiki pages (community pages and GRAPH_REPORT.md) for all of the given words; ranked, with snippets.",
			schema([]string{"query"}, map[string]any{"query": str("Words that must all appear"), "project": str("Limit to one site's pages"), "limit": num("Maximum results (default 10)")})},
		{"vault_read", "Read a vault page by its path from vault_search (paginated), or list a folder.",
			schema([]string{"path"}, map[string]any{"path": str("Path inside the vault, e.g. \"katanapi/GRAPH_REPORT.md\""),
				"offset": num("First line (0-based, default 0)"), "limit": num("Lines to return (default 200)")})},
	}
}

func argStr(a map[string]any, k string) string {
	v, _ := a[k].(string)
	return strings.TrimSpace(v)
}

func argInt(a map[string]any, k string, def int) int {
	if v, ok := a[k].(float64); ok && v > 0 {
		return int(v)
	}
	return def
}

func argBool(a map[string]any, k string) bool { v, _ := a[k].(bool); return v }

func (s *mcpServer) call(name string, a map[string]any) (string, error) {
	switch name {
	case "graph_query", "graph_explain", "graph_path", "graph_affected":
		graph, label, err := s.graphFor(argStr(a, "project"))
		if err != nil {
			return "", err
		}
		var args []string
		switch name {
		case "graph_query":
			q := argStr(a, "question")
			if q == "" {
				return "", errors.New("question is required")
			}
			args = []string{"query", q, "--budget", fmt.Sprint(argInt(a, "budget", 3000))}
			if argBool(a, "dfs") {
				args = append(args, "--dfs")
			}
		case "graph_explain":
			if argStr(a, "symbol") == "" {
				return "", errors.New("symbol is required")
			}
			args = []string{"explain", argStr(a, "symbol")}
			if argBool(a, "all") {
				args = append(args, "--all")
			}
		case "graph_path":
			if argStr(a, "from") == "" || argStr(a, "to") == "" {
				return "", errors.New("from and to are required")
			}
			args = []string{"path", argStr(a, "from"), argStr(a, "to")}
			if argBool(a, "undirected") {
				args = append(args, "--undirected")
			}
		case "graph_affected":
			if argStr(a, "symbol") == "" {
				return "", errors.New("symbol is required")
			}
			args = []string{"affected", argStr(a, "symbol"), "--depth", fmt.Sprint(argInt(a, "depth", 2))}
		}
		out, err := runGraphify(append(args, "--graph", graph)...)
		return "[" + label + "]\n" + out, err
	case "graph_list":
		return s.graphList(), nil
	case "graph_rebuild":
		return s.rebuild(argStr(a, "project"))
	case "vault_search":
		return vaultSearch(argStr(a, "query"), argStr(a, "project"), argInt(a, "limit", 10))
	case "vault_read":
		return vaultRead(argStr(a, "path"), argInt(a, "offset", 0), argInt(a, "limit", 200))
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// graphFor resolves a project argument to a graph file: a site, "all" (merged graph), or the agent's site.
func (s *mcpServer) graphFor(project string) (graph, label string, err error) {
	if graphifyVersion() == "" {
		return "", "", errors.New("graphify is not installed: the user can run `cove install graphify`")
	}
	if project == "" {
		project = s.site
	}
	if project == "" || strings.EqualFold(project, "all") {
		if !fileExists(mergedGraphPath()) {
			return "", "", errors.New("no graphs yet: call graph_rebuild with project \"all\", or the user runs `cove graph --all`")
		}
		return mergedGraphPath(), "all sites (merged graph)", nil
	}
	site, ok := findSite(project)
	if !ok {
		return "", "", fmt.Errorf("no Cove site called %q (graph_list shows them)", project)
	}
	if !fileExists(graphFile(site.Name)) {
		return "", "", fmt.Errorf("site %q has no graph yet: call graph_rebuild with project %q", site.Name, site.Name)
	}
	label = "site " + site.Name
	if st := graphStatus(site); st.Stale {
		label += " · graph is stale (" + st.Reason + "): graph_rebuild refreshes it"
	}
	return graphFile(site.Name), label, nil
}

// runGraphify runs a read-only graphify command and returns its output. Exit 3 (ambiguous name, the
// candidates are listed) and 4 (no match) are answers, not failures.
func runGraphify(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := hidden(exec.CommandContext(ctx, graphifyExe(), args...))
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8")
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n"))
	var exit *exec.ExitError
	if errors.As(err, &exit) && (exit.ExitCode() == 3 || exit.ExitCode() == 4) {
		return text, nil
	}
	if err != nil {
		return "", fmt.Errorf("graphify %s: %v\n%s", args[0], err, tailLines(text, 15))
	}
	return text, nil
}

func (s *mcpServer) graphList() string {
	var b strings.Builder
	if graphifyVersion() == "" {
		b.WriteString("graphify is not installed (the user can run `cove install graphify`).\n")
	}
	if s.site != "" {
		fmt.Fprintf(&b, "Default project for this agent: %s\n\n", s.site)
	} else {
		b.WriteString("Default project for this agent: all (merged graph)\n\n")
	}
	for _, site := range listSites() {
		st := graphStatus(site)
		switch {
		case !st.Built:
			fmt.Fprintf(&b, "%s (%s): no graph\n", site.Name, site.Framework)
		default:
			state := "current"
			if st.Stale {
				state = "stale: " + st.Reason
			}
			var hubs []string
			for _, h := range st.Meta.Hubs {
				hubs = append(hubs, h.Label)
			}
			fmt.Fprintf(&b, "%s (%s): %d nodes, %d edges, %d communities, built %s, %s", site.Name, site.Framework,
				st.Meta.Nodes, st.Meta.Edges, st.Meta.Communities, st.Meta.Built.Local().Format("2006-01-02 15:04"), state)
			if len(hubs) > 0 {
				fmt.Fprintf(&b, "; hubs: %s", strings.Join(hubs, ", "))
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func (s *mcpServer) rebuild(project string) (string, error) {
	if project == "" {
		project = s.site
	}
	var sites []Site
	switch {
	case project == "":
		return "", errors.New("the agent is not inside a Cove site: pass project (a site name or \"all\")")
	case strings.EqualFold(project, "all"):
		sites = listSites()
	default:
		site, ok := findSite(project)
		if !ok {
			return "", fmt.Errorf("no Cove site called %q", project)
		}
		sites = []Site{site}
	}
	var log strings.Builder
	err := buildGraphs(sites, &log)
	return log.String(), err
}

// ---------------------------------------------------------------------------------- vault

func vaultSearch(query, project string, limit int) (string, error) {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return "", errors.New("query is required")
	}
	root := vaultDir()
	if project != "" {
		site, ok := findSite(project)
		if !ok {
			return "", fmt.Errorf("no Cove site called %q", project)
		}
		root = filepath.Join(root, site.Name)
	}
	type hit struct {
		rel     string
		score   int
		snippet string
	}
	var hits []hit
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".md") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		text := strings.ToLower(string(b))
		score := 0
		for _, t := range terms {
			n := strings.Count(text, t)
			if n == 0 {
				return nil
			}
			score += n
		}
		snippet := ""
		for _, line := range strings.Split(string(b), "\n") {
			if strings.Contains(strings.ToLower(line), terms[0]) {
				snippet = strings.TrimSpace(line) // also drops a CRLF file's \r
				if len(snippet) > 200 {
					snippet = snippet[:200] + "…"
				}
				break
			}
		}
		rel, _ := filepath.Rel(vaultDir(), p)
		hits = append(hits, hit{filepath.ToSlash(rel), score, snippet})
		return nil
	})
	if len(hits) == 0 {
		return "No vault page contains all of: " + strings.Join(terms, ", "), nil
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%s (%d matches)\n  %s\n", h.rel, h.score, h.snippet)
	}
	return b.String(), nil
}

// vaultRead returns lines [offset, offset+limit) of a vault page, or a folder's entries. Paths that
// leave the vault are refused.
func vaultRead(rel string, offset, limit int) (string, error) {
	if rel == "" {
		rel = "."
	}
	p := filepath.Join(vaultDir(), filepath.FromSlash(rel))
	if r, err := filepath.Rel(vaultDir(), p); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", errors.New("path must stay inside the vault")
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("no vault page %q (vault_search finds pages)", rel)
	}
	if fi.IsDir() {
		entries, _ := os.ReadDir(p)
		var b strings.Builder
		for _, e := range entries {
			if e.IsDir() {
				b.WriteString(e.Name() + "/\n")
			} else {
				b.WriteString(e.Name() + "\n")
			}
		}
		return b.String(), nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	if offset >= len(lines) {
		return fmt.Sprintf("(%s has %d lines)", rel, len(lines)), nil
	}
	end := min(offset+limit, len(lines))
	head := fmt.Sprintf("%s · lines %d-%d of %d\n", rel, offset+1, end, len(lines))
	if end < len(lines) {
		head = fmt.Sprintf("%s · lines %d-%d of %d (more with offset %d)\n", rel, offset+1, end, len(lines), end)
	}
	return head + strings.Join(lines[offset:end], "\n"), nil
}
