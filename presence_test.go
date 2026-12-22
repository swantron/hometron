package main

import (
	"testing"
	"time"
)

func TestPhoneLike(t *testing.T) {
	for _, c := range []struct {
		h    NetHost
		want bool
	}{
		{NetHost{Private: true, Name: "Android_XG76P2FY.local"}, true},
		{NetHost{Private: true, Name: "Jeremy-iPhone.local"}, true},
		{NetHost{Private: true}, true},                                 // iPhones often have no name
		{NetHost{Private: true, Name: "swantron-m4-air.local"}, false}, // laptops stay home
		{NetHost{Private: true, Self: true}, false},
		{NetHost{Name: "Android.local", Vendor: "Essential Products, Inc."}, false}, // real MAC: a fixed gadget
	} {
		if got := phoneLike(c.h); got != c.want {
			t.Errorf("phoneLike(%+v) = %v", c.h, got)
		}
	}
}

func TestPresenceTransitions(t *testing.T) {
	dir := t.TempDir()
	var posted []Event
	ev := &Events{dir: dir, threads: map[string]int{}, subs: map[chan Event]struct{}{}}
	ev.OnAlert = func(e Event) { posted = append(posted, e) }
	p := newPresence(dir, nil, ev, func(gw string) bool { return gw == "192.168.86.1" })

	t0 := time.Date(2026, 12, 21, 8, 0, 0, 0, time.Local)
	phone := NetHost{MAC: "86:85:97:98:fc:d8", Private: true, Name: "Android_XE5ZYP47.local"}
	scan := func(at time.Time, seen time.Time, gw string) {
		h := phone
		h.LastSeen = seen
		s := NetScan{At: at, Gateway: gw}
		if at.Equal(seen) {
			s.Hosts = []NetHost{h}
		} else {
			s.Gone = []NetHost{h}
		}
		p.OnScan(s)
	}

	scan(t0, t0, "192.168.86.1")
	if e, k := p.Empty(); e || !k {
		t.Fatalf("phone here: empty=%v known=%v", e, k)
	}
	if len(ev.Recent()) != 0 {
		t.Errorf("first scan shouldn't announce anything")
	}
	scan(t0.Add(10*time.Minute), t0, "192.168.86.1") // missed one scan: still home
	if e, _ := p.Empty(); e {
		t.Errorf("one missed scan made the house empty")
	}
	scan(t0.Add(time.Hour), t0, "10.0.0.1") // server on another network: no verdict
	if e, _ := p.Empty(); e {
		t.Errorf("off-home scan emptied the house")
	}
	scan(t0.Add(time.Hour), t0, "192.168.86.1")
	if e, _ := p.Empty(); !e {
		t.Errorf("an hour gone should be empty")
	}
	scan(t0.Add(2*time.Hour), t0.Add(2*time.Hour), "192.168.86.1")
	feed := ev.Recent()
	if len(feed) != 2 || feed[1].Device != "Everyone's out: the house is empty" || feed[0].Device != "Someone's home: Android_XE5ZYP47" {
		t.Errorf("feed = %+v", feed)
	}

	// Restart: the saved state carries over without a fresh announcement.
	p2 := newPresence(dir, nil, ev, nil)
	if e, k := p2.Empty(); e || !k {
		t.Errorf("reloaded state: empty=%v known=%v", e, k)
	}
}
