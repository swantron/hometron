package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
)

// Provider is one integration (Nest, Tailwind, ...). Adding a new kind of device means
// writing one of these, registering it in main, and teaching the UI to draw its Kind.
type Provider interface {
	// Devices returns what to show. It should be fast (serve from a cache or poll loop).
	Devices(ctx context.Context) ([]deviceView, error)
	// Owns reports whether a device id belongs to this provider.
	Owns(ctx context.Context, id string) bool
	// Command runs an allow-listed command. Return errNotAllowed for anything else.
	Command(ctx context.Context, id, command string, params map[string]any) (json.RawMessage, error)
}

var errNotAllowed = errors.New("command not allowed")

// nest adapts the SDM client to Provider.
type nest struct{ sdm *SDM }

func (n nest) Devices(ctx context.Context) ([]deviceView, error) {
	devs, err := n.sdm.Devices(ctx, 30*time.Second)
	if err != nil {
		return nil, err
	}
	out := make([]deviceView, 0, len(devs))
	for _, d := range devs {
		out = append(out, viewOf(d))
	}
	return out, nil
}

func (n nest) Owns(ctx context.Context, id string) bool {
	_, err := n.sdm.Device(ctx, id)
	return err == nil
}

func (n nest) Command(ctx context.Context, id, command string, params map[string]any) (json.RawMessage, error) {
	if !allowedCommands[command] {
		return nil, errNotAllowed
	}
	res, err := n.sdm.Execute(ctx, id, command, params)
	if strings.Contains(command, "Thermostat") {
		n.sdm.Invalidate()
	}
	return res, err
}

// deviceRoutes lists every provider's devices and runs their allow-listed commands.
func deviceRoutes(mux *http.ServeMux, providers []Provider) {
	mux.HandleFunc("GET /api/devices", func(w http.ResponseWriter, r *http.Request) {
		out := []deviceView{}
		for i, p := range providers {
			devs, err := p.Devices(r.Context())
			if err != nil {
				if i == 0 { // Nest is the core; without it there's nothing to show
					httpErr(w, err)
					return
				}
				log.Printf("devices: %v", err)
				continue
			}
			out = append(out, devs...)
		}
		writeJSON(w, out)
	})

	mux.HandleFunc("POST /api/devices/{id}/command", func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		var req struct {
			Command string         `json:"command"`
			Params  map[string]any `json:"params"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Params == nil {
			req.Params = map[string]any{}
		}
		id := r.PathValue("id")
		var owner Provider
		// Most specific first: Nest's Owns would otherwise hit the API for foreign ids.
		for i := len(providers) - 1; i >= 0; i-- {
			if providers[i].Owns(r.Context(), id) {
				owner = providers[i]
				break
			}
		}
		if owner == nil {
			http.NotFound(w, r)
			return
		}
		res, err := owner.Command(r.Context(), id, req.Command, req.Params)
		if i := strings.LastIndex(req.Command, "."); i >= 0 && strings.Contains(req.Command, "CameraLiveStream") {
			log.Printf("camera %s: %s (err: %v)", shortID(id), req.Command[i+1:], err)
		}
		if errors.Is(err, errNotAllowed) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err != nil {
			httpErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(res) == 0 {
			res = json.RawMessage("{}")
		}
		w.Write(res)
	})
}

// deviceView is the trimmed device shape the UI needs.
type deviceView struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Room  string `json:"room"`
	Live  bool   `json:"live"`

	// garage only
	Door     string `json:"door,omitempty"`     // open | closed | unknown
	Problem  string `json:"problem,omitempty"`  // why it can't be operated right now
	NoSensor bool   `json:"noSensor,omitempty"` // door position unknowable; show a camera instead
	Camera   string `json:"camera,omitempty"`   // label of the camera that watches it

	// laundry
	Run       string     `json:"run,omitempty"`       // "Washing", "Done", "Off"
	RemainMin *int       `json:"remainMin,omitempty"` // minutes left in the cycle
	Active    bool       `json:"active,omitempty"`    // a load is in progress
	WaitSince *time.Time `json:"waitSince,omitempty"` // washer: finished then, load not moved yet

	// fridge
	Parts    []FridgePart `json:"parts,omitempty"`
	FilterPc *int         `json:"filterPc,omitempty"` // water filter used, percent
	Ice      string       `json:"ice,omitempty"`      // ice makers, summarized
	KWhMonth *float64     `json:"kwhMonth,omitempty"` // energy used this month
	KWhLast  *float64     `json:"kwhLast,omitempty"`
	Notes    []string     `json:"notes,omitempty"`    // defrosting, Power Freeze on, ...
	SignInBy *time.Time   `json:"signInBy,omitempty"` // when the current token runs out (sign in before then)

	// thermostat (and garage)
	Online   bool     `json:"online,omitempty"`
	TempF    *float64 `json:"tempF,omitempty"`
	Humidity *float64 `json:"humidity,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Modes    []string `json:"modes,omitempty"`
	Hvac     string   `json:"hvac,omitempty"`
	Eco      string   `json:"eco,omitempty"`
	HeatF    *float64 `json:"heatF,omitempty"`
	CoolF    *float64 `json:"coolF,omitempty"`
}

func viewOf(d Device) deviceView {
	v := deviceView{ID: d.ID(), Kind: d.Kind(), Label: d.Label(), Live: d.Has("CameraLiveStream")}
	if len(d.ParentRelations) > 0 {
		v.Room = d.ParentRelations[0].DisplayName
	}
	if v.Kind != "thermostat" {
		return v
	}
	var (
		conn struct{ Status string }
		temp struct {
			AmbientTemperatureCelsius *float64 `json:"ambientTemperatureCelsius"`
		}
		hum struct {
			AmbientHumidityPercent *float64 `json:"ambientHumidityPercent"`
		}
		mode struct {
			Mode           string   `json:"mode"`
			AvailableModes []string `json:"availableModes"`
		}
		hvac struct{ Status string }
		eco  struct{ Mode string }
		sp   struct {
			HeatCelsius *float64 `json:"heatCelsius"`
			CoolCelsius *float64 `json:"coolCelsius"`
		}
	)
	t := func(name string, v any) { _ = json.Unmarshal(d.Traits["sdm.devices.traits."+name], v) }
	t("Connectivity", &conn)
	t("Temperature", &temp)
	t("Humidity", &hum)
	t("ThermostatMode", &mode)
	t("ThermostatHvac", &hvac)
	t("ThermostatEco", &eco)
	t("ThermostatTemperatureSetpoint", &sp)
	v.Online = conn.Status == "ONLINE"
	v.TempF, v.Humidity = toF(temp.AmbientTemperatureCelsius), hum.AmbientHumidityPercent
	v.Mode, v.Modes, v.Hvac, v.Eco = mode.Mode, mode.AvailableModes, hvac.Status, eco.Mode
	v.HeatF, v.CoolF = toF(sp.HeatCelsius), toF(sp.CoolCelsius)
	return v
}

func toF(c *float64) *float64 {
	if c == nil {
		return nil
	}
	f := math.Round((*c*9/5+32)*10) / 10
	return &f
}
