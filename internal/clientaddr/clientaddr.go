// Package clientaddr finds out where a request really comes from when a reverse proxy is
// in front of the server.
package clientaddr

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ParseProxies reads the networks of the proxies to trust.
func ParseProxies(cidrs []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, cidr := range cidrs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, fmt.Errorf("%q is not a network such as 192.0.2.10/32", cidr)
		}
		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("%q would let everybody choose the address they seem to come from", cidr)
		}
		out = append(out, prefix.Masked())
	}
	return out, nil
}

// Middleware puts the client's address into RemoteAddr, where everything else looks for it.
// X-Forwarded-For is only read when the connection itself is from a trusted proxy: anybody
// can send the header. Each proxy adds the address it was called from at the end, so the
// client is the last one that isn't a trusted proxy.
func Middleware(trusted []netip.Prefix, next http.Handler) http.Handler {
	if len(trusted) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if client, ok := behindProxies(trusted, r); ok {
			r = r.WithContext(r.Context())
			r.RemoteAddr = net.JoinHostPort(client.String(), "0")
		}
		next.ServeHTTP(w, r)
	})
}

func behindProxies(trusted []netip.Prefix, r *http.Request) (netip.Addr, bool) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	client := peer.Addr().Unmap()
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0 && isTrusted(trusted, client); i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// What is left of it can't be relied on.
			break
		}
		client = hop.Unmap()
	}
	return client, client != peer.Addr().Unmap()
}

func isTrusted(trusted []netip.Prefix, ip netip.Addr) bool {
	for _, prefix := range trusted {
		if prefix.Contains(ip.WithZone("")) {
			return true
		}
	}
	return false
}
