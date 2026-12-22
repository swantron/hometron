package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Fleet: domains: where each one points (which site or service), its nameservers, and
// when its registration runs out (RDAP).

type DomainInfo struct {
	Name      string   `json:"name"`
	IPs       []string `json:"ips,omitempty"`
	Host      string   `json:"host"`       // where the site lives
	Target    string   `json:"target"`     // the resource serving it, when known
	DNS       string   `json:"dns"`        // who answers for the domain
	Mail      bool     `json:"mail"`       // has MX records
	Expires   string   `json:"expires"`    // registration
	Registrar string   `json:"registrar"`  // from config
	Checked   string   `json:"rdapSource"` // "registry" or "config"
}

// lookupDomains resolves each domain and names whatever serves it.
func (f *Fleet) lookupDomains(ctx context.Context, res []Resource) {
	byIP := map[string]Resource{}
	byDomain := map[string]Resource{}
	for _, r := range res {
		if r.IP != "" {
			byIP[r.IP] = r
		}
		for _, d := range r.Domains {
			byDomain[d] = r
		}
	}
	var wg sync.WaitGroup
	for _, d := range f.cfg.Domains {
		wg.Add(1)
		go func() {
			defer wg.Done()
			info := &DomainInfo{Name: d.Name, Registrar: d.Registrar, Expires: d.Expires, Checked: "config"}
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			var r net.Resolver
			info.IPs, _ = r.LookupHost(ctx, d.Name)
			cname, _ := r.LookupCNAME(ctx, "www."+d.Name)
			if mx, _ := r.LookupMX(ctx, d.Name); len(mx) > 0 {
				info.Mail = true
			}
			if ns, _ := r.LookupNS(ctx, d.Name); len(ns) > 0 {
				info.DNS = dnsHost(ns[0].Host)
			}
			info.Host, info.Target = hostOf(d.Name, info.IPs, cname, byIP, byDomain, res)
			if exp := f.rdapExpiry(ctx, d.Name); exp != "" {
				info.Expires, info.Checked = exp, "registry"
			}
			f.mu.Lock()
			f.domains[d.Name] = info
			f.mu.Unlock()
		}()
	}
	wg.Wait()
}

func dnsHost(ns string) string {
	ns = strings.ToLower(strings.TrimSuffix(ns, "."))
	switch {
	case strings.Contains(ns, "squarespacedns"):
		return "Squarespace"
	case strings.Contains(ns, "googledomains"):
		return "Squarespace (ex-Google Domains)"
	case strings.Contains(ns, "digitalocean"):
		return "DigitalOcean"
	case strings.Contains(ns, "nsone"):
		return "NS1 (Squarespace)"
	case strings.Contains(ns, "cloudflare"):
		return "Cloudflare"
	case strings.Contains(ns, "vercel"):
		return "Vercel"
	}
	return ns
}

// hostOf names the platform behind a domain from its addresses and www CNAME.
func hostOf(domain string, ips []string, cname string, byIP, byDomain map[string]Resource, res []Resource) (string, string) {
	if r, ok := byDomain[domain]; ok {
		if r.Kind == "Firebase site" {
			return "Firebase Hosting", r.Name + " (" + r.Project + ")"
		}
		return r.Provider + " " + r.Kind, r.Name
	}
	for _, ip := range ips {
		if r, ok := byIP[ip]; ok {
			return r.Provider + " " + r.Kind, r.Name
		}
	}
	stem := strings.SplitN(domain, ".", 2)[0]
	find := func(kinds ...string) string {
		for _, r := range res {
			for _, k := range kinds {
				if r.Kind == k && (r.Name == stem || strings.HasPrefix(r.Name, stem) || strings.Contains(r.URL, stem) || strings.Contains(cname, r.Name)) {
					return r.Name + " (" + r.Project + ")"
				}
			}
		}
		return ""
	}
	cname = strings.ToLower(cname)
	for _, ip := range ips {
		switch {
		case ip == "199.36.158.100" || strings.HasSuffix(strings.TrimSuffix(cname, "."), ".web.app"):
			return "Firebase Hosting", find("Firebase site")
		case strings.HasPrefix(ip, "216.239.3") && strings.HasSuffix(ip, ".21"):
			return "Google (Cloud Run / App Engine)", find("Cloud Run")
		case ip == "76.76.21.21" || strings.Contains(cname, "vercel"):
			return "Vercel", ""
		case strings.HasPrefix(ip, "185.199.10") && strings.HasSuffix(ip, ".153"):
			return "GitHub Pages", strings.TrimSuffix(cname, ".")
		}
	}
	if len(ips) > 0 {
		return "unknown (" + ips[0] + ")", ""
	}
	return "", ""
}

// rdapExpiry asks the registry (via rdap.org's redirector) when a domain expires.
func (f *Fleet) rdapExpiry(ctx context.Context, domain string) string {
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://rdap.org/domain/"+url.PathEscape(domain), nil)
	req.Header.Set("Accept", "application/rdap+json")
	resp, err := f.http.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var r struct {
		Events []struct {
			Action string `json:"eventAction"`
			Date   string `json:"eventDate"`
		} `json:"events"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r) != nil {
		return ""
	}
	for _, e := range r.Events {
		if e.Action == "expiration" {
			if t, err := time.Parse(time.RFC3339, e.Date); err == nil {
				return t.Local().Format("2006-01-02")
			}
			return day(e.Date)
		}
	}
	return ""
}
