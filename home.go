package main

import (
	"net/http"
	"strconv"
	"time"
)

// Home holds the "house at a glance" services. Any of them may be nil when not set up.
type Home struct {
	Caster   *Caster
	History  *History
	Weather  *Weather
	Calendar *Calendar
	Printer  *Printer
	Internet *Internet
	Net      *NetWatch

	SmartThings *SmartThings
	Fleet       *Fleet
	Laundry     *Laundry
	Furnace     *Furnace
	Presence    *Presence
}

type homeView struct {
	Weather    *WeatherView   `json:"weather,omitempty"`
	Thermostat *thermoHistory `json:"thermostat,omitempty"`
	Calendar   *calendarView  `json:"calendar,omitempty"`
	Printer    *PrinterView   `json:"printer,omitempty"`
	Internet   *InternetState `json:"internet,omitempty"`
	Net        *NetHealthView `json:"net,omitempty"`
	Presence   *PresenceView  `json:"presence,omitempty"`
	Chime      bool           `json:"chime,omitempty"` // speakers ring for the doorbell
	Setup      []string       `json:"setup,omitempty"` // what isn't configured yet
}

type thermoHistory struct {
	Samples       []Sample     `json:"samples"`
	HeatToday     int          `json:"heatTodayMin"`
	CoolToday     int          `json:"coolTodayMin"`
	HeatYesterday int          `json:"heatYesterdayMin"`
	CoolYesterday int          `json:"coolYesterdayMin"`
	Days          []DayHeat    `json:"days,omitempty"`
	Trend         *HeatTrend   `json:"trend,omitempty"`   // heat per degree-day, this week vs last
	Furnace       *FurnaceView `json:"furnace,omitempty"` // problem watch + filter hours
}

type calendarView struct {
	Events []CalEvent `json:"events"`
	Errors []string   `json:"errors,omitempty"`
}

func (h *Home) view(hours int) homeView {
	var v homeView
	if h == nil {
		return v
	}
	if h.Weather != nil {
		w := h.Weather.View()
		v.Weather = &w
	} else {
		v.Setup = append(v.Setup, "weather")
	}
	if h.History != nil {
		now := time.Now()
		today := dateOnly(now)
		yesterday := today.AddDate(0, 0, -1)
		// One read covers yesterday's runtime (needs a sample from before midnight) and a month of days.
		all := h.History.Read(today.AddDate(0, 0, -32))
		th := &thermoHistory{Samples: []Sample{}}
		cut := now.Add(-time.Duration(hours) * time.Hour)
		for _, s := range all {
			if !s.T.Before(cut) {
				th.Samples = append(th.Samples, s)
			}
		}
		ht, ct := Runtime(all, nil, today, now)
		hy, cy := Runtime(all, nil, yesterday, today)
		th.HeatToday, th.CoolToday = int(ht.Minutes()), int(ct.Minutes())
		th.HeatYesterday, th.CoolYesterday = int(hy.Minutes()), int(cy.Minutes())
		th.Days = Daily(all, 30, now)
		th.Trend = heatTrend(th.Days)
		if h.Furnace != nil {
			f := h.Furnace.View()
			th.Furnace = &f
		}
		v.Thermostat = th
	}
	if h.Calendar != nil {
		evs, errs := h.Calendar.Upcoming()
		v.Calendar = &calendarView{Events: evs, Errors: errs}
	} else {
		v.Setup = append(v.Setup, "calendar")
	}
	if h.Printer != nil {
		v.Printer = h.Printer.View()
	}
	if h.Internet != nil {
		s := h.Internet.View()
		v.Internet = &s
	}
	if h.Net != nil {
		n := h.Net.View(false)
		v.Net = &n
	}
	if h.Presence != nil {
		p := h.Presence.View()
		v.Presence = &p
	}
	if h.Caster != nil {
		v.Chime = true
	} else {
		v.Setup = append(v.Setup, "chime")
	}
	return v
}

// routes serves the "house at a glance" data and network health, and has each optional
// part register its own endpoints. Every part answers even when it isn't set up (nil),
// so the dashboard can tell "not configured" from "broken".
func (h *Home) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/home", func(w http.ResponseWriter, r *http.Request) {
		hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
		if hours <= 0 || hours > 24*7 {
			hours = 24
		}
		writeJSON(w, h.view(hours))
	})
	mux.HandleFunc("GET /api/network/health", func(w http.ResponseWriter, r *http.Request) {
		out := struct {
			Net      *NetHealthView `json:"net,omitempty"`
			Internet *InternetState `json:"internet,omitempty"`
		}{}
		if h != nil && h.Net != nil {
			v := h.Net.View(true)
			out.Net = &v
		}
		if h != nil && h.Internet != nil {
			s := h.Internet.View()
			out.Internet = &s
		}
		writeJSON(w, out)
	})

	var parts Home
	if h != nil {
		parts = *h
	}
	parts.Internet.routes(mux)
	parts.SmartThings.routes(mux)
	parts.Furnace.routes(mux)
	parts.Laundry.routes(mux)
	parts.Fleet.routes(mux)
	parts.Caster.routes(mux)
}
