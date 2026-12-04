package gateway

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"
)

// AppSlug is this HA app's slug in Home Assistant, which Intercom Satellite
// needs to reach the relay through ingress. The Supervisor tells every app about
// itself at /addons/self/info; failing that, the container's host name is
// the slug with dashes.
func AppSlug() string {
	if token := os.Getenv("SUPERVISOR_TOKEN"); token != "" {
		req, _ := http.NewRequest(http.MethodGet, "http://supervisor/addons/self/info", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		c := http.Client{Timeout: 10 * time.Second}
		if res, err := c.Do(req); err == nil {
			defer res.Body.Close()
			var info struct {
				Data struct {
					Slug string `json:"slug"`
				} `json:"data"`
			}
			if json.NewDecoder(res.Body).Decode(&info) == nil && info.Data.Slug != "" {
				return info.Data.Slug
			}
		}
	}
	if h, err := os.Hostname(); err == nil && strings.Contains(h, "-") {
		return strings.ReplaceAll(h, "-", "_")
	}
	return ""
}
