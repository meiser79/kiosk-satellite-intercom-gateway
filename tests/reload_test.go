package tests

import (
	"fmt"
	"testing"
	"time"

	"ks-intercom-gateway/src/gateway"
)

// Saving a change that has nothing to do with the PBX, such as a line, keeps
// the SIP side as it is: no account registers again. A change of the PBX
// settings does start it anew.
func TestReloadRegistersAgainOnlyForThePBX(t *testing.T) {
	pbx := newFakePBX(t)
	store, err := gateway.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := gateway.NewManager(store, 0, 0)
	t.Cleanup(mgr.Close)
	cfg := gateway.Config{
		IntercomKey: testKey,
		SIP: gateway.SIPConfig{Server: fmt.Sprintf("127.0.0.1:%d", pbx.port()), LocalIP: "127.0.0.1",
			LocalPort: freeUDP(t), RTPMin: 21200, RTPMax: 21300, RingTimeout: 10},
		Bridges: []gateway.Bridge{{ID: "b1", Name: "Test", Enabled: true, User: pbxUser, Password: pbxPass, Mode: "ring",
			Kiosks: []gateway.Kiosk{{Name: "Flur", Host: "127.0.0.1", Port: 1}}}},
	}
	save := func(c gateway.Config) gateway.Config {
		t.Helper()
		c, err := store.Update(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.Reload(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	registered := func(d time.Duration) bool {
		select {
		case <-pbx.regd:
			return true
		case <-time.After(d):
			return false
		}
	}
	cfg = save(cfg)
	if !registered(5 * time.Second) {
		t.Fatal("gateway did not register")
	}

	cfg.Lines = append(cfg.Lines, gateway.Line{Name: "Mama", Enabled: true, Bridge: "b1", Number: "601"})
	cfg.Bridges[0].Kiosks = append(cfg.Bridges[0].Kiosks, gateway.Kiosk{Name: "Küche", Host: "127.0.0.1", Port: 2})
	cfg.Bridges[0].Name = "Haustür"
	cfg = save(cfg)
	if registered(time.Second) {
		t.Fatal("registered again for a change of lines, kiosks and names")
	}

	cfg.SIP.RingTimeout = 20
	save(cfg)
	if !registered(5 * time.Second) {
		t.Fatal("did not register again after the PBX settings changed")
	}
}
