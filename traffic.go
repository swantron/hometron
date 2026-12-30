package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Traffic: how much each public site and app gets used, from what the platforms already
// record (nothing new is added to the sites). Each site gets a 30-day daily series per source:
//
//	Firebase Hosting  bytes served per custom domain (crawlers included)
//	Cloud Run         successful requests per service (crawlers included)
//	Page counts       page views a site logs itself: a log-based metric named page_views
//	Firebase Auth     people signed in: per day, and so far this month
//	Firestore         documents written (people saving things)
//	Vercel            visitors and pageviews from Web Analytics: <state>/vercel.json (see vercel.go)
//	Search Console    Google search clicks and impressions; needs webmasters.readonly
//
// The project's sign-ins and writes go on its app's site: fleet.json "apps" names it
// ({"my-project": "app.example.com"}), otherwise it's the busiest non-default Firebase site.

const trafficDays = 30

type Traffic struct {
	Site    string   `json:"site"`
	Project string   `json:"project,omitempty"`
	Series  []Series `json:"series,omitempty"`
	Note    string   `json:"note,omitempty"` // why there's no data, when there isn't
}

type Series struct {
	Name   string    `json:"name"`
	Source string    `json:"source"`
	Text   string    `json:"text"`            // the 30-day figure, ready to show
	Daily  []float64 `json:"daily"`           // trafficDays values, oldest first
	Total  float64   `json:"total"`           // sum of Daily
	Human  bool      `json:"human,omitempty"` // counts people (signed in, analytics, search), not requests
	Bytes  bool      `json:"bytes,omitempty"`

	Search *SearchDetail `json:"search,omitempty"` // Search Console only
}

// metricDaily sums a metric into trafficDays 24-hour buckets ending now, per key (the
// groupBy label values joined with "|"; a single "" key without groupBy).
func (f *Fleet) metricDaily(ctx context.Context, p, metric string, groupBy ...string) map[string][]float64 {
	now := time.Now().UTC().Truncate(time.Minute)
	out := map[string][]float64{}
	for k, v := range f.metricBuckets(ctx, p, metric, now.Add(-trafficDays*24*time.Hour), now, 24*time.Hour, groupBy...) {
		out[k] = v
	}
	return out
}

// metricBuckets: a metric summed over [start, end) in buckets of period, oldest first.
func (f *Fleet) metricBuckets(ctx context.Context, p, metric string, start, end time.Time, period time.Duration, groupBy ...string) map[string][]float64 {
	n := int(math.Ceil(end.Sub(start).Seconds() / period.Seconds()))
	q := url.Values{}
	q.Set("filter", `metric.type="`+metric+`"`)
	q.Set("interval.startTime", start.UTC().Format(time.RFC3339))
	q.Set("interval.endTime", end.UTC().Format(time.RFC3339))
	q.Set("aggregation.alignmentPeriod", strconv.Itoa(int(period.Seconds()))+"s")
	q.Set("aggregation.perSeriesAligner", "ALIGN_SUM")
	q.Set("aggregation.crossSeriesReducer", "REDUCE_SUM")
	for _, g := range groupBy {
		q.Add("aggregation.groupByFields", g)
	}
	var r struct {
		Series []struct {
			Metric   struct{ Labels map[string]string } `json:"metric"`
			Resource struct{ Labels map[string]string } `json:"resource"`
			Points   []struct {
				Interval struct {
					End time.Time `json:"endTime"`
				} `json:"interval"`
				Value struct {
					Int    string   `json:"int64Value"`
					Double *float64 `json:"doubleValue"`
				} `json:"value"`
			} `json:"points"`
		} `json:"timeSeries"`
	}
	out := map[string][]float64{}
	u := "https://monitoring.googleapis.com/v3/projects/" + p + "/timeSeries?" + q.Encode()
	if f.gget(ctx, p, u, &r) != nil && (p == f.cfg.QuotaProject || f.gget(ctx, f.cfg.QuotaProject, u, &r) != nil) {
		return out
	}
	for _, s := range r.Series {
		var keys []string
		for _, g := range groupBy {
			l := strings.TrimPrefix(strings.TrimPrefix(g, "resource.label."), "metric.label.")
			v := s.Resource.Labels[l]
			if v == "" {
				v = s.Metric.Labels[l]
			}
			keys = append(keys, v)
		}
		key := strings.Join(keys, "|")
		vals := out[key]
		if vals == nil {
			vals = make([]float64, n)
		}
		for _, pt := range s.Points {
			// Buckets end at end, end-period, ...; place each by its end time.
			i := n - 1 - int(math.Round(end.Sub(pt.Interval.End).Seconds()/period.Seconds()))
			if i < 0 || i >= n {
				continue
			}
			if pt.Value.Double != nil {
				vals[i] += *pt.Value.Double
			} else {
				v, _ := strconv.ParseFloat(pt.Value.Int, 64)
				vals[i] += v
			}
		}
		out[key] = vals
	}
	return out
}

func sum(v []float64) float64 {
	t := 0.0
	for _, x := range v {
		t += x
	}
	return t
}

func addTo(dst, src []float64) []float64 {
	if dst == nil {
		dst = make([]float64, len(src))
	}
	for i := range src {
		if i < len(dst) {
			dst[i] += src[i]
		}
	}
	return dst
}

// traffic gathers every source. It returns the rows plus notes on sources not connected.
func (f *Fleet) traffic(ctx context.Context, res []Resource) ([]Traffic, []string) {
	t := &trafficTable{rows: map[string]*Traffic{}}
	var wg sync.WaitGroup
	var vercelOff map[string]bool // Vercel projects with Web Analytics turned off
	if f.gcp != nil {
		runDomain := f.runDomains()
		for p, pr := range gcpWebProjects(res) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f.projectTraffic(ctx, p, pr, runDomain, t)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.searchTraffic(ctx, t)
		}()
	}
	if f.vercel.Token != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, off, notes := f.vercelTraffic(ctx)
			vercelOff = off
			for _, n := range notes {
				t.note(n)
			}
			for d, s := range got {
				t.put(d, "", s)
			}
		}()
	}
	wg.Wait()
	f.addQuietSites(t, vercelOff)
	return t.sorted()
}

// trafficTable collects rows as the sources report in (they run concurrently).
type trafficTable struct {
	mu    sync.Mutex
	rows  map[string]*Traffic
	notes []string
}

func (t *trafficTable) put(site, project string, s Series) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s.Total = sum(s.Daily)
	r := t.rows[site]
	if r == nil {
		r = &Traffic{Site: site, Project: project}
		t.rows[site] = r
	}
	if r.Project == "" {
		r.Project = project
	}
	r.Series = append(r.Series, s)
}

func (t *trafficTable) note(n string) {
	t.mu.Lock()
	t.notes = append(t.notes, n)
	t.mu.Unlock()
}

// sorted is the rows with data first, by site, each row's series people-first.
func (t *trafficTable) sorted() ([]Traffic, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Traffic, 0, len(t.rows))
	for _, r := range t.rows {
		sort.SliceStable(r.Series, func(i, j int) bool { return seriesRank(r.Series[i]) < seriesRank(r.Series[j]) })
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if (len(out[i].Series) > 0) != (len(out[j].Series) > 0) {
			return len(out[i].Series) > 0
		}
		return out[i].Site < out[j].Site
	})
	sort.Strings(t.notes)
	return out, t.notes
}

// gcpWebProject is a Google Cloud project's public faces: Firebase sites and Cloud Run services.
type gcpWebProject struct{ sites, runs []Resource }

func gcpWebProjects(res []Resource) map[string]*gcpWebProject {
	projects := map[string]*gcpWebProject{}
	for _, r := range res {
		if r.Provider != "Google Cloud" || (r.Kind != "Firebase site" && r.Kind != "Cloud Run") {
			continue
		}
		pr := projects[r.Project]
		if pr == nil {
			pr = &gcpWebProject{}
			projects[r.Project] = pr
		}
		if r.Kind == "Firebase site" {
			pr.sites = append(pr.sites, r)
		} else {
			pr.runs = append(pr.runs, r)
		}
	}
	return projects
}

// runDomains maps "service (project)" to the domain it answers on, from the domain lookups.
func (f *Fleet) runDomains() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	runDomain := map[string]string{}
	for name, d := range f.domains {
		if d != nil && d.Target != "" {
			runDomain[d.Target] = name
		}
	}
	return runDomain
}

// projectMetrics is one project's 30 days from Cloud Monitoring.
type projectMetrics struct {
	hosting map[string][]float64 // "site|domain" -> bytes served
	runs    map[string][]float64 // "service|2xx" -> requests
	views   map[string][]float64 // service -> page views the site counted itself
	dau     map[string][]float64 // "" -> sign-ins per day
	writes  map[string][]float64 // "" -> Firestore writes per day
	mau     float64              // people signed in so far this month
}

// fetchProjectMetrics asks Cloud Monitoring for everything at once.
func (f *Fleet) fetchProjectMetrics(ctx context.Context, p string, pr *gcpWebProject) projectMetrics {
	var m projectMetrics
	now := time.Now().UTC().Truncate(time.Minute)
	var wg sync.WaitGroup
	wg.Add(6)
	go func() {
		defer wg.Done()
		if len(pr.sites) > 0 {
			m.hosting = f.metricDaily(ctx, p, "firebasehosting.googleapis.com/network/sent_bytes_count", "resource.label.site_name", "resource.label.domain_name")
		}
	}()
	go func() {
		defer wg.Done()
		if len(pr.runs) > 0 {
			m.runs = f.metricDaily(ctx, p, "run.googleapis.com/request_count", "resource.label.service_name", "metric.label.response_code_class")
		}
	}()
	go func() {
		defer wg.Done()
		if len(pr.runs) > 0 {
			m.views = f.metricDaily(ctx, p, "logging.googleapis.com/user/page_views", "resource.label.service_name")
		}
	}()
	go func() {
		defer wg.Done()
		m.dau = f.metricDaily(ctx, p, "identitytoolkit.googleapis.com/usage/daily_new_signin_count")
	}()
	go func() {
		defer wg.Done()
		m.writes = f.metricDaily(ctx, p, "firestore.googleapis.com/document/write_count")
	}()
	go func() {
		defer wg.Done()
		// Monthly active users: each person counts once, the first time they sign in this month.
		local := time.Now()
		start := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, local.Location())
		if now.Sub(start) > time.Hour {
			for _, v := range f.metricBuckets(ctx, p, "identitytoolkit.googleapis.com/usage/monthly_new_signin_count", start, now, now.Sub(start).Truncate(time.Second)) {
				m.mau += sum(v)
			}
		}
	}()
	wg.Wait()
	return m
}

// projectTraffic turns one project's metrics into rows: hosting bytes per domain, Cloud
// Run requests per service, and sign-ins and saves on the project's app site.
func (f *Fleet) projectTraffic(ctx context.Context, p string, pr *gcpWebProject, runDomain map[string]string, t *trafficTable) {
	m := f.fetchProjectMetrics(ctx, p, pr)
	bySite, app := f.hostingBySite(p, pr.sites, m.hosting)
	for d, v := range bySite {
		if sum(v) == 0 {
			continue
		}
		t.put(d, p, Series{Name: "served", Source: "Firebase Hosting", Daily: v, Bytes: true, Text: bytesStr(sum(v)) + " served"})
	}

	ok := map[string][]float64{} // successful requests per service
	for k, v := range m.runs {
		svc, class, _ := strings.Cut(k, "|")
		if class == "2xx" {
			ok[svc] = addTo(ok[svc], v)
		} else if ok[svc] == nil {
			ok[svc] = make([]float64, len(v))
		}
	}
	for svc, v := range ok {
		// Only services that answer on a site's domain. The rest are backend jobs
		// (webhooks, scheduled functions), not visits.
		site := runDomain[svc+" ("+p+")"]
		if site == "" {
			continue
		}
		if v := m.views[svc]; sum(v) > 0 {
			t.put(site, p, Series{Name: "page views", Source: "Page counts", Daily: v, Human: true, Text: compact(sum(v)) + plural(sum(v), " page view", " page views")})
		}
		t.put(site, p, Series{Name: "requests", Source: "Cloud Run", Daily: v, Text: compact(sum(v)) + plural(sum(v), " request", " requests")})
	}

	site := app
	if site == "" {
		site = p
	}
	if v := m.dau[""]; sum(v) > 0 || m.mau > 0 {
		t.put(site, p, Series{Name: "signed in", Source: "Firebase Auth", Daily: v, Human: true,
			Text: fmt.Sprintf("%.0f %s so far in %s", m.mau, plural(m.mau, "person", "people"), time.Now().Format("January"))})
	}
	if v := m.writes[""]; sum(v) > 0 {
		t.put(site, p, Series{Name: "saves", Source: "Firestore", Daily: v, Human: true, Text: compact(sum(v)) + " documents saved"})
	}
}

// hostingBySite folds Firebase Hosting bytes onto the domain each site serves: the default
// *.web.app / *.firebaseapp.com addresses and redirects go to its main domain. It also
// picks the project's app site (where sign-ins and saves are shown): fleet.json "apps",
// else the busiest site other than the project's default one (usually the landing page).
func (f *Fleet) hostingBySite(p string, sites []Resource, hosting map[string][]float64) (bySite map[string][]float64, app string) {
	primary := map[string]string{}
	own := map[string]bool{}
	for _, s := range sites {
		primary[s.Name] = strings.TrimPrefix(s.URL, "https://")
		if len(s.Domains) > 0 {
			primary[s.Name] = s.Domains[0]
		}
		for _, d := range s.Domains {
			own[d] = true
		}
	}
	bySite = map[string][]float64{}
	siteBytes := map[string]float64{}
	for k, v := range hosting {
		site, domain, _ := strings.Cut(k, "|")
		to := primary[site]
		if own[domain] {
			to = domain
		}
		if to == "" {
			to = strings.TrimPrefix(domain, "www.")
		}
		bySite[to] = addTo(bySite[to], v)
		if site != p {
			siteBytes[to] += sum(v)
		}
	}
	app = f.cfg.Apps[p]
	if app == "" {
		best := -1.0
		for d, b := range siteBytes {
			if b > best || b == best && d < app {
				app, best = d, b
			}
		}
	}
	if app == "" && len(sites) > 0 {
		app = primary[sites[0].Name]
	}
	return bySite, app
}

// searchTraffic adds Google search impressions and clicks per verified domain.
func (f *Fleet) searchTraffic(ctx context.Context, t *trafficTable) {
	got, err := f.searchConsole(ctx)
	switch {
	case err == errScope:
		t.note("Google search clicks need the Fleet sign-in redone with webmasters.readonly (see README)")
	case err == errAPIOff:
		t.note("Google search clicks need the Search Console API turned on in " + f.cfg.QuotaProject)
	case err != nil:
		t.note("Search Console: " + shortErr(err))
	}
	for d, s := range got {
		t.put(d, "", s)
	}
}

// addQuietSites gives every domain with a website a row, saying why when there's nothing
// to show.
func (f *Fleet) addQuietSites(t *trafficTable, vercelOff map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, d := range f.cfg.Domains {
		info := f.domains[d.Name]
		if info == nil || len(info.IPs) == 0 || t.rows[d.Name] != nil {
			continue
		}
		note := "no traffic source"
		switch {
		case info.Host == "GitHub Pages":
			note = "GitHub Pages keeps no visitor stats"
		case info.Host == "Vercel":
			note = "on Vercel: add vercel.json to read its Web Analytics"
			if vercelOff[d.Name] {
				note = "on Vercel, with Web Analytics turned off for its project"
			} else if f.vercel.Token != "" {
				note = "on Vercel, with no Web Analytics data"
			}
		case strings.Contains(info.Host, "static IP") || strings.Contains(info.Host, "VM"):
			note = "self-hosted: no request stats collected"
		}
		t.rows[d.Name] = &Traffic{Site: d.Name, Note: note}
	}
}

// seriesRank: people first, then search, then raw traffic.
func seriesRank(s Series) int {
	switch s.Source {
	case "Vercel Web Analytics", "Page counts":
		return 0
	case "Firebase Auth":
		return 1
	case "Firestore":
		return 2
	case "Search Console":
		return 3
	case "Firebase Hosting":
		return 4
	}
	return 5
}

// byDate places dated values ("2006-01-02") into trafficDays slots ending today.
func byDate(n int, at func(int) (string, float64)) []float64 {
	out := make([]float64, trafficDays)
	y, m, d := time.Now().Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		day, v := at(i)
		t, err := time.Parse("2006-01-02", day)
		if err != nil {
			continue
		}
		if k := trafficDays - 1 - int(today.Sub(t).Hours()/24); k >= 0 && k < trafficDays {
			out[k] += v
		}
	}
	return out
}

// searchConsole: Google search impressions per day per verified domain, with clicks in the
// text, and what people searched and which pages they landed on (see SearchDetail).
func (f *Fleet) searchConsole(ctx context.Context) (map[string]Series, error) {
	var sites struct {
		Entries []struct {
			URL        string `json:"siteUrl"`
			Permission string `json:"permissionLevel"`
		} `json:"siteEntry"`
	}
	if err := f.gget(ctx, f.cfg.QuotaProject, "https://www.googleapis.com/webmasters/v3/sites", &sites); err != nil {
		return nil, err
	}
	out := map[string]Series{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	for _, e := range sites.Entries {
		if e.Permission == "siteUnverifiedUser" {
			continue
		}
		domain := strings.TrimPrefix(e.URL, "sc-domain:")
		if u, err := url.Parse(e.URL); err == nil && u.Host != "" {
			domain = u.Host
		}
		domain = strings.TrimPrefix(domain, "www.")
		wg.Add(1)
		go func() {
			defer wg.Done()
			days, err := f.scQuery(ctx, e.URL, "date", 0)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			// The breakdowns are extras: without them the daily series still shows.
			queries, _ := f.scQuery(ctx, e.URL, "query", 250)
			pages, _ := f.scQuery(ctx, e.URL, "page", 250)

			clicks := 0.0
			for _, x := range days {
				clicks += x.Clicks
			}
			daily := byDate(len(days), func(i int) (string, float64) {
				if len(days[i].Keys) == 0 {
					return "", 0
				}
				return days[i].Keys[0], days[i].Impressions
			})
			s := Series{Name: "Google search", Source: "Search Console", Daily: daily, Total: sum(daily), Human: true,
				Text:   fmt.Sprintf("%s %s from %s search impressions", compact(clicks), plural(clicks, "click", "clicks"), compact(sum(daily))),
				Search: searchDetail(domain, queries, pages)}
			mu.Lock()
			defer mu.Unlock()
			if old := out[domain]; old.Daily == nil || s.Total > old.Total { // a domain property and a URL-prefix one for the same site: keep the bigger
				out[domain] = s
			}
		}()
	}
	wg.Wait()
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// scRow is one row of a Search Analytics answer: Keys holds the dimension's value.
type scRow struct {
	Keys        []string `json:"keys"`
	Clicks      float64  `json:"clicks"`
	Impressions float64  `json:"impressions"`
	Position    float64  `json:"position"`
}

// scQuery asks Search Console for the traffic window grouped by one dimension (date,
// query or page). limit 0 leaves the API's default (1,000 rows).
func (f *Fleet) scQuery(ctx context.Context, site, dimension string, limit int) ([]scRow, error) {
	today := time.Now()
	body := map[string]any{"startDate": today.AddDate(0, 0, -(trafficDays - 1)).Format("2006-01-02"), "endDate": today.Format("2006-01-02"),
		"dimensions": []string{dimension}}
	if limit > 0 {
		body["rowLimit"] = limit
	}
	var r struct {
		Rows []scRow `json:"rows"`
	}
	err := f.gcp.DoAs(ctx, "POST", "https://www.googleapis.com/webmasters/v3/sites/"+url.PathEscape(site)+"/searchAnalytics/query", f.cfg.QuotaProject, body, &r)
	return r.Rows, err
}

// SearchDetail: how Google search brings people to a site over the last 30 days. Google
// leaves out rare searches to protect privacy, so the queries never add up to the total.
type SearchDetail struct {
	Queries []SearchRow `json:"queries,omitempty"` // what people searched when the site showed up
	Pages   []SearchRow `json:"pages,omitempty"`   // which of its pages showed up
}

type SearchRow struct {
	Key         string  `json:"key"`
	Clicks      float64 `json:"clicks"`
	Impressions float64 `json:"impressions"`
	Position    float64 `json:"position"` // average rank in the results, 1 = top
}

// searchTop is how many searches and pages a site's detail keeps.
const searchTop = 10

// searchDetail keeps the top searches and pages, most clicks first, then most shown. Pages
// on the site itself are shown as paths.
func searchDetail(domain string, queries, pages []scRow) *SearchDetail {
	top := func(rows []scRow, key func(string) string) []SearchRow {
		var out []SearchRow
		for _, r := range rows {
			if len(r.Keys) == 0 || r.Keys[0] == "" {
				continue
			}
			out = append(out, SearchRow{Key: key(r.Keys[0]), Clicks: r.Clicks, Impressions: r.Impressions, Position: math.Round(r.Position*10) / 10})
		}
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].Clicks != out[j].Clicks {
				return out[i].Clicks > out[j].Clicks
			}
			if out[i].Impressions != out[j].Impressions {
				return out[i].Impressions > out[j].Impressions
			}
			return out[i].Key < out[j].Key
		})
		if len(out) > searchTop {
			out = out[:searchTop]
		}
		return out
	}
	d := &SearchDetail{
		Queries: top(queries, func(q string) string { return q }),
		Pages: top(pages, func(p string) string {
			u, err := url.Parse(p)
			if err != nil || strings.TrimPrefix(u.Host, "www.") != domain {
				return strings.TrimPrefix(strings.TrimPrefix(p, "https://"), "http://")
			}
			path := u.Path
			if path == "" {
				path = "/"
			}
			if u.RawQuery != "" {
				path += "?" + u.RawQuery
			}
			return path
		}),
	}
	if len(d.Queries) == 0 && len(d.Pages) == 0 {
		return nil
	}
	return d
}

// doJSON runs a request and decodes a 2xx JSON answer into out.
func doJSON(c *http.Client, req *http.Request, out any) error {
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b[:min(len(b), 200)])))
	}
	return json.Unmarshal(b, out)
}

// Pins: sites you keep at the top of Traffic, saved on the server so every device
// shows the same order.

func (f *Fleet) loadPins() {
	var sites []string
	readJSON(f.pinsPath, &sites)
	f.pins = map[string]bool{}
	for _, s := range sites {
		f.pins[s] = true
	}
}

// pinnedLocked lists the pinned sites, sorted. Callers hold f.mu.
func (f *Fleet) pinnedLocked() []string {
	out := make([]string, 0, len(f.pins))
	for s := range f.pins {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Pin keeps a site at the top of Traffic, or lets it go back to its place.
func (f *Fleet) Pin(site string, pinned bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pinned {
		f.pins[site] = true
	} else {
		delete(f.pins, site)
	}
	b, _ := json.Marshal(f.pinnedLocked())
	return os.WriteFile(f.pinsPath, append(b, '\n'), 0o600)
}

// validPinSite: a host name, as the Traffic rows name sites.
func validPinSite(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}
