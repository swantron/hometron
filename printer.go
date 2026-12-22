package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Printer reads ink/toner levels and state with IPP Get-Printer-Attributes, which every
// network printer from the last 15 years answers on port 631. No driver, no HP app.
type Printer struct {
	host string // fixed host from <state>/printer.json {"host": "..."}, or "" to find one
	lan  *Network
	http *http.Client
	seen string // <state>/printer-seen: where it was last found, to try first after a restart

	mu   sync.Mutex
	last PrinterView
}

type PrinterView struct {
	Name    string    `json:"name,omitempty"`
	State   string    `json:"state"` // idle | printing | stopped | offline
	Reasons []string  `json:"reasons,omitempty"`
	Message string    `json:"message,omitempty"`
	Markers []Marker  `json:"markers,omitempty"`
	Host    string    `json:"-"`
	At      time.Time `json:"at"`
}

type Marker struct {
	Name  string `json:"name"`
	Level int    `json:"level"` // percent; -1 unknown
	Color string `json:"color,omitempty"`
}

func newPrinter(stateDir string, lan *Network) *Printer {
	p := &Printer{lan: lan, http: &http.Client{Timeout: 8 * time.Second}, seen: filepath.Join(stateDir, "printer-seen")}
	if b, err := os.ReadFile(p.seen); err == nil {
		p.last.Host = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(filepath.Join(stateDir, "printer.json")); err == nil {
		var c struct{ Host string }
		if json.Unmarshal(b, &c) == nil {
			p.host = c.Host
		}
	}
	return p
}

var printerVendors = []string{"HP", "Hewlett", "Brother", "Canon", "Epson", "Seiko Epson", "Xerox", "Lexmark", "Kyocera", "Ricoh"}

func (p *Printer) Run(ctx context.Context) {
	for {
		wait := 5 * time.Minute
		if !p.poll(ctx) && p.View() == nil {
			wait = 30 * time.Second // at startup the network scan may not have finished yet
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// poll asks the printer for its state; it reports whether one answered.
func (p *Printer) poll(ctx context.Context) bool {
	hosts := []string{p.host}
	if p.host == "" {
		hosts = nil
		p.mu.Lock()
		if p.last.Host != "" {
			hosts = append(hosts, p.last.Host)
		}
		p.mu.Unlock()
		for _, h := range p.lan.Last().Hosts {
			for _, v := range printerVendors {
				if strings.HasPrefix(h.Vendor, v) {
					hosts = append(hosts, h.IP)
					break
				}
			}
		}
	}
	for _, h := range hosts {
		v, err := p.query(ctx, h)
		if err == nil {
			v.Host, v.At = h, time.Now()
			p.mu.Lock()
			if p.last.Host != h {
				os.WriteFile(p.seen, []byte(h), 0o600)
			}
			p.last = v
			p.mu.Unlock()
			return true
		}
	}
	p.mu.Lock()
	if !p.last.At.IsZero() {
		p.last.State = "offline" // keep the last known ink levels
	}
	p.mu.Unlock()
	return false
}

func (p *Printer) View() *PrinterView {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last.At.IsZero() {
		return nil
	}
	v := p.last
	return &v
}

func (p *Printer) query(ctx context.Context, host string) (PrinterView, error) {
	uri := "ipp://" + host + ":631/ipp/print"
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+net.JoinHostPort(host, "631")+"/ipp/print", bytes.NewReader(ippGetAttrs(uri)))
	req.Header.Set("Content-Type", "application/ipp")
	res, err := p.http.Do(req)
	if err != nil {
		return PrinterView{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return PrinterView{}, fmt.Errorf("IPP HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return PrinterView{}, err
	}
	attrs, err := parseIPP(b)
	if err != nil {
		return PrinterView{}, err
	}
	return printerFrom(attrs), nil
}

func ippGetAttrs(uri string) []byte {
	var b bytes.Buffer
	b.Write([]byte{2, 0})       // IPP 2.0
	b.Write([]byte{0x00, 0x0B}) // Get-Printer-Attributes
	b.Write([]byte{0, 0, 0, 1}) // request id
	b.WriteByte(0x01)           // operation-attributes
	attr := func(tag byte, name, value string) {
		b.WriteByte(tag)
		binary.Write(&b, binary.BigEndian, uint16(len(name)))
		b.WriteString(name)
		binary.Write(&b, binary.BigEndian, uint16(len(value)))
		b.WriteString(value)
	}
	attr(0x47, "attributes-charset", "utf-8")
	attr(0x48, "attributes-natural-language", "en")
	attr(0x45, "printer-uri", uri)
	for i, k := range []string{"printer-state", "printer-state-reasons", "printer-state-message", "printer-make-and-model",
		"marker-names", "marker-levels", "marker-colors", "marker-types"} {
		name := "requested-attributes"
		if i > 0 {
			name = "" // additional value of the same attribute
		}
		attr(0x44, name, k)
	}
	b.WriteByte(0x03) // end
	return b.Bytes()
}

// ippValue is a decoded attribute value: an int for integer/enum, else a string.
type ippValue any

// parseIPP decodes a response into name -> values (all groups merged).
func parseIPP(b []byte) (map[string][]ippValue, error) {
	if len(b) < 8 {
		return nil, errors.New("IPP: short response")
	}
	if status := binary.BigEndian.Uint16(b[2:4]); status > 0x00FF {
		return nil, fmt.Errorf("IPP status 0x%04x", status)
	}
	out := map[string][]ippValue{}
	last := ""
	for p := 8; p < len(b); {
		tag := b[p]
		p++
		if tag == 0x03 {
			break
		}
		if tag < 0x10 { // group delimiter
			continue
		}
		if p+2 > len(b) {
			return nil, errors.New("IPP: truncated")
		}
		nl := int(binary.BigEndian.Uint16(b[p:]))
		p += 2
		if p+nl+2 > len(b) {
			return nil, errors.New("IPP: truncated")
		}
		name := string(b[p : p+nl])
		p += nl
		vl := int(binary.BigEndian.Uint16(b[p:]))
		p += 2
		if p+vl > len(b) {
			return nil, errors.New("IPP: truncated")
		}
		val := b[p : p+vl]
		p += vl
		if name == "" {
			name = last
		}
		last = name
		var v ippValue
		switch {
		case (tag == 0x21 || tag == 0x23) && vl == 4: // integer, enum
			v = int(int32(binary.BigEndian.Uint32(val)))
		case tag >= 0x40 && tag <= 0x4F, tag >= 0x35 && tag <= 0x36: // text-ish
			v = string(val)
		default:
			continue
		}
		out[name] = append(out[name], v)
	}
	return out, nil
}

func printerFrom(a map[string][]ippValue) PrinterView {
	str := func(k string) string {
		if len(a[k]) > 0 {
			s, _ := a[k][0].(string)
			return s
		}
		return ""
	}
	v := PrinterView{Name: str("printer-make-and-model"), Message: str("printer-state-message")}
	state := 0
	if len(a["printer-state"]) > 0 {
		state, _ = a["printer-state"][0].(int)
	}
	v.State = map[int]string{3: "idle", 4: "printing", 5: "stopped"}[state]
	for _, r := range a["printer-state-reasons"] {
		if s, _ := r.(string); s != "" && s != "none" {
			v.Reasons = append(v.Reasons, s)
		}
	}
	for i, n := range a["marker-names"] {
		m := Marker{Level: -1}
		m.Name, _ = n.(string)
		if i < len(a["marker-levels"]) {
			if l, ok := a["marker-levels"][i].(int); ok && l >= 0 {
				m.Level = l
			}
		}
		if i < len(a["marker-colors"]) {
			m.Color, _ = a["marker-colors"][i].(string)
			// Multi-color cartridges list each color ("#00FFFF#FF00FF#FFFF00"); show the first.
			if k := strings.IndexByte(m.Color[min(1, len(m.Color)):], '#'); strings.HasPrefix(m.Color, "#") && k >= 0 {
				m.Color = m.Color[:k+1]
			}
		}
		v.Markers = append(v.Markers, m)
	}
	return v
}
