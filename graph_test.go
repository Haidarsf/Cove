package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWPDirectoryPlugins(t *testing.T) {
	site := t.TempDir()
	write(t, filepath.Join(site, "wp-content", "plugins", "woocommerce", "readme.txt"), "=== WooCommerce ===\nStable tag: 10.9.3\n")
	write(t, filepath.Join(site, "wp-content", "plugins", "my-plugin", "my-plugin.php"), "<?php // custom")
	write(t, filepath.Join(site, "wp-content", "plugins", "acf", "README.txt"), "Stable Tag: 6.8\n")
	got := strings.Join(wpDirectoryPlugins(site), ",")
	if got != "/wp-content/plugins/acf/,/wp-content/plugins/woocommerce/" {
		t.Fatalf("wordpress.org plugins: %s", got)
	}
}

func TestBundledScripts(t *testing.T) {
	site := t.TempDir()
	write(t, filepath.Join(site, "public", "js", "bundle.js"), strings.Repeat("a", 60<<10))       // one huge line
	write(t, filepath.Join(site, "public", "js", "app.js"), strings.Repeat("let x = 1;\n", 8000)) // 88 KB, short lines
	write(t, filepath.Join(site, "node_modules", "lib", "dist.js"), strings.Repeat("a", 60<<10))  // skipped folder
	write(t, filepath.Join(site, "public", "js", "small.js"), strings.Repeat("a", 10<<10))        // under 50 KB
	got := strings.Join(bundledScripts(site), ",")
	if got != "/public/js/bundle.js" {
		t.Fatalf("bundled scripts: %s", got)
	}
}

func TestGraphStatsHubs(t *testing.T) {
	p := filepath.Join(t.TempDir(), "graph.json")
	write(t, p, `{"nodes":[
		{"id":"f","label":"User.php","source_file":"app/User.php","community":0},
		{"id":"u","label":"User","source_file":"app/User.php","community":0},
		{"id":"s","label":".save()","source_file":"app/User.php","community":1},
		{"id":"c","label":"Controller","source_file":"app/Controller.php","community":1}],
		"links":[{"source":"f","target":"u"},{"source":"f","target":"s"},{"source":"f","target":"c"},
		{"source":"u","target":"s"},{"source":"c","target":"u"}]}`)
	nodes, edges, communities, hubs, err := graphStats(p)
	if err != nil {
		t.Fatal(err)
	}
	if nodes != 4 || edges != 5 || communities != 2 {
		t.Fatalf("counts: %d nodes, %d edges, %d communities", nodes, edges, communities)
	}
	if len(hubs) != 3 || hubs[0].Label != "User" || hubs[0].Degree != 3 {
		t.Fatalf("hubs (file node left out, busiest first): %+v", hubs)
	}
}

func TestObsidianVaultRegistration(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("APPDATA", tmp)
	t.Setenv("COVE_HOME", filepath.Join(tmp, "home"))
	// Obsidian's own file, with a BOM, another vault and a key Cove doesn't know.
	write(t, filepath.Join(tmp, "obsidian", "obsidian.json"), "\xef\xbb\xbf"+`{"vaults":{"aaaa":{"path":"D:\\Notes","ts":1,"open":true}},"frame":"native"}`)
	if vaultRegistered() {
		t.Fatal("registered before registering")
	}
	if obsidianRunning() {
		t.Skip("Obsidian is running: registerVault refuses then")
	}
	if err := registerVault(); err != nil {
		t.Fatal(err)
	}
	if err := registerVault(); err != nil { // second call is a no-op
		t.Fatal(err)
	}
	cfg, _ := readObsidianConfig()
	if !vaultRegistered() || len(vaultEntries(cfg)) != 2 || cfg["frame"] != "native" {
		t.Fatalf("after register: %v", cfg)
	}
	if err := unregisterVault(); err != nil {
		t.Fatal(err)
	}
	cfg, _ = readObsidianConfig()
	if vaultRegistered() || len(vaultEntries(cfg)) != 1 || !fileExists(obsidianConfigPath()+".bak-cove") {
		t.Fatalf("after unregister: %v", cfg)
	}
}
