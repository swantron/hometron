package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Fleet: the DigitalOcean inventory (apps, droplets, volumes, snapshots, databases, load
// balancers, reserved IPs, DNS zones) and its month-to-date bill and invoices.

func (f *Fleet) doGet(ctx context.Context, path string, out any) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.digitalocean.com/v2/"+path, nil)
	req.Header.Set("Authorization", "Bearer "+f.doToken)
	resp, err := f.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s: HTTP %d", strings.SplitN(path, "?", 2)[0], resp.StatusCode)
	}
	return json.Unmarshal(b, out)
}

// digitalOcean lists everything in the DigitalOcean account, with this month's bill so
// far and the last six invoices. Listing failures are joined into one error; the rest
// of the inventory still comes back.
func (f *Fleet) digitalOcean(ctx context.Context) ([]Resource, *float64, []Invoice, error) {
	l := &doLister{f: f, ctx: ctx}
	month, invoices := l.billing()
	l.apps()
	l.droplets()
	l.volumes()
	l.snapshots()
	l.databases()
	l.loadBalancers()
	l.reservedIPs()
	l.dnsZones()
	var err error
	if len(l.errs) > 0 {
		err = errors.New(strings.Join(l.errs, "; "))
	}
	return l.out, month, invoices, err
}

// doLister collects the DigitalOcean inventory; each method below lists one product.
type doLister struct {
	f    *Fleet
	ctx  context.Context
	out  []Resource
	errs []string
}

func (l *doLister) get(path string, out any) error { return l.f.doGet(l.ctx, path, out) }

func (l *doLister) add(r Resource) {
	r.Provider = "DigitalOcean"
	l.out = append(l.out, r)
}

func (l *doLister) fail(err error) {
	if err != nil {
		l.errs = append(l.errs, err.Error())
	}
}

func usd(v float64) *float64 { return &v }

// billing is the month-to-date usage and recent invoices.
func (l *doLister) billing() (*float64, []Invoice) {
	var bal struct {
		MTD string `json:"month_to_date_usage"`
	}
	var month *float64
	if err := l.get("customers/my/balance", &bal); err == nil {
		if v, err := strconv.ParseFloat(bal.MTD, 64); err == nil {
			month = &v
		}
	} else {
		l.fail(err)
	}
	var invs struct {
		Invoices []struct {
			Period string `json:"invoice_period"`
			Amount string `json:"amount"`
		} `json:"invoices"`
	}
	var invoices []Invoice
	if err := l.get("customers/my/invoices?per_page=6", &invs); err == nil {
		for _, i := range invs.Invoices {
			v, _ := strconv.ParseFloat(i.Amount, 64)
			invoices = append(invoices, Invoice{Period: i.Period, USD: v})
		}
	} else {
		l.fail(err)
	}
	return month, invoices
}

// apps lists App Platform apps, each priced from its components' instance sizes.
func (l *doLister) apps() {
	var tiers struct {
		Sizes []struct {
			Slug  string `json:"slug"`
			Month string `json:"usd_per_month"`
		} `json:"instance_sizes"`
	}
	price := map[string]float64{}
	if l.get("apps/tiers/instance_sizes", &tiers) == nil {
		for _, s := range tiers.Sizes {
			price[s.Slug], _ = strconv.ParseFloat(s.Month, 64)
		}
	}
	var apps struct {
		Apps []struct {
			Spec struct {
				Name     string `json:"name"`
				Services []struct {
					Name  string `json:"name"`
					Size  string `json:"instance_size_slug"`
					Count int    `json:"instance_count"`
				} `json:"services"`
				Workers []struct {
					Name  string `json:"name"`
					Size  string `json:"instance_size_slug"`
					Count int    `json:"instance_count"`
				} `json:"workers"`
				StaticSites []struct {
					Name string `json:"name"`
				} `json:"static_sites"`
				Domains []struct {
					Domain string `json:"domain"`
				} `json:"domains"`
			} `json:"spec"`
			LiveURL          string `json:"live_url"`
			DefaultIngress   string `json:"default_ingress"`
			CreatedAt        string `json:"created_at"`
			LastDeployActive string `json:"last_deployment_active_at"`
			Active           *struct {
				Phase string `json:"phase"`
			} `json:"active_deployment"`
			InProgress *struct {
				Phase string `json:"phase"`
			} `json:"in_progress_deployment"`
		} `json:"apps"`
	}
	if err := l.get("apps?per_page=100", &apps); err != nil {
		l.fail(err)
		return
	}
	for _, a := range apps.Apps {
		r := Resource{Kind: "app", Name: a.Spec.Name, URL: a.LiveURL, Created: day(a.CreatedAt)}
		var parts []string
		total := 0.0
		for _, s := range append(a.Spec.Services, a.Spec.Workers...) {
			n := max(s.Count, 1)
			parts = append(parts, fmt.Sprintf("%s %d× %s", s.Name, n, s.Size))
			total += price[s.Size] * float64(n)
		}
		for _, s := range a.Spec.StaticSites {
			parts = append(parts, s.Name+" (static)")
		}
		r.Detail = strings.Join(parts, ", ")
		if total > 0 {
			r.USD = usd(total)
		}
		if a.Active != nil {
			r.State = strings.ToLower(a.Active.Phase)
		}
		if a.InProgress != nil {
			r.State = "deploying"
		}
		if a.LastDeployActive != "" {
			r.Usage = "deployed " + day(a.LastDeployActive)
		}
		for _, d := range a.Spec.Domains {
			r.Domains = append(r.Domains, d.Domain)
		}
		l.add(r)
	}
}

func (l *doLister) droplets() {
	var drops struct {
		Droplets []struct {
			Name    string `json:"name"`
			Status  string `json:"status"`
			Created string `json:"created_at"`
			Size    struct {
				Slug  string  `json:"slug"`
				Month float64 `json:"price_monthly"`
			} `json:"size"`
			Region struct {
				Slug string `json:"slug"`
			} `json:"region"`
			Networks struct {
				V4 []struct {
					IP   string `json:"ip_address"`
					Type string `json:"type"`
				} `json:"v4"`
			} `json:"networks"`
			Backups []int `json:"backup_ids"`
		} `json:"droplets"`
	}
	if err := l.get("droplets?per_page=200", &drops); err != nil {
		l.fail(err)
		return
	}
	for _, d := range drops.Droplets {
		r := Resource{Kind: "droplet", Name: d.Name, State: d.Status, Detail: d.Size.Slug + " · " + d.Region.Slug,
			USD: usd(d.Size.Month), Created: day(d.Created)}
		for _, n := range d.Networks.V4 {
			if n.Type == "public" {
				r.IP = n.IP
			}
		}
		l.add(r)
	}
}

// volumes are priced at DigitalOcean's $0.10/GB-month.
func (l *doLister) volumes() {
	var vols struct {
		Volumes []struct {
			Name     string `json:"name"`
			Size     int    `json:"size_gigabytes"`
			Droplets []int  `json:"droplet_ids"`
			Created  string `json:"created_at"`
		} `json:"volumes"`
	}
	if l.get("volumes?per_page=200", &vols) != nil {
		return
	}
	for _, v := range vols.Volumes {
		st := "attached"
		if len(v.Droplets) == 0 {
			st = "unattached"
		}
		l.add(Resource{Kind: "volume", Name: v.Name, Detail: fmt.Sprintf("%d GB", v.Size), State: st,
			USD: usd(float64(v.Size) * 0.10), Created: day(v.Created)})
	}
}

// snapshots are priced at DigitalOcean's $0.06/GB-month.
func (l *doLister) snapshots() {
	var snaps struct {
		Snapshots []struct {
			Name    string  `json:"name"`
			Size    float64 `json:"size_gigabytes"`
			Created string  `json:"created_at"`
			Type    string  `json:"resource_type"`
		} `json:"snapshots"`
	}
	if l.get("snapshots?per_page=200", &snaps) != nil {
		return
	}
	for _, s := range snaps.Snapshots {
		l.add(Resource{Kind: "snapshot", Name: s.Name, Detail: fmt.Sprintf("%s · %.1f GB", s.Type, s.Size),
			USD: usd(s.Size * 0.06), Created: day(s.Created)})
	}
}

func (l *doLister) databases() {
	var dbs struct {
		Databases []struct {
			Name    string `json:"name"`
			Engine  string `json:"engine"`
			Size    string `json:"size"`
			Status  string `json:"status"`
			Created string `json:"created_at"`
		} `json:"databases"`
	}
	if l.get("databases", &dbs) != nil {
		return
	}
	for _, d := range dbs.Databases {
		l.add(Resource{Kind: "database", Name: d.Name, Detail: d.Engine + " · " + d.Size, State: d.Status, Created: day(d.Created)})
	}
}

func (l *doLister) loadBalancers() {
	var lbs struct {
		LBs []struct {
			Name    string `json:"name"`
			Status  string `json:"status"`
			IP      string `json:"ip"`
			Created string `json:"created_at"`
		} `json:"load_balancers"`
	}
	if l.get("load_balancers", &lbs) != nil {
		return
	}
	for _, lb := range lbs.LBs {
		l.add(Resource{Kind: "load balancer", Name: lb.Name, State: lb.Status, IP: lb.IP, Created: day(lb.Created)})
	}
}

// reservedIPs: an unassigned one is billed while doing nothing.
func (l *doLister) reservedIPs() {
	var rips struct {
		IPs []struct {
			IP      string           `json:"ip"`
			Droplet *json.RawMessage `json:"droplet"`
		} `json:"reserved_ips"`
	}
	if l.get("reserved_ips", &rips) != nil {
		return
	}
	for _, ip := range rips.IPs {
		st := "assigned"
		if ip.Droplet == nil || string(*ip.Droplet) == "null" {
			st = "unassigned"
		}
		l.add(Resource{Kind: "reserved IP", Name: ip.IP, IP: ip.IP, State: st})
	}
}

func (l *doLister) dnsZones() {
	var doms struct {
		Domains []struct {
			Name string `json:"name"`
		} `json:"domains"`
	}
	if l.get("domains", &doms) != nil {
		return
	}
	for _, d := range doms.Domains {
		l.add(Resource{Kind: "DNS zone", Name: d.Name, Infra: true})
	}
}

func day(ts string) string {
	if len(ts) >= 10 {
		return ts[:10]
	}
	return ts
}
