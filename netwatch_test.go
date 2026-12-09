package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParsePing(t *testing.T) {
	ok := `--- 1.1.1.1 ping statistics ---
5 packets transmitted, 4 packets received, 20.0% packet loss
round-trip min/avg/max/stddev = 21.112/27.594/40.381/7.522 ms`
	if h := parsePing(ok); h.Loss != 20 || h.Ms != 27.6 || h.Jitter != 7.5 {
		t.Errorf("ok = %+v", h)
	}
	dead := "5 packets transmitted, 0 packets received, 100.0% packet loss\n"
	if h := parsePing(dead); h.ok() || h.Ms != 0 {
		t.Errorf("dead = %+v", h)
	}
	if h := parsePing("ping: cannot resolve x: Unknown host"); h.ok() {
		t.Errorf("garbage counted as reachable: %+v", h)
	}
}

func TestDiagnose(t *testing.T) {
	good, bad := &Hop{Ms: 5}, &Hop{Loss: 100}
	cases := []struct {
		s    NetSample
		ok   bool
		want string
	}{
		{NetSample{Wifi: good, Router: good, ISP: good, Internet: good, DNSms: 12}, true, "All good"},
		{NetSample{Wifi: bad, Router: bad, Internet: bad}, false, "Google Wifi from the server"},
		{NetSample{Wifi: good, Router: bad, ISP: bad, Internet: bad}, false, "router it plugs into"},
		{NetSample{Wifi: good, Router: good, ISP: bad, Internet: bad}, false, "ISP isn't answering"},
		{NetSample{Wifi: good, Router: good, ISP: good, Internet: bad}, false, "internet beyond"},
		// ISP routers often ignore pings; with the internet fine that's not a problem.
		{NetSample{Wifi: good, Router: good, ISP: bad, Internet: good}, true, "All good"},
		{NetSample{Wifi: good, Internet: good, DNSms: -1}, false, "DNS"},
		{NetSample{Wifi: good, Internet: &Hop{Ms: 30, Loss: 40}}, false, "40%"},
	}
	for i, c := range cases {
		ok, words := Diagnose(c.s)
		if ok != c.ok || !strings.Contains(words, c.want) {
			t.Errorf("%d: %v %q", i, ok, words)
		}
	}
}

func TestUptimeReport(t *testing.T) {
	now := mustTime(t, "2026-11-30 12:00")
	s := InternetState{Up: true, Watching: now.AddDate(0, 0, -10), Outages: []Outage{
		{Start: now.Add(-2 * time.Hour), End: now.Add(-2*time.Hour + 30*time.Minute)},
		{Start: now.AddDate(0, 0, -9), End: now.AddDate(0, 0, -9).Add(90 * time.Minute)},
	}}
	r := uptimeReport(s, now)
	if r.Outages30 != 2 || r.DownMin30 != 120 {
		t.Errorf("30d = %+v", r)
	}
	// 7 days only includes the 30-minute one.
	if want := 100 * (1 - 30.0/(7*24*60)); r.Up7 < want-0.001 || r.Up7 > want+0.001 {
		t.Errorf("up7 = %v, want %v", r.Up7, want)
	}
	// 30 days only counts the 10 days we've been watching.
	if want := 100 * (1 - 120.0/(10*24*60)); r.Up30 < want-0.001 || r.Up30 > want+0.001 {
		t.Errorf("up30 = %v, want %v", r.Up30, want)
	}
}

func TestOnScanDropoutsAndNewcomers(t *testing.T) {
	e := newTestEvents(t)
	w := &NetWatch{events: e, routers: map[string]*RouterInfo{}, devices: map[string]*watched{}}
	t0 := mustTime(t, "2026-11-23 10:00")
	old := t0.Add(-72 * time.Hour)
	printer := NetHost{IP: "10.0.0.150", MAC: "aa:00:00:00:00:01", Vendor: "HP Inc.", FirstSeen: old, LastSeen: t0}
	switchOff := NetHost{IP: "10.0.0.136", MAC: "aa:00:00:00:00:02", Vendor: "Nintendo Co.,Ltd", FirstSeen: old, LastSeen: t0}
	phone := NetHost{IP: "10.0.0.90", MAC: "da:00:00:00:00:03", Private: true, FirstSeen: t0, LastSeen: t0}

	w.OnScan(NetScan{At: t0, Hosts: []NetHost{printer, switchOff, phone}}) // first scan: never announces
	// 30 minutes later the printer and the Switch are gone; a new real device appears.
	newcomer := NetHost{IP: "10.0.0.77", MAC: "aa:00:00:00:00:04", Vendor: "Shelly", FirstSeen: t0.Add(30 * time.Minute), LastSeen: t0.Add(30 * time.Minute)}
	w.OnScan(NetScan{At: t0.Add(30 * time.Minute), Hosts: []NetHost{newcomer}, Gone: []NetHost{printer, switchOff}})
	w.OnScan(NetScan{At: t0.Add(40 * time.Minute), Gone: []NetHost{printer, switchOff}}) // still gone: no repeat
	printer.LastSeen = t0.Add(3 * time.Hour)
	w.OnScan(NetScan{At: t0.Add(3 * time.Hour), Hosts: []NetHost{printer}})

	var got []string
	for _, ev := range e.Recent() {
		got = append(got, ev.Device)
	}
	want := []string{"Printer is back on the network (gone 3h 0m)", "Printer dropped off the network", "New device joined: Shelly (10.0.0.77)"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("feed = %q", got)
	}
}

func TestParseTailscale(t *testing.T) {
	exp := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	js := `{"Self":{"HostName":"swantron m2 air","OS":"macOS","Online":true,"LastSeen":"0001-01-01T00:00:00Z","KeyExpiry":"2026-12-14T00:00:00Z"},
	 "Peer":{"k1":{"HostName":"Pixel 9a","OS":"android","Online":false,"LastSeen":"2026-11-24T02:20:00Z","KeyExpiry":"2026-12-14T00:00:00Z"},
	         "k2":{"HostName":"swantron m4 air","OS":"macOS","Online":true}}}`
	nodes, err := parseTailscale([]byte(js))
	if err != nil || len(nodes) != 3 {
		t.Fatalf("%v %v", nodes, err)
	}
	if !nodes[0].Self || nodes[0].KeyExpiry == nil || !nodes[0].KeyExpiry.Equal(exp) || nodes[0].LastSeen != nil {
		t.Errorf("self = %+v", nodes[0])
	}
	if nodes[1].Name != "Pixel 9a" || nodes[1].Online || nodes[1].LastSeen == nil || nodes[2].KeyExpiry != nil {
		t.Errorf("peers = %+v", nodes[1:])
	}

	// Expiry warnings at 14, 7, 3, 1 days, each once.
	e := newTestEvents(t)
	w := &NetWatch{events: e, tsWarned: map[string]int{}, tsStatus: func(context.Context) ([]byte, error) { return []byte(js), nil }}
	for _, d := range []int{20, 13, 12, 6, 6, 2} {
		w.checkTailscale(context.Background(), exp.AddDate(0, 0, -d))
	}
	if n := len(e.Recent()); n != 6 { // two nodes × (14, 7, 3)
		t.Errorf("warnings = %d", n)
	}
}

func TestParseAirport(t *testing.T) {
	js := `{"SPAirPortDataType":[{"spairport_airport_interfaces":[{"_name":"en0",
	  "spairport_current_network_information":{"spairport_network_channel":"11 (2GHz, 20MHz)","spairport_signal_noise":"-71 dBm / -94 dBm","spairport_network_rate":28}}]}]}`
	l, ok := parseAirport([]byte(js), "en0")
	if !ok || l.Band != "2.4 GHz" || l.Signal != -71 || l.Noise != -94 || l.RateMb != 28 {
		t.Errorf("link = %+v %v", l, ok)
	}
	if _, ok := parseAirport([]byte(js), "en3"); ok {
		t.Error("ethernet interface treated as Wi-Fi")
	}
}

func TestParseTraceroute(t *testing.T) {
	out := " 1  192.168.86.1  7.563 ms\n 2  192.168.0.1  4.397 ms\n 3  100.64.0.1  9 ms\n 4  203.0.113.9  27.578 ms\n 5  *\n"
	if got := parseTraceroute(out); got != "203.0.113.9" {
		t.Errorf("got %q", got)
	}
}

func TestRouterRestart(t *testing.T) {
	uptime := int64(5000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"software": map[string]any{"softwareVersion": "14150.883.1264", "updateStatus": "idle"},
			"system":   map[string]any{"groupRole": "root", "uptime": uptime},
			"wan":      map[string]any{"online": true, "gatewayIpAddress": "192.168.0.1"},
		})
	}))
	defer srv.Close()
	e := newTestEvents(t)
	w := &NetWatch{events: e, lan: newNetwork(t.TempDir()), http: srv.Client(), routers: map[string]*RouterInfo{}, sweepAt: time.Now()}
	host := strings.TrimPrefix(srv.URL, "http://") // the fake "gateway" is host:port
	now := time.Now()
	w.checkRouters(context.Background(), host, now)
	uptime = 60 // it rebooted
	w.checkRouters(context.Background(), host, now.Add(5*time.Minute))
	v := w.View(false)
	if len(v.Routers) != 1 || !v.Routers[0].Root || v.Routers[0].Name != "Main Wifi" || w.routers[host].upstream != "192.168.0.1" {
		t.Fatalf("routers = %+v", v.Routers)
	}
	if r := e.Recent(); len(r) != 1 || r[0].Device != "Main Wifi restarted" {
		t.Errorf("feed = %+v", r)
	}
}

func TestTickUsesHops(t *testing.T) {
	w := &NetWatch{path: t.TempDir() + "/n.jsonl", lan: newNetwork(t.TempDir()), routers: map[string]*RouterInfo{}, devices: map[string]*watched{},
		tsWarned: map[string]int{}, http: &http.Client{Timeout: time.Millisecond},
		ispHop: "203.0.113.1", ispAt: time.Now(), tailAt: time.Now(), sweepAt: time.Now(), routerAt: time.Now()}
	w.routers["gw"] = &RouterInfo{IP: "gw", Root: true, upstream: "192.168.0.1"}
	pinged := map[string]bool{}
	var mu = make(chan struct{}, 1)
	w.ping = func(_ context.Context, host string) Hop {
		mu <- struct{}{}
		pinged[host] = true
		<-mu
		if host == "1.1.1.1" {
			return Hop{Loss: 100} // Cloudflare down, Google fine: internet is up
		}
		return Hop{Host: host, Ms: 10}
	}
	w.resolve = func(context.Context) (int, error) { return 15, nil }
	w.tick(context.Background(), time.Now())
	v := w.View(true)
	if !v.OK || v.Now.Internet.Host != "8.8.8.8" || !pinged["192.168.0.1"] || !pinged["203.0.113.1"] {
		t.Errorf("view = %+v pinged = %v", v.Now, pinged)
	}
	if got := w.read(time.Now().Add(-time.Hour)); len(got) != 1 {
		t.Errorf("persisted %d samples", len(got))
	}
}

func TestMeshPointDrops(t *testing.T) {
	e := newTestEvents(t)
	cold := 9.0
	uptime := int64(40000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"system": map[string]any{"groupRole": "leaf", "uptime": uptime, "ledAnimation": "CONNECTED"},
			"software": map[string]any{"softwareVersion": "1.56"}})
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	w := &NetWatch{events: e, http: srv.Client(), routers: map[string]*RouterInfo{host: {Name: "Garage Wifi", IP: host, UptimeSec: uptime}},
		meshDown: map[string]*meshState{}, outdoor: func() *float64 { return &cold }, meshFrom: time.Now().Add(-48 * time.Hour)}
	up := Hop{Name: "Garage Wifi", Host: host, Ms: 12}
	down := Hop{Name: "Garage Wifi", Host: host, Loss: 100}
	t0 := time.Now().Add(-30 * time.Minute)
	seq := []Hop{up, down, up, down, down, down, up} // a one-minute blip, then a 3-minute drop
	for i, h := range seq {
		if i == 6 {
			uptime = 90 // it restarted while gone
		}
		ts := t0.Add(time.Duration(i) * time.Minute)
		s := NetSample{T: ts, Points: []Hop{h}}
		w.samples = append(w.samples, s)
		w.trackPoints(context.Background(), s, ts)
	}
	var got []string
	for _, ev := range e.Recent() {
		got = append(got, ev.Device)
	}
	want := "Garage Wifi restarted and is back (gone 3m)|Garage Wifi dropped off the mesh"
	if strings.Join(got, "|") != want {
		t.Errorf("feed = %q", got)
	}
	if len(w.meshLog) != 1 || !w.meshLog[0].Restarted || w.meshLog[0].OutF == nil || *w.meshLog[0].OutF != 9 {
		t.Errorf("log = %+v", w.meshLog)
	}
	if ok, words := Diagnose(NetSample{Wifi: &Hop{Ms: 5}, Internet: &Hop{Ms: 20}, Points: []Hop{down}}); ok || !strings.Contains(words, "Garage Wifi isn't reachable") {
		t.Errorf("diagnose = %v %q", ok, words)
	}
	v := w.View(false)
	u := v.Routers[0]
	if u.Avail24 == nil || *u.Avail24 < 42.8 || *u.Avail24 > 42.9 || u.Drops7 != 1 || u.Avail7 == nil || *u.Avail7 > 99.99 {
		t.Errorf("unit view = %+v avail24=%v avail7=%v", u, deref(u.Avail24), deref(u.Avail7))
	}
}

func deref(f *float64) float64 {
	if f == nil {
		return -1
	}
	return *f
}

// Nov 30: the garage point answered while Main Wifi didn't, so its mesh link broke,
// not the internet. The outage gets that cause and stays out of internet uptime.
func TestBlameGarageLink(t *testing.T) {
	t0 := mustTime(t, "2026-11-30 19:29")
	garage := func(loss int) []Hop { return []Hop{{Name: "Garage Wifi", Host: "192.168.86.25", Ms: 7, Loss: loss}} }
	w := &NetWatch{samples: []NetSample{
		{T: t0.Add(-time.Minute), Wifi: &Hop{Ms: 9}, Internet: &Hop{Ms: 27}, Points: garage(0)},
		{T: t0, Wifi: &Hop{Loss: 80}, Router: &Hop{Loss: 100}, Internet: &Hop{Loss: 80}, Points: garage(0)},
		{T: t0.Add(time.Minute), Wifi: &Hop{Loss: 100}, Internet: &Hop{Loss: 100}, Points: garage(0)},
		{T: t0.Add(2 * time.Minute), Wifi: &Hop{Loss: 20}, Router: &Hop{Loss: 60}, Internet: &Hop{Loss: 80}, Points: garage(0)},
		{T: t0.Add(5 * time.Minute), Wifi: &Hop{Ms: 6}, Internet: &Hop{Ms: 27}, Points: garage(60)},
	}}
	why, local := w.Blame(t0, t0.Add(3*time.Minute))
	if !local || why != "Garage Wifi lost its link to Main Wifi (the server connects through it)" {
		t.Fatalf("blame = %q local=%v", why, local)
	}
	if ok, words := Diagnose(w.samples[2]); ok || !strings.Contains(words, "Garage Wifi can't reach Main Wifi") {
		t.Errorf("diagnose = %q", words)
	}
	o := Outage{Start: t0, End: t0.Add(3 * time.Minute), Cause: why, Local: local}
	if got := outageWords(o); got != "The server was offline 3m: Garage Wifi lost its link to Main Wifi (the server connects through it). The internet itself was likely fine" {
		t.Errorf("words = %q", got)
	}
	r := uptimeReport(InternetState{Up: true, Watching: t0.AddDate(0, 0, -1), Outages: []Outage{o}}, t0.Add(time.Hour))
	if r.Outages30 != 0 || r.Up7 != 100 {
		t.Errorf("a house Wi-Fi outage counted against the internet: %+v", r)
	}
	// The ISP going quiet is the internet, and counts.
	w.samples = []NetSample{{T: t0, Wifi: &Hop{Ms: 5}, Router: &Hop{Ms: 6}, ISP: &Hop{Loss: 100}, Internet: &Hop{Loss: 100}}}
	if why, local := w.Blame(t0, t0.Add(time.Minute)); local || why != "the ISP stopped answering" {
		t.Errorf("isp blame = %q local=%v", why, local)
	}
}

// The server wandering onto another Wi-Fi network: say so once each way, and don't
// report the house's devices as dropped off while it can't see them.
func TestServerLeavesHomeNetwork(t *testing.T) {
	e := newTestEvents(t)
	w := &NetWatch{events: e, routers: map[string]*RouterInfo{}, devices: map[string]*watched{}, home: "192.168.86.1"}
	t0 := mustTime(t, "2026-11-30 20:08")
	w.trackGateway("192.168.86.1", t0.Add(-time.Minute))
	w.trackGateway("192.168.0.1", t0)
	w.trackGateway("192.168.0.1", t0.Add(time.Minute))

	old := t0.Add(-72 * time.Hour)
	printer := NetHost{IP: "192.168.86.150", MAC: "aa:00:00:00:00:01", Vendor: "HP Inc.", FirstSeen: old, LastSeen: t0}
	w.OnScan(NetScan{At: t0, Gateway: "192.168.86.1", Hosts: []NetHost{printer}})
	w.OnScan(NetScan{At: t0.Add(30 * time.Minute), Gateway: "192.168.0.1", Gone: []NetHost{printer}})
	w.trackGateway("192.168.86.1", t0.Add(90*time.Minute))

	var got []string
	for _, ev := range e.Recent() {
		got = append(got, ev.Device)
	}
	want := []string{
		"The server is back on the home Wi-Fi (away 1h 30m)",
		"The server left the home Wi-Fi and joined another network (router 192.168.0.1): it can't see the house until it's back",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("feed = %q", got)
	}
}

// Nov 30 replayed: the server behind the garage point (point fine, Main Wifi gone), then
// on Main Wifi watching the garage link limp along. One alert when it starts struggling,
// none while it stays bad, one when it's been healthy for five minutes.
func TestMeshSickAlerts(t *testing.T) {
	e := newTestEvents(t)
	w := &NetWatch{events: e}
	t0 := mustTime(t, "2026-11-30 19:27")
	g := func(ms float64, loss int) []Hop {
		return []Hop{{Name: "Garage Wifi", Host: "192.168.86.25", Ms: ms, Loss: loss}}
	}
	ok := &Hop{Ms: 9}
	steps := []NetSample{
		{Wifi: ok, Points: g(6, 0)},
		{Wifi: ok, Points: g(8, 0)},
		{Wifi: &Hop{Loss: 80}, Points: g(8, 0)}, // 19:29: behind the point, Main unreachable
		{Wifi: &Hop{Loss: 80}, Points: g(6, 0)},
		{Wifi: &Hop{Loss: 80}, Points: g(7, 0)}, // third bad minute: alert
		{Wifi: ok, Points: g(90, 60)},           // moved to Main; the garage link limps
		{Wifi: ok, Points: g(550, 40)},
		{Wifi: ok, Points: g(0, 100)},
		{Wifi: ok, Points: g(8, 0)},
		{Wifi: ok, Points: g(7, 0)},
		{Wifi: ok, Points: g(6, 0)},
		{Wifi: ok, Points: g(9, 0)},
		{Wifi: ok, Points: g(6, 0)}, // fifth good minute: healthy again
		{Wifi: ok, Points: g(6, 0)},
	}
	for i, s := range steps {
		s.T = t0.Add(time.Duration(i) * time.Minute)
		w.trackSick(s, s.T)
	}
	var got []string
	for _, ev := range e.Recent() {
		if ev.Kind != "mesh" {
			t.Errorf("kind %q", ev.Kind)
		}
		got = append(got, ev.Device)
	}
	if len(got) != 2 || !strings.HasPrefix(got[1], "Garage Wifi's link to Main Wifi is dropping most of its traffic (80% lost)") || got[0] != "Garage Wifi is healthy again (struggled 6m)" {
		t.Errorf("feed = %q", got)
	}
	// A quiet blip (one slow minute) is not an alert; the server's own Wi-Fi failing isn't the point's fault.
	e2 := newTestEvents(t)
	w2 := &NetWatch{events: e2}
	for i, s := range []NetSample{{Wifi: ok, Points: g(300, 0)}, {Wifi: ok, Points: g(6, 0)}, {Wifi: &Hop{Loss: 100}, Points: g(0, 100)},
		{Wifi: &Hop{Loss: 100}, Points: g(0, 100)}, {Wifi: &Hop{Loss: 100}, Points: g(0, 100)}} {
		s.T = t0.Add(time.Duration(i) * time.Minute)
		w2.trackSick(s, s.T)
	}
	// Dec 2, 13:55 and 14:53: every hop slow together (the server's own Wi-Fi), not the garage link.
	slow := func(ms float64) NetSample {
		return NetSample{Wifi: &Hop{Ms: ms}, Internet: &Hop{Ms: ms + 30}, Points: g(ms+10, 0)}
	}
	for i, s := range []NetSample{slow(124), slow(305), slow(391), slow(372), slow(300)} {
		s.T = t0.Add(time.Duration(10+i) * time.Minute)
		w2.trackSick(s, s.T)
	}
	if r := e2.Recent(); len(r) != 0 {
		t.Errorf("false alert: %+v", r)
	}
}

// Dec 5-6 overnight: the server on Office Wifi, whose wireless link to Attic Wifi (the main
// unit) limped for hours. The other points still answered, meshed through Office, so only
// Office is to blame: one alert naming it and the main unit, not one per point.
func TestMeshSickBlamesServersPoint(t *testing.T) {
	e := newTestEvents(t)
	w := &NetWatch{events: e}
	t0 := mustTime(t, "2026-12-05 22:44")
	pts := func(office int) []Hop {
		return []Hop{
			{Name: "Dining Room Wifi", Host: "192.168.86.138", Ms: 10, Loss: 0},
			{Name: "Garage Wifi", Host: "192.168.86.25", Ms: 13, Loss: 0},
			{Name: "Office Wifi", Host: "192.168.86.105", Ms: 5, Loss: office},
		}
	}
	ok := &Hop{Ms: 11}
	var steps []NetSample
	for range 4 {
		steps = append(steps, NetSample{Main: "Attic Wifi", Wifi: &Hop{Ms: 40, Loss: 60}, Points: pts(0)})
	}
	for range 6 {
		steps = append(steps, NetSample{Main: "Attic Wifi", Wifi: ok, Points: pts(0)})
	}
	for i, s := range steps {
		s.T = t0.Add(time.Duration(i) * time.Minute)
		w.trackSick(s, s.T)
	}
	var got []string
	for _, ev := range e.Recent() {
		got = append(got, ev.Device)
	}
	if len(got) != 2 || !strings.HasPrefix(got[1], "Office Wifi's link to Attic Wifi is dropping about half its traffic (60% lost)") || !strings.HasPrefix(got[0], "Office Wifi is healthy again") {
		t.Errorf("feed = %q", got)
	}
	if ok, words := Diagnose(steps[0]); ok || !strings.HasPrefix(words, "Office Wifi's link to Attic Wifi is dropping about half") {
		t.Errorf("diagnose = %q", words)
	}
	// Nothing at all getting through is still "can't reach".
	cut := NetSample{Main: "Attic Wifi", Wifi: &Hop{Loss: 100}, Points: pts(0)}
	if ok, words := Diagnose(cut); ok || !strings.HasPrefix(words, "Office Wifi can't reach Attic Wifi") {
		t.Errorf("diagnose = %q", words)
	}
	if w := sickWords(cut, cut.Points[2], 100, 0); !strings.HasPrefix(w, "Office Wifi can't reach Attic Wifi: anything connected through it (including the server) has no internet") {
		t.Errorf("sickWords = %q", w)
	}
}

// Dec 9, 06:52-07:33: Office answered the server in 10-20 ms all along, but Attic Wifi
// beyond it lost 20-60% and took up to 1.7 s. Minutes with partial loss or a slow main
// unit count against Office's link, the stretch is logged, and the view shows the link.
func TestMeshSickSlowLinkThroughServersPoint(t *testing.T) {
	e := newTestEvents(t)
	w := &NetWatch{events: e}
	t0 := mustTime(t, "2026-12-09 07:28")
	pts := func(office float64) []Hop {
		return []Hop{
			{Name: "Dining Room Wifi", Host: "192.168.86.138", Ms: 40},
			{Name: "Garage Wifi", Host: "192.168.86.25", Ms: 40},
			{Name: "Office Wifi", Host: "192.168.86.105", Ms: office},
		}
	}
	steps := []NetSample{
		{Wifi: &Hop{Ms: 112}, Points: pts(20)},
		{Wifi: &Hop{Ms: 451, Loss: 20}, Points: pts(10)}, // slow and losing a little: bad
		{Wifi: &Hop{Ms: 1749, Loss: 40}, Points: pts(9)}, // bad
		{Wifi: &Hop{Ms: 314, Loss: 60}, Points: pts(14)}, // third bad minute: alert
		{Wifi: &Hop{Ms: 12}, Points: pts(7)},
	}
	for range wellNeed {
		steps = append(steps, NetSample{Wifi: &Hop{Ms: 10}, Points: pts(5)})
	}
	for i := range steps {
		steps[i].Main, steps[i].T = "Attic Wifi", t0.Add(time.Duration(i)*time.Minute)
		w.trackSick(steps[i], steps[i].T)
		w.samples = append(w.samples, steps[i])
	}
	var got []string
	for _, ev := range e.Recent() {
		got = append(got, ev.Device)
	}
	if len(got) != 2 || !strings.HasPrefix(got[1], "Office Wifi's link to Attic Wifi is dropping about half its traffic (40% lost)") ||
		got[0] != "Office Wifi is healthy again (struggled 3m)" {
		t.Errorf("feed = %q", got)
	}
	if len(w.struggles) != 1 || w.struggles[0].IP != "192.168.86.105" || w.struggles[0].Worst != 60 || w.struggles[0].WorstMs != 1749 ||
		w.struggles[0].End.Sub(w.struggles[0].Start) != 3*time.Minute {
		t.Errorf("struggles = %+v", w.struggles)
	}
	if ok, words := Diagnose(steps[1]); ok || !strings.HasPrefix(words, "Office Wifi's link to Attic Wifi is dropping some") {
		t.Errorf("diagnose = %q", words)
	}
	v := viaLink(w.samples, w.samples[len(w.samples)-1].T)
	if v == nil || v.Point != "Office Wifi" || v.Main != "Attic Wifi" || v.Minutes != len(steps) || v.ExtraMs != 5 {
		t.Errorf("via = %+v", v)
	}
	// The server on the main unit itself: no point in between.
	if _, ok := viaPoint(NetSample{Wifi: &Hop{Ms: 3}, Points: pts(9)}); ok {
		t.Error("viaPoint with the server on the main unit")
	}
}

func TestBackfillStruggles(t *testing.T) {
	w := &NetWatch{}
	t0 := mustTime(t, "2026-12-07 21:10")
	var ss []NetSample
	for i := range 12 {
		s := NetSample{T: t0.Add(time.Duration(i) * time.Minute), Wifi: &Hop{Ms: 10},
			Points: []Hop{{Name: "Office Wifi", Host: "192.168.86.105", Ms: 5}}}
		if i >= 2 && i < 7 {
			s.Wifi = &Hop{Ms: 300, Loss: 40}
		}
		ss = append(ss, s)
	}
	w.backfillStruggles(ss[:8]) // still struggling at the end of what's on disk
	if len(w.struggles) != 1 || !w.struggles[0].Start.Equal(t0.Add(2*time.Minute)) || !w.struggles[0].End.Equal(t0.Add(7*time.Minute)) || w.meshSick != nil {
		t.Errorf("struggles = %+v", w.struggles)
	}
}

func TestShaky(t *testing.T) {
	t0 := mustTime(t, "2026-12-06 09:35")
	w := &NetWatch{samples: []NetSample{
		{T: t0, Wifi: &Hop{Loss: 40}, Internet: &Hop{Loss: 40}},
		{T: t0.Add(5 * time.Minute), Wifi: &Hop{}, Internet: &Hop{}},
	}}
	if !w.Shaky(t0.Add(-time.Minute)) || w.Shaky(t0.Add(time.Minute)) {
		t.Error("Shaky")
	}
}
