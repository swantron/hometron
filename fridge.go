package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// The fridge itself: reading its SmartThings status (doors, temperatures, ice, filter,
// energy), door-open and too-warm alerts, and the card's data. The SmartThings sign-in and
// polling that feed it are in smartthings.go.

type fridge struct {
	ID, Name string
	Parts    map[string]*fridgePart // component -> state ("cooler", "freezer", "main", ...)
	FilterPc *int                   // water filter used, percent
	FilterOK string
	Ice      string // "Cubed ice making · Ice Bites ready"
	KWhMonth *float64
	KWhLast  *float64
	Notes    []string // defrosting, Power Freeze on, ...
	Seen     time.Time
}

type fridgePart struct {
	Open      *bool
	OpenSince time.Time
	TempF     *float64
	SetF      *float64
	Mode      string // convertible drawer: "Deli", "Wine", ...
	warmSince time.Time
	alerted   bool // door-open alert sent for this opening
	warmSent  bool
}

// stStatus is component -> capability -> attribute -> {value, unit}.
type stStatus struct {
	Components map[string]map[string]map[string]struct {
		Value any    `json:"value"`
		Unit  string `json:"unit"`
	} `json:"components"`
}

func (s stStatus) attr(comp, capab, attr string) (any, string) {
	a, ok := s.Components[comp][capab][attr]
	if !ok {
		return nil, ""
	}
	return a.Value, a.Unit
}

func (s stStatus) tempF(comp, capab, attr string) *float64 {
	v, unit := s.attr(comp, capab, attr)
	f, ok := v.(float64)
	if !ok {
		return nil
	}
	if unit == "C" {
		f = f*9/5 + 32
	}
	f = math.Round(f)
	return &f
}

// Door left open this long gets an alert; a compartment this warm for warmFor does too.
const (
	fridgeDoorAlert = 2 * time.Minute
	warmFor         = 30 * time.Minute
)

func (st *SmartThings) update(id, name string, s stStatus, now time.Time) {
	var posts []Event
	st.mu.Lock()
	f := st.fridges[id]
	if f == nil {
		f = &fridge{ID: id, Parts: map[string]*fridgePart{}}
		st.fridges[id] = f
	}
	f.Name, f.Seen = name, now
	// "main" reports "any door open"; when the compartments report their own doors,
	// alerting on main too would say everything twice.
	perDoor := false
	for comp := range s.Components {
		if v, _ := s.attr(comp, "contactSensor", "contact"); v != nil && comp != "main" {
			perDoor = true
		}
	}
	for comp := range s.Components {
		p := f.Parts[comp]
		if p == nil {
			p = &fridgePart{}
		}
		if v, _ := s.attr(comp, "contactSensor", "contact"); v != nil && !(comp == "main" && perDoor) {
			open := v == "open"
			if open && (p.Open == nil || !*p.Open) {
				p.OpenSince, p.alerted = now, false
			}
			if !open && p.Open != nil && *p.Open && p.alerted {
				posts = append(posts, Event{Time: now, DeviceID: "st:" + id + ":" + comp, Device: partName(comp) + " door closed (open " + shortDur(now.Sub(p.OpenSince)) + ")", Kind: "fridge"})
			}
			p.Open = &open
			if open && !p.alerted && now.Sub(p.OpenSince) >= fridgeDoorAlert {
				p.alerted = true
				posts = append(posts, Event{Time: now, DeviceID: "st:" + id + ":" + comp, Device: partName(comp) + " door has been open " + shortDur(now.Sub(p.OpenSince)), Kind: "fridge"})
			}
		}
		if strings.HasPrefix(comp, "icemaker") {
			continue // summarized separately
		}
		if v, _ := s.attr(comp, "custom.fridgeMode", "fridgeMode"); v != nil && comp == "cvroom" {
			m, _ := v.(string)
			p.Mode = drawerMode(m)
		}
		p.TempF = s.tempF(comp, "temperatureMeasurement", "temperature")
		p.SetF = s.tempF(comp, "thermostatCoolingSetpoint", "coolingSetpoint")
		if limit, ok := warmLimit(comp); ok && p.TempF != nil {
			if *p.TempF > limit {
				if p.warmSince.IsZero() {
					p.warmSince = now
				}
				if !p.warmSent && now.Sub(p.warmSince) >= warmFor {
					p.warmSent = true
					posts = append(posts, Event{Time: now, DeviceID: "st:" + id + ":" + comp, Device: fmt.Sprintf("%s is warm: %.0f°F for %s", partName(comp), *p.TempF, shortDur(now.Sub(p.warmSince))), Kind: "fridge"})
				}
			} else {
				p.warmSince, p.warmSent = time.Time{}, false
			}
		}
		if p.Open != nil || p.TempF != nil {
			f.Parts[comp] = p
		}
	}
	if v, _ := s.attr("main", "custom.waterFilter", "waterFilterUsage"); v != nil {
		if n, ok := v.(float64); ok {
			pc := int(n)
			f.FilterPc = &pc
		}
	}
	if v, _ := s.attr("main", "custom.waterFilter", "waterFilterStatus"); v != nil {
		f.FilterOK, _ = v.(string)
	}
	f.Ice = iceSummary(s)
	kwh := func(attr string) *float64 {
		v, _ := s.attr("main", "samsungce.energyManagement", attr)
		if n, ok := v.(float64); ok {
			k := math.Round(n/100) / 10 // reported in Wh
			return &k
		}
		return nil
	}
	f.KWhMonth, f.KWhLast = kwh("thisMonthEnergyConsumption"), kwh("lastMonthEnergyConsumption")
	f.Notes = nil
	if v, _ := s.attr("main", "refrigeration", "defrost"); v == "on" {
		f.Notes = append(f.Notes, "defrosting")
	}
	if v, _ := s.attr("main", "samsungce.powerFreeze", "activated"); v == true {
		f.Notes = append(f.Notes, "Power Freeze on")
	}
	if v, _ := s.attr("main", "samsungce.powerCool", "activated"); v == true {
		f.Notes = append(f.Notes, "Power Cool on")
	}
	if v, _ := s.attr("main", "samsungce.sabbathMode", "status"); v == "on" {
		f.Notes = append(f.Notes, "Sabbath mode")
	}
	if v, _ := s.attr("main", "samsungce.selfCheck", "result"); v != nil && v != "passed" {
		f.Notes = append(f.Notes, fmt.Sprintf("self-check: %v", v))
	}
	st.mu.Unlock()
	for _, e := range posts {
		if st.events != nil {
			st.events.Post(e)
		}
	}
}

// iceSummary describes each ice maker: "Cubed ice making · Ice Bites ready".
func iceSummary(s stStatus) string {
	var comps []string
	for c := range s.Components {
		if strings.HasPrefix(c, "icemaker") {
			comps = append(comps, c)
		}
	}
	sort.Strings(comps)
	var out []string
	for _, c := range comps {
		name := "Ice"
		if v, _ := s.attr(c, "samsungce.fridgeIcemakerInfo", "name"); v != nil {
			switch v {
			case "CUBED_ICE":
				name = "Cubed ice"
			case "ICE_BITES":
				name = "Ice Bites"
			default:
				name = titleCase(strings.ToLower(strings.ReplaceAll(fmt.Sprint(v), "_", " ")))
			}
		}
		state := ""
		if v, _ := s.attr(c, "switch", "switch"); v == "off" {
			state = "off"
		} else if v, _ := s.attr(c, "samsungce.fridgeIcemakerOperatingState", "operatingState"); v != nil {
			state = map[string]string{"running": "making", "ready": "full"}[fmt.Sprint(v)]
			if state == "" {
				state = strings.ToLower(fmt.Sprint(v))
			}
		} else if v, _ := s.attr(c, "switch", "switch"); v == "on" {
			state = "on"
		}
		if state != "" {
			out = append(out, name+" "+state)
		}
	}
	return strings.Join(out, " · ")
}

func drawerMode(m string) string {
	m = strings.TrimPrefix(m, "CV_FDR_")
	switch m {
	case "WINE":
		return "Wine"
	case "DELI":
		return "Deli"
	case "BEVERAGE":
		return "Beverage"
	case "MEAT", "MEAT_FISH":
		return "Meat"
	case "":
		return ""
	}
	return titleCase(strings.ToLower(strings.ReplaceAll(m, "_", " ")))
}

// warmLimit: above this for half an hour is worth knowing about (FDA: fridge ≤ 40°F,
// freezer ≤ 0°F; a little slack for door openings and defrost cycles).
func warmLimit(comp string) (float64, bool) {
	switch comp {
	case "cooler":
		return 45, true
	case "freezer":
		return 15, true
	}
	return 0, false
}

func partName(comp string) string {
	switch comp {
	case "main":
		return "Fridge"
	case "cooler":
		return "Fridge"
	case "freezer":
		return "Freezer"
	case "cvroom":
		return "Convertible drawer"
	case "onedoor":
		return "Fridge"
	}
	return strings.ToUpper(comp[:1]) + comp[1:]
}

// FridgePart is one compartment as the UI shows it.
type FridgePart struct {
	Name    string   `json:"name"`
	Open    *bool    `json:"open,omitempty"`
	OpenMin int      `json:"openMin,omitempty"`
	TempF   *float64 `json:"tempF,omitempty"`
	SetF    *float64 `json:"setF,omitempty"`
	Mode    string   `json:"mode,omitempty"`
}

func (st *SmartThings) Devices(ctx context.Context) ([]deviceView, error) {
	connected := st.Connected() // before st.mu: a refresh in progress holds authMu
	st.authMu.Lock()
	renewErr, signingIn, auto, renewedAt, step := st.renewErr, st.signingIn, st.cfg.Auto, st.cfg.RenewedAt, st.signStep
	st.authMu.Unlock()
	st.mu.Lock()
	defer st.mu.Unlock()
	if signingIn {
		return []deviceView{{ID: "st:signin", Kind: "fridge", Label: "SmartThings", Run: "signing-in", Problem: signInWords(step)}}, nil
	}
	if auto && errors.Is(renewErr, errNeedsSignIn) && len(st.fridges) == 0 {
		return []deviceView{{ID: "st:signin", Kind: "fridge", Label: "SmartThings", Run: "signin", Problem: "SmartThings sign-in expired"}}, nil
	}
	if !connected {
		return []deviceView{{ID: "st:connect", Kind: "fridge", Label: "SmartThings", Problem: "not connected", Run: "connect"}}, nil
	}
	if st.err != "" && len(st.fridges) == 0 {
		return []deviceView{{ID: "st:error", Kind: "fridge", Label: "SmartThings", Problem: st.err}}, nil
	}
	out := []deviceView{}
	for _, f := range st.fridges {
		v := deviceView{ID: "st:" + f.ID, Kind: "fridge", Label: f.Name, Online: time.Since(f.Seen) < 5*time.Minute, FilterPc: f.FilterPc, Ice: f.Ice,
			KWhMonth: f.KWhMonth, KWhLast: f.KWhLast, Notes: f.Notes}
		if st.err != "" {
			v.Problem = st.err
		}
		if auto && errors.Is(renewErr, errNeedsSignIn) {
			v.Run = "needs-signin" // still working on the current token; sign in before it expires
			if !renewedAt.IsZero() {
				by := renewedAt.Add(24 * time.Hour)
				v.SignInBy = &by
			}
		}
		if renewErr != nil && !errors.Is(renewErr, errNeedsSignIn) {
			v.Problem = strings.TrimSpace(v.Problem + " · token renewal: " + renewErr.Error())
		}
		names := make([]string, 0, len(f.Parts))
		for c := range f.Parts {
			names = append(names, c)
		}
		sort.Slice(names, func(i, j int) bool { return partOrder(names[i]) < partOrder(names[j]) })
		seen := map[string]bool{}
		for _, c := range names {
			p := f.Parts[c]
			n := partName(c)
			if c == "main" && (f.Parts["cooler"] != nil || f.Parts["freezer"] != nil) {
				continue // "main" mirrors the compartments when they're listed separately
			}
			if seen[n] {
				continue
			}
			seen[n] = true
			fp := FridgePart{Name: n, Open: p.Open, TempF: p.TempF, SetF: p.SetF, Mode: p.Mode}
			if p.Open != nil && *p.Open {
				fp.OpenMin = int(time.Since(p.OpenSince).Minutes())
			}
			v.Parts = append(v.Parts, fp)
		}
		out = append(out, v)
	}
	return out, nil
}

// signInWords is the waiting card's line for each step of signing in on the server.
func signInWords(step string) string {
	switch step {
	case stepSamsung:
		return "Step 1 of 2: sign in to Samsung in Chrome on the server."
	case stepConsent:
		return "Step 2 of 2: click Continue on the SmartThings page in Chrome on the server."
	case stepTokens:
		return "Signed in. Picking it up…"
	}
	return "Sign in to Samsung in Chrome on the server, then click Continue on the SmartThings page. Leave Chrome open afterwards."
}

func partOrder(c string) int {
	switch c {
	case "cooler", "main", "onedoor":
		return 0
	case "freezer":
		return 1
	}
	return 2
}
