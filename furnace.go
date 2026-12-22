package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Furnace watches the thermostat history for a heating system that has stopped heating:
// the furnace running for an hour without the house warming, the inside dropping toward
// freezing, or the thermostat going offline (Nest thermostats are powered by the furnace,
// so a tripped furnace breaker usually looks like this). It also counts blower hours for
// a filter-change reminder. Everything comes from samples hometron already records.
//
// Optional config: <state>/furnace.json, any of
//
//	{"noRiseMinutes": 60, "belowSetpointF": 2, "freezeF": 50, "offlineMinutes": 30, "filterHours": 300}
type FurnaceConfig struct {
	NoRiseMin   int     `json:"noRiseMinutes"`
	BelowF      float64 `json:"belowSetpointF"`
	FreezeF     float64 `json:"freezeF"`
	OfflineMin  int     `json:"offlineMinutes"`
	FilterHours float64 `json:"filterHours"`
}

func (c *FurnaceConfig) defaults() {
	if c.NoRiseMin <= 0 {
		c.NoRiseMin = 60
	}
	if c.BelowF <= 0 {
		c.BelowF = 2
	}
	if c.FreezeF <= 0 {
		c.FreezeF = 50
	}
	if c.OfflineMin <= 0 {
		c.OfflineMin = 30
	}
	if c.FilterHours <= 0 {
		c.FilterHours = 300
	}
}

// Furnace problem levels, least to most urgent.
const (
	furnaceOK      = ""
	furnaceSlow    = "slow"    // heat running, house not warming
	furnaceOffline = "offline" // thermostat unreachable in heating season
	furnaceFreeze  = "freeze"  // inside below freezeF
)

var furnaceRank = map[string]int{furnaceOK: 0, furnaceSlow: 1, furnaceOffline: 2, furnaceFreeze: 3}

type Furnace struct {
	cfg    FurnaceConfig
	read   func(since time.Time) []Sample
	events *Events
	say    func(ctx context.Context, text string) error // speakers; nil without cast.json
	quiet  string                                       // "21:00-08:00": only a freeze is spoken then
	empty  func() (empty, known bool)                   // who's home, for the alert text

	filterPath string

	mu           sync.Mutex
	level        string
	words        string
	since        time.Time // current problem began
	okRuns       int       // consecutive OK checks while a problem is open (recovery needs 2)
	reminded     bool      // the 2-hour "still" alert went out
	offlineSince time.Time
	lastMode     string // last mode seen while online, to tell heating season from summer
	filter       filterState
	filterAt     time.Time // last time filter minutes were added up
}

type filterState struct {
	Since    time.Time `json:"since"`    // filter changed (or counting began)
	Minutes  float64   `json:"minutes"`  // blower minutes since then (heat + AC)
	Until    time.Time `json:"until"`    // counted up to here
	Reminded bool      `json:"reminded"` // the change reminder went out
	Guessed  bool      `json:"guessed"`  // Since is just when history began, not a real change
}

// FurnaceView is the thermostat card's furnace line.
type FurnaceView struct {
	Level       string    `json:"level,omitempty"`
	Words       string    `json:"words,omitempty"`
	Since       time.Time `json:"since,omitzero"`
	FilterHours float64   `json:"filterHours"`
	FilterLimit float64   `json:"filterLimit"`
	FilterSince time.Time `json:"filterSince"`
	FilterGuess bool      `json:"filterGuess,omitempty"`
}

func loadFurnace(stateDir string, read func(time.Time) []Sample, events *Events) (*Furnace, error) {
	f := &Furnace{read: read, events: events, filterPath: filepath.Join(stateDir, "filter.json")}
	if err := readJSON(filepath.Join(stateDir, "furnace.json"), &f.cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("furnace.json: %w", err)
	}
	f.cfg.defaults()
	if err := readJSON(f.filterPath, &f.filter); err != nil {
		// First run: count from the start of the recorded history. The card says the
		// date is a guess until "Changed it" is tapped.
		all := read(time.Time{})
		start := time.Now()
		if len(all) > 0 {
			start = all[0].T
		}
		f.filter = filterState{Since: start, Until: start, Guessed: true}
	}
	return f, nil
}

// Check runs after each thermostat sample.
func (f *Furnace) Check(d deviceView, now time.Time) {
	samples := f.read(now.Add(-3 * time.Hour))
	f.countFilter(now)

	f.mu.Lock()
	if d.Online {
		f.offlineSince = time.Time{}
		if d.Mode != "" {
			f.lastMode = d.Mode
			if d.Eco == "MANUAL_ECO" {
				f.lastMode = "ECO"
			}
		}
	} else if f.offlineSince.IsZero() {
		f.offlineSince = now
	}
	level, words := furnaceLevel(f.cfg, samples, d, f.offlineSince, f.lastMode, now)
	post := f.transition(level, words, now)
	f.mu.Unlock()

	if post != nil {
		f.announce(*post, level, now)
	}
}

// furnaceLevel decides what, if anything, is wrong right now.
func furnaceLevel(cfg FurnaceConfig, samples []Sample, d deviceView, offlineSince time.Time, lastMode string, now time.Time) (string, string) {
	heatingSeason := lastMode == "HEAT" || lastMode == "HEATCOOL" || lastMode == "ECO"
	if !d.Online {
		if heatingSeason && !offlineSince.IsZero() && now.Sub(offlineSince) >= time.Duration(cfg.OfflineMin)*time.Minute {
			return furnaceOffline, fmt.Sprintf("Thermostat offline for %s. A tripped furnace breaker or a power cut does this.", shortDur(now.Sub(offlineSince)))
		}
		return furnaceOK, ""
	}
	if d.TempF != nil && *d.TempF < cfg.FreezeF {
		return furnaceFreeze, fmt.Sprintf("Inside is down to %.0f°. The heat may be out.", *d.TempF)
	}
	if (d.Mode != "HEAT" && d.Mode != "HEATCOOL") || d.Eco == "MANUAL_ECO" || d.Hvac != "HEATING" ||
		d.TempF == nil || d.HeatF == nil || *d.TempF > *d.HeatF-cfg.BelowF {
		return furnaceOK, ""
	}
	// Walk back to where this heating run began.
	start := -1
	for i := len(samples) - 1; i >= 0 && samples[i].Hvac == "HEATING"; i-- {
		start = i
	}
	if start < 0 || samples[start].TempF == nil {
		return furnaceOK, ""
	}
	ran := now.Sub(samples[start].T)
	if ran < time.Duration(cfg.NoRiseMin)*time.Minute || *d.TempF > *samples[start].TempF+0.3 {
		return furnaceOK, ""
	}
	return furnaceSlow, fmt.Sprintf("Heat has run %s and inside is still %.0f° (set to %.0f°). The furnace may not be firing.",
		shortDur(ran), *d.TempF, *d.HeatF)
}

// transition updates the open problem and returns a feed event to post, if any.
// Called with f.mu held.
func (f *Furnace) transition(level, words string, now time.Time) *Event {
	ev := func(text string) *Event {
		return &Event{Time: now, DeviceID: "furnace:house", Device: text, Kind: "furnace"}
	}
	switch {
	case level != furnaceOK && furnaceRank[level] > furnaceRank[f.level]:
		// New problem, or a worse one.
		if f.level == furnaceOK {
			f.since = now
		}
		f.level, f.words, f.okRuns, f.reminded = level, words, 0, false
		return ev(words)
	case level != furnaceOK:
		f.words, f.okRuns = words, 0
		if f.level != level { // eased off to a lesser problem: keep the worse one open
			return nil
		}
		if !f.reminded && now.Sub(f.since) >= 2*time.Hour {
			f.reminded = true
			return ev("Still: " + words)
		}
	case f.level != furnaceOK:
		f.okRuns++
		if f.okRuns < 2 { // one good reading isn't a fix
			return nil
		}
		was, what := f.since, "Heat is working again"
		if f.level == furnaceOffline {
			what = "Thermostat is back online"
		}
		f.level, f.words, f.since, f.okRuns, f.reminded = furnaceOK, "", time.Time{}, 0, false
		return ev(what + " (problem lasted " + shortDur(now.Sub(was)) + ").")
	}
	return nil
}

func (f *Furnace) announce(ev Event, level string, now time.Time) {
	if f.events != nil {
		f.events.Post(ev)
	}
	if f.say == nil || level == furnaceOK { // recoveries go to the feed and phones only
		return
	}
	if level != furnaceFreeze && quietHours(f.quiet, now) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := f.say(ctx, "Heads up. "+spoken(ev.Device)); err != nil {
			log.Printf("furnace: speakers: %v", err)
		}
	}()
}

// spoken makes alert text read better aloud.
func spoken(s string) string {
	return strings.NewReplacer("°", " degrees", "Still: ", "Still a problem. ").Replace(s)
}

// countFilter adds blower time (heating or cooling) since the last count. Hourly is plenty.
func (f *Furnace) countFilter(now time.Time) {
	f.mu.Lock()
	if now.Sub(f.filterAt) < time.Hour && !f.filterAt.IsZero() {
		f.mu.Unlock()
		return
	}
	from := f.filter.Until
	f.mu.Unlock()

	samples := f.read(from.Add(-6 * time.Hour)) // a sample from before `from` says what was running then
	heat, cool := Runtime(samples, nil, from, now)

	var post *Event
	f.mu.Lock()
	if f.filter.Until.Equal(from) { // a reset didn't land meanwhile
		f.filter.Minutes += (heat + cool).Minutes()
		f.filter.Until = now
	}
	f.filterAt = now
	if !f.filter.Reminded && f.filter.Minutes/60 >= f.cfg.FilterHours {
		f.filter.Reminded = true
		post = &Event{Time: now, DeviceID: "furnace:filter", Kind: "filter",
			Device: fmt.Sprintf("Furnace filter: %.0f hours of run time since %s. Time to change it.", f.filter.Minutes/60, f.filter.Since.Format("Jan 2"))}
	}
	st := f.filter
	f.mu.Unlock()
	f.saveFilter(st)
	if post != nil && f.events != nil {
		f.events.Post(*post)
	}
}

// FilterChanged restarts the filter count ("Changed it" on the card).
func (f *Furnace) FilterChanged(now time.Time) {
	f.mu.Lock()
	f.filter = filterState{Since: now, Until: now}
	st := f.filter
	f.mu.Unlock()
	f.saveFilter(st)
}

func (f *Furnace) saveFilter(st filterState) {
	b, _ := json.MarshalIndent(st, "", "  ")
	if err := os.WriteFile(f.filterPath, append(b, '\n'), 0o600); err != nil {
		log.Printf("furnace: %v", err)
	}
}

func (f *Furnace) View() FurnaceView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return FurnaceView{Level: f.level, Words: f.words, Since: f.since,
		FilterHours: math.Round(f.filter.Minutes/6) / 10, FilterLimit: f.cfg.FilterHours,
		FilterSince: f.filter.Since, FilterGuess: f.filter.Guessed}
}

// ---------- runtime vs. weather ----------

// hddBase is the outdoor temperature (°F) below which a house needs heat: the standard
// heating degree-day base.
const hddBase = 65.0

// HeatTrend compares furnace minutes per heating degree-day, last 7 full days against the
// 7 before. Setpoint changes move it too, so it's a trend, not a verdict.
type HeatTrend struct {
	ThisWeek     float64 `json:"thisWeek"`           // minutes of heat per degree-day
	LastWeek     float64 `json:"lastWeek,omitempty"` // 0 when there isn't enough data
	HoursPerDay  float64 `json:"hoursPerDay"`        // average heat per day, last 7 full days
	DegreeDays   float64 `json:"degreeDays"`         // last 7 full days
	DaysWithData int     `json:"days"`
}

// degreeDays is a day's heating degree-days from its outdoor low and high.
func degreeDays(d DayHeat) (float64, bool) {
	if d.OutLo == nil || d.OutHi == nil {
		return 0, false
	}
	return math.Max(0, hddBase-(*d.OutLo+*d.OutHi)/2), true
}

// heatTrend works on Daily's output (oldest first, the last entry being today, which is skipped).
func heatTrend(days []DayHeat) *HeatTrend {
	if len(days) < 2 {
		return nil
	}
	full := days[:len(days)-1]
	week := func(ds []DayHeat) (minutes, hdd float64, n int) {
		for _, d := range ds {
			dd, ok := degreeDays(d)
			if !ok {
				continue
			}
			minutes += float64(d.HeatMin)
			hdd += dd
			n++
		}
		return
	}
	tail := func(from, to int) []DayHeat {
		a, b := max(len(full)-to, 0), max(len(full)-from, 0)
		return full[a:b]
	}
	m1, h1, n1 := week(tail(0, 7))
	if n1 < 4 || h1 < 20 { // too little data or a mild week: the ratio would be noise
		return nil
	}
	t := &HeatTrend{ThisWeek: round10(m1 / h1), HoursPerDay: round10(m1 / float64(n1) / 60), DegreeDays: math.Round(h1), DaysWithData: n1}
	if m2, h2, n2 := week(tail(7, 14)); n2 >= 4 && h2 >= 20 {
		t.LastWeek = round10(m2 / h2)
	}
	return t
}

func round10(v float64) float64 { return math.Round(v*10) / 10 }

// routes serves "Changed it": a new furnace filter went in; restart the run-hours count.
func (f *Furnace) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/furnace/filter", func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) || f == nil {
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		f.FilterChanged(time.Now())
		writeJSON(w, f.View())
	})
}
