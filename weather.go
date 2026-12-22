package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Outdoor weather from the US National Weather Service (api.weather.gov): free, no key.
//
// Config: <state>/weather.json   {"lat": 45.68, "lon": -111.04}
//
// Keep it to two decimals (about 1 km); NWS doesn't need the exact house.
type Weather struct {
	lat, lon float64
	http     *http.Client

	mu         sync.Mutex
	grid       *nwsPoint
	now        WeatherNow
	forecast   []WeatherPeriod
	hourly     []WeatherHour
	updated    time.Time
	forecastAt time.Time
	err        string

	// Active NWS alerts (watches, warnings, advisories) for the house's point.
	events     *Events              // warnings and watches go in the feed (and to phones)
	alertsPath string               // <state>/weather-alerts.json: alert ids already announced
	alerts     []WeatherAlert       // active now
	seenAlerts map[string]time.Time // id -> when first seen
}

// WeatherAlert is one active NWS alert, trimmed for the card.
type WeatherAlert struct {
	ID          string    `json:"id"`
	Event       string    `json:"event"`    // "Winter Storm Warning"
	Severity    string    `json:"severity"` // Extreme | Severe | Moderate | Minor | Unknown
	Headline    string    `json:"headline,omitempty"`
	Description string    `json:"description,omitempty"`
	Instruction string    `json:"instruction,omitempty"`
	Onset       time.Time `json:"onset,omitzero"`
	Ends        time.Time `json:"ends,omitzero"`  // ends, else expires
	Loud        bool      `json:"loud,omitempty"` // a warning or watch: feed + phones, not just the card
}

type nwsPoint struct {
	Forecast, Hourly, Stations, City string
	Station                          string
}

type WeatherNow struct {
	TempF   *float64  `json:"tempF,omitempty"`
	Text    string    `json:"text,omitempty"`
	Hum     *float64  `json:"rh,omitempty"`
	WindMph *float64  `json:"windMph,omitempty"`
	At      time.Time `json:"at"`
}

type WeatherPeriod struct {
	Name   string    `json:"name"` // "Tonight", "Tuesday"
	Start  time.Time `json:"start"`
	Day    bool      `json:"day"`
	TempF  float64   `json:"tempF"`
	Text   string    `json:"text"`
	Precip *float64  `json:"precip,omitempty"` // chance, percent
}

type WeatherHour struct {
	T     time.Time `json:"t"`
	TempF float64   `json:"tempF"`
}

type WeatherView struct {
	City    string          `json:"city,omitempty"`
	Now     WeatherNow      `json:"now"`
	Periods []WeatherPeriod `json:"periods"`
	Hourly  []WeatherHour   `json:"hourly,omitempty"`
	Alerts  []WeatherAlert  `json:"alerts,omitempty"`
	Error   string          `json:"error,omitempty"`
	Updated time.Time       `json:"updated"`
}

const nwsBase = "https://api.weather.gov/"

func loadWeather(stateDir string) (*Weather, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, "weather.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c struct{ Lat, Lon float64 }
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("weather.json: %w", err)
	}
	if c.Lat == 0 || c.Lon == 0 || math.Abs(c.Lat) > 90 || math.Abs(c.Lon) > 180 {
		return nil, errors.New("weather.json: lat/lon missing or out of range")
	}
	w := &Weather{lat: math.Round(c.Lat*100) / 100, lon: math.Round(c.Lon*100) / 100, http: &http.Client{Timeout: 20 * time.Second},
		alertsPath: filepath.Join(stateDir, "weather-alerts.json"), seenAlerts: map[string]time.Time{}}
	_ = readJSON(w.alertsPath, &w.seenAlerts)
	return w, nil
}

func (w *Weather) get(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	// NWS asks every client to identify itself with a User-Agent.
	req.Header.Set("User-Agent", "hometron (https://github.com/swantron/hometron)")
	req.Header.Set("Accept", "application/geo+json")
	res, err := w.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return fmt.Errorf("NWS %s: HTTP %d %s", url, res.StatusCode, b)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

// Run refreshes current conditions every 10 minutes and the forecast every hour.
func (w *Weather) Run(ctx context.Context) {
	for {
		if err := w.refresh(ctx); err != nil {
			log.Printf("weather: %v", err)
			w.mu.Lock()
			w.err = err.Error()
			w.mu.Unlock()
		}
		if err := w.refreshAlerts(ctx, time.Now()); err != nil {
			log.Printf("weather alerts: %v", err) // keep the last list; try again next round
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Minute):
		}
	}
}

// refresh updates current conditions, and the forecasts when they're over an hour old.
func (w *Weather) refresh(ctx context.Context) error {
	if w.grid == nil {
		g, err := w.lookupPoint(ctx)
		if err != nil {
			return err
		}
		w.grid = g
	}
	now := w.observe(ctx)

	w.mu.Lock()
	needForecast := time.Since(w.forecastAt) > time.Hour
	w.mu.Unlock()
	var periods []WeatherPeriod
	var hours []WeatherHour
	if needForecast {
		var err error
		if periods, hours, err = w.fetchForecast(ctx); err != nil {
			return err
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if now.TempF == nil { // station silent: use the current hour's forecast
		src := hours
		if len(src) == 0 {
			src = w.hourly
		}
		for _, hr := range src {
			if hr.T.Add(time.Hour).After(time.Now()) {
				t := hr.TempF
				now.TempF = &t
				break
			}
		}
	}
	w.now, w.updated, w.err = now, time.Now(), ""
	if needForecast {
		w.forecast, w.forecastAt = periods, time.Now()
		if len(hours) > 0 {
			w.hourly = hours
		}
	}
	return nil
}

// lookupPoint finds the NWS forecast grid, city and nearest observation station for the
// house's point. It doesn't change, so it's asked once.
func (w *Weather) lookupPoint(ctx context.Context) (*nwsPoint, error) {
	var p struct {
		Properties struct {
			Forecast            string `json:"forecast"`
			ForecastHourly      string `json:"forecastHourly"`
			ObservationStations string `json:"observationStations"`
			RelativeLocation    struct {
				Properties struct{ City, State string } `json:"properties"`
			} `json:"relativeLocation"`
		} `json:"properties"`
	}
	if err := w.get(ctx, fmt.Sprintf("%spoints/%.2f,%.2f", nwsBase, w.lat, w.lon), &p); err != nil {
		return nil, err
	}
	g := &nwsPoint{Forecast: p.Properties.Forecast, Hourly: p.Properties.ForecastHourly, Stations: p.Properties.ObservationStations,
		City: p.Properties.RelativeLocation.Properties.City}
	var st struct {
		Features []struct {
			Properties struct {
				StationIdentifier string `json:"stationIdentifier"`
			} `json:"properties"`
		} `json:"features"`
	}
	if err := w.get(ctx, g.Stations, &st); err != nil {
		return nil, err
	}
	if len(st.Features) > 0 {
		g.Station = st.Features[0].Properties.StationIdentifier
	}
	return g, nil
}

// observe is the station's latest observation, or an empty reading (just the time) when
// the station is silent or its last report is over 3 hours old.
func (w *Weather) observe(ctx context.Context) WeatherNow {
	now := WeatherNow{At: time.Now()}
	if w.grid.Station == "" {
		return now
	}
	var o struct {
		Properties struct {
			Timestamp        time.Time `json:"timestamp"`
			TextDescription  string    `json:"textDescription"`
			Temperature      nwsValue  `json:"temperature"`
			RelativeHumidity nwsValue  `json:"relativeHumidity"`
			WindSpeed        nwsValue  `json:"windSpeed"`
		} `json:"properties"`
	}
	if err := w.get(ctx, nwsBase+"stations/"+w.grid.Station+"/observations/latest", &o); err != nil ||
		time.Since(o.Properties.Timestamp) >= 3*time.Hour {
		return now
	}
	return WeatherNow{TempF: cToF(o.Properties.Temperature.Value), Text: o.Properties.TextDescription,
		Hum: round1(o.Properties.RelativeHumidity.Value), WindMph: kmhToMph(o.Properties.WindSpeed.Value), At: o.Properties.Timestamp}
}

// fetchForecast is the day/night periods and the next 36 hours. The hourly one is
// optional: without it the periods still come back.
func (w *Weather) fetchForecast(ctx context.Context) ([]WeatherPeriod, []WeatherHour, error) {
	var periods []WeatherPeriod
	var hours []WeatherHour
	var f nwsForecast
	if err := w.get(ctx, w.grid.Forecast, &f); err != nil {
		return nil, nil, err
	}
	for _, p := range f.Properties.Periods {
		periods = append(periods, WeatherPeriod{Name: p.Name, Start: p.StartTime, Day: p.IsDaytime, TempF: toFUnit(p.Temperature, p.TemperatureUnit),
			Text: p.ShortForecast, Precip: p.ProbabilityOfPrecipitation.Value})
	}
	var hf nwsForecast
	if err := w.get(ctx, w.grid.Hourly, &hf); err == nil {
		for i, p := range hf.Properties.Periods {
			if i >= 36 {
				break
			}
			hours = append(hours, WeatherHour{T: p.StartTime, TempF: toFUnit(p.Temperature, p.TemperatureUnit)})
		}
	}
	return periods, hours, nil
}

type nwsValue struct {
	Value *float64 `json:"value"`
}

type nwsForecast struct {
	Properties struct {
		Periods []struct {
			Name                       string    `json:"name"`
			StartTime                  time.Time `json:"startTime"`
			IsDaytime                  bool      `json:"isDaytime"`
			Temperature                float64   `json:"temperature"`
			TemperatureUnit            string    `json:"temperatureUnit"`
			ShortForecast              string    `json:"shortForecast"`
			ProbabilityOfPrecipitation nwsValue  `json:"probabilityOfPrecipitation"`
		} `json:"periods"`
	} `json:"properties"`
}

// nwsAlerts is the part of /alerts/active we use.
type nwsAlerts struct {
	Features []struct {
		Properties struct {
			ID          string     `json:"id"`
			Event       string     `json:"event"`
			Severity    string     `json:"severity"`
			Status      string     `json:"status"` // Actual | Exercise | Test | ...
			MessageType string     `json:"messageType"`
			Headline    string     `json:"headline"`
			Description string     `json:"description"`
			Instruction string     `json:"instruction"`
			Onset       *time.Time `json:"onset"`
			Ends        *time.Time `json:"ends"`
			Expires     *time.Time `json:"expires"`
			References  []struct {
				Identifier string `json:"identifier"`
			} `json:"references"`
		} `json:"properties"`
	} `json:"features"`
}

// loudAlert: watches, warnings and emergencies reach phones; advisories and statements
// (frequent in a Montana winter) only show on the weather card.
func loudAlert(event, severity string) bool {
	e := strings.ToLower(event)
	return strings.Contains(e, "warning") || strings.Contains(e, "watch") || strings.Contains(e, "emergency") ||
		severity == "Extreme" || severity == "Severe"
}

// refreshAlerts fetches the active alerts for the house's point and posts new loud ones.
// An update to an alert already announced (NWS re-issues them with a reference to the
// old id) stays quiet.
func (w *Weather) refreshAlerts(ctx context.Context, now time.Time) error {
	var a nwsAlerts
	if err := w.get(ctx, fmt.Sprintf("%salerts/active?point=%.2f,%.2f", nwsBase, w.lat, w.lon), &a); err != nil {
		return err
	}
	posts := w.takeAlerts(a, now)
	for _, ev := range posts {
		if w.events != nil {
			w.events.Post(ev)
		}
	}
	return nil
}

func (w *Weather) takeAlerts(a nwsAlerts, now time.Time) []Event {
	w.mu.Lock()
	defer w.mu.Unlock()
	var active []WeatherAlert
	var posts []Event
	changed := false
	for _, f := range a.Features {
		p := f.Properties
		if (p.Status != "" && p.Status != "Actual") || p.MessageType == "Cancel" || p.ID == "" {
			continue
		}
		al := WeatherAlert{ID: p.ID, Event: p.Event, Severity: p.Severity, Headline: p.Headline,
			Description: clip(p.Description, 2000), Instruction: clip(p.Instruction, 1000), Loud: loudAlert(p.Event, p.Severity)}
		if p.Onset != nil {
			al.Onset = *p.Onset
		}
		switch {
		case p.Ends != nil:
			al.Ends = *p.Ends
		case p.Expires != nil:
			al.Ends = *p.Expires
		}
		if !al.Ends.IsZero() && al.Ends.Before(now) {
			continue
		}
		active = append(active, al)

		if _, ok := w.seenAlerts[p.ID]; ok {
			continue
		}
		update := false
		for _, r := range p.References {
			if _, ok := w.seenAlerts[r.Identifier]; ok {
				update = true
			}
		}
		w.seenAlerts[p.ID], changed = now, true
		if al.Loud && !update {
			text := al.Event
			if !al.Ends.IsZero() {
				text += " until " + al.Ends.Local().Format("Mon 3 PM")
			}
			posts = append(posts, Event{Time: now, DeviceID: "nws:" + al.Event, Device: text, Kind: "weather"})
		}
	}
	for id, t := range w.seenAlerts { // NWS ids don't come back; forget old ones
		if now.Sub(t) > 30*24*time.Hour {
			delete(w.seenAlerts, id)
			changed = true
		}
	}
	w.alerts = active
	if changed {
		b, _ := json.Marshal(w.seenAlerts)
		if err := os.WriteFile(w.alertsPath, b, 0o600); err != nil {
			log.Printf("weather alerts: %v", err)
		}
	}
	return posts
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (w *Weather) View() WeatherView {
	w.mu.Lock()
	defer w.mu.Unlock()
	v := WeatherView{Now: w.now, Periods: w.forecast, Hourly: w.hourly, Alerts: w.alerts, Error: w.err, Updated: w.updated}
	if w.grid != nil {
		v.City = w.grid.City
	}
	if len(v.Periods) > 6 {
		v.Periods = v.Periods[:6]
	}
	return v
}

// OutdoorF is the current outside temperature, for the thermostat history.
func (w *Weather) OutdoorF() *float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.now.TempF == nil || time.Since(w.updated) > time.Hour {
		return nil
	}
	t := *w.now.TempF
	return &t
}

func cToF(c *float64) *float64 {
	if c == nil {
		return nil
	}
	f := math.Round(*c*9/5 + 32)
	return &f
}

func kmhToMph(k *float64) *float64 {
	if k == nil {
		return nil
	}
	m := math.Round(*k / 1.609)
	return &m
}

func round1(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := math.Round(*v)
	return &r
}

func toFUnit(t float64, unit string) float64 {
	if unit == "C" {
		return math.Round(t*9/5 + 32)
	}
	return t
}
