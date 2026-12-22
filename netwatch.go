package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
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
