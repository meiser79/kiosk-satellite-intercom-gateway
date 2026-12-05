package gateway

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

// LogBuffer keeps the last log lines for the UI. The zero value is ready to use.
type LogBuffer struct {
	mu    sync.Mutex
	lines []string
}

func (b *LogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.lines = append(b.lines, strings.TrimRight(string(p), "\n"))
	if len(b.lines) > 300 {
		b.lines = b.lines[len(b.lines)-300:]
	}
	b.mu.Unlock()
	return len(p), nil
}

// Text returns the buffered lines.
func (b *LogBuffer) Text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.lines, "\n")
}

// ingressPeers are the only clients the UI answers: Home Assistant's
// ingress proxy. Not 127.0.0.1: with host networking that is the HA host,
// where any process or other app could send ingress's X-Remote-User-*
// headers itself and pass for an administrator.
var ingressPeers = map[string]bool{"172.30.32.2": true}

// IngressOnly refuses every client but Home Assistant's ingress proxy. With
// host networking the UI's port is open on the LAN; this keeps it closed,
// and only then are ingress's headers about the user to be believed.
func IngressOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if !ingressPeers[host] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// NewUI is the configuration page and its JSON API, behind Home Assistant
// ingress: everything but the relay's routes is for HA administrators.
func NewUI(store *Store, mgr *Manager, logs *LogBuffer) http.Handler {
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, 200, store.Get().Public())
		case http.MethodPut:
			var in Config
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			cfg, err := store.Update(in)
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			if err := mgr.Reload(cfg); err != nil {
				writeJSON(w, 502, map[string]string{"error": "saved, but: " + err.Error()})
				return
			}
			writeJSON(w, 200, cfg.Public())
		default:
			http.Error(w, "method", 405)
		}
	})
	mux.HandleFunc("/api/config/export", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", 405)
			return
		}
		secrets := r.URL.Query().Get("secrets") == "1"
		name := "ks-intercom-gateway-config-" + time.Now().Format("2006-01-02") + ".json"
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(store.Export(secrets))
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, mgr.Status()) })
	mux.HandleFunc("/api/kiosks", func(w http.ResponseWriter, r *http.Request) {
		d := mgr.Discovery()
		out := struct {
			Enabled   bool              `json:"enabled"`
			Listening bool              `json:"listening"`
			Kiosks    []DiscoveredKiosk `json:"kiosks"`
		}{Kiosks: []DiscoveredKiosk{}}
		if d != nil {
			out.Enabled, out.Listening, out.Kiosks = true, d.Listening(), d.List()
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("/api/kiosks/scan", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", 405)
			return
		}
		if d := mgr.Discovery(); d != nil {
			d.Scan()
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, logs.Text())
	})
	mux.HandleFunc("/api/test", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Host string `json:"host"`
			Port int    `json:"port"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in) != nil || in.Host == "" {
			http.Error(w, "bad request", 400)
			return
		}
		st, detail := mgr.TestKiosk(in.Host, in.Port)
		writeJSON(w, 200, map[string]string{"status": st, "detail": detail})
	})
	mux.HandleFunc("/relay/tunnel", func(w http.ResponseWriter, r *http.Request) { mgr.Relay().ServeHTTP(w, r) })
	mux.HandleFunc("/api/relay", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, mgr.Relay().Intercoms()) })
	mux.HandleFunc("/api/relay/info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"slug": mgr.Relay().Slug()})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An ingress path with a trailing slash makes //relay/…; clean it here
		// rather than let the mux redirect, which would leave ingress.
		r.URL.Path = path.Clean("/" + r.URL.Path)
		if !strings.HasPrefix(r.URL.Path, "/relay/") && !haAdmin(r) {
			http.Error(w, "Only Home Assistant administrators can open the gateway's settings", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// haAdmin is whether Home Assistant ingress marked the user as an
// administrator. Ingress sends the user's groups with every request; a
// request without them is not taken for an admin.
func haAdmin(r *http.Request) bool {
	for _, g := range strings.Split(r.Header.Get("X-Remote-User-Groups"), ",") {
		if strings.TrimSpace(g) == "system-admin" {
			return true
		}
	}
	return false
}
