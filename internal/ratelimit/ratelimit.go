// Package ratelimit limits what can be tried without signing in, by address and overall.
package ratelimit

import (
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// maxAddresses bounds the memory. Further addresses share one bucket.
const maxAddresses = 4096

// knownFor is how long an address that succeeded is spared the overall limit. Otherwise
// anybody who fails often enough, from enough addresses, locks out all others.
const knownFor = 24 * time.Hour

// Limiter counts attempts in windows of a fixed length.
type Limiter struct {
	window              time.Duration
	perAddress, overall int
	now                 func() time.Time

	mu        sync.Mutex
	total     bucket
	addresses map[string]*bucket
}

type bucket struct {
	start      time.Time
	count      int
	knownUntil time.Time
}

// New makes a limiter. now is time.Now, except in tests.
func New(window time.Duration, perAddress, overall int, now func() time.Time) *Limiter {
	return &Limiter{window: window, perAddress: perAddress, overall: overall, now: now, addresses: make(map[string]*bucket)}
}

// Take counts an attempt. If there were too many it says how long to wait.
func (l *Limiter) Take(address string) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.renew(&l.total, now)
	key := network(address)
	b := l.addresses[key]
	if b != nil {
		l.renew(b, now)
		if b.count >= l.perAddress {
			return b.start.Add(l.window).Sub(now), false
		}
	}
	if l.total.count >= l.overall && (b == nil || !now.Before(b.knownUntil)) {
		return l.total.start.Add(l.window).Sub(now), false
	}
	if b == nil {
		if b = l.add(key, now); b.count >= l.perAddress {
			return b.start.Add(l.window).Sub(now), false
		}
	}
	b.count++
	l.total.count++
	return 0, true
}

// Succeeded takes back an attempt, where only failures are to be limited.
func (l *Limiter) Succeeded(address string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b := l.addresses[network(address)]
	if b == nil {
		if b = l.addresses[""]; b == nil {
			return
		}
	} else {
		b.knownUntil = now.Add(knownFor)
	}
	b.count = max(0, b.count-1)
	l.total.count = max(0, l.total.count-1)
}

func (l *Limiter) renew(b *bucket, now time.Time) {
	if now.Sub(b.start) >= l.window {
		b.start, b.count = now, 0
	}
}

func (l *Limiter) add(key string, now time.Time) *bucket {
	if len(l.addresses) >= maxAddresses {
		for k, b := range l.addresses {
			if now.Sub(b.start) >= l.window && !now.Before(b.knownUntil) {
				delete(l.addresses, k)
			}
		}
	}
	if len(l.addresses) >= maxAddresses {
		key = ""
	}
	b := l.addresses[key]
	if b == nil {
		b = &bucket{start: now}
		l.addresses[key] = b
	}
	l.renew(b, now)
	return b
}

// network is what counts as one address: with IPv6 everybody has a /64 to choose from.
func network(address string) string {
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return address
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

// Refuse answers a request that has to wait.
func Refuse(w http.ResponseWriter, wait time.Duration) {
	seconds := max(1, int((wait+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"error":"rate_limited"}` + "\n"))
}
