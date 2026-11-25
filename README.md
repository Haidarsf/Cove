# ≋ Cove

A fast, native local PHP stack for Windows 11, built as a modern replacement for WAMP. It's one
8 MB Go binary with no Apache, no VC++ installer wizard and no services registered in Windows.

| Component | Source | Notes |
|---|---|---|
| PHP 8.1 – 8.5 | windows.php.net release feed (SHA-256 verified) | NTS x64, several versions side by side, OPcache + JIT |
| nginx | nginx.org (latest mainline) | HTTP/2, gzip, graceful reloads |
| MySQL | Oracle CDN (latest release) | root / no password, utf8mb4 |
| Redis | redis-windows builds of upstream Redis (SHA-256 verified) | 127.0.0.1:6379, persisted to `data\redis` |
| PostgreSQL (optional) | EnterpriseDB Windows binaries (latest release) | `cove install postgres`; user postgres / no password, 127.0.0.1:5432 |
| Composer | getcomposer.org (latest stable) | plus the global `laravel` installer |
| Node.js | nodejs.org (latest LTS, SHA-256 verified) | several versions side by side; `.nvmrc` / `.node-version` pick one per project |

## Laravel Herd–style features

- **Parked folders**: every folder in `%USERPROFILE%\Sites` is served at `http://<folder>.test`.
- **Linking**: run `cove link` inside any project to serve it as `<name>.test`.
- **Wildcard `.test` DNS**: a built-in DNS server and a Windows NRPT rule, so you never edit the hosts file.
- **One-command HTTPS**: `cove secure` issues a certificate signed by a local CA that Windows trusts.
- **Per-site PHP**: `cove isolate 8.3` pins one site, and every other site follows the default.
- **Mail catcher**: SMTP on `127.0.0.1:2525`. Mails appear in the dashboard and you get a notification for each one.
- **Live logs**: nginx, PHP, MySQL and Cove logs, in the dashboard or with `cove logs nginx -f`.
- **Databases**: list, create and drop MySQL databases from the CLI or the dashboard.
- **Tray app**: start and stop services, switch PHP, open sites, view logs and mail, and set start-at-login.
- **Dashboard**: `http://cove.test`, also at `http://127.0.0.1:7771`.
- Framework detection (Laravel, Symfony, WordPress, Craft, static) and `public/` roots are handled automatically.
- **Dumps**: switch on capture in the Dumps tab and `dump()` / `dd()` from any site land there live (Symfony VarDumper's dump-server mode) instead of in the page.
- **Sharing**: `cove share` gives a site a public `https://….trycloudflare.com` link through a Cloudflare quick tunnel (no account needed).
- **Automatic databases**: when a site's `.env` points at Cove's MySQL, its `DB_DATABASE` is created for you. New folders in a parked directory are served within seconds.

## Build

```powershell
.\build.ps1            # needs Go 1.22+ → dist\cove.exe, CoveTray.exe, CoveApp.exe
.\build.ps1 -Release   # bump VERSION first; publishes a GitHub release that `cove update` installs
```

## Install

```powershell
.\dist\cove.exe setup
```

`setup` copies Cove into `%USERPROFILE%\.cove\bin` and adds that folder to your PATH. It downloads
everything and asks you twice:

1. **"Install certificate?"**: click *Yes* so the local CA is trusted (current user, no admin needed).
2. **UAC prompt**: adds the `.test` DNS rule (once only).

> **Coming from WAMP?** Cove wants ports 80, 443 and 3306. Stop WAMP first, or change `ports` in
> `%USERPROFILE%\.cove\config.json`. Run `cove doctor` to see what's holding each port.

## CLI

```
cove up | down                      start/stop Cove + tray icon
cove status                         services, versions, ports
cove start|stop|restart [svc]       all | nginx | php | mysql | redis | postgres | mail | dns
cove php [8.4]                      list / switch default PHP (auto-installs)
cove node [22]                      list / switch default Node.js (an .nvmrc wins per project)
cove install php 8.3|nginx|mysql|redis|postgres|composer|node
cove isolate 8.3 [site] / unisolate
cove sites | park [dir] | link [name] | unlink
cove secure [site] | unsecure [site]
cove open [site] | dashboard
cove share [site] | unshare [site]  public https link via a Cloudflare quick tunnel
cove logs [name] [-f] [-n 100]      cove logs php -f, cove logs nginx -f
cove db [create|drop name]
cove new my-app                     composer create-project laravel/laravel → my-app.test
cove install graphify               code graphs: graphify in Cove's own Python
cove graph [site...] | --all        build code graphs + Obsidian pages (no name: the site you are in)
cove graphs                         list graphs: current, stale (and why) or not built
cove mcp                            MCP server (stdio) for coding agents: graphs + vault as tools
cove agents [setup|remove]          connect omp / Claude Code to cove mcp (no argument: status)
cove doctor | trust | dns | hosts | autostart on|off
cove uninstall                      also under Settings → Apps; asks before deleting data
```

## Code graphs

`cove graph` maps a site's code with [graphify](https://pypi.org/project/graphifyy/): every class, function and
module becomes a node, every call, import and inheritance an edge, grouped into communities. It runs offline
(local AST, no API key) and writes nothing into your project.

- **Install**: `cove install graphify` downloads a standalone CPython (python-build-standalone, SHA-256 verified)
  into `python\` and pip-installs the pinned graphify there; your system Python and PATH are not used.
- **Output**: `graphs\<site>\` (graph.json, GRAPH_REPORT.md, `cove-graph.json` with counts, commit and excludes),
  `graphs\merged-graph.json` (all sites, for cross-site questions) and an Obsidian vault in `vault\`
  (`index.md`, one folder of community pages per site).
- **What is graphed**: the site's own code. Always left out: `node_modules`, `vendor`, build output, minified
  and source-map files, and bundled scripts (50 KB+ files whose lines average over 300 characters, e.g.
  Filament's published assets). Per framework: Laravel `storage`, `bootstrap/cache`, `public/build`,
  `public/vendor`; Symfony `var`, `public/bundles`; WordPress core, uploads, caches, the default themes and
  every plugin published on wordpress.org (its `readme.txt` has a `Stable tag:`). Your own themes and plugins stay.
- **Your rules**: `graph_exclude` in `config.json` adds gitignore-style patterns per site, applied last, so
  `!pattern` re-includes something Cove left out:
  `"graph_exclude": {"shop": ["/wp-content/plugins/big-vendor-plugin/", "!/wp-content/plugins/my-fork/"]}`.
- **Staleness**: `cove graphs` marks a graph stale after new commits, file changes, a graphify upgrade or
  changed exclude rules; `cove graph <site>` rebuilds it. Graphs of sites that are gone are dropped on the next build.
- **Dashboard**: the **Graphs** tab lists every site's graph (status, nodes, edges, communities, top hubs, age)
  with Rebuild, Rebuild stale and Rebuild all, streaming the build log; site cards carry a `graph` chip.
- **Obsidian**: *Open in Obsidian* (whole vault, or one site's pages) adds Cove's vault to Obsidian's vault list
  the first time (close Obsidian once for that; `obsidian.json` is backed up to `obsidian.json.bak-cove`) and opens
  it. `cove uninstall` removes the vault from that list when it deletes Cove's data.
- **Coding agents**: `cove mcp` is a Model Context Protocol server (stdio) with `graph_query`, `graph_explain`,
  `graph_path`, `graph_affected`, `graph_list`, `graph_rebuild`, `vault_search` and `vault_read`. Tools take a
  `project` (a site name, or `all` for the merged graph); without one they use the site the agent was started
  in.
- **Connecting agents**: `cove agents setup` (or *Connect* on the Graphs tab) registers `cove mcp` as the
  MCP server `cove` with every installed agent and adds a short guidance block telling it to ask the graphs
  before grepping. Both go into the agents' *user* settings, because agents read project context files only up
  to a repository's root: omp gets `~/.omp/agent/mcp.json` and `~/.omp/agent/AGENTS.md`; Claude Code gets
  `claude mcp add --scope user` and `~/.claude/CLAUDE.md`. Changed files are backed up with a `.bak-cove`
  suffix, the block sits between `<!-- >>> cove >>> -->` markers next to your own text, and
  `cove agents remove` undoes all of it. Restart an agent to load the tools.

## Customising

- PHP: put your overrides in `%USERPROFILE%\.cove\php\<ver>\php.local.ini`.
- MySQL: put your overrides in `%USERPROFILE%\.cove\config\my.local.ini`.
- nginx: add server blocks in `%USERPROFILE%\.cove\config\nginx.d\*.conf`.
- Everything else lives in `config.json`: TLD, ports, PHP worker count and autostart services.
- Set `COVE_HOME` to use a different data location.

## How it's fast

- nginx talks to a **pool of php-cgi workers per PHP version**, load-balanced with failover. Workers
  recycle every 2000 requests.
- OPcache with `revalidate_freq=0` and tracing JIT, and a 16 MB realpath cache.
- Config changes apply with a **graceful nginx reload** and no downtime.
- Every child process lives in a **Windows Job Object**, so if Cove exits nothing is left holding a port.
