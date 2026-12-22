package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Fleet: site checks: each site is fetched every minute; outages go in the feed,
// with a guard against blaming the sites when the house's own internet is down.

type siteState struct {
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	Up       bool      `json:"up"`
	Status   int       `json:"status,omitempty"`
	Ms       int       `json:"ms"`
	Error    string    `json:"error,omitempty"`
	CertDays *int      `json:"certDays,omitempty"`
	Since    time.Time `json:"since"` // when Up last changed
	Checked  time.Time `json:"checked"`

	fails    int
	alerted  bool
	certWarn time.Time
}

type fleetSample struct {
	T time.Time      `json:"t"`
	R map[string]int `json:"r"` // name -> ms, or -1 for down
}

// ourConnection: when most sites fail in the same minute, the problem is this server's own
// connection (its Wi-Fi point lost its link, say), not a dozen sites on different hosts
// going down together. Those minutes say nothing about the sites.
func ourConnection(total, down int) bool { return total >= 3 && down*10 >= total*8 }

func (s fleetSample) ours() bool {
	down := 0
	for _, ms := range s.R {
		if ms < 0 {
			down++
		}
	}
	return ourConnection(len(s.R), down)
}

// targets: every domain with an address, plus the extra checks.
func (f *Fleet) targets() map[string]string {
	out := map[string]string{}
	for _, d := range f.cfg.Domains {
		f.mu.Lock()
		info := f.domains[d.Name]
		f.mu.Unlock()
		if info != nil && len(info.IPs) == 0 {
			continue // no website (mail only, or parked)
		}
		out[d.Name] = "https://" + d.Name + "/"
	}
	for _, u := range f.cfg.Checks {
		if p, err := url.Parse(u); err == nil {
			name := p.Host
			if p.Path != "" && p.Path != "/" {
				name += p.Path
			}
			out[name] = u
		}
	}
	return out
}

func (f *Fleet) runChecks(ctx context.Context) {
	time.Sleep(20 * time.Second) // let the first DNS lookups land
	for {
		f.checkAll(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

var siteClient = &http.Client{
	Timeout: 15 * time.Second,
	// The first answer is what we judge: a redirect means the site is serving.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{},
		DisableKeepAlives: true, // measure a real connection each time
		Proxy:             nil,
	},
}

func (f *Fleet) checkAll(ctx context.Context, now time.Time) {
	if f.internet != nil {
		if s := f.internet.View(); !s.Checked.IsZero() && !s.Up {
			return // our own connection is down: says nothing about the sites
		}
	}
	targets := f.targets()
	results := make(chan siteResult, len(targets))
	for name, u := range targets {
		go func() { results <- checkSite(ctx, name, u) }()
	}
	var rs []siteResult
	for range targets {
		r := <-results
		if ctx.Err() != nil {
			return // shutting down
		}
		rs = append(rs, r)
	}

	down := 0
	for _, r := range rs {
		if !r.up() {
			down++
		}
	}
	if ourConnection(len(rs), down) {
		log.Printf("fleet: %d of %d sites failed at once: this server's connection, not the sites; not counted", down, len(rs))
		return
	}
	// A limping connection fails only some checks, too few to look like ours: the minute
	// the ping watcher saw losses, failures say nothing about the sites either.
	if down > 0 && f.shaky != nil && f.shaky(now.Add(-90*time.Second)) {
		log.Printf("fleet: %d of %d sites failed while this server's connection was losing pings; not counted", down, len(rs))
		return
	}

	sample := fleetSample{T: now.Truncate(time.Second), R: map[string]int{}}
	for _, r := range rs {
		sample.R[r.name] = f.record(r, now)
	}
	f.keepSample(sample, now)
	f.checkDomainExpiry(now)
}

// siteResult is one fetch of one site.
type siteResult struct {
	name, url, err string
	status, ms     int
	certDays       *int // days until the TLS certificate expires
}

// up: answered without a server error (a 404 is still up).
func (r siteResult) up() bool { return r.err == "" && r.status < 500 }

func checkSite(ctx context.Context, name, u string) siteResult {
	r := siteResult{name: name, url: u}
	start := time.Now()
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("User-Agent", "hometron-fleet-check/1")
	resp, err := siteClient.Do(req)
	r.ms = int(time.Since(start).Milliseconds())
	if err != nil {
		r.err = err.Error()
		if i := strings.LastIndex(r.err, ": "); i > 0 {
			r.err = r.err[i+2:]
		}
		return r
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 256<<10))
	resp.Body.Close()
	r.status = resp.StatusCode
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		d := int(time.Until(resp.TLS.PeerCertificates[0].NotAfter).Hours() / 24)
		r.certDays = &d
	}
	return r
}

// record updates a site's state from one result and posts its alerts: down after three
// failed minutes in a row, back, and a certificate expiring within 14 days (once a day).
// It returns the sample value: response time, or -1 for down.
func (f *Fleet) record(r siteResult, now time.Time) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sites[r.name]
	if s == nil {
		s = &siteState{Name: r.name, Up: true, Since: now}
		f.sites[r.name] = s
	}
	s.URL, s.Status, s.Ms, s.Error, s.Checked = r.url, r.status, r.ms, r.err, now
	if r.certDays != nil {
		s.CertDays = r.certDays
	}
	ms := r.ms
	if r.up() {
		if s.alerted {
			f.post(now, r.name, r.name+" is back (down "+durWords(now.Sub(s.Since))+")")
			s.alerted = false
		}
		if !s.Up {
			s.Since = now
		}
		s.Up, s.fails = true, 0
	} else {
		ms = -1
		s.fails++
		if s.Up {
			s.Up, s.Since = false, now
		}
		if s.fails == 3 && !s.alerted { // three minutes in a row
			why := r.err
			if why == "" {
				why = "HTTP " + strconv.Itoa(r.status)
			}
			f.post(now, r.name, r.name+" is down ("+why+")")
			s.alerted = true
		}
	}
	if s.CertDays != nil && *s.CertDays < 14 && now.Sub(s.certWarn) > 24*time.Hour {
		f.post(now, r.name, fmt.Sprintf("%s: TLS certificate expires in %d days", r.name, *s.CertDays))
		s.certWarn = now
	}
	return ms
}

// keepSample adds a minute's results to the 7-day history and the on-disk log.
func (f *Fleet) keepSample(sample fleetSample, now time.Time) {
	f.mu.Lock()
	f.history = append(f.history, sample)
	cut := 0
	for cut < len(f.history) && now.Sub(f.history[cut].T) > 7*24*time.Hour {
		cut++
	}
	f.history = f.history[cut:]
	f.mu.Unlock()
	if b, err := json.Marshal(sample); err == nil {
		if fh, err := os.OpenFile(f.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fh.Write(append(b, '\n'))
			fh.Close()
		}
	}
}

func (f *Fleet) post(now time.Time, name, text string) {
	if f.events != nil {
		go f.events.Post(Event{Time: now, DeviceID: "fleet:" + name, Device: text, Kind: "fleet"})
	}
}

// checkDomainExpiry warns once a day when a registration is within 30 days. Holds no lock.
var domainWarned = map[string]time.Time{}

func (f *Fleet) checkDomainExpiry(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.domains {
		t, err := time.Parse("2006-01-02", d.Expires)
		if err != nil || t.Sub(now) > 30*24*time.Hour || now.Sub(domainWarned[d.Name]) < 24*time.Hour {
			continue
		}
		domainWarned[d.Name] = now
		f.post(now, d.Name, fmt.Sprintf("%s registration expires %s", d.Name, d.Expires))
	}
}

func durWords(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()+0.5))
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

// loadHistory reads the last week of checks, and trims the file when it has grown.
func (f *Fleet) loadHistory(now time.Time) {
	b, err := os.ReadFile(f.logPath)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	kept := lines[:0]
	for _, l := range lines {
		var s fleetSample
		if json.Unmarshal([]byte(l), &s) != nil || now.Sub(s.T) > 7*24*time.Hour {
			continue
		}
		f.history = append(f.history, s)
		kept = append(kept, l)
	}
	// Show the last results right away after a restart, rather than an empty table.
	if n := len(f.history); n > 0 {
		last := f.history[n-1]
		for name, ms := range last.R {
			f.sites[name] = &siteState{Name: name, Up: ms >= 0, Ms: max(ms, 0), Checked: last.T, Since: last.T}
		}
	}
	if len(kept) < len(lines) && len(b) > 4<<20 {
		os.WriteFile(f.logPath, []byte(strings.Join(kept, "\n")+"\n"), 0o600)
	}
}
