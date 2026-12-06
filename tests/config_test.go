package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"ks-intercom-gateway/src/gateway"
)

// Bridges are kept by name, case and umlauts aside, whatever order the UI
// sends them in.
func TestBridgesAreSortedByName(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Update(gateway.Config{Bridges: []gateway.Bridge{
		{Name: "Zimmer"}, {Name: "büro"}, {Name: "Ärztezimmer"}, {Name: "Bad"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range cfg.Bridges {
		got = append(got, b.Name)
	}
	want := []string{"Ärztezimmer", "Bad", "büro", "Zimmer"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
}

// So are the kiosks of a bridge: one added from the mDNS list lands at the
// end and takes its place on save.
func TestKiosksAreSortedByName(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.Update(gateway.Config{Bridges: []gateway.Bridge{{Name: "Haus", Kiosks: []gateway.Kiosk{
		{Name: "Wohnzimmer", Host: "10.0.0.3"}, {Name: "Flur", Host: "10.0.0.1"}, {Name: "Echo Dot 2", Host: "10.0.0.9"}, {Name: "Ärztezimmer", Host: "10.0.0.4"},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, k := range cfg.Bridges[0].Kiosks {
		got = append(got, k.Name)
	}
	want := []string{"Ärztezimmer", "Echo Dot 2", "Flur", "Wohnzimmer"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
}

// The export leaves the secrets out unless asked for them, and then holds
// everything a restore needs.
func TestExport(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(gateway.Config{IntercomKey: "geheimer-schluessel", SIP: gateway.SIPConfig{Server: "pbx", RTPMin: 10000, RTPMax: 10100},
		Bridges: []gateway.Bridge{{Name: "Haus", Enabled: true, User: "200", Password: "sip-passwort",
			Kiosks: []gateway.Kiosk{{Name: "Flur", Host: "10.0.0.1"}}}}}); err != nil {
		t.Fatal(err)
	}
	ui := gateway.NewUI(store, gateway.NewManager(store, 0, 0), &gateway.LogBuffer{})
	get := func(url string) (string, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, asAdmin(httptest.NewRequest(http.MethodGet, url, nil)))
		return w.Body.String(), w
	}

	body, w := get("/api/config/export")
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("export: %d %v", w.Code, w.Header())
	}
	if strings.Contains(body, "geheimer-schluessel") || strings.Contains(body, "sip-passwort") || strings.Contains(body, "_set") {
		t.Fatalf("secrets in the plain export:\n%s", body)
	}
	var c gateway.Config
	if err := json.Unmarshal([]byte(body), &c); err != nil || len(c.Bridges) != 1 || c.Bridges[0].User != "200" || c.Bridges[0].Kiosks[0].Host != "10.0.0.1" {
		t.Fatalf("export: %v\n%s", err, body)
	}

	body, _ = get("/api/config/export?secrets=1")
	if err := json.Unmarshal([]byte(body), &c); err != nil || c.IntercomKey != "geheimer-schluessel" || c.Bridges[0].Password != "sip-passwort" {
		t.Fatalf("full export: %v\n%s", err, body)
	}
}

// An import is the exported file saved through the UI's API. Without the
// secrets it keeps the stored ones; with them it restores a fresh gateway.
func TestImportRoundTrip(t *testing.T) {
	src, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Update(gateway.Config{IntercomKey: "geheimer-schluessel", SIP: gateway.SIPConfig{Server: "pbx", RTPMin: 10000, RTPMax: 10100},
		Bridges: []gateway.Bridge{{Name: "Haus", Enabled: true, User: "200", Password: "sip-passwort",
			Kiosks: []gateway.Kiosk{{ID: "a1b2", Name: "Flur", Host: "10.0.0.1"}}}}}); err != nil {
		t.Fatal(err)
	}
	put := func(store *gateway.Store, body []byte) {
		t.Helper()
		ui := gateway.NewUI(store, gateway.NewManager(store, 0, 0), &gateway.LogBuffer{})
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, asAdmin(httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(string(body)))))
		// 502: saved, but the SIP accounts could not start here; the config is what counts.
		if w.Code != 200 && w.Code != 502 {
			t.Fatalf("import: %d %s", w.Code, w.Body)
		}
	}
	full := func(store *gateway.Store) gateway.Config {
		var c gateway.Config
		if err := json.Unmarshal(store.Export(true), &c); err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Into the same gateway, without secrets.
	put(src, src.Export(false))
	if c := full(src); c.IntercomKey != "geheimer-schluessel" || c.Bridges[0].Password != "sip-passwort" || c.Bridges[0].Kiosks[0].ID != "a1b2" {
		t.Fatalf("secrets lost on a plain import: %+v", c)
	}

	// Into a fresh one, with secrets.
	dst, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put(dst, src.Export(true))
	c := full(dst)
	if c.IntercomKey != "geheimer-schluessel" || len(c.Bridges) != 1 || c.Bridges[0].Password != "sip-passwort" || c.Bridges[0].User != "200" || c.Bridges[0].Kiosks[0].Host != "10.0.0.1" {
		t.Fatalf("restore: %+v", c)
	}
	if c.GatewayID == full(src).GatewayID {
		t.Fatal("the restored gateway took over the other one's id")
	}
}

// The relay's port range has a default and must be a sane TCP range.
func TestRelayPortRange(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if r := store.Get().Relay; r.PortMin != gateway.RelayPortMin || r.PortMax != gateway.RelayPortMax {
		t.Fatalf("default range %+v", r)
	}
	for _, tc := range []struct {
		min, max int
		ok       bool
	}{
		{2400, 2409, true},
		{2400, 2400, true},
		{2410, 2400, false},
		{80, 90, false},
		{65000, 65536, false},
		{3000, 5000, false},
	} {
		_, err := store.Update(gateway.Config{SIP: gateway.SIPConfig{RTPMin: 10000, RTPMax: 10100},
			Relay: gateway.RelayConfig{PortMin: tc.min, PortMax: tc.max}})
		if (err == nil) != tc.ok {
			t.Errorf("%d-%d: %v", tc.min, tc.max, err)
		}
	}
	if r := store.Get().Relay; r.PortMin != 2400 || r.PortMax != 2400 {
		t.Fatalf("saved range %+v", r)
	}
}

// The app's version in config.yaml, which Home Assistant shows and updates
// by, is the one the gateway reports.
func TestVersionMatchesTheApp(t *testing.T) {
	b, err := os.ReadFile("../config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "version:"); ok {
			if v = strings.Trim(strings.TrimSpace(v), `"'`); v != gateway.Version {
				t.Fatalf("config.yaml says %q, the gateway %q", v, gateway.Version)
			}
			return
		}
	}
	t.Fatal("no version in config.yaml")
}
