package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Names are what the household types on the Network page: a display name, whose device
// it is, and whether it counts for "who's home". Keyed by MAC. A phone's private address
// stays the same on this Wi-Fi, while the hostname and IP move. Stored in the state
// directory, never the repo, and applied when a scan is served so it doesn't get
// written back into the seen history.
type Alias struct {
	Name   string `json:"name,omitempty"`
	Person string `json:"person,omitempty"`
	Home   bool   `json:"home,omitempty"`
}

type Names struct {
	mu      sync.Mutex
	path    string
	Devices map[string]Alias
}

type nameView struct {
	People  []string         `json:"people"`
	Devices map[string]Alias `json:"devices"`
}

func loadNames(stateDir string) *Names {
	n := &Names{path: filepath.Join(stateDir, "names.json"), Devices: map[string]Alias{}}
	var f struct {
		Devices map[string]Alias `json:"devices"`
	}
	if err := readJSON(n.path, &f); err == nil && f.Devices != nil {
		n.Devices = f.Devices
	}
	return n
}

func (n *Names) saveLocked() error {
	b, err := json.MarshalIndent(struct {
		Devices map[string]Alias `json:"devices"`
	}{n.Devices}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(n.path, append(b, '\n'), 0o600)
}

var macRe = regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){5}$`)

func cleanLabel(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len([]rune(s)) > 40 {
		return "", errors.New("keep it under 40 characters")
	}
	for _, r := range s {
		if r < 0x20 || r == '<' || r == '>' {
			return "", errors.New("that name won't work")
		}
	}
	return s, nil
}

// Set stores a name for mac. An empty name, person, and home clears it.
func (n *Names) Set(mac, name, person string, home bool) error {
	mac = normMAC(mac)
	if !macRe.MatchString(mac) {
		return errors.New("that isn't a MAC address")
	}
	var err error
	if name, err = cleanLabel(name); err != nil {
		return err
	}
	if person, err = cleanLabel(person); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if name == "" && person == "" && !home {
		delete(n.Devices, mac)
	} else {
		n.Devices[mac] = Alias{Name: name, Person: person, Home: home}
	}
	return n.saveLocked()
}

func (n *Names) View() nameView {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := nameView{People: n.peopleLocked(), Devices: map[string]Alias{}}
	for k, v := range n.Devices {
		out.Devices[k] = v
	}
	return out
}

func (n *Names) peopleLocked() []string {
	seen := map[string]string{}
	for _, a := range n.Devices {
		if a.Person == "" {
			continue
		}
		seen[strings.ToLower(a.Person)] = a.Person
	}
	out := make([]string, 0, len(seen))
	for _, p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Apply copies names onto a scan. The caller's stored scan is left alone.
func (n *Names) Apply(s NetScan) NetScan {
	if n == nil {
		return s
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	s.Hosts = decorate(s.Hosts, n.Devices)
	s.Gone = decorate(s.Gone, n.Devices)
	return s
}

func decorate(in []NetHost, m map[string]Alias) []NetHost {
	out := append([]NetHost(nil), in...)
	for i := range out {
		a, ok := m[normMAC(out[i].MAC)]
		if !ok {
			continue
		}
		out[i].Label = a.Name
		out[i].Person = a.Person
		out[i].Home = a.Home
	}
	return out
}

func (n *Names) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/names", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, n.View())
	})
	mux.HandleFunc("POST /api/names", func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		var body struct {
			MAC    string `json:"mac"`
			Name   string `json:"name"`
			Person string `json:"person"`
			Home   bool   `json:"home"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if err := n.Set(body.MAC, body.Name, body.Person, body.Home); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, n.View())
	})
}
