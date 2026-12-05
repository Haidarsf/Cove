package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Code knowledge graphs: graphify (a Python tool) maps a site's code into nodes and edges, and an
// Obsidian vault of Markdown pages is published from each graph. Cove runs graphify from its own
// standalone Python, so nothing depends on a system Python or PATH.

// graphifyPin is the graphify release Cove installs ("graphifyy" on PyPI); bump it deliberately.
const graphifyPin = "0.9.95"

// graphPython is the Python line the standalone interpreter is taken from.
const graphPython = "3.12"

func pythonDir() string   { return filepath.Join(Home(), "python") }
func pythonExe() string   { return filepath.Join(pythonDir(), "python.exe") }
func graphifyExe() string { return filepath.Join(pythonDir(), "Scripts", "graphify.exe") }

// graphifyVersion is the installed graphify release, "" when graphify is not installed.
func graphifyVersion() string {
	if !fileExists(graphifyExe()) {
		return ""
	}
	b, _ := os.ReadFile(filepath.Join(pythonDir(), "GRAPHIFY_VERSION"))
	return strings.TrimSpace(string(b))
}

// installGraphify puts a standalone CPython (astral-sh/python-build-standalone, SHA-256 verified)
// into python\ and pip-installs the pinned graphify into it. Re-running upgrades graphify to the pin.
func installGraphify(w io.Writer) error {
	if !fileExists(pythonExe()) {
		tag, url, sha, err := githubAsset("astral-sh/python-build-standalone", func(n string) bool {
			return strings.HasPrefix(n, "cpython-"+graphPython+".") && strings.HasSuffix(n, "-x86_64-pc-windows-msvc-install_only.tar.gz")
		})
		if err != nil {
			return fmt.Errorf("standalone Python: %w", err)
		}
		fmt.Fprintf(w, "→ Python %s (python-build-standalone %s)\n", graphPython, tag)
		archive, err := download(url, sha, w)
		if err != nil {
			return err
		}
		defer os.Remove(archive)
		os.RemoveAll(pythonDir())
		if err := untarGz(archive, pythonDir()); err != nil {
			os.RemoveAll(pythonDir())
			return fmt.Errorf("unpack Python: %w", err)
		}
	}
	fmt.Fprintf(w, "→ graphify %s\n", graphifyPin)
	pip := hidden(exec.Command(pythonExe(), "-m", "pip", "install", "--disable-pip-version-check", "--no-warn-script-location", "graphifyy=="+graphifyPin))
	pip.Stdout, pip.Stderr = w, w
	if err := pip.Run(); err != nil {
		return fmt.Errorf("pip install graphifyy==%s: %w", graphifyPin, err)
	}
	if !fileExists(graphifyExe()) {
		return fmt.Errorf("graphify installed but %s is missing", graphifyExe())
	}
	os.WriteFile(filepath.Join(pythonDir(), "GRAPHIFY_VERSION"), []byte(graphifyPin), 0o644)
	fmt.Fprintf(w, "✓ graphify %s installed — run `cove graph <site>` or `cove graph --all`\n", graphifyPin)
	return nil
}

// untarGz extracts a .tar.gz into dst, dropping the archive's single top folder (python/).
// Entries that would land outside dst are refused.
func untarGz(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	root, _ := filepath.Abs(dst)
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(h.Name)
		if i := strings.IndexRune(name, filepath.Separator); i >= 0 {
			name = name[i+1:]
		} else {
			continue // the top folder itself
		}
		if name == "" {
			continue
		}
		target := filepath.Join(root, name)
		if !strings.HasPrefix(target, root+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q escapes the target folder", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return err
			}
		}
	}
}

// ---------------------------------------------------------------------------------- building

func graphsDir() string           { return filepath.Join(Home(), "graphs") }
func graphDir(site string) string { return filepath.Join(graphsDir(), site) }
func vaultDir() string            { return filepath.Join(Home(), "vault") }
func mergedGraphPath() string     { return filepath.Join(graphsDir(), "merged-graph.json") }

// graphFile is graphify's output for a site (extract --out <graphDir> writes <graphDir>/graphify-out/).
func graphFile(site string) string {
	return filepath.Join(graphDir(site), "graphify-out", "graph.json")
}

// GraphMeta is what Cove records next to a site's graph (graphs\<site>\cove-graph.json).
type GraphMeta struct {
	Site        string     `json:"site"`
	Path        string     `json:"path"`
	Framework   string     `json:"framework"`
	Built       time.Time  `json:"built"`
	Commit      string     `json:"commit,omitempty"` // git HEAD the graph was built from
	Nodes       int        `json:"nodes"`
	Edges       int        `json:"edges"`
	Communities int        `json:"communities"`
	Graphify    string     `json:"graphify"`
	Excludes    []string   `json:"excludes"`
	Hubs        []GraphHub `json:"hubs,omitempty"` // most-connected symbols, busiest first
}

// GraphHub is one of a graph's most-connected symbols.
type GraphHub struct {
	Label  string `json:"label"`
	File   string `json:"file"`
	Degree int    `json:"degree"`
}

func metaPath(site string) string { return filepath.Join(graphDir(site), "cove-graph.json") }

func readGraphMeta(site string) (GraphMeta, bool) {
	var m GraphMeta
	b, err := os.ReadFile(metaPath(site))
	if err != nil || json.Unmarshal(b, &m) != nil || !fileExists(graphFile(site)) {
		return GraphMeta{}, false
	}
	return m, true
}

// commonExcludes is left out of every graph: dependencies, build output and generated or minified files.
var commonExcludes = []string{
	"node_modules/", "vendor/", "dist/", "build/", ".next/", ".nuxt/", ".output/", ".angular/",
	".cache/", "coverage/", "tmp/", "graphify-out/",
	"*.min.js", "*.min.css", "*.map", "*.d.ts", "*.lock", "package-lock.json",
}

// frameworkExcludes holds what each framework generates or ships that is not the site's own code.
var frameworkExcludes = map[string][]string{
	"Laravel": {"/storage/", "/bootstrap/cache/", "/public/build/", "/public/vendor/", "/public/hot"},
	"Symfony": {"/var/", "/public/bundles/"},
	"Craft":   {"/storage/", "/web/cpresources/"},
	"WordPress": {
		// Core, uploads and caches; the bundled default plugin and themes. wordpress.org plugins are
		// added per site by wpDirectoryPlugins.
		"/wp-admin/", "/wp-includes/", "/wp-*.php", "/xmlrpc.php", "/license.txt", "/readme.html",
		"/wp-content/uploads/", "/wp-content/cache/", "/wp-content/upgrade/", "/wp-content/languages/",
		"/wp-content/plugins/akismet/", "/wp-content/plugins/hello.php", "/wp-content/themes/twenty*/",
	},
}

// graphExcludes is the full exclude list for a site: common, its framework's (plus a WordPress site's
// wordpress.org plugins), then config.json's graph_exclude, last so a "!pattern" there re-includes.
func graphExcludes(s Site) []string {
	ex := append([]string{}, commonExcludes...)
	ex = append(ex, frameworkExcludes[s.Framework]...)
	if s.Framework == "WordPress" {
		ex = append(ex, wpDirectoryPlugins(s.Path)...)
	}
	ex = append(ex, bundledScripts(s.Path)...)
	return append(ex, getConfig().GraphExclude[s.Name]...)
}

// bundledScripts excludes built or vendored JavaScript that sits among a site's own files (Filament's
// published assets, Mix/webpack output, a theme's compiled bundle): files of 50 KB or more whose lines
// average over 300 characters. Hand-written scripts never look like that.
func bundledScripts(site string) []string {
	skip := map[string]bool{".git": true, "node_modules": true, "vendor": true, "storage": true, "wp-admin": true,
		"wp-includes": true, "uploads": true, "cache": true, "dist": true, "build": true}
	var out []string
	filepath.WalkDir(site, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != site && skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		if ext != ".js" && ext != ".mjs" && ext != ".cjs" {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() < 50<<10 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if lines := strings.Count(string(b), "\n") + 1; len(b)/lines > 300 {
			rel, _ := filepath.Rel(site, p)
			out = append(out, "/"+filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// wpDirectoryPlugins excludes the plugins published on wordpress.org: their readme.txt carries a
// "Stable tag:" header, which hand-written plugins don't. Themes are never excluded this way, since
// custom themes built from starter themes often keep that header.
func wpDirectoryPlugins(site string) []string {
	var out []string
	root := filepath.Join(site, "wp-content", "plugins")
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(root, e.Name()))
		for _, f := range files {
			if !strings.EqualFold(f.Name(), "readme.txt") {
				continue
			}
			b, _ := os.ReadFile(filepath.Join(root, e.Name(), f.Name()))
			if strings.Contains(strings.ToLower(string(b[:min(len(b), 4096)])), "stable tag:") {
				out = append(out, "/wp-content/plugins/"+e.Name()+"/")
			}
		}
	}
	return out
}

// gitHead is the commit checked out in dir, "" outside a git repository.
func gitHead(dir string) string {
	out, err := hidden(exec.Command("git", "-C", dir, "rev-parse", "HEAD")).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// newestChange is the latest modification time under dir, skipping dependency, VCS and build
// folders by name. Cheap enough for a staleness check; not an exact replay of the excludes.
func newestChange(dir string) time.Time {
	skip := map[string]bool{".git": true, ".svn": true, "node_modules": true, "vendor": true, "storage": true,
		"dist": true, "build": true, ".next": true, ".nuxt": true, ".cache": true, "uploads": true, "cache": true,
		"wp-admin": true, "wp-includes": true, "var": true}
	var newest time.Time
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest
}

// GraphStatus is one site's graph as `cove graphs` and the dashboard show it.
type GraphStatus struct {
	Site      string    `json:"site"`
	Framework string    `json:"framework"`
	Built     bool      `json:"built"`
	Stale     bool      `json:"stale"`
	Reason    string    `json:"reason,omitempty"` // why it is stale
	Meta      GraphMeta `json:"meta"`
}

func graphStatus(s Site) GraphStatus {
	st := GraphStatus{Site: s.Name, Framework: s.Framework}
	m, ok := readGraphMeta(s.Name)
	if !ok {
		return st
	}
	st.Built, st.Meta = true, m
	switch head := gitHead(s.Path); {
	case m.Commit != "" && head != "" && head != m.Commit:
		st.Stale, st.Reason = true, "new commits since the build"
	case m.Graphify != graphifyVersion():
		st.Stale, st.Reason = true, "built with graphify "+m.Graphify
	case strings.Join(m.Excludes, "\n") != strings.Join(graphExcludes(s), "\n"):
		st.Stale, st.Reason = true, "exclude rules changed"
	case newestChange(s.Path).After(m.Built):
		st.Stale, st.Reason = true, "files changed since the build"
	}
	return st
}

// graphLock keeps two builds (CLI and dashboard) from writing the same graphs at once.
func graphLock() (func(), error) {
	p := filepath.Join(dir("graphs"), ".lock")
	if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > 3*time.Hour {
		os.Remove(p) // left behind by a build that was killed
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("another graph build is running (%s)", p)
	}
	fmt.Fprint(f, os.Getpid())
	f.Close()
	return func() { os.Remove(p) }, nil
}

// graphify runs the installed graphify with args in cwd, streaming its output to w.
func graphify(w io.Writer, cwd string, args ...string) error {
	cmd := hidden(exec.Command(graphifyExe(), args...))
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "GRAPHIFY_MAX_GRAPH_BYTES=4GB", "PYTHONIOENCODING=utf-8")
	cmd.Stdout, cmd.Stderr = w, w
	return cmd.Run()
}

// errEmptyGraph means graphify found no code to index in the site (after the excludes).
var errEmptyGraph = fmt.Errorf("no code to graph")

// buildGraph graphs one site: extract (code only, local AST, no API key) with Cove's excludes,
// cluster into communities, export the wiki pages and publish them to the vault. Nothing is
// written into the site's folder.
func buildGraph(s Site, w io.Writer) (GraphMeta, error) {
	if graphifyVersion() == "" {
		return GraphMeta{}, fmt.Errorf("graphify is not installed: run `cove install graphify`")
	}
	gdir := graphDir(s.Name)
	out := filepath.Join(gdir, "graphify-out")
	os.MkdirAll(gdir, 0o755)
	excludes := graphExcludes(s)
	args := []string{"extract", s.Path, "--code-only", "--force", "--out", gdir}
	for _, e := range excludes {
		args = append(args, "--exclude", e)
	}
	var log strings.Builder
	if err := graphify(io.MultiWriter(w, &log), gdir, args...); err != nil {
		if strings.Contains(log.String(), "graph is empty") || strings.Contains(log.String(), "No supported files") {
			os.RemoveAll(gdir)
			os.RemoveAll(filepath.Join(vaultDir(), s.Name))
			return GraphMeta{}, errEmptyGraph
		}
		return GraphMeta{}, fmt.Errorf("graphify extract: %w\n%s", err, tailLines(log.String(), 8))
	}
	if err := graphify(w, gdir, "cluster-only", gdir, "--no-label", "--no-viz"); err != nil {
		return GraphMeta{}, fmt.Errorf("graphify cluster-only: %w", err)
	}
	os.RemoveAll(filepath.Join(out, "wiki"))
	if err := graphify(w, gdir, "export", "wiki", "--graph", filepath.Join(out, "graph.json")); err != nil {
		return GraphMeta{}, fmt.Errorf("graphify export wiki: %w", err)
	}
	if err := publishVault(s.Name, out); err != nil {
		return GraphMeta{}, fmt.Errorf("vault: %w", err)
	}
	nodes, edges, communities, hubs, err := graphStats(filepath.Join(out, "graph.json"))
	if err != nil {
		return GraphMeta{}, err
	}
	m := GraphMeta{Site: s.Name, Path: s.Path, Framework: s.Framework, Built: time.Now().UTC(), Commit: gitHead(s.Path),
		Nodes: nodes, Edges: edges, Communities: communities, Graphify: graphifyVersion(), Excludes: excludes, Hubs: hubs}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(metaPath(s.Name), b, 0o644); err != nil {
		return GraphMeta{}, err
	}
	return m, nil
}

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// graphStats counts nodes, edges and distinct communities in a graph.json and picks its five
// most-connected symbols (file-level nodes are left out of the hubs: they connect to everything).
func graphStats(path string) (nodes, edges, communities int, hubs []GraphHub, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	type edge struct {
		Source string `json:"source"`
		Target string `json:"target"`
	}
	var g struct {
		Nodes []struct {
			ID        string `json:"id"`
			Label     string `json:"label"`
			File      string `json:"source_file"`
			Community any    `json:"community"`
		} `json:"nodes"`
		Links []edge `json:"links"`
		Edges []edge `json:"edges"`
	}
	if err := json.Unmarshal(b, &g); err != nil {
		return 0, 0, 0, nil, fmt.Errorf("read %s: %w", path, err)
	}
	all := append(g.Links, g.Edges...)
	degree := map[string]int{}
	for _, e := range all {
		degree[e.Source]++
		degree[e.Target]++
	}
	seen := map[string]bool{}
	for _, n := range g.Nodes {
		if n.Community != nil {
			seen[fmt.Sprint(n.Community)] = true
		}
		if n.Label == "" || n.Label == filepath.Base(filepath.FromSlash(n.File)) || filepath.Ext(n.Label) != "" && !strings.Contains(n.Label, "(") {
			continue
		}
		hubs = append(hubs, GraphHub{Label: n.Label, File: filepath.ToSlash(n.File), Degree: degree[n.ID]})
	}
	sort.SliceStable(hubs, func(i, j int) bool { return hubs[i].Degree > hubs[j].Degree })
	if len(hubs) > 5 {
		hubs = hubs[:5]
	}
	return len(g.Nodes), len(all), len(seen), hubs, nil
}

// publishVault copies a graph's wiki pages and report into vault\<site>\ (regenerated each build).
func publishVault(site, out string) error {
	dst := filepath.Join(vaultDir(), site)
	os.RemoveAll(dst)
	if err := copyTree(filepath.Join(out, "wiki"), dst); err != nil {
		return err
	}
	if b, err := os.ReadFile(filepath.Join(out, "GRAPH_REPORT.md")); err == nil {
		return os.WriteFile(filepath.Join(dst, "GRAPH_REPORT.md"), b, 0o644)
	}
	return nil
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}

// refreshIndex rewrites the merged graph (every site's graph in one, for cross-site questions) and
// the vault's index page, and drops graphs of sites that no longer exist.
func refreshIndex(w io.Writer) error {
	sites := map[string]bool{}
	for _, s := range listSites() {
		sites[s.Name] = true
	}
	entries, _ := os.ReadDir(graphsDir())
	var built []GraphMeta
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if !sites[e.Name()] {
			os.RemoveAll(graphDir(e.Name()))
			os.RemoveAll(filepath.Join(vaultDir(), e.Name()))
			fmt.Fprintf(w, "  removed the graph of %s (no longer a site)\n", e.Name())
			continue
		}
		if m, ok := readGraphMeta(e.Name()); ok {
			built = append(built, m)
		}
	}
	sort.Slice(built, func(i, j int) bool { return built[i].Nodes > built[j].Nodes })

	var files []string
	for _, m := range built {
		files = append(files, graphFile(m.Site))
	}
	os.Remove(mergedGraphPath())
	switch len(files) {
	case 0:
	case 1:
		b, err := os.ReadFile(files[0])
		if err != nil {
			return err
		}
		os.WriteFile(mergedGraphPath(), b, 0o644)
	default:
		if err := graphify(io.Discard, graphsDir(), append(append([]string{"merge-graphs"}, files...), "--out", mergedGraphPath())...); err != nil {
			return fmt.Errorf("graphify merge-graphs: %w", err)
		}
	}

	var b strings.Builder
	b.WriteString("# Cove sites\n\nCode graphs built by `cove graph` with graphify. Each folder holds the community wiki and `GRAPH_REPORT.md` (hubs, surprising links).\n\n")
	b.WriteString("| Site | Framework | Nodes | Edges | Communities | Built |\n|---|---|---|---|---|---|\n")
	for _, m := range built {
		fmt.Fprintf(&b, "| [[%s/index\\|%s]] | %s | %d | %d | %d | %s |\n", m.Site, m.Site, m.Framework, m.Nodes, m.Edges, m.Communities, m.Built.Local().Format("2006-01-02 15:04"))
	}
	os.MkdirAll(vaultDir(), 0o755)
	return os.WriteFile(filepath.Join(vaultDir(), "index.md"), []byte(b.String()), 0o644)
}

// buildGraphs builds the given sites, then refreshes the merged graph and vault index.
func buildGraphs(sites []Site, w io.Writer) error {
	unlock, err := graphLock()
	if err != nil {
		return err
	}
	defer unlock()
	names := make([]string, len(sites))
	for i, s := range sites {
		names[i] = s.Name
	}
	buildProgress.begin(names)
	defer buildProgress.end()
	failed := 0
	for i, s := range sites {
		buildProgress.at(i)
		fmt.Fprintf(w, "→ [%d/%d] %s (%s)\n", i+1, len(sites), s.Name, s.Framework)
		start := time.Now()
		m, err := buildGraph(s, io.Discard)
		switch {
		case err == errEmptyGraph:
			fmt.Fprintf(w, "  – %s: no code to graph, skipped\n", s.Name)
		case err != nil:
			failed++
			fmt.Fprintf(w, "  ✗ %s: %v\n", s.Name, err)
		default:
			fmt.Fprintf(w, "  ✓ %s: %d nodes, %d edges, %d communities (%s)\n", s.Name, m.Nodes, m.Edges, m.Communities, time.Since(start).Round(time.Second))
		}
	}
	if err := refreshIndex(w); err != nil {
		return err
	}
	fmt.Fprintf(w, "✓ graphs in %s, Obsidian vault in %s\n", graphsDir(), vaultDir())
	if failed > 0 {
		return fmt.Errorf("%d of %d graphs failed", failed, len(sites))
	}
	return nil
}

// ---------------------------------------------------------------------------------- CLI

// cmdGraph: `cove graph` (the site you are in), `cove graph <site>...` or `cove graph --all`.
func cmdGraph(args []string) error {
	var sites []Site
	switch {
	case len(args) == 1 && (args[0] == "--all" || args[0] == "-a"):
		sites = listSites()
	case len(args) == 0:
		wd, _ := os.Getwd()
		s, ok := siteForDir(wd)
		if !ok {
			return fmt.Errorf("not inside a site: run `cove graph <site>` or `cove graph --all` (`cove graphs` lists them)")
		}
		sites = []Site{s}
	default:
		for _, name := range args {
			s, ok := findSite(name)
			if !ok {
				return fmt.Errorf("no site called %q (see `cove sites`)", name)
			}
			sites = append(sites, s)
		}
	}
	if len(sites) == 0 {
		return fmt.Errorf("no sites to graph")
	}
	if graphifyVersion() == "" {
		return fmt.Errorf("graphify is not installed: run `cove install graphify`")
	}
	return buildGraphs(sites, os.Stdout)
}

// cmdGraphs lists every site's graph: current, stale (and why) or not built.
func cmdGraphs() error {
	if graphifyVersion() == "" {
		fmt.Println("graphify is not installed: run `cove install graphify`")
	}
	sites := listSites()
	if len(sites) == 0 {
		fmt.Println("No sites yet.")
		return nil
	}
	fmt.Println()
	for _, s := range sites {
		st := graphStatus(s)
		switch {
		case !st.Built:
			fmt.Printf("  %s○%s %-24s %s%-10s not built%s\n", cDim, cReset, s.Name, cDim, s.Framework, cReset)
		default:
			mark, note := cGreen+"●"+cReset, ""
			if st.Stale {
				mark, note = cYellow+"◐"+cReset, cYellow+"  stale: "+st.Reason+cReset
			}
			fmt.Printf("  %s %-24s %s%-10s%s %7d nodes %7d edges  %s%s%s\n", mark, s.Name, cDim, s.Framework, cReset,
				st.Meta.Nodes, st.Meta.Edges, cDim, ago(st.Meta.Built), cReset+note)
		}
	}
	fmt.Printf("\n  %s`cove graph <site>` builds one, `cove graph --all` every site · vault: %s%s\n\n", cDim, vaultDir(), cReset)
	return nil
}

// ago renders t as "5 min ago", "3 h ago", "2 days ago".
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}
