package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Presence works out whether anyone is home from the phones on the Wi-Fi, so nobody has
// to tap anything. A phone uses a private (randomized) MAC that stays fixed on this
// network, and usually either no mDNS name or one like "Android_XG76P2FY" or
// "Jeremy-iPhone". Laptops ("swantron-m4-air") stay home all day and would make the house
// look occupied, so they don't count unless someone marks them.
//
// If any device is marked Home on the Network page, exactly those count instead of the
// automatic guess.
type Presence struct {
	names  *Names
	events *Events
	onHome func(gateway string) bool // the server is on the house's Wi-Fi (not some other network)
	path   string                    // <state>/presence.json: state across restarts

	mu      sync.Mutex
	state   presenceState
	devices []PresenceDevice
	auto    bool
	scanned bool
}

type presenceState struct {
	Known    bool      `json:"known"`
	Occupied bool      `json:"occupied"`
	Since    time.Time `json:"since"`
}

type PresenceDevice struct {
	MAC      string    `json:"mac"`
	Title    string    `json:"title"`
	Person   string    `json:"person,omitempty"`
	Here     bool      `json:"here"`
	LastSeen time.Time `json:"lastSeen"`
}

type PresenceView struct {
	Known    bool             `json:"known"`           // there's something to count, seen from the home Wi-Fi
	Occupied bool             `json:"occupied"`        // someone's home
	Since    time.Time        `json:"since,omitzero"`  // in this state since
	Auto     bool             `json:"auto"`            // counting phones automatically (nothing marked Home)
	Devices  []PresenceDevice `json:"devices"`         // what counts, here first
	Stale    bool             `json:"stale,omitempty"` // no scan from the home Wi-Fi yet
}

// presentWindow: a phone that hasn't answered for this long has left. Phones doze and
// skip a scan now and then; the ARP cache adds up to 20 minutes on top.
const presentWindow = 20 * time.Minute

var phoneName = regexp.MustCompile(`(?i)android|iphone|pixel|galaxy|oneplus|motorola|moto-`)

// phoneLike guesses whether a host is somebody's phone.
func phoneLike(h NetHost) bool {
	if h.Self || h.Gateway || !h.Private {
		return false
	}
	name := strings.TrimSuffix(h.Name, ".local")
	return name == "" || phoneName.MatchString(name)
}

func newPresence(stateDir string, names *Names, events *Events, onHome func(string) bool) *Presence {
	p := &Presence{names: names, events: events, onHome: onHome, path: filepath.Join(stateDir, "presence.json")}
	if err := readJSON(p.path, &p.state); err != nil && !os.IsNotExist(err) {
		log.Printf("presence: %v", err)
	}
	return p
}

// OnScan updates who's home from a finished LAN scan.
func (p *Presence) OnScan(s NetScan) {
	if s.Error != "" || (p.onHome != nil && !p.onHome(s.Gateway)) {
		return // the server can't see the house right now; don't call it empty
	}
	marked := map[string]Alias{}
	if p.names != nil {
		for mac, a := range p.names.View().Devices {
			if a.Home {
				marked[mac] = a
			}
		}
	}
	auto := len(marked) == 0
	var devs []PresenceDevice
	add := func(h NetHost) {
		a, ok := marked[normMAC(h.MAC)]
		if auto && !phoneLike(h) || !auto && !ok {
			return
		}
		if s.At.Sub(h.LastSeen) > 3*24*time.Hour { // long gone (a guest's phone)
			return
		}
		title := a.Name
		if title == "" {
			title = strings.TrimSuffix(h.Name, ".local")
		}
		if title == "" {
			title = "Phone …" + strings.ToUpper(strings.ReplaceAll(h.MAC, ":", "")[8:])
		}
		devs = append(devs, PresenceDevice{MAC: h.MAC, Title: title, Person: a.Person,
			Here: s.At.Sub(h.LastSeen) <= presentWindow, LastSeen: h.LastSeen})
	}
	for _, h := range s.Hosts {
		add(h)
	}
	for _, h := range s.Gone {
		add(h)
	}
	sort.Slice(devs, func(i, j int) bool {
		if devs[i].Here != devs[j].Here {
			return devs[i].Here
		}
		return devs[i].LastSeen.After(devs[j].LastSeen)
	})

	occupied, who := false, ""
	for _, d := range devs {
		if d.Here {
			occupied = true
			if who == "" {
				who = d.Title
				if d.Person != "" {
					who = d.Person
				}
			}
		}
	}
	known := len(devs) > 0

	var post *Event
	p.mu.Lock()
	first := !p.scanned
	p.scanned, p.devices, p.auto = true, devs, auto
	prev := p.state
	switch {
	case !known:
		p.state = presenceState{}
	case prev.Known && prev.Occupied == occupied:
		// no change
	case first || !prev.Known:
		// Just started, or something to count just appeared: take the state as it is now
		// without announcing it (when it really changed is unknown).
		p.state = presenceState{Known: true, Occupied: occupied, Since: s.At}
	default:
		p.state = presenceState{Known: true, Occupied: occupied, Since: s.At}
		if occupied {
			post = &Event{Time: s.At, DeviceID: "presence:house", Kind: "presence", Device: "Someone's home: " + who}
		} else {
			post = &Event{Time: s.At, DeviceID: "presence:house", Kind: "presence", Device: "Everyone's out: the house is empty"}
		}
	}
	st := p.state
	p.mu.Unlock()

	if st != prev {
		b, _ := json.Marshal(st)
		if err := os.WriteFile(p.path, b, 0o600); err != nil {
			log.Printf("presence: %v", err)
		}
	}
	if post != nil && p.events != nil {
		p.events.Post(*post)
	}
}

// Empty reports whether the house is empty, and whether that's known at all.
func (p *Presence) Empty() (empty, known bool) {
	if p == nil {
		return false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Known && !p.state.Occupied, p.state.Known
}

func (p *Presence) View() PresenceView {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := PresenceView{Known: p.state.Known, Occupied: p.state.Occupied, Since: p.state.Since, Auto: p.auto,
		Devices: append([]PresenceDevice{}, p.devices...), Stale: !p.scanned}
	if !p.scanned {
		v.Auto = true
	}
	return v
}
