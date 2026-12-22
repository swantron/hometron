package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NetWatch is the "Network health" view: every minute it pings each step on the way out
// of the house (Google Wifi → the ISP's router → the ISP → the internet) so a problem
// can be pinned to one of them; it also watches the Google Wifi units, devices dropping
// off or joining the LAN, Tailscale, and the server's own Wi-Fi link.
type NetWatch struct {
	path   string // <state>/netwatch.jsonl: one line per minute
	lan    *Network
	events *Events

	ping     func(ctx context.Context, host string) Hop
	resolve  func(ctx context.Context) (int, error) // DNS lookup time, ms
	tsStatus func(ctx context.Context) ([]byte, error)
	wifiInfo func(ctx context.Context) ([]byte, error)
	http     *http.Client

	mu       sync.Mutex
	samples  []NetSample // last 24 h, oldest first
	ispHop   string      // first public router on the way out, from traceroute
	ispAt    time.Time
	routers  map[string]*RouterInfo // ip -> Google Wifi unit
	routerAt time.Time
	sweepAt  time.Time         // last full search for units
	unitName map[string]string // ip -> Home-app name
	tail     []TailNode
	tailAt   time.Time
	tsWarned map[string]int // node -> smallest "expires in N days" already announced
	tsErr    string
	link     *LinkInfo
	devices  map[string]*watched // mac -> dropout tracking
	scans    int

	outdoor    func() *float64   // outside temperature, if weather is set up
	meshPath   string            // <state>/mesh.json: Wi-Fi point drop log
	meshLog    []MeshDrop        // newest first
	meshFrom   time.Time         // when point watching began; availability counts from here
	savedUnits map[string]string // units as last written to mesh.json
	meshDown   map[string]*meshState

	meshSick     map[string]*sickState // ip -> is its link to the main unit struggling
	struggles    []MeshDrop            // stretches of a point's link to the main unit going bad, newest first
	struggleFrom time.Time             // when struggles began being kept

	home   string    // the main Google Wifi unit's address: the server's gateway when it's on the home network
	away   bool      // the server is on some other network (its gateway isn't home)
	awayAt time.Time // when it left
}

type meshState struct {
	misses    int
	since     time.Time
	announced bool
	uptime    int64 // before it went missing
}

// Hop is one ping result. Ms is the average round trip; Loss is percent.
type Hop struct {
	Name   string  `json:"name,omitempty"` // Wi-Fi points only
	Host   string  `json:"host,omitempty"`
	Ms     float64 `json:"ms"`
	Jitter float64 `json:"jitter,omitempty"`
	Loss   int     `json:"loss"`
}

func (h Hop) ok() bool { return h.Loss < 100 }

type NetSample struct {
	T        time.Time `json:"t"`
	Wifi     *Hop      `json:"wifi,omitempty"`
	Router   *Hop      `json:"router,omitempty"`
	ISP      *Hop      `json:"isp,omitempty"`
	Internet *Hop      `json:"internet,omitempty"`
	DNSms    int       `json:"dns"`               // -1 when lookups fail
	Points   []Hop     `json:"points,omitempty"`  // each mesh Wi-Fi point (pinging one crosses the mesh link)
	OffHome  bool      `json:"offHome,omitempty"` // the server was on another network, so these hops aren't the house's
	Main     string    `json:"main,omitempty"`    // the main Wi-Fi unit's name, for the words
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

type TailNode struct {
	Name      string     `json:"name"`
	OS        string     `json:"os"`
	Self      bool       `json:"self,omitempty"`
	Online    bool       `json:"online"`
	LastSeen  *time.Time `json:"lastSeen,omitempty"`
	KeyExpiry *time.Time `json:"keyExpiry,omitempty"` // nil: expiry disabled
}

type LinkInfo struct {
	Wired   bool      `json:"wired"`
	Band    string    `json:"band,omitempty"`    // "2.4 GHz" / "5 GHz"
	Channel string    `json:"channel,omitempty"` // "11 (2GHz, 20MHz)"
	Signal  int       `json:"signal,omitempty"`  // dBm
	Noise   int       `json:"noise,omitempty"`
	RateMb  int       `json:"rateMbps,omitempty"`
	At      time.Time `json:"at"`
}

type watched struct {
	name   string
	down   bool
	downAt time.Time
}

func newNetWatch(stateDir string, lan *Network, events *Events) *NetWatch {
	w := &NetWatch{
		path: filepath.Join(stateDir, "netwatch.jsonl"), lan: lan, events: events,
		ping: pingHost, resolve: dnsTime, tsStatus: tailscaleStatus, wifiInfo: airportInfo,
		http:    &http.Client{Timeout: 4 * time.Second},
		routers: map[string]*RouterInfo{}, devices: map[string]*watched{}, tsWarned: map[string]int{},
		meshPath: filepath.Join(stateDir, "mesh.json"), meshDown: map[string]*meshState{},
	}
	w.samples = w.read(time.Now().Add(-24 * time.Hour))
	var saved meshFile
	if b, err := os.ReadFile(w.meshPath); err == nil {
		json.Unmarshal(b, &saved)
	}
	w.meshLog, w.meshFrom = saved.Drops, saved.Since
	w.struggles, w.struggleFrom = saved.Struggles, saved.StrugglesFrom
	w.savedUnits = saved.Units
	w.home = saved.Home
	for ip, name := range saved.Units {
		w.routers[ip] = &RouterInfo{IP: ip, Name: name}
	}
	if w.meshFrom.IsZero() {
		w.meshFrom = time.Now()
	}
	if w.struggleFrom.IsZero() {
		w.backfillStruggles(w.read(time.Now().Add(-7 * 24 * time.Hour)))
	}
	if saved.Since.IsZero() || saved.StrugglesFrom.IsZero() {
		w.saveMesh()
	}
	return w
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

func (w *NetWatch) Run(ctx context.Context) {
	for {
		w.tick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

// tick runs one round: the hop pings every minute, the slower checks less often.
func (w *NetWatch) tick(ctx context.Context, now time.Time) {
	gw := defaultGateway()
	w.mu.Lock()
	needISP := w.ispHop == "" || now.Sub(w.ispAt) > time.Hour
	needRouters := now.Sub(w.routerAt) > 5*time.Minute || w.sweepAt.IsZero() // retry until the first sweep finds the units
	needSlow := now.Sub(w.tailAt) > 10*time.Minute
	w.mu.Unlock()

	if needRouters {
		w.checkRouters(ctx, gw, now)
	}
	if needISP {
		if hop := firstPublicHop(ctx); hop != "" {
			w.mu.Lock()
			w.ispHop, w.ispAt = hop, now
			w.mu.Unlock()
		}
	}
	if needSlow {
		w.checkTailscale(ctx, now)
		w.checkLink(ctx, now)
		w.mu.Lock()
		w.tailAt = now
		w.mu.Unlock()
	}

	w.trackGateway(gw, now)
	w.mu.Lock()
	upstream, isp, away, mainName := "", w.ispHop, w.away, ""
	var points []RouterInfo
	for _, r := range w.routers {
		if r.Root && r.upstream != "" {
			upstream = r.upstream
		}
		if r.Root {
			mainName = r.Name
		}
		if !r.Root {
			points = append(points, *r)
		}
	}
	w.mu.Unlock()
	sort.Slice(points, func(i, j int) bool { return points[i].Name < points[j].Name })

	s := NetSample{T: now.Truncate(time.Second), OffHome: away, Main: mainName}
	var wg sync.WaitGroup
	do := func(dst **Hop, host string) {
		if host == "" {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := w.ping(ctx, host)
			*dst = &h
		}()
	}
	do(&s.Wifi, gw)
	do(&s.Router, upstream)
	do(&s.ISP, isp)
	do(&s.Internet, "1.1.1.1")
	s.Points = make([]Hop, len(points))
	for i, p := range points {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := w.ping(ctx, p.IP)
			h.Name = p.Name
			s.Points[i] = h
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if ms, err := w.resolve(ctx); err == nil {
			s.DNSms = ms
		} else {
			s.DNSms = -1
		}
	}()
	wg.Wait()
	if ctx.Err() != nil {
		return // shutting down: the probes were cut short, not lost
	}
	if s.Internet != nil && !s.Internet.ok() { // 1.1.1.1 alone isn't the internet
		if h := w.ping(ctx, "8.8.8.8"); h.ok() {
			s.Internet = &h
		}
	}
	w.add(s)
	w.trackPoints(ctx, s, now)
	w.trackSick(s, now)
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

func (w *NetWatch) add(s NetSample) {
	w.mu.Lock()
	w.samples = append(w.samples, s)
	cut := s.T.Add(-24 * time.Hour)
	i := 0
	for i < len(w.samples) && w.samples[i].T.Before(cut) {
		i++
	}
	w.samples = w.samples[i:]
	w.mu.Unlock()

	f, err := os.OpenFile(w.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(s)
	f.Write(append(b, '\n'))
}

func (w *NetWatch) read(since time.Time) []NetSample {
	f, err := os.Open(w.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > 8<<20 {
		f.Seek(st.Size()-8<<20, io.SeekStart) // ~9 days of lines at ~0.9 MB a day with four Wi-Fi units
	}
	var out []NetSample
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var s NetSample
		if json.Unmarshal(sc.Bytes(), &s) == nil && !s.T.Before(since) {
			out = append(out, s)
		}
	}
	return out
}

// Diagnose says, in words, what's wrong now (or that nothing is), from the latest sample.
// The first failing step is the culprit: if the Google Wifi answers but the router past
// it doesn't, it's that router, whatever happens further out.
func Diagnose(s NetSample) (ok bool, words string) {
	switch {
	case s.OffHome:
		return false, "The server is on a different Wi-Fi network, not the home Google Wifi, so it can't see the house"
	case lossy(s.Wifi, 100) && upPoint(s, 40) != "":
		return false, upPoint(s, 40) + " can't reach " + mainName(s) + ": anything connected through it is offline, including the server"
	case lossy(s.Wifi, 40) && upPoint(s, 40) != "":
		return false, upPoint(s, 40) + "'s link to " + mainName(s) + " is " + linkWords(s.Wifi.Loss, s.Wifi.Ms) + ": anything connected through it, including the server, has patchy internet"
	case s.Wifi != nil && !s.Wifi.ok():
		return false, "Can't reach the Google Wifi from the server (could be the server's own Wi-Fi)"
	case s.Router != nil && !s.Router.ok() && (s.Internet == nil || !s.Internet.ok()):
		return false, "Google Wifi is fine, but the router it plugs into isn't answering"
	case s.Internet != nil && !s.Internet.ok() && s.ISP != nil && !s.ISP.ok():
		return false, "Your routers are fine; the ISP isn't answering"
	case s.Internet != nil && !s.Internet.ok():
		return false, "Routers and the ISP answer, but the internet beyond doesn't"
	case viaSlow(s) != "":
		v, _ := viaPoint(s)
		return false, v.Name + "'s link to " + mainName(s) + " is " + linkWords(s.Wifi.Loss, s.Wifi.Ms) + ": anything connected through it, including the server, has patchy internet"
	case downPoint(s) != "":
		return false, downPoint(s) + " isn't reachable: devices near it may be offline"
	case s.DNSms < 0:
		return false, "Internet works but name lookups (DNS) fail, so websites won't load"
	case s.Internet != nil && s.Internet.Loss >= 20:
		return false, fmt.Sprintf("Internet is up but dropping %d%% of packets", s.Internet.Loss)
	case s.Internet != nil && s.Internet.Ms > 250:
		return false, fmt.Sprintf("Internet is up but slow to respond (%.0f ms)", s.Internet.Ms)
	}
	return true, "All good"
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

// Shaky says whether this server's own connection lost pings in any minute since t, so
// checks of things out on the internet made then (the sites) say nothing about them.
func (w *NetWatch) Shaky(t time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := len(w.samples) - 1; i >= 0 && !w.samples[i].T.Before(t); i-- {
		s := w.samples[i]
		if !s.OffHome && (lossy(s.Wifi, 20) || lossy(s.Internet, 20)) {
			return true
		}
	}
	return false
}

// cause names where one minute's sample broke: the first step that lost most of its
// pings. local means the problem was inside the house (the internet itself may have
// been fine).
func cause(s NetSample) (why string, local bool) {
	const bad = 40
	switch {
	case s.OffHome:
		return "the server was on a different Wi-Fi network", true
	case lossy(s.Wifi, 100) && upPoint(s, bad) != "":
		return upPoint(s, bad) + " lost its link to " + mainName(s) + " (the server connects through it)", true
	case lossy(s.Wifi, bad) && upPoint(s, bad) != "":
		return upPoint(s, bad) + "'s link to " + mainName(s) + " was dropping traffic (the server connects through it)", true
	case lossy(s.Wifi, bad):
		return "the server lost its Wi-Fi connection", true
	case lossy(s.Router, bad):
		return "the router Google Wifi plugs into stopped answering", false
	case lossy(s.ISP, bad):
		return "the ISP stopped answering", false
	case lossy(s.Internet, bad):
		return "the internet past the ISP stopped answering", false
	}
	return "", false
}

// Blame says what most often broke in the samples from start to end: the reason for an
// outage the internet monitor saw. Empty if the samples don't show one.
func (w *NetWatch) Blame(start, end time.Time) (why string, local bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	count := map[string]int{}
	isLocal := map[string]bool{}
	for _, s := range w.samples {
		if s.T.Before(start.Add(-time.Minute)) || s.T.After(end) {
			continue
		}
		if c, l := cause(s); c != "" {
			count[c]++
			isLocal[c] = l
		}
	}
	best := 0
	for c, n := range count {
		if n > best || (n == best && c < why) {
			why, best = c, n
		}
	}
	return why, isLocal[why]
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

// ---------- Tailscale ----------

func (w *NetWatch) checkTailscale(ctx context.Context, now time.Time) {
	b, err := w.tsStatus(ctx)
	if err != nil {
		w.mu.Lock()
		first := w.tail == nil && w.tsErr == ""
		w.tsErr = err.Error()
		w.mu.Unlock()
		if first {
			log.Printf("tailscale: %v", err)
		}
		return
	}
	nodes, err := parseTailscale(b)
	if err != nil {
		log.Printf("tailscale: %v", err)
		return
	}
	var posts []Event
	w.mu.Lock()
	w.tail = nodes
	for _, n := range nodes {
		if n.KeyExpiry == nil {
			continue
		}
		days := int(n.KeyExpiry.Sub(now).Hours() / 24)
		for _, step := range []int{14, 7, 3, 1} {
			if days <= step && (w.tsWarned[n.Name] == 0 || step < w.tsWarned[n.Name]) {
				w.tsWarned[n.Name] = step
				posts = append(posts, Event{Time: now, DeviceID: "ts:" + n.Name,
					Device: fmt.Sprintf("Tailscale key for %s expires in %d days: disable key expiry in the admin console", n.Name, max(days, 0)), Kind: "network"})
				break
			}
		}
	}
	w.mu.Unlock()
	for _, e := range posts {
		if w.events != nil {
			w.events.Post(e)
		}
	}
}

func parseTailscale(b []byte) ([]TailNode, error) {
	type node struct {
		HostName  string     `json:"HostName"`
		DNSName   string     `json:"DNSName"`
		OS        string     `json:"OS"`
		Online    bool       `json:"Online"`
		LastSeen  time.Time  `json:"LastSeen"`
		KeyExpiry *time.Time `json:"KeyExpiry"`
	}
	var st struct {
		Self node            `json:"Self"`
		Peer map[string]node `json:"Peer"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	conv := func(n node, self bool) TailNode {
		t := TailNode{Name: n.HostName, OS: n.OS, Self: self, Online: n.Online || self}
		if n.LastSeen.Year() > 2000 {
			ls := n.LastSeen
			t.LastSeen = &ls
		}
		if n.KeyExpiry != nil && n.KeyExpiry.Year() > 2000 {
			t.KeyExpiry = n.KeyExpiry
		}
		return t
	}
	out := []TailNode{conv(st.Self, true)}
	for _, p := range st.Peer {
		out = append(out, conv(p, false))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Self != out[j].Self {
			return out[i].Self
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func tailscaleStatus(ctx context.Context) ([]byte, error) {
	for _, bin := range []string{"/Applications/Tailscale.app/Contents/MacOS/Tailscale", "/usr/local/bin/tailscale", "/opt/homebrew/bin/tailscale"} {
		if _, err := os.Stat(bin); err == nil {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "status", "--json")
			// The Mac app's binary only acts as a CLI when it sees a terminal type; under
			// launchd (no TERM) it tries to open the GUI instead.
			cmd.Env = append(os.Environ(), "TERM=dumb")
			out, err := cmd.Output()
			if err == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "{") {
				err = fmt.Errorf("unexpected output: %.60s", out)
			}
			return out, err
		}
	}
	return nil, fmt.Errorf("tailscale CLI not found")
}

// ---------- the server's own link ----------

func (w *NetWatch) checkLink(ctx context.Context, now time.Time) {
	ifName, _, _, err := lanInterface()
	if err != nil {
		return
	}
	l := &LinkInfo{At: now, Wired: true}
	if b, err := w.wifiInfo(ctx); err == nil {
		if wl, ok := parseAirport(b, ifName); ok {
			wl.At = now
			l = wl
		}
	}
	w.mu.Lock()
	w.link = l
	w.mu.Unlock()
}

func airportInfo(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "/usr/sbin/system_profiler", "SPAirPortDataType", "-json").Output()
}

var dbmRE = regexp.MustCompile(`(-?\d+) dBm / (-?\d+) dBm`)

// parseAirport pulls the current network's band, signal and rate for interface ifName
// out of system_profiler's JSON. ok is false if that interface isn't Wi-Fi.
func parseAirport(b []byte, ifName string) (*LinkInfo, bool) {
	var doc struct {
		Data []struct {
			Interfaces []struct {
				Name    string `json:"_name"`
				Current *struct {
					Channel    any    `json:"spairport_network_channel"`
					SignalNois string `json:"spairport_signal_noise"`
					Rate       any    `json:"spairport_network_rate"`
				} `json:"spairport_current_network_information"`
			} `json:"spairport_airport_interfaces"`
		} `json:"SPAirPortDataType"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil, false
	}
	for _, d := range doc.Data {
		for _, ifc := range d.Interfaces {
			if ifc.Name != ifName || ifc.Current == nil {
				continue
			}
			l := &LinkInfo{Channel: fmt.Sprint(ifc.Current.Channel)}
			switch {
			case strings.Contains(l.Channel, "2GHz"):
				l.Band = "2.4 GHz"
			case strings.Contains(l.Channel, "5GHz"):
				l.Band = "5 GHz"
			case strings.Contains(l.Channel, "6GHz"):
				l.Band = "6 GHz"
			}
			if m := dbmRE.FindStringSubmatch(ifc.Current.SignalNois); m != nil {
				l.Signal, _ = strconv.Atoi(m[1])
				l.Noise, _ = strconv.Atoi(m[2])
			}
			switch r := ifc.Current.Rate.(type) {
			case float64:
				l.RateMb = int(r)
			case string:
				l.RateMb, _ = strconv.Atoi(strings.Fields(r + " 0")[0])
			}
			return l, true
		}
	}
	return nil, false
}

// ---------- probes ----------

var (
	lossRE = regexp.MustCompile(`([\d.]+)% packet loss`)
	rttRE  = regexp.MustCompile(`= ([\d.]+)/([\d.]+)/([\d.]+)/([\d.]+) ms`)
)

// pingHost sends 5 pings 0.2 s apart with the system ping (Go's standard library can't
// send ICMP without root).
func pingHost(ctx context.Context, host string) Hop {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "/sbin/ping", "-c", "5", "-i", "0.2", "-t", "4", "-q", host).CombinedOutput()
	h := parsePing(string(out))
	h.Host = host
	return h
}

func parsePing(out string) Hop {
	h := Hop{Loss: 100}
	if m := lossRE.FindStringSubmatch(out); m != nil {
		f, _ := strconv.ParseFloat(m[1], 64)
		h.Loss = int(f + 0.5)
	}
	if m := rttRE.FindStringSubmatch(out); m != nil {
		h.Ms, _ = strconv.ParseFloat(m[2], 64)
		h.Jitter, _ = strconv.ParseFloat(m[4], 64)
		h.Ms, h.Jitter = round(h.Ms), round(h.Jitter)
	}
	return h
}

func round(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

// dnsTime looks up a name through the house's own DNS (Google Wifi → router → ISP),
// which is what every phone and laptop uses.
func dnsTime(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	// A fresh name each time so no cache along the way can answer for a dead upstream.
	name := fmt.Sprintf("hometron-%d.example.com", time.Now().UnixNano()%100000)
	_, err := net.DefaultResolver.LookupHost(ctx, name)
	if dnsErr, ok := err.(*net.DNSError); ok && dnsErr.IsNotFound {
		err = nil // NXDOMAIN came back from a working resolver: that's a success
	}
	return int(time.Since(start).Milliseconds()), err
}

// firstPublicHop finds the ISP's first router with a short traceroute.
func firstPublicHop(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/traceroute", "-n", "-m", "5", "-w", "1", "-q", "1", "1.1.1.1").Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	return parseTraceroute(string(out))
}

func parseTraceroute(out string) string {
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		ip := net.ParseIP(f[1])
		if ip == nil || ip.IsPrivate() || ip.IsLoopback() || ip.Equal(net.ParseIP("1.1.1.1")) {
			continue
		}
		if ip4 := ip.To4(); ip4 != nil && ip4[0] == 100 && ip4[1]&0xC0 == 64 {
			continue // carrier-grade NAT space: still inside the ISP's plumbing, but not "public"
		}
		return ip.String()
	}
	return ""
}

// ---------- view ----------

type NetHealthView struct {
	OK        bool         `json:"ok"`
	Words     string       `json:"words"`
	Now       *NetSample   `json:"now,omitempty"`
	Samples   []NetSample  `json:"samples,omitempty"`
	Routers   []RouterInfo `json:"routers,omitempty"`
	Tailscale []TailNode   `json:"tailscale,omitempty"`
	Link      *LinkInfo    `json:"link,omitempty"`
	Via       *ViaLink     `json:"via,omitempty"`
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

func (w *NetWatch) View(withSamples bool) NetHealthView {
	w.mu.Lock()
	defer w.mu.Unlock()
	v := NetHealthView{OK: true, Words: "Starting up…"}
	if n := len(w.samples); n > 0 {
		last := w.samples[n-1]
		v.Now = &last
		v.OK, v.Words = Diagnose(last)
	}
	if withSamples {
		v.Samples = append([]NetSample(nil), w.samples...)
	}
	now := time.Now()
	for _, r := range w.routers {
		u := *r
		if up := w.routers[u.uplinkIP]; up != nil && !u.Root {
			u.Uplink = up.Name
		}
		if !u.Root {
			for _, d := range w.struggles {
				if d.IP != u.IP || d.Start.Before(now.AddDate(0, 0, -7)) {
					continue
				}
				u.Struggles7++
				if len(u.Struggles) < 8 {
					u.Struggles = append(u.Struggles, d)
				}
			}
			total, okN := 0, 0
			for _, s := range w.samples {
				for _, p := range s.Points {
					if p.Host == u.IP {
						total++
						if p.ok() {
							okN++
						}
						last := p
						u.Ping = &last
					}
				}
			}
			if total > 0 {
				a := 100 * float64(okN) / float64(total)
				u.Avail24 = &a
			}
			var down time.Duration
			for _, d := range w.meshLog {
				if d.IP != u.IP || d.Start.Before(now.AddDate(0, 0, -7)) {
					continue
				}
				u.Drops7++
				down += d.End.Sub(d.Start)
				if len(u.Drops) < 8 {
					u.Drops = append(u.Drops, d)
				}
			}
			if st := w.meshDown[u.IP]; st != nil && st.announced {
				down += now.Sub(st.since)
			}
			from := now.AddDate(0, 0, -7)
			if w.meshFrom.After(from) {
				from = w.meshFrom
			}
			if span := now.Sub(from); span > time.Hour {
				a7 := 100 * (1 - down.Seconds()/span.Seconds())
				u.Avail7 = &a7
			}
		}
		v.Routers = append(v.Routers, u)
	}
	sort.Slice(v.Routers, func(i, j int) bool { return v.Routers[i].Root && !v.Routers[j].Root })
	v.Tailscale = append([]TailNode(nil), w.tail...)
	if w.link != nil {
		l := *w.link
		v.Link = &l
	}
	v.Via = viaLink(w.samples, now)
	return v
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
