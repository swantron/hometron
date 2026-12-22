package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fleet: the Google Cloud inventory, project by project (Cloud Run, VMs, disks, IPs,
// functions, image repos, Firebase sites, buckets, API keys), plus the Cloud Monitoring
// numbers that show whether each is used.

// gget calls a Google API, charging quota to project (the project being looked at, so
// no API needs turning on anywhere else). Disabled APIs come back as errAPIOff.
var errAPIOff = errors.New("api not enabled")

// errScope: the API only accepts full cloud-platform access, which hometron doesn't ask for.
var errScope = errors.New("needs full cloud access")

func (f *Fleet) gget(ctx context.Context, project, rawURL string, out any) error {
	err := f.gcp.DoAs(ctx, "GET", rawURL, project, nil, out)
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == 403 || ae.Status == 404) && (strings.Contains(ae.Body, "SERVICE_DISABLED") || strings.Contains(ae.Body, "has not been used") || strings.Contains(ae.Body, "is disabled")) {
		return errAPIOff
	}
	if errors.As(err, &ae) && ae.Status == 403 && strings.Contains(ae.Body, "insufficient authentication scopes") {
		return errScope
	}
	return err
}

func (f *Fleet) googleCloud(ctx context.Context) ([]Resource, []GCPProject, []string) {
	qp := f.cfg.QuotaProject
	var errs []string
	var pl struct {
		Projects []struct {
			ID      string `json:"projectId"`
			Name    string `json:"name"`
			Created string `json:"createTime"`
		} `json:"projects"`
	}
	if err := f.gget(ctx, qp, "https://cloudresourcemanager.googleapis.com/v1/projects?filter=lifecycleState%3AACTIVE&pageSize=200", &pl); err != nil {
		return nil, nil, []string{"Google Cloud projects: " + shortErr(err)}
	}
	accounts := map[string]string{}
	var ba struct {
		Accounts []struct {
			Name, DisplayName string
		} `json:"billingAccounts"`
	}
	if f.gget(ctx, qp, "https://cloudbilling.googleapis.com/v1/billingAccounts", &ba) == nil {
		seen := map[string]int{}
		for _, a := range ba.Accounts {
			seen[a.DisplayName]++
		}
		for _, a := range ba.Accounts {
			name := a.DisplayName
			if seen[name] > 1 || name == "" { // tell same-named accounts apart by the end of their ID
				id := strings.TrimPrefix(a.Name, "billingAccounts/")
				name = strings.TrimSpace(name + " …" + id[max(0, len(id)-6):])
			}
			accounts[a.Name] = name
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	var all []Resource
	projects := make([]GCPProject, len(pl.Projects))
	for i, p := range pl.Projects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gp := GCPProject{ID: p.ID, Name: p.Name, Created: day(p.Created)}
			var bi struct {
				Account string `json:"billingAccountName"`
				Enabled bool   `json:"billingEnabled"`
			}
			if f.gget(ctx, qp, "https://cloudbilling.googleapis.com/v1/projects/"+p.ID+"/billingInfo", &bi) == nil {
				gp.Billed = bi.Enabled
				gp.BillRead = true
				gp.Billing = accounts[bi.Account]
				if gp.Billing == "" {
					gp.Billing = strings.TrimPrefix(bi.Account, "billingAccounts/")
				}
			}
			res, apis, perrs := f.gcpProject(ctx, p.ID)
			gp.APIs = len(apis)
			for _, a := range apis {
				if !defaultAPI(a) {
					gp.Notable = append(gp.Notable, a)
				}
			}
			sort.Strings(gp.Notable)
			for _, r := range res {
				if !r.Infra {
					gp.Resources++
				}
			}
			mu.Lock()
			projects[i] = gp
			all = append(all, res...)
			for _, e := range perrs {
				errs = append(errs, p.ID+": "+e)
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(projects, func(i, j int) bool { return projects[i].ID < projects[j].ID })
	return all, projects, errs
}

// gcpProject lists one project's resources, asking only the APIs it has turned on.
func (f *Fleet) gcpProject(ctx context.Context, p string) ([]Resource, []string, []string) {
	on, err := f.enabledAPIs(ctx, p)
	if err == errAPIOff {
		return f.apiKeys(ctx, p), nil, nil // not even Service Usage is on: nothing runs here, but it can still hold an API key
	}
	if err != nil {
		return nil, nil, []string{"enabled APIs: " + shortErr(err)}
	}
	l := &gcpLister{f: f, ctx: ctx, p: p}
	if on["run"] {
		l.cloudRun()
	}
	if on["compute"] {
		l.vms()
		l.disks()
		l.staticIPs()
	}
	if on["cloudfunctions"] {
		l.functions()
	}
	if on["artifactregistry"] {
		l.imageRepos()
	}
	if on["firebasehosting"] {
		l.firebaseSites()
	}
	if on["storage"] || on["storage-api"] || on["storage-component"] {
		l.buckets()
	}
	out := append(l.out, f.apiKeys(ctx, p)...)
	var apis []string
	for a := range on {
		apis = append(apis, a)
	}
	return out, apis, l.errs
}

// enabledAPIs is the set of services turned on in a project ("run", "compute", ...).
func (f *Fleet) enabledAPIs(ctx context.Context, p string) (map[string]bool, error) {
	var su struct {
		Services []struct {
			Config struct {
				Name string `json:"name"`
			} `json:"config"`
		} `json:"services"`
	}
	if err := f.gget(ctx, p, "https://serviceusage.googleapis.com/v1/projects/"+p+"/services?filter=state:ENABLED&pageSize=200", &su); err != nil {
		return nil, err
	}
	on := map[string]bool{}
	for _, s := range su.Services {
		on[strings.TrimSuffix(s.Config.Name, ".googleapis.com")] = true
	}
	return on, nil
}

// gcpLister collects one project's resources; each method below lists one service.
type gcpLister struct {
	f    *Fleet
	ctx  context.Context
	p    string
	out  []Resource
	errs []string
}

func (l *gcpLister) get(url string, out any) error { return l.f.gget(l.ctx, l.p, url, out) }

func (l *gcpLister) add(r Resource) {
	r.Provider, r.Project = "Google Cloud", l.p
	l.out = append(l.out, r)
}

// note records a listing failure worth showing. An API that's off, or a listing the
// read-only token can't do, isn't one.
func (l *gcpLister) note(what string, err error) {
	if err != nil && err != errAPIOff && err != errScope {
		l.errs = append(l.errs, what+": "+shortErr(err))
	}
}

// cloudRun lists Cloud Run services (with 30 days of requests) and jobs.
func (l *gcpLister) cloudRun() {
	var rs struct {
		Services []struct {
			Name     string `json:"name"`
			URI      string `json:"uri"`
			Created  string `json:"createTime"`
			Updated  string `json:"updateTime"`
			Template struct {
				Scaling struct {
					Min int `json:"minInstanceCount"`
				} `json:"scaling"`
			} `json:"template"`
			Terminal struct {
				State string `json:"state"`
			} `json:"terminalCondition"`
		} `json:"services"`
	}
	err := l.get("https://run.googleapis.com/v2/projects/"+l.p+"/locations/-/services", &rs)
	l.note("Cloud Run", err)
	reqs := l.f.runRequests(l.ctx, l.p)
	for _, s := range rs.Services {
		parts := strings.Split(s.Name, "/") // projects/P/locations/L/services/N
		name, region := parts[len(parts)-1], parts[3]
		d := region
		if s.Template.Scaling.Min > 0 {
			d += fmt.Sprintf(" · min %d instance(s) always on", s.Template.Scaling.Min)
		}
		r := Resource{Kind: "Cloud Run", Name: name, Detail: d, URL: s.URI, Created: day(s.Created), State: strings.ToLower(strings.TrimPrefix(s.Terminal.State, "CONDITION_"))}
		if n, ok := reqs[name]; ok {
			r.Usage = fmt.Sprintf("%s requests/30d (%s OK)", compact(n[0]), compact(n[1]))
		} else {
			r.Usage = "0 requests/30d"
		}
		l.add(r)
	}
	if err == errScope { // can't list services: show the ones monitoring saw serving traffic
		for name, n := range reqs {
			l.add(Resource{Kind: "Cloud Run", Name: name, Detail: "from monitoring (listing needs full access)",
				Usage: fmt.Sprintf("%s requests/30d (%s OK)", compact(n[0]), compact(n[1]))})
		}
	}
	var js struct {
		Jobs []struct {
			Name string `json:"name"`
		} `json:"jobs"`
	}
	if l.get("https://run.googleapis.com/v2/projects/"+l.p+"/locations/-/jobs", &js) == nil {
		for _, j := range js.Jobs {
			l.add(Resource{Kind: "Cloud Run job", Name: j.Name[strings.LastIndex(j.Name, "/")+1:]})
		}
	}
}

// vms lists Compute Engine VMs with their public IP and a week's average CPU.
func (l *gcpLister) vms() {
	var vms struct {
		Items map[string]struct {
			Instances []struct {
				Name    string `json:"name"`
				Status  string `json:"status"`
				Machine string `json:"machineType"`
				Created string `json:"creationTimestamp"`
				NICs    []struct {
					Access []struct {
						NatIP string `json:"natIP"`
					} `json:"accessConfigs"`
				} `json:"networkInterfaces"`
			} `json:"instances"`
		} `json:"items"`
	}
	err := l.get("https://compute.googleapis.com/compute/v1/projects/"+l.p+"/aggregated/instances?returnPartialSuccess=true", &vms)
	l.note("VMs", err)
	cpu := l.f.vmCPU(l.ctx, l.p)
	for zone, z := range vms.Items {
		for _, v := range z.Instances {
			r := Resource{Kind: "VM", Name: v.Name, State: strings.ToLower(v.Status), Created: day(v.Created),
				Detail: v.Machine[strings.LastIndex(v.Machine, "/")+1:] + " · " + strings.TrimPrefix(zone, "zones/")}
			for _, n := range v.NICs {
				for _, a := range n.Access {
					if a.NatIP != "" {
						r.IP = a.NatIP
					}
				}
			}
			if c, ok := cpu[v.Name]; ok {
				r.Usage = fmt.Sprintf("%.0f%% CPU avg/7d", c*100)
			}
			l.add(r)
		}
	}
}

// disks lists persistent disks; an unattached one is costing money for nothing.
func (l *gcpLister) disks() {
	var disks struct {
		Items map[string]struct {
			Disks []struct {
				Name  string   `json:"name"`
				Size  string   `json:"sizeGb"`
				Type  string   `json:"type"`
				Users []string `json:"users"`
			} `json:"disks"`
		} `json:"items"`
	}
	if l.get("https://compute.googleapis.com/compute/v1/projects/"+l.p+"/aggregated/disks?returnPartialSuccess=true", &disks) != nil {
		return
	}
	for _, z := range disks.Items {
		for _, d := range z.Disks {
			st := "attached"
			if len(d.Users) == 0 {
				st = "unattached"
			}
			l.add(Resource{Kind: "disk", Name: d.Name, Detail: d.Size + " GB " + d.Type[strings.LastIndex(d.Type, "/")+1:], State: st, Infra: st == "attached"})
		}
	}
}

// staticIPs lists reserved external addresses (internal ones are free and skipped).
func (l *gcpLister) staticIPs() {
	var addrs struct {
		Items map[string]struct {
			Addresses []struct {
				Name    string `json:"name"`
				Address string `json:"address"`
				Status  string `json:"status"`
				Type    string `json:"addressType"`
			} `json:"addresses"`
		} `json:"items"`
	}
	if l.get("https://compute.googleapis.com/compute/v1/projects/"+l.p+"/aggregated/addresses?returnPartialSuccess=true", &addrs) != nil {
		return
	}
	for _, z := range addrs.Items {
		for _, a := range z.Addresses {
			if a.Type == "INTERNAL" {
				continue
			}
			l.add(Resource{Kind: "static IP", Name: a.Name, IP: a.Address, State: strings.ToLower(strings.ReplaceAll(a.Status, "_", " "))})
		}
	}
}

// functions lists Cloud Functions. 2nd-gen ones also run as a Cloud Run service of the
// same name, listed by cloudRun.
func (l *gcpLister) functions() {
	var fs struct {
		Functions []struct {
			Name    string `json:"name"`
			State   string `json:"state"`
			Env     string `json:"environment"`
			Updated string `json:"updateTime"`
		} `json:"functions"`
	}
	err := l.get("https://cloudfunctions.googleapis.com/v2/projects/"+l.p+"/locations/-/functions", &fs)
	l.note("Functions", err)
	for _, fn := range fs.Functions {
		l.add(Resource{Kind: "function", Name: fn.Name[strings.LastIndex(fn.Name, "/")+1:], State: strings.ToLower(fn.State),
			Detail: strings.ToLower(strings.ReplaceAll(fn.Env, "_", " ")), Usage: "updated " + day(fn.Updated)})
	}
}

// imageRepos lists Artifact Registry repositories in US locations, with their size and
// whether a cleanup policy keeps them from growing forever.
func (l *gcpLister) imageRepos() {
	var locs struct {
		Locations []struct {
			ID string `json:"locationId"`
		} `json:"locations"`
	}
	if l.get("https://artifactregistry.googleapis.com/v1/projects/"+l.p+"/locations", &locs) != nil {
		return
	}
	for _, loc := range locs.Locations {
		if !strings.HasPrefix(loc.ID, "us") { // where these projects keep images
			continue
		}
		var rs struct {
			Repos []struct {
				Name    string         `json:"name"`
				Size    string         `json:"sizeBytes"`
				Fmt     string         `json:"format"`
				Cleanup map[string]any `json:"cleanupPolicies"`
			} `json:"repositories"`
		}
		if l.get("https://artifactregistry.googleapis.com/v1/projects/"+l.p+"/locations/"+loc.ID+"/repositories", &rs) != nil {
			continue
		}
		for _, r := range rs.Repos {
			n, _ := strconv.ParseFloat(r.Size, 64)
			if len(r.Cleanup) == 0 && n >= 500e6 {
				// The list leaves cleanup policies out; only a repo big enough to flag is worth asking about.
				var one struct {
					Cleanup map[string]any `json:"cleanupPolicies"`
				}
				if l.get("https://artifactregistry.googleapis.com/v1/"+r.Name, &one) == nil {
					r.Cleanup = one.Cleanup
				}
			}
			name := r.Name[strings.LastIndex(r.Name, "/")+1:]
			detail := fmt.Sprintf("%s · %s · %s", loc.ID, strings.ToLower(r.Fmt), bytesStr(n))
			if len(r.Cleanup) > 0 {
				detail += " · " + cleanupNote
			}
			l.add(Resource{Kind: "image repo", Name: name, Detail: detail, Bytes: n,
				Infra: n < 1e6 || name == "gcf-artifacts" || name == "gae-standard"})
		}
	}
}

// firebaseSites lists Firebase Hosting sites and their custom domains.
func (l *gcpLister) firebaseSites() {
	var hs struct {
		Sites []struct {
			Name string `json:"name"`
			URL  string `json:"defaultUrl"`
			Type string `json:"type"`
		} `json:"sites"`
	}
	err := l.get("https://firebasehosting.googleapis.com/v1beta1/projects/"+l.p+"/sites", &hs)
	l.note("Firebase Hosting", err)
	for _, s := range hs.Sites {
		r := Resource{Kind: "Firebase site", Name: s.Name[strings.LastIndex(s.Name, "/")+1:], URL: s.URL}
		// Its custom domains: the ones it serves go in Domains (so a domain on the shared
		// Firebase address is matched to the right site), the redirects in Detail.
		var cd struct {
			Domains []struct {
				Name     string `json:"name"`
				Redirect string `json:"redirectTarget"`
			} `json:"customDomains"`
		}
		if l.get("https://firebasehosting.googleapis.com/v1beta1/"+s.Name+"/customDomains", &cd) == nil {
			var redirects []string
			for _, d := range cd.Domains {
				name := d.Name[strings.LastIndex(d.Name, "/")+1:]
				if d.Redirect != "" {
					redirects = append(redirects, name)
				} else {
					r.Domains = append(r.Domains, name)
				}
			}
			if len(redirects) > 0 {
				r.Detail = "also " + strings.Join(redirects, ", ") + " (redirect)"
			}
		}
		l.add(r)
	}
}

// buckets lists Cloud Storage buckets with their size from monitoring.
func (l *gcpLister) buckets() {
	var bs struct {
		Items []struct {
			Name     string `json:"name"`
			Location string `json:"location"`
			Created  string `json:"timeCreated"`
		} `json:"items"`
	}
	err := l.get("https://storage.googleapis.com/storage/v1/b?project="+l.p, &bs)
	l.note("buckets", err)
	sizes := l.f.bucketBytes(l.ctx, l.p)
	for _, b := range bs.Items {
		r := Resource{Kind: "bucket", Name: b.Name, Detail: strings.ToLower(b.Location), Created: day(b.Created), Infra: platformBucket(b.Name)}
		if n, ok := sizes[b.Name]; ok {
			r.Detail += " · " + bytesStr(n)
			r.Bytes = n
		}
		l.add(r)
	}
}

// apiKeys lists a project's API keys with 30 days of requests each.
func (f *Fleet) apiKeys(ctx context.Context, p string) []Resource {
	var out []Resource
	// API keys: a project that "runs nothing" often exists only to hold one (a Gemini key
	// from AI Studio, say). List them with 30 days of requests so an unused key is obvious
	// and a project holding a live one isn't called empty. The API Keys API is asked through
	// the quota project, since it's rarely turned on in the project that owns the key.
	var ks struct {
		Keys []struct {
			UID          string `json:"uid"`
			Name         string `json:"displayName"`
			Created      string `json:"createTime"`
			Restrictions struct {
				Targets []struct {
					Service string `json:"service"`
				} `json:"apiTargets"`
			} `json:"restrictions"`
		} `json:"keys"`
	}
	if err := f.gget(ctx, f.cfg.QuotaProject, "https://apikeys.googleapis.com/v2/projects/"+p+"/locations/global/keys", &ks); err == nil && len(ks.Keys) > 0 {
		uses := f.monitoring(ctx, p, "serviceruntime.googleapis.com/api/request_count", "ALIGN_SUM", "resource.label.credential_id", 30*24*time.Hour, "")
		for _, k := range ks.Keys {
			var svcs []string
			for _, t := range k.Restrictions.Targets {
				svcs = append(svcs, strings.TrimSuffix(t.Service, ".googleapis.com"))
			}
			detail := "any API"
			if len(svcs) > 0 {
				detail = strings.Join(svcs, ", ")
			}
			name := k.Name
			if name == "" {
				name = "unnamed key"
			}
			n := 0.0
			if u := uses["apikey:"+k.UID]; u != nil {
				n = u[0]
			}
			// Firebase makes a browser key for every web app; deleting it breaks the app's sign-in and SDK.
			firebase := strings.Contains(name, "auto created by Firebase")
			if firebase {
				detail = "Firebase web SDK"
			}
			out = append(out, Resource{Provider: "Google Cloud", Project: p, Kind: "API key", Name: name, Detail: detail, Created: day(k.Created), Usage: compact(n) + " requests/30d", Infra: firebase})
		}
	}
	return out
}

// containerRegistryBucket: the bucket gcr.io kept images in (artifacts.<project>.appspot.com,
// or us./eu./asia. in front of it).
func containerRegistryBucket(name string) bool {
	n := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(name, "us."), "eu."), "asia.")
	return strings.HasPrefix(n, "artifacts.") && strings.HasSuffix(n, ".appspot.com")
}

const cleanupNote = "cleanup policy"

// platformBucket: buckets Google makes for App Engine, Cloud Build, Functions and Firebase.
func platformBucket(name string) bool {
	for _, s := range []string{".appspot.com", "_cloudbuild", "gcf-sources-", "gcf-v2-", "gcf-uploads", ".firebasestorage.app", "artifacts.", "-tfstate"} {
		if strings.Contains(name, s) {
			return true
		}
	}
	return false
}

// monitoring sums or averages one metric per resource label over a window.
func (f *Fleet) monitoring(ctx context.Context, p, metric, aligner, groupBy string, window time.Duration, extraGroup string) map[string][]float64 {
	q := url.Values{}
	q.Set("filter", `metric.type="`+metric+`"`)
	q.Set("interval.startTime", time.Now().Add(-window).UTC().Format(time.RFC3339))
	q.Set("interval.endTime", time.Now().UTC().Format(time.RFC3339))
	q.Set("aggregation.alignmentPeriod", strconv.Itoa(int(window.Seconds()))+"s")
	q.Set("aggregation.perSeriesAligner", aligner)
	if aligner == "ALIGN_SUM" {
		q.Set("aggregation.crossSeriesReducer", "REDUCE_SUM")
		q.Add("aggregation.groupByFields", groupBy)
		if extraGroup != "" {
			q.Add("aggregation.groupByFields", extraGroup)
		}
	}
	var r struct {
		Series []struct {
			Metric struct {
				Labels map[string]string `json:"labels"`
			} `json:"metric"`
			Resource struct {
				Labels map[string]string `json:"labels"`
			} `json:"resource"`
			Points []struct {
				Value struct {
					Int    string   `json:"int64Value"`
					Double *float64 `json:"doubleValue"`
				} `json:"value"`
			} `json:"points"`
		} `json:"timeSeries"`
	}
	out := map[string][]float64{}
	u := "https://monitoring.googleapis.com/v3/projects/" + p + "/timeSeries?" + q.Encode()
	// Charged to the project being read; one without the Monitoring API on (an AI Studio
	// project, say) is read through the quota project instead.
	if f.gget(ctx, p, u, &r) != nil && (p == f.cfg.QuotaProject || f.gget(ctx, f.cfg.QuotaProject, u, &r) != nil) {
		return out
	}
	for _, s := range r.Series {
		key := s.Resource.Labels[strings.TrimPrefix(groupBy, "resource.label.")]
		if key == "" {
			key = s.Metric.Labels[strings.TrimPrefix(groupBy, "metric.label.")]
		}
		total := 0.0
		for _, pt := range s.Points {
			if pt.Value.Double != nil {
				total += *pt.Value.Double
			} else {
				v, _ := strconv.ParseFloat(pt.Value.Int, 64)
				total += v
			}
		}
		if aligner == "ALIGN_MEAN" && len(s.Points) > 0 {
			total /= float64(len(s.Points))
		}
		ok := 0.0
		if s.Metric.Labels["response_code_class"] == "2xx" || extraGroup == "" {
			ok = total
		}
		cur := out[key]
		if cur == nil {
			cur = []float64{0, 0}
		}
		out[key] = []float64{cur[0] + total, cur[1] + ok}
	}
	return out
}

// runRequests: [all, 2xx] requests per Cloud Run service over 30 days.
func (f *Fleet) runRequests(ctx context.Context, p string) map[string][]float64 {
	return f.monitoring(ctx, p, "run.googleapis.com/request_count", "ALIGN_SUM", "resource.label.service_name", 30*24*time.Hour, "metric.label.response_code_class")
}

// vmCPU: average CPU utilization (0..1) per VM over 7 days.
func (f *Fleet) vmCPU(ctx context.Context, p string) map[string]float64 {
	out := map[string]float64{}
	for k, v := range f.monitoring(ctx, p, "compute.googleapis.com/instance/cpu/utilization", "ALIGN_MEAN", "metric.label.instance_name", 7*24*time.Hour, "") {
		out[k] = v[0]
	}
	return out
}

// bucketBytes: bytes stored per bucket (the metric is sampled daily).
func (f *Fleet) bucketBytes(ctx context.Context, p string) map[string]float64 {
	out := map[string]float64{}
	for k, v := range f.monitoring(ctx, p, "storage.googleapis.com/storage/total_bytes", "ALIGN_MEAN", "resource.label.bucket_name", 2*24*time.Hour, "") {
		out[k] = v[0]
	}
	return out
}

// defaultAPI: services Google turns on for new projects (or that come along with
// them). Anything else on an otherwise empty project hints at a key in use.
func defaultAPI(a string) bool {
	for _, p := range []string{"bigquery", "storage", "cloudapis", "cloudtrace", "datastore", "logging", "monitoring", "servicemanagement",
		"serviceusage", "sql-component", "analyticshub", "dataform", "dataplex", "appenginereporting", "deploymentmanager", "oslogin",
		"runtimeconfig", "telemetry", "compute", "iamcredentials", "sts", "backupdr", "servicenetworking", "cloudresourcemanager",
		"pubsub", "containerregistry", "artifactregistry", "cloudbuild", "run", "iam", "secretmanager", "cloudbilling", "source", "testing"} {
		if a == p || strings.HasPrefix(a, p) && (p == "bigquery" || p == "storage") {
			return true
		}
	}
	return false
}
