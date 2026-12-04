package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	gatewayName  = "Kiosk Satellite Intercom Gateway"
	Version      = "0.2.0"
	defaultAdmin = 2324
)

// Kiosk is one Kiosk Satellite device a bridge rings.
type Kiosk struct {
	ID   string `json:"id,omitempty"` // its mDNS id when found that way: calls follow it to a new address
	Name string `json:"name"`
	Host string `json:"host"` // last known address
	Port int    `json:"port"` // remote admin port, 2324 by default
}

// Bridge maps one SIP account to one or more kiosks.
type Bridge struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Enabled     bool    `json:"enabled"`
	User        string  `json:"user"`
	AuthUser    string  `json:"auth_user"`
	Password    string  `json:"password,omitempty"`
	PasswordSet bool    `json:"password_set,omitempty"`
	Mode        string  `json:"mode"` // "ring": all ring, first answer wins; "announce": one way to all
	Kiosks      []Kiosk `json:"kiosks"`
}

type SIPConfig struct {
	Server      string `json:"server"`       // PBX host[:port]
	LocalIP     string `json:"local_ip"`     // optional, detected when empty
	LocalPort   int    `json:"local_port"`   // UDP port of the gateway's SIP socket
	RTPMin      int    `json:"rtp_min"`      //
	RTPMax      int    `json:"rtp_max"`      //
	RingTimeout int    `json:"ring_timeout"` // seconds
}

// RelayConfig is the TCP port range the relay takes the intercoms' ports P from.
type RelayConfig struct {
	PortMin int `json:"port_min"`
	PortMax int `json:"port_max"`
}

type Config struct {
	GatewayID      string      `json:"gateway_id"`
	IntercomKey    string      `json:"intercom_key,omitempty"`
	IntercomKeySet bool        `json:"intercom_key_set,omitempty"`
	SIP            SIPConfig   `json:"sip"`
	Relay          RelayConfig `json:"relay"`
	Bridges        []Bridge    `json:"bridges"`
}

func defaultConfig() Config {
	return Config{
		GatewayID: randHex(6),
		SIP:       SIPConfig{LocalPort: 5070, RTPMin: 10000, RTPMax: 10100, RingTimeout: 40},
		Relay:     RelayConfig{PortMin: RelayPortMin, PortMax: RelayPortMax},
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Store keeps the configuration in <dir>/config.json (HA: app_config).
type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "config.json"), cfg: defaultConfig()}
	b, err := os.ReadFile(s.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &s.cfg); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path, err)
		}
		s.cfg.normalize()
	case errors.Is(err, os.ErrNotExist):
		if err := s.save(); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	return s, nil
}

func (c *Config) normalize() {
	d := defaultConfig()
	if c.GatewayID == "" {
		c.GatewayID = d.GatewayID
	}
	if c.SIP.LocalPort == 0 {
		c.SIP.LocalPort = d.SIP.LocalPort
	}
	if c.SIP.RTPMin == 0 || c.SIP.RTPMax == 0 {
		c.SIP.RTPMin, c.SIP.RTPMax = d.SIP.RTPMin, d.SIP.RTPMax
	}
	if c.SIP.RingTimeout <= 0 {
		c.SIP.RingTimeout = d.SIP.RingTimeout
	}
	if c.Relay.PortMin == 0 && c.Relay.PortMax == 0 {
		c.Relay = d.Relay
	}
	c.IntercomKey = strings.TrimSpace(c.IntercomKey)
	c.IntercomKeySet = false
	sort.SliceStable(c.Bridges, func(i, j int) bool { return sortKey(c.Bridges[i].Name) < sortKey(c.Bridges[j].Name) })
	for i := range c.Bridges {
		b := &c.Bridges[i]
		if b.ID == "" {
			b.ID = randHex(4)
		}
		if b.Mode != "announce" {
			b.Mode = "ring"
		}
		b.PasswordSet = false
		b.User = strings.TrimSpace(b.User)
		for j := range b.Kiosks {
			k := &b.Kiosks[j]
			k.ID = strings.TrimSpace(k.ID)
			k.Host = strings.TrimSpace(k.Host)
			if k.Port == 0 {
				k.Port = defaultAdmin
			}
			if k.Name == "" {
				k.Name = k.Host
			}
		}
		sort.SliceStable(b.Kiosks, func(i, j int) bool { return sortKey(b.Kiosks[i].Name) < sortKey(b.Kiosks[j].Name) })
	}
}

var sortFold = strings.NewReplacer("ä", "a", "ö", "o", "ü", "u", "ß", "ss")

// sortKey orders names the way a German reader expects: case ignored and
// umlauts with their base letter.
func sortKey(s string) string { return sortFold.Replace(strings.ToLower(strings.TrimSpace(s))) }

func (c Config) validate() error {
	if c.SIP.RTPMin >= c.SIP.RTPMax {
		return errors.New("invalid RTP port range")
	}
	if r := c.Relay; r.PortMin < 1024 || r.PortMax > 65535 || r.PortMin > r.PortMax {
		return errors.New("invalid relay port range: from 1024 to 65535, the first not above the last")
	}
	if c.Relay.PortMax-c.Relay.PortMin >= relayMaxPorts {
		return fmt.Errorf("relay port range: at most %d ports", relayMaxPorts)
	}
	users := map[string]bool{}
	for _, b := range c.Bridges {
		if !b.Enabled {
			continue
		}
		if c.SIP.Server == "" {
			return errors.New("SIP server is missing")
		}
		if b.User == "" {
			return fmt.Errorf("bridge %q: SIP user is missing", b.Name)
		}
		if users[b.User] {
			return fmt.Errorf("SIP user %q is used twice", b.User)
		}
		users[b.User] = true
		if len(b.Kiosks) == 0 {
			return fmt.Errorf("bridge %q: no kiosk", b.Name)
		}
		for _, k := range b.Kiosks {
			if k.Host == "" {
				return fmt.Errorf("bridge %q: kiosk without host", b.Name)
			}
		}
	}
	return nil
}

// Get returns a deep copy.
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.cfg)
}

func clone(c Config) Config {
	b, _ := json.Marshal(c)
	var out Config
	_ = json.Unmarshal(b, &out)
	return out
}

// Public hides the secrets, as the UI sees them.
func (c Config) Public() Config {
	out := clone(c)
	out.IntercomKeySet = out.IntercomKey != ""
	out.IntercomKey = ""
	for i := range out.Bridges {
		out.Bridges[i].PasswordSet = out.Bridges[i].Password != ""
		out.Bridges[i].Password = ""
	}
	return out
}

// Export is the stored configuration as a config.json file. Without secrets
// the intercom key and the SIP passwords are left out, so the file can be
// passed around; with them it is a full backup.
func (s *Store) Export(secrets bool) []byte {
	s.mu.RLock()
	c := clone(s.cfg)
	s.mu.RUnlock()
	c.IntercomKeySet = false
	for i := range c.Bridges {
		c.Bridges[i].PasswordSet = false
	}
	if !secrets {
		c.IntercomKey = ""
		for i := range c.Bridges {
			c.Bridges[i].Password = ""
		}
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return append(b, '\n')
}

// Update takes the UI's config. Empty secrets keep the stored ones.
func (s *Store) Update(in Config) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in.GatewayID = s.cfg.GatewayID
	in.normalize()
	if in.IntercomKey == "" {
		in.IntercomKey = s.cfg.IntercomKey
	}
	old := map[string]string{}
	for _, b := range s.cfg.Bridges {
		old[b.ID] = b.Password
	}
	for i := range in.Bridges {
		if in.Bridges[i].Password == "" {
			in.Bridges[i].Password = old[in.Bridges[i].ID]
		}
	}
	if err := in.validate(); err != nil {
		return Config{}, err
	}
	prev := s.cfg
	s.cfg = in
	if err := s.save(); err != nil {
		s.cfg = prev
		return Config{}, err
	}
	return clone(s.cfg), nil
}

func (s *Store) save() error {
	c := clone(s.cfg)
	c.IntercomKeySet = false
	for i := range c.Bridges {
		c.Bridges[i].PasswordSet = false
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
