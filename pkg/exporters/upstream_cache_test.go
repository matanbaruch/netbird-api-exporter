package exporters

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// A failure in any newly added collector must retain the previous complete
// snapshot, including the fork's DNS-label enrichment metric.
func TestUpstreamCollectorsPreserveCompleteSnapshot(t *testing.T) {
	for _, endpoint := range []string{"/api/setup-keys", "/api/policies", "/api/routes"} {
		t.Run(endpoint, func(t *testing.T) {
			failed := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if failed && r.URL.Path == endpoint {
					http.Error(w, "unavailable", 503)
					return
				}
				body := `[]`
				switch r.URL.Path {
				case "/api/setup-keys":
					data, _ := json.Marshal(testSetupKeys())
					body = string(data)
				case "/api/policies":
					data, _ := json.Marshal(testPolicies())
					body = string(data)
				case "/api/routes":
					data, _ := json.Marshal(testRoutes())
					body = string(data)
				case "/api/peers":
					body = `[{"id":"test-peer","name":"Laptop","hostname":"laptop","dns_label":"laptop.redhat.corp","country_code":"CZ","city_name":"Brno","os":"linux","connected":true,"user_id":"test-user","groups":[{"id":"g1","name":"Test"}]}]`
				case "/api/dns/settings":
					body = `{"disabled_management_groups":[]}`
				}
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			reg := prometheus.NewRegistry()
			reg.MustRegister(NewNetBirdExporter(server.URL, "test-token"))
			cache := NewCachedGatherer(reg)
			cache.Refresh()
			if cache.lastSuccess.IsZero() {
				t.Fatal("initial refresh failed")
			}
			first := cache.lastSuccess
			failed = true
			cache.Refresh()
			if !cache.lastSuccess.Equal(first) {
				t.Fatal("partial snapshot replaced successful snapshot")
			}
			metrics, err := cache.Gather()
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]bool{}
			for _, family := range metrics {
				found[family.GetName()] = true
				if family.GetName() == "netbird_peer_info" {
					labels := map[string]string{}
					for _, l := range family.Metric[0].Label {
						labels[l.GetName()] = l.GetValue()
					}
					if labels["dns_label"] != "laptop.redhat.corp" || labels["country_code"] != "CZ" {
						t.Fatalf("custom enrichment lost: %v", labels)
					}
				}
			}
			for _, name := range []string{"netbird_peer_info", "netbird_peers_connected_by_group", "netbird_setup_keys", "netbird_policies", "netbird_routes"} {
				if !found[name] {
					t.Errorf("missing metric %s", name)
				}
			}
		})
	}
}
