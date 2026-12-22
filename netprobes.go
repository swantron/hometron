package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Probes NetWatch runs: Tailscale node status, the server's own Wi-Fi link, and the
// ping / DNS / traceroute measurements behind each minute's sample.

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
