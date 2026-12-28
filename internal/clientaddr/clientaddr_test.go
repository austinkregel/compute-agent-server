package clientaddr

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/austinkregel/compute-agent-server/internal/audit"
)

func TestMiddleware(t *testing.T) {
	proxies := []string{"172.18.0.0/16", "2001:db8:ffff::/48"}
	for name, c := range map[string]struct {
		trusted []string
		peer    string
		header  []string
		want    string
	}{
		"no proxies configured":        {nil, "172.18.0.2:4000", []string{"198.51.100.7"}, "172.18.0.2"},
		"header from a stranger":       {proxies, "203.0.113.9:4000", []string{"198.51.100.7"}, "203.0.113.9"},
		"through the proxy":            {proxies, "172.18.0.2:4000", []string{"198.51.100.7"}, "198.51.100.7"},
		"client sent a header too":     {proxies, "172.18.0.2:4000", []string{"192.0.2.66, 198.51.100.7"}, "198.51.100.7"},
		"in a header line of its own":  {proxies, "172.18.0.2:4000", []string{"192.0.2.66", "198.51.100.7"}, "198.51.100.7"},
		"claims to be a proxy":         {proxies, "172.18.0.2:4000", []string{"172.18.0.9, 198.51.100.7"}, "198.51.100.7"},
		"two proxies":                  {proxies, "172.18.0.2:4000", []string{"192.0.2.66, 198.51.100.7, 172.18.0.3"}, "198.51.100.7"},
		"only proxies":                 {proxies, "172.18.0.2:4000", []string{"172.18.0.4, 172.18.0.3"}, "172.18.0.4"},
		"no header":                    {proxies, "172.18.0.2:4000", nil, "172.18.0.2"},
		"rubbish":                      {proxies, "172.18.0.2:4000", []string{"198.51.100.7, unknown"}, "172.18.0.2"},
		"rubbish before the client":    {proxies, "172.18.0.2:4000", []string{"<x>, 198.51.100.7"}, "198.51.100.7"},
		"IPv6":                         {proxies, "[2001:db8:ffff::1]:4000", []string{"2001:db8::7"}, "2001:db8::7"},
		"IPv4 peer on an IPv6 socket":  {proxies, "[::ffff:172.18.0.2]:4000", []string{"198.51.100.7"}, "198.51.100.7"},
		"IPv4 client written as IPv6":  {proxies, "172.18.0.2:4000", []string{"::ffff:198.51.100.7"}, "198.51.100.7"},
		"another header is never read": {proxies, "172.18.0.2:4000", nil, "172.18.0.2"},
	} {
		t.Run(name, func(t *testing.T) {
			trusted, err := ParseProxies(c.trusted)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = c.peer
			r.Header.Set("X-Real-IP", "192.0.2.99")
			r.Header.Set("Forwarded", "for=192.0.2.99")
			for _, line := range c.header {
				r.Header.Add("X-Forwarded-For", line)
			}
			got := ""
			Middleware(trusted, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = audit.RemoteIP(r) })).
				ServeHTTP(httptest.NewRecorder(), r)
			if got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
		})
	}
}

func TestParseProxies_Refuses(t *testing.T) {
	for _, bad := range []string{"", "172.18.0.2", "proxy.example", "0.0.0.0/0", "::/0", "172.18.0.0/33"} {
		if _, err := ParseProxies([]string{bad}); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}
