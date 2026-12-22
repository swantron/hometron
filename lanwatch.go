package main

import (
	"strings"
	"time"
)

// LAN watch: always-on devices dropping off or joining the network, and the server itself
// leaving the home Wi-Fi for another network. Part of NetWatch.

type watched struct {
	name   string
	down   bool
	downAt time.Time
}

// OnHomeNet reports whether a scan with this gateway was taken from the house's own Wi-Fi.
// Until the home gateway is learned, every network counts.
func (w *NetWatch) OnHomeNet(gw string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.home == "" || gw == "" || gw == w.home
}

// trackGateway notices the server moving off the home network (it joined some other
// Wi-Fi) and coming back, and says so in the feed: while it's away hometron can't see
// the house's devices, the Google Wifi units, or the chime speaker.
func (w *NetWatch) trackGateway(gw string, now time.Time) {
	if gw == "" {
		return
	}
	var post *Event
	w.mu.Lock()
	switch {
	case w.home == "":
	case gw != w.home && !w.away:
		w.away, w.awayAt = true, now
		post = &Event{Time: now, DeviceID: "net:server", Kind: "network",
			Device: "The server left the home Wi-Fi and joined another network (router " + gw + "): it can't see the house until it's back"}
	case gw == w.home && w.away:
		w.away = false
		post = &Event{Time: now, DeviceID: "net:server", Kind: "network",
			Device: "The server is back on the home Wi-Fi (away " + shortDur(now.Sub(w.awayAt)) + ")"}
	}
	w.mu.Unlock()
	if post != nil && w.events != nil {
		w.events.Post(*post)
	}
}

// ---------- devices dropping off / joining ----------

// watchVendors are the always-on things worth an alert when they disappear. Phones,
// consoles and TVs come and go all day, so they're left out.
var watchVendors = []string{"Nest Labs", "Google", "Espressif", "The Chamberlain", "HP", "Hewlett"}

// OnScan diffs each LAN scan: a watched device missing for 20+ minutes is "offline",
// its return is "back", and a device never seen before (with a real MAC) is "new".
func (w *NetWatch) OnScan(s NetScan) {
	if s.Error != "" {
		return
	}
	w.mu.Lock()
	if w.home != "" && s.Gateway != "" && s.Gateway != w.home {
		w.mu.Unlock()
		return // the server is on some other network: the house's devices aren't missing, just out of sight
	}
	w.scans++
	first := w.scans == 1
	names := map[string]string{}
	for _, r := range w.routers {
		names[r.IP] = r.Name
	}
	var posts []Event
	for _, h := range s.Hosts {
		d := w.devices[h.MAC]
		if d != nil && d.down {
			posts = append(posts, Event{Time: s.At, DeviceID: "net:" + h.MAC, Device: d.name + " is back on the network (gone " + shortDur(s.At.Sub(d.downAt)) + ")", Kind: "network"})
			d.down = false
		}
		// Brand new to this network. On the very first scan everything looks new if the
		// history file was empty, so skip that one.
		if !first && !h.Private && !h.Self && h.FirstSeen.Equal(h.LastSeen) {
			v := h.Vendor
			if v == "" {
				v = "Unknown maker"
			}
			posts = append(posts, Event{Time: s.At, DeviceID: "net:" + h.MAC, Device: "New device joined: " + v + " (" + h.IP + ")", Kind: "network"})
		}
	}
	for _, g := range s.Gone {
		if _, unit := w.routers[g.IP]; unit {
			continue // Wi-Fi units are watched every minute by trackPoints
		}
		if !watchable(g) || s.At.Sub(g.LastSeen) < 20*time.Minute || s.At.Sub(g.LastSeen) > 24*time.Hour {
			continue
		}
		d := w.devices[g.MAC]
		if d == nil {
			d = &watched{}
			w.devices[g.MAC] = d
		}
		if d.down {
			continue
		}
		d.name = deviceName(g, names)
		d.down, d.downAt = true, g.LastSeen
		if !first { // don't announce what dropped off while hometron was stopped
			posts = append(posts, Event{Time: s.At, DeviceID: "net:" + g.MAC, Device: d.name + " dropped off the network", Kind: "network"})
		}
	}
	w.mu.Unlock()
	for _, e := range posts {
		if w.events != nil {
			w.events.Post(e)
		}
	}
}

func watchable(h NetHost) bool {
	if h.Private || h.FirstSeen.IsZero() || h.LastSeen.Sub(h.FirstSeen) < 24*time.Hour {
		return false // new arrivals have to stick around a day before they count
	}
	for _, v := range watchVendors {
		if strings.HasPrefix(h.Vendor, v) {
			return true
		}
	}
	return h.Tailwind
}

func deviceName(h NetHost, routers map[string]string) string {
	switch {
	case routers[h.IP] != "":
		return routers[h.IP]
	case h.Tailwind || strings.HasPrefix(h.Vendor, "Espressif"):
		return "Tailwind garage opener"
	case strings.HasPrefix(h.Vendor, "HP"), strings.HasPrefix(h.Vendor, "Hewlett"):
		return "Printer"
	case strings.HasPrefix(h.Vendor, "The Chamberlain"):
		return "MyQ garage hub"
	case h.Name != "":
		return h.Name
	case strings.HasPrefix(h.Vendor, "Nest Labs"):
		return "Nest device (" + h.IP + ")"
	}
	return h.Vendor + " (" + h.IP + ")"
}
