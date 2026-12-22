// hometron: one dashboard for Nest cameras, doorbell and thermostat, talking
// straight to Google's Smart Device Management API. No Google Home app required.
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	homeDir, _ := os.UserHomeDir()
	listen := flag.String("listen", "127.0.0.1:8080", "comma-separated addresses to serve on: the Tailscale IP for phones, plus 127.0.0.1:PORT if `tailscale serve` adds HTTPS in front")
	state := flag.String("state", filepath.Join(homeDir, "nest"), "directory with credentials.json, token.json and events/")
	topic := flag.String("topic", "home-nest-events", "Pub/Sub topic Device Access publishes to")
	sub := flag.String("sub", "hometron", "Pub/Sub subscription to pull from")
	noEvents := flag.Bool("no-events", false, "skip Pub/Sub (devices and live view only)")
	flag.Parse()

	g, err := loadGoogle(*state)
	if err != nil {
		log.Fatal(err)
	}
	sdm := &SDM{g: g}
	events, err := newEvents(sdm, *state)
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if devs, err := sdm.Devices(ctx, 0); err != nil {
		log.Fatalf("listing devices: %v", err)
	} else {
		log.Printf("%d devices", len(devs))
	}

	lan := newNetwork(*state)
	names := loadNames(*state)
	home := startHouse(ctx, *state, lan, names, events)
	nestP := nest{sdm}
	startThermostat(*state, home, nestP, events)
	if !*noEvents {
		startNestEvents(ctx, g, *topic, *sub, home.History, events)
	}
	providers := startDevices(ctx, *state, nestP, home, events)
	startServices(ctx, *state, home, lan, events)
	connectSpeakers(*state, home)
	go home.History.Run(ctx, sdm.Invalidate) // after the furnace watch is fully wired

	push, err := loadPush(*state)
	if err != nil {
		log.Fatalf("push: %v", err)
	}
	push.empty = home.Presence.Empty
	events.OnAlert = func(ev Event) {
		if home.Caster != nil {
			go home.Caster.OnEvent(ev)
		}
		push.Notify(ev)
	}

	go func() {
		for t := time.NewTicker(time.Hour); ; <-t.C {
			events.Prune(14 * 24 * time.Hour)
		}
	}()

	if cap := newCapture(*state, *listen); cap != nil {
		go cap.Run(ctx)
	}

	mediaDir := filepath.Join(*state, "events")
	serve(ctx, *listen, routes(providers, events, lan, newSnapshots(mediaDir), push, home, mediaDir, names))
}

// startHouse starts the network side (LAN scans, printer, internet and Wi-Fi health,
// who's home) and the weather.
func startHouse(ctx context.Context, state string, lan *Network, names *Names, events *Events) *Home {
	home := &Home{Printer: newPrinter(state, lan), Internet: newInternet(state, events), Net: newNetWatch(state, lan, events)}
	home.Presence = newPresence(state, names, events, home.Net.OnHomeNet)
	lan.OnScan = func(s NetScan) { home.Net.OnScan(s); home.Presence.OnScan(s) } // set before the first scan
	home.Internet.blame = home.Net.Blame
	go lan.Run(ctx, 10*time.Minute)
	go home.Printer.Run(ctx)
	go home.Internet.Run(ctx)
	go home.Net.Run(ctx)

	var err error
	if home.Weather, err = loadWeather(state); err != nil {
		log.Fatalf("weather: %v", err)
	}
	if home.Weather != nil {
		home.Weather.events = events
		go home.Weather.Run(ctx)
		home.Net.outdoor = home.Weather.OutdoorF
	}
	return home
}

// startThermostat sets up the thermostat history and the furnace watch that reads it.
// The history isn't started here: the furnace's speakers come later (connectSpeakers).
func startThermostat(state string, home *Home, nestP nest, events *Events) {
	var outdoor func() *float64
	if home.Weather != nil {
		outdoor = home.Weather.OutdoorF
	}
	home.History = newHistory(state, nestP.Devices, outdoor)
	var err error
	if home.Furnace, err = loadFurnace(state, home.History.Read, events); err != nil {
		log.Fatalf("furnace: %v", err)
	}
	home.Furnace.empty = home.Presence.Empty
	home.History.onSample = home.Furnace.Check
}

// startNestEvents pulls camera, doorbell and thermostat events from Pub/Sub.
func startNestEvents(ctx context.Context, g *Google, topic, sub string, history *History, events *Events) {
	ps := newPubSub(g, topic, sub)
	if err := ps.Ensure(ctx); err != nil {
		log.Fatalf("pubsub setup: %v", err)
	}
	log.Printf("events: pulling %s (Device Access must publish to %s)", ps.sub, ps.topic)
	go ps.Run(ctx, func(b []byte) {
		if isTraitUpdate(b) {
			history.Poke() // thermostat changed: record it
		}
		events.Handle(ctx, b)
	})
}

// startDevices starts the optional device integrations next to Nest and returns them
// all, Nest first. Each is skipped when its config file is missing.
func startDevices(ctx context.Context, state string, nestP nest, home *Home, events *Events) []Provider {
	providers := []Provider{nestP}
	tw, err := loadTailwind(state, events)
	if err != nil {
		log.Fatalf("tailwind: %v", err)
	}
	if tw != nil {
		log.Printf("tailwind: polling %s", tw.cfg.Host)
		go tw.Run(ctx)
		providers = append(providers, tw)
	}
	laundry, err := loadLaundry(state, events)
	if err != nil {
		log.Fatalf("laundry: %v", err)
	}
	if laundry != nil {
		log.Printf("laundry: polling LG ThinQ")
		go laundry.Run(ctx)
		providers = append(providers, laundry)
		home.Laundry = laundry
	}
	if home.SmartThings, err = loadSmartThings(state, events); err != nil {
		log.Fatalf("smartthings: %v", err)
	}
	if home.SmartThings != nil {
		go home.SmartThings.Run(ctx)
		providers = append(providers, home.SmartThings)
	}
	return providers
}

// startServices starts the rest of the optional pieces: Fleet, the calendar, and the
// Cast speakers. Each is skipped when its config file is missing.
func startServices(ctx context.Context, state string, home *Home, lan *Network, events *Events) {
	var err error
	if home.Fleet, err = loadFleet(state, home.Internet, events); err != nil {
		log.Fatalf("fleet: %v", err)
	}
	if home.Fleet != nil {
		home.Fleet.shaky = home.Net.Shaky
		go home.Fleet.Run(ctx)
	}
	if home.Calendar, err = loadCalendar(state, events); err != nil {
		log.Fatalf("calendar: %v", err)
	}
	if home.Calendar != nil {
		go home.Calendar.Run(ctx)
	}
	if home.Caster, err = loadCaster(state, lan); err != nil {
		log.Fatalf("cast: %v", err)
	}
	if home.Caster != nil {
		go func() {
			if err := home.Caster.Serve(ctx); err != nil && ctx.Err() == nil {
				log.Printf("cast: can't serve the chime: %v", err) // dashboard keeps working
			}
		}()
	}
}

// connectSpeakers hands the laundry reminder and the furnace watch a way to speak.
// Without cast.json they stay silent (feed and phones only).
func connectSpeakers(state string, home *Home) {
	if home.Laundry != nil {
		var rc LaundryReminderConfig
		var say func(ctx context.Context, text string) error
		if home.Caster != nil {
			if c := home.Caster.cfg.Laundry; c != nil {
				rc = *c
			}
			say = func(ctx context.Context, text string) error {
				err := home.Caster.Say(ctx, rc.Speakers, text)
				if err != nil && len(rc.Speakers) > 0 && strings.HasPrefix(err.Error(), "no speakers found") {
					log.Printf("laundry: %v; using the doorbell speakers", err)
					return home.Caster.Say(ctx, nil, text) // the doorbell's speakers
				}
				return err
			}
		}
		home.Laundry.SetReminder(rc, state, say)
	}

	if home.Caster != nil {
		home.Furnace.quiet = "21:00-08:00"
		if c := home.Caster.cfg.Laundry; c != nil && c.Quiet != "" {
			home.Furnace.quiet = c.Quiet // the household's one idea of quiet hours
		}
		home.Furnace.say = func(ctx context.Context, text string) error { return home.Caster.Say(ctx, nil, text) }
	}
}

// serve listens on each address until ctx is cancelled.
func serve(ctx context.Context, listen string, h http.Handler) {
	srv := &http.Server{Handler: h}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	errs := make(chan error, 1)
	for _, addr := range strings.Split(listen, ",") {
		ln, err := net.Listen("tcp", strings.TrimSpace(addr))
		if err != nil {
			log.Fatal(err) // launchd restarts us; e.g. the Tailscale IP isn't up yet at boot
		}
		log.Printf("serving on http://%s", ln.Addr())
		go func() { errs <- srv.Serve(ln) }()
	}
	if err := <-errs; err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// routes is every HTTP endpoint; each part of hometron registers its own.
func routes(providers []Provider, events *Events, lan *Network, snaps *Snapshots, push *Push, home *Home, mediaDir string, names *Names) http.Handler {
	mux := http.NewServeMux()
	webRoutes(mux)
	home.routes(mux)
	names.routes(mux)
	push.routes(mux)
	deviceRoutes(mux, providers)
	snaps.routes(mux, providers[0], events)
	lan.routes(mux, names)
	events.routes(mux, mediaDir)
	return logRequests(mux)
}
