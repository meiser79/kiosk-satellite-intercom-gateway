package tests

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"ks-intercom-gateway/src/gateway"
)

// asAdmin marks a request as ingress does for a Home Assistant administrator.
func asAdmin(r *http.Request) *http.Request {
	r.Header.Set("X-Remote-User-Groups", "system-admin")
	return r
}

// Only Home Assistant's ingress proxy reaches the UI; with host networking
// its port is open on the LAN and on the HA host.
func TestUIIngressOnly(t *testing.T) {
	ui := gateway.IngressOnly(gateway.NewUI(nil, nil, &gateway.LogBuffer{}))
	// Ingress marks the user an admin; the settings answer then.
	for _, tc := range []struct {
		peer string
		want int
	}{
		{"172.30.32.2:41000", 200},
		// The HA host itself: any process there could forge ingress's headers.
		{"127.0.0.1:41000", 403},
		{"[::1]:41000", 403},
		{"192.168.1.20:41000", 403},
		{"172.30.32.3:41000", 403},
	} {
		w := httptest.NewRecorder()
		r := asAdmin(httptest.NewRequest(http.MethodGet, "/api/logs", nil))
		r.RemoteAddr = tc.peer
		ui.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("from %s: HTTP %d, want %d", tc.peer, w.Code, tc.want)
		}
	}
}

// Behind ingress, the settings are only for Home Assistant administrators,
// told by the groups ingress sends; the relay's routes are for every user.
func TestUIAdminsOnly(t *testing.T) {
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gateway.NewUI(store, gateway.NewManager(store, 0, 0), &gateway.LogBuffer{}))
	defer srv.Close()
	for _, tc := range []struct {
		path, groups string
		want         int
	}{
		{"/", "", 403},
		{"/", "system-users", 403},
		{"/api/logs", "system-users", 403},
		{"/", "system-admin", 200},
		{"/api/logs", "system-users,system-admin", 200},
		// The tunnel answers a plain GET with 400, past the admin check.
		{"/relay/tunnel", "", 400},
		{"/relay/tunnel", "system-users", 400},
		{"//relay/tunnel", "system-users", 400}, // an ingress path with a trailing slash
		{"//api/logs", "system-users", 403},
	} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+tc.path, nil)
		if tc.groups != "" {
			req.Header.Set("X-Remote-User-Groups", tc.groups)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s with groups %q: HTTP %d, want %d", tc.path, tc.groups, res.StatusCode, tc.want)
		}
	}
}
