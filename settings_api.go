package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// Dashboard Settings: the parts of config.json worth changing from the window, and config.json itself.

type settingsService struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Installed bool   `json:"installed"`
}

// GET /api/settings: the config, whether Cove starts with Windows, and the services it can autostart.
func apiSettings(w http.ResponseWriter, r *http.Request) {
	var svcs []settingsService
	for _, s := range services {
		st := s.Status()
		svcs = append(svcs, settingsService{st.Name, st.Label, st.Installed})
	}
	reply(w, map[string]any{
		"config":      getConfig(),
		"config_path": configPath(),
		"login":       autostartEnabled(),
		"services":    svcs,
		"broken":      cfgBroken != nil,
	}, nil)
}

var tldRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// POST /api/settings: any of {tld, ports, php_workers, autostart, capture_dumps, login}. Replies with
// what has to restart for the change to take effect: "services" or "cove" (the whole app).
func apiSaveSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TLD          *string   `json:"tld"`
		Ports        *Ports    `json:"ports"`
		PHPWorkers   *int      `json:"php_workers"`
		Autostart    *[]string `json:"autostart"`
		CaptureDumps *bool     `json:"capture_dumps"`
		Login        *bool     `json:"login"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		reply(w, nil, fmt.Errorf("bad request: %v", err))
		return
	}
	old := getConfig()
	if body.TLD != nil {
		t := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(*body.TLD)), ".")
		if !tldRe.MatchString(t) {
			reply(w, nil, fmt.Errorf("the domain must be letters, digits or dashes, like test or local"))
			return
		}
		switch t {
		case "com", "net", "org", "io", "dev", "app", "co", "uk", "de":
			reply(w, nil, fmt.Errorf(".%s is a real top-level domain: sites on it would hide real websites", t))
			return
		}
		body.TLD = &t
	}
	if p := body.Ports; p != nil {
		named := map[string]int{"HTTP": p.HTTP, "HTTPS": p.HTTPS, "MySQL": p.MySQL, "Redis": p.Redis, "PostgreSQL": p.Postgres,
			"Dumps": p.Dumps, "SMTP": p.SMTP, "DNS": p.DNS, "Dashboard": p.API}
		seen := map[int]string{}
		for n, v := range named {
			if v < 1 || v > 65535 {
				reply(w, nil, fmt.Errorf("the %s port must be between 1 and 65535", n))
				return
			}
			if o, dup := seen[v]; dup {
				reply(w, nil, fmt.Errorf("%s and %s both use port %d", o, n, v))
				return
			}
			seen[v] = n
		}
	}
	if n := body.PHPWorkers; n != nil && (*n < 1 || *n > 32) {
		reply(w, nil, fmt.Errorf("PHP workers must be between 1 and 32"))
		return
	}
	if a := body.Autostart; a != nil {
		for _, n := range *a {
			if _, ok := serviceMap[n]; !ok {
				reply(w, nil, fmt.Errorf("no service called %q", n))
				return
			}
		}
	}
	if body.Login != nil {
		if err := setAutostart(*body.Login); err != nil {
			reply(w, nil, err)
			return
		}
	}
	err := updateConfig(func(c *Config) {
		if body.TLD != nil {
			c.TLD = *body.TLD
		}
		if body.Ports != nil {
			c.Ports = *body.Ports
		}
		if body.PHPWorkers != nil {
			c.PHPWorkers = *body.PHPWorkers
		}
		if body.Autostart != nil {
			c.Autostart = append([]string{}, *body.Autostart...)
		}
		if body.CaptureDumps != nil {
			c.CaptureDumps = *body.CaptureDumps
		}
	})
	if err != nil {
		reply(w, nil, err)
		return
	}
	reply(w, map[string]string{"restart": restartNeeded(old, getConfig())}, reconcile())
}

// restartNeeded says what a config change needs to take effect: the dashboard port, DNS and the TLD
// are bound when Cove starts; the other ports and the PHP pool when their services start.
func restartNeeded(a, b Config) string {
	if a.TLD != b.TLD || a.Ports.API != b.Ports.API || a.Ports.DNS != b.Ports.DNS || a.Ports.Dumps != b.Ports.Dumps || a.Ports.SMTP != b.Ports.SMTP {
		return "cove"
	}
	if a.Ports != b.Ports || a.PHPWorkers != b.PHPWorkers {
		return "services"
	}
	return ""
}

// GET /api/settings/raw: config.json as it is on disk.
func apiSettingsRaw(w http.ResponseWriter, r *http.Request) {
	b, err := os.ReadFile(configPath())
	if os.IsNotExist(err) {
		b, _ = json.MarshalIndent(getConfig(), "", "  ")
		err = nil
	}
	reply(w, map[string]string{"text": string(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))}, err)
}

// POST /api/settings/raw {"text": "..."}: replaces config.json once it parses. A broken file on disk
// (which blocks every other save) can be fixed here too.
func apiSaveSettingsRaw(w http.ResponseWriter, r *http.Request) {
	var body struct{ Text string }
	json.NewDecoder(r.Body).Decode(&body)
	nc := defaultConfig()
	dec := json.NewDecoder(strings.NewReader(body.Text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(nc); err != nil {
		reply(w, nil, fmt.Errorf("config.json is not valid: %v", err))
		return
	}
	if !tldRe.MatchString(nc.TLD) {
		reply(w, nil, fmt.Errorf("tld must be letters, digits or dashes, like test"))
		return
	}
	old := getConfig()
	cfgMu.Lock()
	cfgBroken = nil // the new text replaces whatever couldn't be read
	cfgMu.Unlock()
	if err := updateConfig(func(c *Config) { *c = *nc }); err != nil {
		reply(w, nil, err)
		return
	}
	loadConfig() // fill in the defaults the text left out
	reply(w, map[string]string{"restart": restartNeeded(old, getConfig())}, reconcile())
}
