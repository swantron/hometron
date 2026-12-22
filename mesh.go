package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// Wi-Fi mesh: whether each Google/Nest Wifi point's link to the main unit is struggling
// (mesh alerts and the "struggles" log), points dropping off the mesh, and the units'
// own status pages (uptime, firmware, restarts). Part of NetWatch.

type meshState struct {
	misses    int
	since     time.Time
	announced bool
	uptime    int64 // before it went missing
}

// MeshDrop is one stretch of a Wi-Fi point being unreachable.
type MeshDrop struct {
	Unit      string    `json:"unit"`
	IP        string    `json:"ip"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end,omitempty"`
	Restarted bool      `json:"restarted,omitempty"` // its uptime reset while it was gone
	OutF      *float64  `json:"outF,omitempty"`      // outside temperature when it dropped
	Struggle  bool      `json:"struggle,omitempty"`  // it stayed up, but its link to the main unit went bad
	Worst     int       `json:"worst,omitempty"`     // struggle: the worst minute's loss, percent
	WorstMs   int       `json:"worstMs,omitempty"`   // struggle: the slowest minute's round trip across the link
}

type RouterInfo struct {
	Name      string    `json:"name"`
	IP        string    `json:"ip"`
	Root      bool      `json:"root,omitempty"`   // the unit plugged into the ISP's router
	Online    *bool     `json:"online,omitempty"` // root only: its WAN is up
	UptimeSec int64     `json:"uptimeSec"`
	Firmware  string    `json:"firmware,omitempty"`
	Updating  bool      `json:"updating,omitempty"`
	LED       string    `json:"led,omitempty"` // the unit's own light state, e.g. CONNECTED
	Seen      time.Time `json:"seen"`

	// Points only: the unit its traffic goes through (from its own status page; only the
	// Nest Wifi routers report it) and whether that link is a cable.
	Uplink      string `json:"uplink,omitempty"`
	UplinkWired bool   `json:"uplinkWired,omitempty"`

	// view only
	Ping       *Hop       `json:"ping,omitempty"`
	Struggles7 int        `json:"struggles7,omitempty"` // bad-link stretches in the last 7 days
	Struggles  []MeshDrop `json:"struggles,omitempty"`  // newest first
	Avail24    *float64   `json:"avail24,omitempty"`    // percent of the last day's minutes it answered
	Avail7     *float64   `json:"avail7,omitempty"`
	Drops7     int        `json:"drops7,omitempty"`
	Drops      []MeshDrop `json:"drops,omitempty"` // newest first

	upstream string // root only: the router it plugs into
	uplinkIP string // points: the unit it connects through
}

// backfillStruggles replays the minutes already on disk through the bad-link tracker, so
// the struggle log starts with the last few days instead of empty. Nothing is announced.
func (w *NetWatch) backfillStruggles(samples []NetSample) {
	for _, s := range samples {
		w.sickStep(s, s.T)
	}
	w.mu.Lock()
	for ip, st := range w.meshSick {
		if d := w.openStruggle(ip); d != nil {
			d.End = st.lastBad.Add(time.Minute)
		}
	}
	w.meshSick = nil
	w.struggleFrom = time.Now()
	w.mu.Unlock()
}

// sickState follows one Wi-Fi point whose link to the main unit may be struggling. A
// struggling link is worse than a dead one: the point keeps broadcasting, so phones and
// laptops near it stay connected to it and get no internet.
type sickState struct {
	recent  []bool // the last few minutes, newest last: was the link bad?
	loss    []int  // the link's loss in those minutes
	ms      []float64
	sick    bool
	since   time.Time
	lastBad time.Time
	good    int // healthy minutes in a row since it got sick
}

const (
	sickWindow = 4 // minutes looked at
	sickNeed   = 3 // bad minutes among them to call the link struggling
	wellNeed   = 5 // healthy minutes in a row to call it fine again
	slowLink   = 150.0
)

// pointBad says whether this minute shows the point's link to the main unit struggling.
// With the server on the main unit, its pings to the point cross that link, so losses or
// slow answers are the link's. With the server connected through the point, the point
// answers but the main unit beyond it doesn't, or answers slowly.
func pointBad(s NetSample, p Hop) bool {
	if lossy(s.Wifi, 40) {
		// Only the point the server connects through is to blame (the others answer by way
		// of it); none answering means the server's own Wi-Fi is down, not a point's link.
		return p.Name == upPoint(s, 40)
	}
	if v, ok := viaPoint(s); ok && v.Host == p.Host {
		// The server connects through this point: the main unit is one link past it.
		return s.Wifi.Loss >= 20 || s.Wifi.Ms-p.Ms > slowLink
	}
	// Slowness counts only beyond the server's own first hop: when the server's Wi-Fi is
	// slow every ping is slow, the point's included, and that isn't the point's link.
	base := 0.0
	if s.Wifi != nil && s.Wifi.ok() {
		base = s.Wifi.Ms
	}
	return p.Loss >= 20 || p.Ms-base > slowLink
}

// serversPoint: the server reaches the main unit through p this minute.
func serversPoint(s NetSample, p Hop) bool {
	if lossy(s.Wifi, 40) {
		return p.Name == upPoint(s, 40)
	}
	v, ok := viaPoint(s)
	return ok && v.Host == p.Host
}

// linkLoss and linkMs are the loss and round trip across p's link to the main unit: for the
// server's own point that's the main unit's answer, for the others their own.
func linkLoss(s NetSample, p Hop) int {
	if serversPoint(s, p) {
		return s.Wifi.Loss
	}
	return p.Loss
}

func linkMs(s NetSample, p Hop) float64 {
	if serversPoint(s, p) {
		if s.Wifi.ok() {
			return s.Wifi.Ms
		}
		return 0
	}
	return p.Ms
}

// linkWords says how bad a link is: "dropping about half its traffic (60% lost)".
func linkWords(loss int, ms float64) string {
	switch {
	case loss >= 100:
		return "down"
	case loss >= 70:
		return fmt.Sprintf("dropping most of its traffic (%d%% lost)", loss)
	case loss >= 35:
		return fmt.Sprintf("dropping about half its traffic (%d%% lost)", loss)
	case loss >= 20:
		return fmt.Sprintf("dropping some of its traffic (%d%% lost)", loss)
	case ms >= 1000:
		return fmt.Sprintf("very slow (%.1f s round trips)", ms/1000)
	}
	return fmt.Sprintf("very slow (%.0f ms round trips)", ms)
}

// sickWords is the alert for a point whose link went bad; loss and ms describe the bad
// minutes that tipped it (average loss, slowest round trip).
func sickWords(s NetSample, p Hop, loss int, ms float64) string {
	fix := "Switch to a hotspot if you need to stay online, or unplug " + p.Name + " for 10 seconds."
	switch {
	case !p.ok():
		return p.Name + " dropped off the mesh. Devices near it should move to another unit; if yours doesn't, switch to a hotspot."
	case serversPoint(s, p) && loss >= 100:
		return p.Name + " can't reach " + mainName(s) + ": anything connected through it (including the server) has no internet. " + fix
	case serversPoint(s, p):
		return p.Name + "'s link to " + mainName(s) + " is " + linkWords(loss, ms) + ": anything connected through it (including the server) has slow, patchy internet. " + fix
	}
	return p.Name + "'s link to " + mainName(s) + " is " + linkWords(loss, ms) + ". Devices connected to it may lose internet without switching. " + fix
}

// trackSick raises a "mesh" alert (pushed to phones) when a point's link has been bad
// for 3 of the last 4 minutes, and another when it's been healthy for 5 in a row. Each
// stretch goes in the struggle log.
func (w *NetWatch) trackSick(s NetSample, now time.Time) {
	posts, changed := w.sickStep(s, now)
	if changed {
		w.saveMesh()
	}
	for _, e := range posts {
		if w.events != nil {
			w.events.Post(e)
		}
	}
}

func (w *NetWatch) sickStep(s NetSample, now time.Time) (posts []Event, changed bool) {
	if s.OffHome {
		return nil, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.meshSick == nil {
		w.meshSick = map[string]*sickState{}
	}
	cut := lossy(s.Wifi, 40) // the server's path to the main unit is broken
	up := upPoint(s, 40)
	for _, p := range s.Points {
		if cut && up != "" && p.Name != up {
			continue // reached by way of the server's own point: this minute says nothing about its link
		}
		st := w.meshSick[p.Host]
		if st == nil {
			st = &sickState{}
			w.meshSick[p.Host] = st
		}
		bad := pointBad(s, p)
		loss, ms := linkLoss(s, p), linkMs(s, p)
		st.recent, st.loss, st.ms = append(st.recent, bad), append(st.loss, loss), append(st.ms, ms)
		if len(st.recent) > sickWindow {
			k := len(st.recent) - sickWindow
			st.recent, st.loss, st.ms = st.recent[k:], st.loss[k:], st.ms[k:]
		}
		if bad {
			st.lastBad = now
		}
		n, first, sum, worst, slowest := 0, -1, 0, 0, 0.0
		for i, b := range st.recent {
			if !b {
				continue
			}
			n++
			if first < 0 {
				first = i
			}
			sum += st.loss[i]
			worst = max(worst, st.loss[i])
			slowest = max(slowest, st.ms[i])
		}
		switch {
		case !st.sick && n >= sickNeed:
			st.sick, st.good = true, 0
			st.since = now.Add(-time.Duration(len(st.recent)-1-first) * time.Minute)
			posts = append(posts, Event{Time: now, DeviceID: "mesh:" + p.Host, Kind: "mesh", Device: sickWords(s, p, (sum+n/2)/n, slowest)})
			w.struggles = append([]MeshDrop{{Unit: p.Name, IP: p.Host, Start: st.since, Struggle: true, Worst: worst, WorstMs: int(slowest)}}, w.struggles...)
			if len(w.struggles) > 300 {
				w.struggles = w.struggles[:300]
			}
			changed = true
		case st.sick && bad:
			st.good = 0
			if d := w.openStruggle(p.Host); d != nil {
				d.Worst, d.WorstMs = max(d.Worst, loss), max(d.WorstMs, int(ms))
			}
		case st.sick:
			if st.good++; st.good >= wellNeed {
				st.sick, st.recent, st.loss, st.ms = false, nil, nil, nil
				end := st.lastBad.Add(time.Minute)
				if d := w.openStruggle(p.Host); d != nil {
					d.End = end
				}
				changed = true
				posts = append(posts, Event{Time: now, DeviceID: "mesh:" + p.Host, Kind: "mesh",
					Device: p.Name + " is healthy again (struggled " + shortDur(end.Sub(st.since)) + ")"})
			}
		}
	}
	return posts, changed
}

// openStruggle is the point's struggle still under way, if any. Holds w.mu.
func (w *NetWatch) openStruggle(ip string) *MeshDrop {
	for i := range w.struggles {
		if w.struggles[i].IP == ip {
			if w.struggles[i].End.IsZero() {
				return &w.struggles[i]
			}
			return nil
		}
	}
	return nil
}

// trackPoints turns per-minute pings of each Wi-Fi point into drops: two missed minutes
// in a row is "dropped off the mesh"; when it answers again we check its uptime to tell
// a restart from a lost link, and log both with the outside temperature.
func (w *NetWatch) trackPoints(ctx context.Context, s NetSample, now time.Time) {
	var posts []Event
	for _, p := range s.Points {
		w.mu.Lock()
		st := w.meshDown[p.Host]
		if st == nil {
			st = &meshState{}
			w.meshDown[p.Host] = st
		}
		if r := w.routers[p.Host]; r != nil && st.misses == 0 {
			st.uptime = r.UptimeSec
		}
		w.mu.Unlock()

		if !p.ok() {
			w.mu.Lock()
			if st.misses == 0 {
				st.since = s.T
			}
			st.misses++
			if st.misses == 2 && !st.announced {
				st.announced = true
				posts = append(posts, Event{Time: now, DeviceID: "mesh:" + p.Host, Device: p.Name + " dropped off the mesh", Kind: "network"})
			}
			w.mu.Unlock()
			continue
		}
		if st.misses == 0 {
			continue
		}
		w.mu.Lock()
		was := *st
		*st = meshState{}
		w.mu.Unlock()
		if !was.announced {
			continue // a single missed minute: not worth a log entry
		}
		// Back: did it restart? Ask it for its uptime now.
		restarted := false
		if stt, err := w.routerStatus(ctx, p.Host); err == nil {
			gone := now.Sub(was.since).Seconds()
			restarted = (was.uptime > 0 && stt.System.Uptime < was.uptime) || float64(stt.System.Uptime) < gone+120
			w.mu.Lock()
			if r := w.routers[p.Host]; r != nil {
				r.UptimeSec, r.LED = stt.System.Uptime, stt.System.LedAnimation
			}
			w.mu.Unlock()
		}
		d := MeshDrop{Unit: p.Name, IP: p.Host, Start: was.since, End: s.T, Restarted: restarted}
		if w.outdoor != nil {
			d.OutF = w.outdoor()
		}
		w.mu.Lock()
		w.meshLog = append([]MeshDrop{d}, w.meshLog...)
		if len(w.meshLog) > 300 {
			w.meshLog = w.meshLog[:300]
		}
		w.mu.Unlock()
		w.saveMesh()
		msg := p.Name + " is back on the mesh (gone " + shortDur(d.End.Sub(d.Start)) + ")"
		if restarted {
			msg = p.Name + " restarted and is back (gone " + shortDur(d.End.Sub(d.Start)) + ")"
		}
		posts = append(posts, Event{Time: now, DeviceID: "mesh:" + p.Host, Device: msg, Kind: "network"})
	}
	for _, e := range posts {
		if w.events != nil {
			w.events.Post(e)
		}
	}
}

type meshFile struct {
	Since time.Time         `json:"since"`
	Drops []MeshDrop        `json:"drops"`
	Units map[string]string `json:"units,omitempty"` // ip -> name: the points to watch from the first minute after a restart
	Home  string            `json:"home,omitempty"`  // the main unit's address, so a restart knows the home network

	Struggles     []MeshDrop `json:"struggles,omitempty"`
	StrugglesFrom time.Time  `json:"strugglesFrom,omitempty"`
}

func (w *NetWatch) saveMesh() {
	w.mu.Lock()
	w.savedUnits = w.unitList()
	b, _ := json.MarshalIndent(meshFile{Since: w.meshFrom, Drops: w.meshLog, Units: w.unitList(), Home: w.home,
		Struggles: w.struggles, StrugglesFrom: w.struggleFrom}, "", " ")
	w.mu.Unlock()
	if w.meshPath != "" {
		os.WriteFile(w.meshPath, b, 0o600)
	}
}

func downPoint(s NetSample) string {
	for _, p := range s.Points {
		if !p.ok() {
			return p.Name
		}
	}
	return ""
}

// lossy: the hop was probed and lost at least pct percent.
func lossy(h *Hop, pct int) bool { return h != nil && h.Loss >= pct }

// upPoint is the Wi-Fi point the server connects through, found when the main unit stops
// answering but points still do: the server can only reach a point without the main unit
// by way of its own, so that point's link to the main unit is what failed. Other points
// may answer too (meshed through the server's point), but the server's own answers fastest.
func upPoint(s NetSample, pct int) string {
	best := -1
	for i, p := range s.Points {
		if p.Loss < pct && (best < 0 || p.Ms < s.Points[best].Ms) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return s.Points[best].Name
}

// viaPoint is the Wi-Fi point the server connects through: the fastest point to answer,
// when it answers faster than the main unit (pings to the main unit cross its link) or
// the main unit isn't answering. ok is false when the server is on the main unit itself.
func viaPoint(s NetSample) (Hop, bool) {
	if s.Wifi == nil {
		return Hop{}, false
	}
	best := -1
	for i, p := range s.Points {
		if p.Loss < 40 && (best < 0 || p.Ms < s.Points[best].Ms) {
			best = i
		}
	}
	if best < 0 {
		return Hop{}, false
	}
	p := s.Points[best]
	return p, lossy(s.Wifi, 40) || p.Ms < s.Wifi.Ms
}

// viaSlow names the server's point when its link to the main unit is losing some pings
// or slow this minute (but not so broken that the main unit stops answering).
func viaSlow(s NetSample) string {
	v, ok := viaPoint(s)
	if !ok || lossy(s.Wifi, 40) {
		return ""
	}
	if s.Wifi.Loss >= 20 || s.Wifi.Ms-v.Ms > slowLink {
		return v.Name
	}
	return ""
}

// mainName is the main Wi-Fi unit's name as of the sample.
func mainName(s NetSample) string {
	if s.Main != "" {
		return s.Main
	}
	return "Main Wifi"
}

// ---------- Google Wifi units ----------

// checkRouters reads each Google/Nest Wifi unit's local status page (no login needed):
// uptime, firmware, and for the main unit whether its internet side is up. A drop in
// uptime means the unit restarted, which goes in the feed.
func (w *NetWatch) checkRouters(ctx context.Context, gw string, now time.Time) {
	w.mu.Lock()
	full := now.Sub(w.sweepAt) > time.Hour
	candidates := map[string]bool{}
	for ip := range w.routers {
		candidates[ip] = true
	}
	w.mu.Unlock()
	if gw != "" {
		candidates[gw] = true
	}
	hosts := w.lan.Last().Hosts
	if full && len(hosts) > 0 { // hourly (once the first LAN scan is in): find units, refresh names
		for _, h := range hosts {
			if strings.HasPrefix(h.Vendor, "Google") || strings.HasPrefix(h.Vendor, "Nest") {
				candidates[h.IP] = true
			}
		}
		names := map[string]string{}
		for n, a := range discoverCast(ctx, hosts) {
			names[a] = n // points answer Cast's name query with their Home-app name
		}
		w.mu.Lock()
		w.unitName, w.sweepAt = names, now
		w.mu.Unlock()
	}
	for ip := range candidates {
		st, err := w.routerStatus(ctx, ip)
		if err != nil {
			continue
		}
		w.mu.Lock()
		names := w.unitName
		w.mu.Unlock()
		w.mu.Lock()
		r := w.routers[ip]
		if r == nil {
			r = &RouterInfo{IP: ip}
			w.routers[ip] = r
		}
		restarted := r.UptimeSec > 0 && st.System.Uptime < r.UptimeSec
		r.Root = st.System.GroupRole == "root" || ip == gw
		learned := false
		if r.Root && ip == gw && w.home != ip {
			w.home, learned = ip, true
		}
		r.UptimeSec, r.Firmware, r.Seen = st.System.Uptime, st.Software.SoftwareVersion, now
		r.Updating = st.Software.UpdateStatus != "" && st.Software.UpdateStatus != "idle"
		r.LED = st.System.LedAnimation
		r.upstream, r.uplinkIP, r.UplinkWired = "", "", false
		if !r.Root && net.ParseIP(st.WAN.GatewayIPAddress) != nil {
			r.uplinkIP, r.UplinkWired = st.WAN.GatewayIPAddress, st.WAN.EthernetLink
		}
		if r.Root {
			on := st.WAN.Online
			r.Online = &on
			if g := net.ParseIP(st.WAN.GatewayIPAddress); g != nil && g.IsPrivate() {
				r.upstream = g.String()
			}
		}
		switch {
		case names[ip] != "":
			r.Name = titleCase(names[ip])
		case r.Name != "" && r.Name != "Main Wifi" && !strings.HasPrefix(r.Name, "Wifi point "):
			// keep the name from the last sweep or mesh.json; Nest Wifi routers (the main
			// unit, or one used as a point) don't answer Cast, so mesh.json is where they get one
		case r.Root:
			r.Name = "Main Wifi"
		default:
			r.Name = "Wifi point " + ip
		}
		name := r.Name
		w.mu.Unlock()
		if learned {
			w.saveMesh()
		}
		w.mu.Lock()
		missing := w.meshDown[ip] != nil && w.meshDown[ip].misses > 0
		w.mu.Unlock()
		if restarted && !missing && w.events != nil { // a point coming back after a drop is reported by trackPoints
			w.events.Post(Event{Time: now, DeviceID: "net:" + ip, Device: name + " restarted", Kind: "network"})
		}
	}
	w.mu.Lock()
	w.routerAt = now
	changed := fmt.Sprint(w.unitList()) != fmt.Sprint(w.savedUnits)
	w.mu.Unlock()
	if changed {
		w.saveMesh()
	}
}

// unitList is the known Wi-Fi units by ip. Holds w.mu.
func (w *NetWatch) unitList() map[string]string {
	m := map[string]string{}
	for ip, r := range w.routers {
		m[ip] = r.Name
	}
	return m
}

type gwifiStatus struct {
	Software struct {
		SoftwareVersion string `json:"softwareVersion"`
		UpdateStatus    string `json:"updateStatus"`
	} `json:"software"`
	System struct {
		GroupRole    string `json:"groupRole"`
		Uptime       int64  `json:"uptime"`
		LedAnimation string `json:"ledAnimation"`
	} `json:"system"`
	WAN struct {
		Online           bool   `json:"online"`
		GatewayIPAddress string `json:"gatewayIpAddress"`
		EthernetLink     bool   `json:"ethernetLink"`
	} `json:"wan"`
}

func (w *NetWatch) routerStatus(ctx context.Context, ip string) (gwifiStatus, error) {
	var st gwifiStatus
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+ip+"/api/v1/status", nil)
	res, err := w.http.Do(req)
	if err != nil {
		return st, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return st, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&st); err != nil {
		return st, err
	}
	if st.System.Uptime == 0 && st.Software.SoftwareVersion == "" {
		return st, fmt.Errorf("not a Google Wifi")
	}
	return st, nil
}

func titleCase(s string) string {
	parts := strings.Fields(s)
	for i, p := range parts {
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

// ViaLink is the link from the point the server connects through to the main unit, over
// the last hour: how much longer the main unit takes to answer than the point, and the
// pings lost on the way.
type ViaLink struct {
	Point   string  `json:"point"`
	Main    string  `json:"main"`
	ExtraMs float64 `json:"extraMs"`
	Loss    float64 `json:"loss"`
	Minutes int     `json:"minutes"`
}

// viaLink sums up the last hour of the server's point's link, if the server is on a point.
func viaLink(samples []NetSample, now time.Time) *ViaLink {
	if len(samples) == 0 {
		return nil
	}
	cur, ok := viaPoint(samples[len(samples)-1])
	if !ok {
		return nil
	}
	var extra []float64
	loss, n := 0, 0
	for i := len(samples) - 1; i >= 0 && samples[i].T.After(now.Add(-time.Hour)); i-- {
		s := samples[i]
		v, ok := viaPoint(s)
		if !ok || v.Host != cur.Host || s.OffHome {
			continue
		}
		n++
		loss += s.Wifi.Loss
		if s.Wifi.ok() {
			extra = append(extra, max(0, s.Wifi.Ms-v.Ms))
		}
	}
	if n == 0 {
		return nil
	}
	sort.Float64s(extra)
	l := &ViaLink{Point: cur.Name, Main: mainName(samples[len(samples)-1]), Loss: round(float64(loss) / float64(n)), Minutes: n}
	if len(extra) > 0 {
		l.ExtraMs = round(extra[len(extra)/2])
	}
	return l
}
