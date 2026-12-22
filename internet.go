package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Internet checks the connection every minute and keeps the outage history. Speed tests
// run in a browser (see RecordSpeed): the server is on Wi-Fi too weak to measure it.
type Internet struct {
	path   string // <state>/internet.json: outage history and speed tests
	events *Events
	dial   func(ctx context.Context, addr string) error

	mu     sync.Mutex
	state  InternetState
	downAt time.Time // first failed check of a possible outage

	// blame says why the server was offline from start to end (NetWatch.Blame); local
	// means the break was inside the house and the internet itself was likely fine.
	blame func(start, end time.Time) (why string, local bool)
}

type InternetState struct {
	Up        bool      `json:"up"`
	Since     time.Time `json:"since"`
	LatencyMs int       `json:"latencyMs,omitempty"`
	Speeds    []Speed   `json:"speeds,omitempty"`  // browser speed tests, newest first
	Outages   []Outage  `json:"outages,omitempty"` // newest first
	Checked   time.Time `json:"checked"`
	Watching  time.Time `json:"watching"` // monitoring began; uptime only counts from here

	Report *UptimeReport `json:"report,omitempty"` // computed for the view
}

type Speed struct {
	At     time.Time `json:"at"`
	Down   float64   `json:"down"`         // Mbps
	Up     float64   `json:"up,omitempty"` // Mbps
	PingMs float64   `json:"pingMs,omitempty"`
	By     string    `json:"by,omitempty"` // which device ran it ("Mac Chrome")
	Where  string    `json:"where,omitempty"`
}

type UptimeReport struct {
	Up7       float64   `json:"up7"`
	Up30      float64   `json:"up30"`
	Outages30 int       `json:"outages30"`
	DownMin30 int       `json:"downMin30"`
	Since     time.Time `json:"since"`
}

type Outage struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Cause string    `json:"cause,omitempty"` // where it broke, from the hop pings
	Local bool      `json:"local,omitempty"` // inside the house (Wi-Fi), not the internet: left out of uptime
}

func newInternet(stateDir string, events *Events) *Internet {
	in := &Internet{path: filepath.Join(stateDir, "internet.json"), events: events}
	in.dial = func(ctx context.Context, addr string) error {
		c, err := (&net.Dialer{Timeout: 4 * time.Second}).DialContext(ctx, "tcp", addr)
		if err == nil {
			c.Close()
		}
		return err
	}
	if b, err := os.ReadFile(in.path); err == nil {
		json.Unmarshal(b, &in.state)
	}
	if in.state.Watching.IsZero() {
		in.state.Watching = time.Now()
	}
	return in
}

func (in *Internet) Run(ctx context.Context) {
	in.explainPast()
	in.check(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
		in.check(ctx, time.Now())
	}
}

// check: up if either of two big anycast services answers on 443. Two failures in a row
// (two minutes) count as an outage, so one dropped packet doesn't.
func (in *Internet) check(ctx context.Context, now time.Time) {
	start := time.Now()
	up := false
	for _, addr := range []string{"1.1.1.1:443", "8.8.8.8:443"} {
		if in.dial(ctx, addr) == nil {
			up = true
			break
		}
	}
	lat := int(time.Since(start).Milliseconds())
	if ctx.Err() != nil {
		return // shutting down, not offline
	}

	in.mu.Lock()
	was := in.state.Up
	firstRun := in.state.Checked.IsZero()
	in.state.Checked = now
	if up {
		in.state.LatencyMs = lat
	}
	var outage *Outage
	switch {
	case firstRun:
		in.state.Up, in.state.Since = up, now
	case up && !was:
		o := Outage{Start: in.state.Since, End: now}
		if in.blame != nil {
			in.mu.Unlock() // Blame takes NetWatch's lock; don't hold ours across it
			o.Cause, o.Local = in.blame(o.Start, o.End)
			in.mu.Lock()
		}
		in.state.Outages = append([]Outage{o}, in.state.Outages...)
		if len(in.state.Outages) > 500 {
			in.state.Outages = in.state.Outages[:500]
		}
		in.state.Up, in.state.Since = true, now
		outage = &o
	case !up && was:
		// Record the down transition after a second failed check; until then remember
		// when the first failure was.
		if pending := in.downAt; pending.IsZero() {
			in.downAt = now
		} else {
			in.state.Up, in.state.Since = false, pending
			in.downAt = time.Time{}
		}
	case up:
		in.downAt = time.Time{}
	}
	in.save()
	in.mu.Unlock()

	if outage != nil && in.events != nil {
		in.events.Post(Event{Time: now, DeviceID: "internet", Device: outageWords(*outage), Kind: "internet"})
	}
}

// RecordSpeed stores a speed test run in someone's browser. The server is on weak Wi-Fi,
// so it can't measure the internet itself; a laptop or phone can.
func (in *Internet) RecordSpeed(sp Speed) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.state.Speeds = append([]Speed{sp}, in.state.Speeds...)
	if len(in.state.Speeds) > 50 {
		in.state.Speeds = in.state.Speeds[:50]
	}
	in.save()
}

func (in *Internet) View() InternetState {
	in.mu.Lock()
	defer in.mu.Unlock()
	s := in.state
	r := uptimeReport(s, time.Now())
	s.Report = &r
	s.Outages = append([]Outage(nil), s.Outages...)
	if len(s.Outages) > 20 {
		s.Outages = s.Outages[:20]
	}
	s.Speeds = append([]Speed(nil), s.Speeds...)
	if len(s.Speeds) > 10 {
		s.Speeds = s.Speeds[:10]
	}
	return s
}

func (in *Internet) save() {
	b, _ := json.MarshalIndent(in.state, "", " ")
	os.WriteFile(in.path, b, 0o600)
}

// uptimeReport works out the share of time the internet was up over the last 7 and 30
// days, counting only time since monitoring began.
func uptimeReport(s InternetState, now time.Time) UptimeReport {
	r := UptimeReport{Since: s.Watching}
	window := func(days int) (float64, int, time.Duration) {
		from := now.AddDate(0, 0, -days)
		if s.Watching.After(from) {
			from = s.Watching
		}
		total := now.Sub(from)
		var down time.Duration
		n := 0
		spans := append([]Outage(nil), s.Outages...)
		if !s.Up && !s.Since.IsZero() {
			spans = append(spans, Outage{Start: s.Since, End: now}) // still down
		}
		for _, o := range spans {
			if o.Local {
				continue // a Wi-Fi problem in the house, not the internet
			}
			a, b := o.Start, o.End
			if a.Before(from) {
				a = from
			}
			if b.After(a) {
				down += b.Sub(a)
				n++
			}
		}
		if total <= 0 {
			return 100, n, down
		}
		return 100 * (1 - down.Seconds()/total.Seconds()), n, down
	}
	r.Up7, _, _ = window(7)
	var down time.Duration
	r.Up30, r.Outages30, down = window(30)
	r.DownMin30 = int(down.Minutes())
	return r
}

// outageWords is the feed line for a finished outage.
func outageWords(o Outage) string {
	d := shortDur(o.End.Sub(o.Start))
	switch {
	case o.Local:
		return "The server was offline " + d + ": " + o.Cause + ". The internet itself was likely fine"
	case o.Cause != "":
		return "Internet was down " + d + ": " + o.Cause
	}
	return "Internet was down " + d
}

// explainPast fills in causes for recent outages recorded before hometron knew how to
// blame them (the hop samples only go back a day).
func (in *Internet) explainPast() {
	if in.blame == nil {
		return
	}
	in.mu.Lock()
	outs := append([]Outage(nil), in.state.Outages...)
	in.mu.Unlock()
	changed := false
	for i, o := range outs {
		if o.Cause == "" && time.Since(o.End) < 24*time.Hour {
			outs[i].Cause, outs[i].Local = in.blame(o.Start, o.End)
			changed = changed || outs[i].Cause != ""
		}
	}
	if !changed {
		return
	}
	in.mu.Lock()
	for i := range in.state.Outages {
		for _, o := range outs {
			if in.state.Outages[i].Start.Equal(o.Start) && in.state.Outages[i].Cause == "" {
				in.state.Outages[i].Cause, in.state.Outages[i].Local = o.Cause, o.Local
			}
		}
	}
	in.save()
	in.mu.Unlock()
}

// routes takes speed tests run in the browser (the server's own Wi-Fi is too weak to
// measure the internet), so the dashboard keeps a history.
func (in *Internet) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/internet/speed", func(w http.ResponseWriter, r *http.Request) {
		var sp Speed
		if !sameOrigin(r) || json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&sp) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if in == nil {
			http.NotFound(w, r)
			return
		}
		if sp.Down <= 0 || sp.Down > 100000 || sp.Up < 0 || sp.Up > 100000 || sp.PingMs < 0 || sp.PingMs > 10000 {
			http.Error(w, "speeds out of range", http.StatusBadRequest)
			return
		}
		if len(sp.Where) > 60 {
			sp.Where = sp.Where[:60]
		}
		sp.At, sp.By = time.Now(), shortUA(r.UserAgent())
		in.RecordSpeed(sp)
		writeJSON(w, sp)
	})
}
