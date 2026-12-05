package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Dashboard side of code graphs: graph status, streamed rebuilds and the Obsidian vault.

// graphStatusCache keeps each site's staleness for a short while: working it out walks the site's
// files, and the Sites and Graphs views both ask.
var graphStatusCache = struct {
	sync.Mutex
	at  map[string]time.Time
	val map[string]GraphStatus
}{at: map[string]time.Time{}, val: map[string]GraphStatus{}}

func cachedGraphStatus(s Site) GraphStatus {
	graphStatusCache.Lock()
	if t, ok := graphStatusCache.at[s.Name]; ok && time.Since(t) < 20*time.Second {
		st := graphStatusCache.val[s.Name]
		graphStatusCache.Unlock()
		return st
	}
	graphStatusCache.Unlock()
	st := graphStatus(s)
	graphStatusCache.Lock()
	graphStatusCache.at[s.Name], graphStatusCache.val[s.Name] = time.Now(), st
	graphStatusCache.Unlock()
	return st
}

func forgetGraphStatus() {
	graphStatusCache.Lock()
	graphStatusCache.at = map[string]time.Time{}
	graphStatusCache.Unlock()
}

// GET /api/graphs: graphify, the Obsidian vault and every site's graph status.
func apiGraphs(w http.ResponseWriter, r *http.Request) {
	sites := listSites()
	list := make([]GraphStatus, len(sites))
	var wg sync.WaitGroup
	for i, s := range sites {
		wg.Add(1)
		go func() { defer wg.Done(); list[i] = cachedGraphStatus(s) }()
	}
	wg.Wait()
	reply(w, map[string]any{
		"graphify":   graphifyVersion(),
		"pin":        graphifyPin,
		"vault":      vaultDir(),
		"graphs":     graphsDir(),
		"obsidian":   obsidianInstalled(),
		"registered": vaultRegistered(),
		"sites":      list,
	}, nil)
}

var graphBuildMu sync.Mutex

// buildProgress is the graph build running in this process, so the dashboard can show it to any
// page that opens while it runs, not only the one that started it.
var buildProgress = &graphProgress{}

type graphProgress struct {
	sync.Mutex
	running bool
	sites   []string
	index   int
	started time.Time
}

func (p *graphProgress) begin(sites []string) {
	p.Lock()
	p.running, p.sites, p.index, p.started = true, sites, 0, time.Now()
	p.Unlock()
}
func (p *graphProgress) at(i int) { p.Lock(); p.index = i; p.Unlock() }
func (p *graphProgress) end()     { p.Lock(); p.running = false; p.Unlock() }

// GET /api/graphs/build: the build in progress, if any. "external" is a build another process
// (the CLI or an agent's `cove mcp`) holds the lock for; its steps aren't known here.
func apiGraphBuildStatus(w http.ResponseWriter, r *http.Request) {
	p := buildProgress
	p.Lock()
	st := map[string]any{"running": p.running}
	if p.running {
		st["sites"], st["index"], st["started"] = p.sites, p.index, p.started
	}
	p.Unlock()
	if !p.running {
		if fi, err := os.Stat(filepath.Join(dir("graphs"), ".lock")); err == nil && time.Since(fi.ModTime()) < 3*time.Hour {
			st["running"], st["external"], st["started"] = true, true, fi.ModTime()
		}
	}
	reply(w, st, nil)
}

// POST /api/graphs/build {"names": [...]} or {"all": true}: streams the build log as text.
func apiGraphBuild(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Names []string
		All   bool
	}
	json.NewDecoder(r.Body).Decode(&body)
	var sites []Site
	if body.All {
		sites = listSites()
	} else {
		for _, n := range body.Names {
			s, ok := findSite(n)
			if !ok {
				http.Error(w, fmt.Sprintf("no site called %q", n), 404)
				return
			}
			sites = append(sites, s)
		}
	}
	if len(sites) == 0 {
		http.Error(w, "no sites to graph", 400)
		return
	}
	if !graphBuildMu.TryLock() {
		http.Error(w, "a graph build is already running", 409)
		return
	}
	defer graphBuildMu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	fw := &flushWriter{w: w}
	err := buildGraphs(sites, fw)
	forgetGraphStatus()
	if err != nil {
		fmt.Fprintf(fw, "✗ %v\n", err)
		return
	}
	fmt.Fprintln(fw, "done")
}

// POST /api/graphs/obsidian {"site": "..."}: registers Cove's vault with Obsidian when needed and opens
// it at the site's pages (or the vault index).
func apiGraphObsidian(w http.ResponseWriter, r *http.Request) {
	var body struct{ Site string }
	json.NewDecoder(r.Body).Decode(&body)
	reply(w, map[string]bool{"ok": true}, openVault(body.Site))
}

// ---------------------------------------------------------------------------------- Obsidian

func obsidianConfigPath() string {
	return filepath.Join(os.Getenv("APPDATA"), "obsidian", "obsidian.json")
}

// obsidianInstalled: Obsidian's per-user install, or its obsidian:// handler.
func obsidianInstalled() bool {
	if fileExists(filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Obsidian", "Obsidian.exe")) {
		return true
	}
	out, err := hidden(exec.Command("reg", "query", `HKCU\Software\Classes\obsidian`)).Output()
	return err == nil && len(out) > 0
}

func obsidianRunning() bool {
	out, _ := hidden(exec.Command("tasklist", "/FI", "IMAGENAME eq Obsidian.exe", "/NH")).Output()
	return strings.Contains(strings.ToLower(string(out)), "obsidian.exe")
}

// readObsidianConfig returns obsidian.json as a generic map, so keys Cove doesn't know survive a rewrite.
func readObsidianConfig() (map[string]any, error) {
	cfg := map[string]any{}
	b, err := os.ReadFile(obsidianConfigPath())
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(string(b), "\xef\xbb\xbf")), &cfg); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", obsidianConfigPath(), err)
	}
	return cfg, nil
}

func vaultEntries(cfg map[string]any) map[string]any {
	v, _ := cfg["vaults"].(map[string]any)
	if v == nil {
		v = map[string]any{}
		cfg["vaults"] = v
	}
	return v
}

// vaultID is the key of Cove's vault in obsidian.json, "" when it isn't registered.
func vaultID(cfg map[string]any) string {
	for id, e := range vaultEntries(cfg) {
		if m, ok := e.(map[string]any); ok {
			if p, _ := m["path"].(string); strings.EqualFold(filepath.Clean(p), filepath.Clean(vaultDir())) {
				return id
			}
		}
	}
	return ""
}

func vaultRegistered() bool {
	cfg, err := readObsidianConfig()
	return err == nil && vaultID(cfg) != ""
}

// writeObsidianConfig backs obsidian.json up and rewrites it (UTF-8 without a BOM, as Obsidian writes it).
func writeObsidianConfig(cfg map[string]any) error {
	p := obsidianConfigPath()
	if b, err := os.ReadFile(p); err == nil {
		os.WriteFile(p+".bak-cove", b, 0o644)
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	os.MkdirAll(filepath.Dir(p), 0o755)
	return os.WriteFile(p, b, 0o644)
}

// registerVault adds Cove's vault to Obsidian's vault list. Obsidian rewrites that file while it runs,
// so a running Obsidian must be closed first.
func registerVault() error {
	cfg, err := readObsidianConfig()
	if err != nil {
		return err
	}
	if vaultID(cfg) != "" {
		return nil
	}
	if obsidianRunning() {
		return fmt.Errorf("close Obsidian once so Cove can add its vault, then try again")
	}
	id := make([]byte, 8)
	rand.Read(id)
	vaultEntries(cfg)[hex.EncodeToString(id)] = map[string]any{"path": vaultDir(), "ts": time.Now().UnixMilli()}
	return writeObsidianConfig(cfg)
}

// unregisterVault drops Cove's vault from Obsidian's list (uninstall). A no-op when it isn't there.
func unregisterVault() error {
	cfg, err := readObsidianConfig()
	if err != nil {
		return err
	}
	id := vaultID(cfg)
	if id == "" {
		return nil
	}
	if obsidianRunning() {
		return fmt.Errorf("Obsidian is running: Cove's vault stays in its list until you remove it there")
	}
	delete(vaultEntries(cfg), id)
	return writeObsidianConfig(cfg)
}

// openVault opens Cove's vault in Obsidian at a site's pages (or the index), registering it first.
func openVault(site string) error {
	if !obsidianInstalled() {
		return fmt.Errorf("Obsidian is not installed: get it from obsidian.md or run `winget install Obsidian.Obsidian`")
	}
	if !fileExists(filepath.Join(vaultDir(), "index.md")) {
		return fmt.Errorf("the vault is empty: build a graph first")
	}
	if err := registerVault(); err != nil {
		return err
	}
	target := filepath.Join(vaultDir(), "index.md")
	if site != "" {
		for _, page := range []string{"index.md", "GRAPH_REPORT.md"} {
			if p := filepath.Join(vaultDir(), site, page); fileExists(p) {
				target = p
				break
			}
		}
	}
	openURL("obsidian://open?path=" + url.QueryEscape(target))
	return nil
}
