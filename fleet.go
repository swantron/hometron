package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Fleet: what's running out on the internet. A daily-ish inventory of DigitalOcean and
// Google Cloud (read-only), where each domain points, and a check of every site each
// minute from here. The point is to notice what's broken and what's no longer used.
//
// Config is <state>/fleet.json:
//
//	{"domains": [{"name": "example.com", "expires": "2027-11-08", "registrar": "Squarespace"}],
//	 "checks": ["https://status.example.com/health"],      // extra URLs to watch
//	 "fixed": [{"name": "Claude Pro", "usd": 20}],          // subscriptions with no API
//	 "gcpQuotaProject": "my-project"}                       // a project with the Resource Manager + Billing APIs on
//
// Credentials: <state>/digitalocean.json {"token": "..."} (a read-only token) and
// <state>/fleet-token.json (a Google refresh token with cloud-platform.read-only).

type fleetConfig struct {
	Domains []struct {
		Name      string `json:"name"`
		Expires   string `json:"expires"`
		Registrar string `json:"registrar"`
	} `json:"domains"`
	Checks       []string          `json:"checks"`
	Fixed        []FixedCost       `json:"fixed"`
	QuotaProject string            `json:"gcpQuotaProject"`
	Workspace    *workspaceConfig  `json:"workspace"`
	Apps         map[string]string `json:"apps"` // project -> the site its sign-ins and saves belong to
}

type FixedCost struct {
	Name string  `json:"name"`
	USD  float64 `json:"usd"`
	Note string  `json:"note,omitempty"`
}

type Fleet struct {
	cfg      fleetConfig
	doToken  string
	gcp      *Google // nil without fleet-token.json
	vercel   vercelConfig
	internet *Internet
	shaky    func(since time.Time) bool // this server's own connection lost pings since then
	events   *Events
	http     *http.Client
	logPath  string
	invPath  string // last inventory, so a restart shows it straight away
	pinsPath string // traffic-pins.json: sites kept at the top of Traffic

	mu      sync.Mutex
	inv     FleetInventory
	sites   map[string]*siteState // by check name
	history []fleetSample         // last 7 days, oldest first
	domains map[string]*DomainInfo
	pins    map[string]bool
	refresh chan struct{}
}

// ---------- inventory ----------

type Resource struct {
	Provider string   `json:"provider"` // DigitalOcean | Google Cloud
	Project  string   `json:"project,omitempty"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Detail   string   `json:"detail,omitempty"`
	State    string   `json:"state,omitempty"`
	URL      string   `json:"url,omitempty"`
	USD      *float64 `json:"usd,omitempty"` // monthly, where the provider says
	Usage    string   `json:"usage,omitempty"`
	Created  string   `json:"created,omitempty"`
	IP       string   `json:"ip,omitempty"`
	Domains  []string `json:"domains,omitempty"`
	Infra    bool     `json:"infra,omitempty"` // created by the platform (staging buckets etc.), not by you
	Bytes    float64  `json:"bytes,omitempty"` // stored size, for image repos and buckets
}

type GCPProject struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Created   string   `json:"created"`
	Billing   string   `json:"billing,omitempty"` // billing account name
	Billed    bool     `json:"billed"`
	BillRead  bool     `json:"billingKnown"`      // the billing lookup worked
	Resources int      `json:"resources"`         // things you made (not platform leftovers)
	Notable   []string `json:"notable,omitempty"` // APIs on beyond the defaults (e.g. a Gemini or Docs key in use)
	APIs      int      `json:"apis"`
}

type Suggestion struct {
	Level string `json:"level"` // kill | trim | check
	Text  string `json:"text"`
	Why   string `json:"why,omitempty"`
}

type FleetInventory struct {
	At          time.Time      `json:"at"`
	Resources   []Resource     `json:"resources"`
	Projects    []GCPProject   `json:"projects,omitempty"`
	DOMonth     *float64       `json:"doMonthToDate,omitempty"`
	DOInvoices  []Invoice      `json:"doInvoices,omitempty"`
	Errors      []string       `json:"errors,omitempty"`
	Suggestions []Suggestion   `json:"suggestions,omitempty"`
	Workspace   *WorkspaceView `json:"workspace,omitempty"`
	Traffic     []Traffic      `json:"traffic,omitempty"`
	TrafficNote []string       `json:"trafficNotes,omitempty"` // sources not connected
}

type Invoice struct {
	Period string  `json:"period"`
	USD    float64 `json:"usd"`
}

func loadFleet(stateDir string, internet *Internet, events *Events) (*Fleet, error) {
	var cfg fleetConfig
	if err := readJSON(filepath.Join(stateDir, "fleet.json"), &cfg); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	f := &Fleet{cfg: cfg, internet: internet, events: events, http: &http.Client{Timeout: 30 * time.Second},
		logPath: filepath.Join(stateDir, "fleet-checks.jsonl"), invPath: filepath.Join(stateDir, "fleet-inventory.json"), pinsPath: filepath.Join(stateDir, "traffic-pins.json"), sites: map[string]*siteState{},
		domains: map[string]*DomainInfo{}, refresh: make(chan struct{}, 1)}
	var do struct{ Token string }
	if readJSON(filepath.Join(stateDir, "digitalocean.json"), &do) == nil {
		f.doToken = do.Token
	}
	readJSON(filepath.Join(stateDir, "vercel.json"), &f.vercel)
	if g, err := loadGoogleToken(stateDir, "fleet-token.json"); err == nil {
		f.gcp = g
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("fleet: google: %v", err)
	}
	f.loadHistory(time.Now())
	f.loadPins()
	var saved fleetSaved
	if readJSON(f.invPath, &saved) == nil {
		f.inv = saved.Inventory
		for k, v := range saved.Domains {
			f.domains[k] = v
		}
	}
	return f, nil
}

func (f *Fleet) Run(ctx context.Context) {
	go f.runChecks(ctx)
	for {
		f.Inventory(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(6 * time.Hour):
		case <-f.refresh:
		}
	}
}

// Refresh asks for a new inventory now.
func (f *Fleet) Refresh() {
	select {
	case f.refresh <- struct{}{}:
	default:
	}
}

// Inventory lists everything, works out where domains point, and diffs against last time.
func (f *Fleet) Inventory(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	f.mu.Lock()
	last := f.inv // only Run calls Inventory, so nothing else changes f.inv meanwhile
	f.mu.Unlock()

	inv, failed := f.gather(ctx)
	keepLastGood(&inv, last, failed)
	sortResources(inv.Resources)
	f.lookupDomains(ctx, inv.Resources)
	inv.Traffic, inv.TrafficNote = f.traffic(ctx, inv.Resources)
	if failed.gcp && !last.At.IsZero() {
		inv.Traffic, inv.TrafficNote = last.Traffic, last.TrafficNote
	}
	inv.Suggestions = f.suggest(inv)
	inv.Suggestions = append(inv.Suggestions, workspaceSuggestions(inv.Workspace, f.skip2SV())...)
	if last.At.IsZero() || (len(inv.Errors) == 0 && len(last.Errors) == 0) {
		f.diff(last, inv) // "new"/"gone" feed lines, only when both lists are complete
	}

	f.mu.Lock()
	f.inv = inv
	saved, _ := json.Marshal(fleetSaved{Inventory: inv, Domains: f.domains})
	f.mu.Unlock()
	os.WriteFile(f.invPath, saved, 0o600)
	log.Printf("fleet: %d resources, %d projects, %d suggestions, %d errors", len(inv.Resources), len(inv.Projects), len(inv.Suggestions), len(inv.Errors))
	for _, e := range inv.Errors {
		log.Printf("fleet: %s", e)
	}
}

// providerFailures says which providers failed outright this round (expired sign-in,
// API down), as opposed to a few listings failing.
type providerFailures struct{ do, gcp, ws bool }

// gather asks DigitalOcean and Google (Cloud and Workspace) at the same time.
func (f *Fleet) gather(ctx context.Context) (FleetInventory, providerFailures) {
	inv := FleetInventory{At: time.Now()}
	var failed providerFailures
	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if f.doToken == "" {
			return
		}
		res, month, invs, err := f.digitalOcean(ctx)
		mu.Lock()
		defer mu.Unlock()
		inv.Resources = append(inv.Resources, res...)
		inv.DOMonth, inv.DOInvoices = month, invs
		if err != nil {
			inv.Errors = append(inv.Errors, "DigitalOcean: "+err.Error())
			failed.do = len(res) == 0
		}
	}()
	go func() {
		defer wg.Done()
		if f.gcp == nil {
			return
		}
		ws, wsErr := f.workspace(ctx)
		res, projects, errs := f.googleCloud(ctx)
		mu.Lock()
		defer mu.Unlock()
		inv.Resources = append(inv.Resources, res...)
		inv.Projects = projects
		inv.Workspace = ws
		switch {
		case wsErr == errScope:
			inv.Errors = append(inv.Errors, "Google Workspace: the Fleet sign-in doesn't include the Admin read-only scopes yet")
		case wsErr != nil:
			inv.Errors = append(inv.Errors, "Google Workspace: "+shortErr(wsErr))
		}
		inv.Errors = append(inv.Errors, errs...)
		failed.gcp = len(projects) == 0 && len(errs) > 0
		failed.ws = ws == nil && wsErr != nil && wsErr != errScope
	}()
	wg.Wait()
	return inv, failed
}

// keepLastGood puts back the last round's data for a provider that failed outright, so a
// bad morning doesn't empty the page or look like everything was deleted. Its errors say
// how old the data is.
func keepLastGood(inv *FleetInventory, last FleetInventory, failed providerFailures) {
	if last.At.IsZero() {
		return
	}
	stale := " (showing what it found " + last.At.Format("Jan 2 15:04") + ")"
	keep := func(provider string) {
		for _, r := range last.Resources {
			if r.Provider == provider {
				inv.Resources = append(inv.Resources, r)
			}
		}
		for i, e := range inv.Errors {
			if strings.HasPrefix(e, provider) && !strings.HasSuffix(e, ")") {
				inv.Errors[i] = e + stale
			}
		}
	}
	if failed.do {
		keep("DigitalOcean")
		inv.DOMonth, inv.DOInvoices = last.DOMonth, last.DOInvoices
	}
	if failed.gcp {
		keep("Google Cloud")
		inv.Projects = last.Projects
	}
	if failed.ws && last.Workspace != nil {
		inv.Workspace = last.Workspace
	}
}

// sortResources: Google Cloud, then DigitalOcean; by project, then kind and name.
func sortResources(res []Resource) {
	sort.SliceStable(res, func(i, j int) bool {
		a, b := res[i], res[j]
		if a.Provider != b.Provider {
			return a.Provider > b.Provider
		}
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		return a.Kind+a.Name < b.Kind+b.Name
	})
}

// diff posts what appeared or vanished since the last inventory (not on the first one).
func (f *Fleet) diff(old, cur FleetInventory) {
	if old.At.IsZero() || f.events == nil {
		return
	}
	key := func(r Resource) string { return r.Provider + "|" + r.Project + "|" + r.Kind + "|" + r.Name }
	// Only compare providers both inventories could read: a newly connected one isn't
	// "all new", and one that failed this time isn't "all gone".
	in := func(inv FleetInventory) map[string]bool {
		m := map[string]bool{}
		for _, r := range inv.Resources {
			m[r.Provider] = true
		}
		return m
	}
	before, after := in(old), in(cur)
	was := map[string]Resource{}
	for _, r := range old.Resources {
		was[key(r)] = r
	}
	now := time.Now()
	for _, r := range cur.Resources {
		if _, ok := was[key(r)]; !ok && !r.Infra && before[r.Provider] {
			f.events.Post(Event{Time: now, DeviceID: "fleet:" + key(r), Device: "New " + r.Kind + ": " + r.Name + where(r), Kind: "fleet"})
		}
		delete(was, key(r))
	}
	for _, r := range was {
		if !r.Infra && after[r.Provider] {
			f.events.Post(Event{Time: now, DeviceID: "fleet:" + key(r), Device: "Gone: " + r.Kind + " " + r.Name + where(r), Kind: "fleet"})
		}
	}
}

func where(r Resource) string {
	if r.Project != "" {
		return " (" + r.Provider + " · " + r.Project + ")"
	}
	return " (" + r.Provider + ")"
}

func shortErr(err error) string {
	s := err.Error()
	var ae *APIError
	if errors.As(err, &ae) {
		var b struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(ae.Body), &b) == nil && b.Error.Message != "" {
			s = fmt.Sprintf("HTTP %d: %s", ae.Status, b.Error.Message)
		}
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// ---------- suggestions ----------

func (f *Fleet) suggest(inv FleetInventory) []Suggestion {
	var out []Suggestion
	add := func(level, text, why string) { out = append(out, Suggestion{Level: level, Text: text, Why: why}) }
	microsByBilling := map[string][]string{}
	billing := map[string]string{}
	for _, p := range inv.Projects {
		billing[p.ID] = p.Billing
		switch {
		case p.Resources > 0 || p.ID == f.cfg.QuotaProject:
		case len(p.Notable) > 0:
			add("check", "Google Cloud project "+p.ID+" runs nothing, but has "+strings.Join(p.Notable, ", ")+" turned on",
				"Probably an API key in use somewhere (Gemini, Docs, ...). Delete it only if that key isn't.")
		case p.APIs == 0:
			add("check", "Google Cloud project "+p.ID+" has nothing turned on", "Often an AI Studio project holding an API key. Delete it if the key is unused.")
		default:
			add("kill", "Google Cloud project "+p.ID+" is empty", "Only the APIs Google turns on for every project, and nothing running. Deleting a project can be undone for 30 days.")
		}
	}
	for _, r := range inv.Resources {
		switch {
		case r.Kind == "app" && strings.Contains(r.Detail, "professional") && r.USD != nil && *r.USD > 12:
			add("trim", fmt.Sprintf("%s app costs $%.0f/mo (%s)", r.Name, *r.USD, r.Detail),
				"Professional instances are sized for production traffic. A personal site fits on one basic instance (~$5/mo).")
		case r.Kind == "droplet" && r.State == "off":
			add("kill", "Droplet "+r.Name+" is powered off", "A powered-off droplet is still billed in full.")
		case (r.Kind == "volume" || r.Kind == "disk") && r.State == "unattached":
			add("kill", r.Kind+" "+r.Name+" ("+r.Detail+") isn't attached to anything", "Billed for storage while unused.")
		case (r.Kind == "reserved IP" && r.State == "unassigned") || (r.Kind == "static IP" && r.State == "reserved"):
			add("kill", r.Kind+" "+r.IP+" isn't in use", "Unused IPs are billed by the hour.")
		case r.Kind == "snapshot" && olderThan(r.Created, 90):
			add("check", "Snapshot "+r.Name+" is from "+r.Created, "Old snapshots are rarely restored.")
		case r.Kind == "Cloud Run" && strings.HasPrefix(r.Usage, "0 requests"):
			add("kill", "Cloud Run "+r.Name+" ("+r.Project+") had no requests in 30 days", "")
		case r.Kind == "image repo" && !r.Infra && r.Bytes >= 500e6 && !strings.Contains(r.Detail, cleanupNote):
			// 0.5 GB is the free Artifact Registry storage; past that, old images are what you pay for.
			add("trim", "Image repo "+r.Name+" ("+r.Project+") holds "+bytesStr(r.Bytes)+" with no cleanup policy",
				"Old images pile up with every deploy. A cleanup policy that keeps the last few is a one-time setting.")
		case r.Kind == "bucket" && containerRegistryBucket(r.Name) && r.Bytes > 0:
			add("kill", "Bucket "+r.Name+" ("+r.Project+") is old Container Registry storage ("+bytesStr(r.Bytes)+")",
				"Google shut Container Registry down in 2025; images live in Artifact Registry now. Nothing reads this bucket anymore.")
		case r.Kind == "API key" && !r.Infra && strings.HasPrefix(r.Usage, "0 requests"):
			add("check", "API key \""+r.Name+"\" ("+r.Project+") wasn't used in 30 days",
				"Delete it if nothing needs it, and the project too if that's all it holds.")
		case r.Kind == "VM" && strings.HasPrefix(r.Detail, "e2-micro") && r.State == "running":
			microsByBilling[billing[r.Project]] = append(microsByBilling[billing[r.Project]], r.Name)
		}
	}
	for acct, vms := range microsByBilling {
		if len(vms) > 1 {
			where := fmt.Sprintf("on billing account %q", acct)
			if acct == "" {
				where = "(check whether they share a billing account)"
			}
			add("check", fmt.Sprintf("%d e2-micro VMs %s: %s", len(vms), where, strings.Join(vms, ", ")),
				"Google's free tier covers one e2-micro per billing account (in us-west1, us-central1 or us-east1). The others cost roughly $7/mo each, plus about $3.65/mo per public IP.")
		}
	}
	f.mu.Lock()
	for _, d := range f.domains {
		if d.Host == "" && !d.Mail {
			add("check", d.Name+" has no website and no email", "Renews "+d.Expires+". Let it lapse if you're not holding it for later.")
		}
	}
	f.mu.Unlock()
	return out
}

func olderThan(date string, days int) bool {
	t, err := time.Parse("2006-01-02", date)
	return err == nil && time.Since(t) > time.Duration(days)*24*time.Hour
}

// ---------- view ----------

type SiteView struct {
	siteState
	Up24   *float64    `json:"up24,omitempty"`
	Up7    *float64    `json:"up7,omitempty"`
	P50    int         `json:"p50,omitempty"` // median response, last 24h
	Strip  []int       `json:"strip"`         // last 24h in 48 half-hours: -1 none, else % up
	Domain *DomainInfo `json:"domain,omitempty"`
}

type FleetView struct {
	Inventory FleetInventory `json:"inventory"`
	Sites     []SiteView     `json:"sites"`
	Domains   []DomainInfo   `json:"domains"`
	Fixed     []FixedCost    `json:"fixed,omitempty"`
	Missing   []string       `json:"missing,omitempty"` // credentials not set up
	Pinned    []string       `json:"pinned,omitempty"`  // sites kept at the top of Traffic
}

func (f *Fleet) View() FleetView {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := FleetView{Inventory: f.inv, Fixed: f.cfg.Fixed}
	v.Pinned = f.pinnedLocked()
	if f.doToken == "" {
		v.Missing = append(v.Missing, "DigitalOcean (digitalocean.json)")
	}
	if f.gcp == nil {
		v.Missing = append(v.Missing, "Google Cloud (fleet-token.json)")
	}
	now := time.Now()
	for _, s := range f.sites {
		sv := SiteView{siteState: *s, Strip: make([]int, 48), Domain: f.domains[s.Name]}
		var n24, up24, n7, up7 int
		var lat []int
		slotN, slotUp := make([]int, 48), make([]int, 48)
		for _, h := range f.history {
			if h.ours() {
				continue // recorded before checkAll learned to skip these
			}
			ms, ok := h.R[s.Name]
			if !ok {
				continue
			}
			age := now.Sub(h.T)
			n7++
			if ms >= 0 {
				up7++
			}
			if age <= 24*time.Hour {
				n24++
				slot := 47 - int(age/(30*time.Minute))
				if slot >= 0 && slot < 48 {
					slotN[slot]++
				}
				if ms >= 0 {
					up24++
					lat = append(lat, ms)
					if slot >= 0 && slot < 48 {
						slotUp[slot]++
					}
				}
			}
		}
		for i := range sv.Strip {
			sv.Strip[i] = -1
			if slotN[i] > 0 {
				sv.Strip[i] = slotUp[i] * 100 / slotN[i]
			}
		}
		if n24 > 0 {
			p := float64(up24) * 100 / float64(n24)
			sv.Up24 = &p
		}
		if n7 > 0 {
			p := float64(up7) * 100 / float64(n7)
			sv.Up7 = &p
		}
		if len(lat) > 0 {
			sort.Ints(lat)
			sv.P50 = lat[len(lat)/2]
		}
		v.Sites = append(v.Sites, sv)
	}
	sort.Slice(v.Sites, func(i, j int) bool {
		if v.Sites[i].Up != v.Sites[j].Up {
			return !v.Sites[i].Up // down first
		}
		return v.Sites[i].Name < v.Sites[j].Name
	})
	for _, d := range f.cfg.Domains {
		if info := f.domains[d.Name]; info != nil {
			v.Domains = append(v.Domains, *info)
		} else {
			v.Domains = append(v.Domains, DomainInfo{Name: d.Name, Expires: d.Expires, Registrar: d.Registrar, Checked: "config"})
		}
	}
	return v
}

type fleetSaved struct {
	Inventory FleetInventory         `json:"inventory"`
	Domains   map[string]*DomainInfo `json:"domains"`
}

// routes serves the Fleet page's data ({"setup": true} when fleet.json is missing) and a
// refresh.
func (f *Fleet) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/fleet", func(w http.ResponseWriter, r *http.Request) {
		if f == nil {
			writeJSON(w, map[string]any{"setup": true})
			return
		}
		writeJSON(w, f.View())
	})
	mux.HandleFunc("POST /api/fleet/refresh", func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) || f == nil {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		f.Refresh()
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/fleet/pin", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Site   string `json:"site"`
			Pinned bool   `json:"pinned"`
		}
		if !sameOrigin(r) || f == nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body) != nil || !validPinSite(body.Site) {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		if err := f.Pin(body.Site, body.Pinned); err != nil {
			httpErr(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
}
