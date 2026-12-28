package ratelimit

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func newClock() *clock { return &clock{time.UnixMilli(1_798_000_000_000)} }

func TestTake_PerAddress(t *testing.T) {
	c := newClock()
	l := New(time.Minute, 2, 100, c.Now)
	for i := range 2 {
		if _, ok := l.Take("192.0.2.1"); !ok {
			t.Fatalf("attempt %d refused", i)
		}
	}
	c.now = c.now.Add(20 * time.Second)
	if wait, ok := l.Take("192.0.2.1"); ok || wait != 40*time.Second {
		t.Errorf("third: %v, %v", wait, ok)
	}
	if _, ok := l.Take("192.0.2.2"); !ok {
		t.Error("another address was refused")
	}
	c.now = c.now.Add(40 * time.Second)
	if _, ok := l.Take("192.0.2.1"); !ok {
		t.Error("refused after the window")
	}
}

func TestTake_IPv6CountsByNetwork(t *testing.T) {
	l := New(time.Minute, 1, 100, newClock().Now)
	l.Take("2001:db8:1:2::1")
	if _, ok := l.Take("2001:db8:1:2:ffff::9"); ok {
		t.Error("another address of the same /64 has its own limit")
	}
	if _, ok := l.Take("2001:db8:1:3::1"); !ok {
		t.Error("another network was refused")
	}
	l.Take("192.0.2.1")
	if _, ok := l.Take("::ffff:192.0.2.1"); ok {
		t.Error("an IPv4 address written as IPv6 has its own limit")
	}
}

func TestTake_OverallSparesTheKnown(t *testing.T) {
	c := newClock()
	l := New(time.Minute, 5, 10, c.Now)
	l.Take("192.0.2.1")
	l.Succeeded("192.0.2.1")
	for i := range 10 {
		if _, ok := l.Take(fmt.Sprintf("198.51.100.%d", i)); !ok {
			t.Fatalf("attempt %d refused: the success was counted", i)
		}
	}
	if wait, ok := l.Take("203.0.113.1"); ok || wait != time.Minute {
		t.Errorf("a stranger over the overall limit: %v, %v", wait, ok)
	}
	for range 5 {
		if _, ok := l.Take("192.0.2.1"); !ok {
			t.Fatal("others locked out an address that succeeded before")
		}
	}
	if _, ok := l.Take("192.0.2.1"); ok {
		t.Error("it has no limit of its own")
	}
	c.now = c.now.Add(knownFor + time.Minute)
	for i := range 10 {
		l.Take(fmt.Sprintf("198.51.100.%d", i))
	}
	if _, ok := l.Take("192.0.2.1"); ok {
		t.Error("it is known for ever")
	}
}

func TestTake_MemoryIsBounded(t *testing.T) {
	c := newClock()
	l := New(time.Minute, 3, 1<<30, c.Now)
	for i := range 3 * maxAddresses {
		l.Take(fmt.Sprintf("10.%d.%d.%d", i>>16, i>>8&255, i&255))
	}
	if n := len(l.addresses); n > maxAddresses+1 {
		t.Fatalf("%d addresses kept", n)
	}
	if _, ok := l.Take("203.0.113.9"); ok {
		t.Error("the shared bucket has no limit")
	}
	c.now = c.now.Add(time.Minute)
	if _, ok := l.Take("203.0.113.9"); !ok || len(l.addresses) != 1 {
		t.Errorf("old ones weren't forgotten: %v, %d left", ok, len(l.addresses))
	}
}

func TestRefuse_RoundsUp(t *testing.T) {
	w := httptest.NewRecorder()
	Refuse(w, 1500*time.Millisecond)
	if w.Code != 429 || w.Header().Get("Retry-After") != "2" || w.Body.String() != `{"error":"rate_limited"}`+"\n" {
		t.Errorf("%d %v %q", w.Code, w.Header(), w.Body)
	}
}
