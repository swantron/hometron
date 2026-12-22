package main

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTP plumbing shared by every route: same-origin checks, JSON replies, and request logging.

// sameOrigin blocks other websites from driving the thermostat through the user's browser.
func sameOrigin(r *http.Request) bool {
	return r.Header.Get("Content-Type") == "application/json" && originOK(r)
}

func originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	host := r.Host
	// Behind `tailscale serve` (which connects from loopback) the browser's origin is the
	// https://<machine>.ts.net name; trust the proxy's forwarded host only from loopback.
	if fh := r.Header.Get("X-Forwarded-Host"); fh != "" && isLoopback(r.RemoteAddr) {
		host = fh
	}
	if o == "" {
		return true // non-browser client (curl)
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == host
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	status := http.StatusBadGateway
	if ae, ok := err.(*APIError); ok && ae.Status/100 == 4 {
		status = ae.Status
	}
	http.Error(w, err.Error(), status)
}

// logRequests logs every change request after it's handled: its status, how long it took,
// and roughly what sent it, so a button that "does nothing" on one phone can be traced.
func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			h.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		h.ServeHTTP(sw, r)
		log.Printf("%s %s -> %d in %dms (%s)", r.Method, r.URL.Path, sw.status, time.Since(start).Milliseconds(), client(r))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) { s.status = code; s.ResponseWriter.WriteHeader(code) }

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// client is a short name for what sent a request: the device kind and browser, and
// whether it came through the Tailscale HTTPS name.
func client(r *http.Request) string {
	ua := r.UserAgent()
	kind := "other"
	for _, k := range []struct{ match, name string }{
		{"HeadlessChrome", "server's headless Chrome"}, {"iPhone", "iPhone"}, {"iPad", "iPad"},
		{"Android", "Android"}, {"Macintosh", "Mac"}, {"Windows", "Windows"}, {"curl", "curl"},
	} {
		if strings.Contains(ua, k.match) {
			kind = k.name
			break
		}
	}
	switch {
	case strings.Contains(ua, "Firefox/"):
		kind += " Firefox"
	case strings.Contains(ua, "Edg/"):
		kind += " Edge"
	case strings.Contains(ua, "Chrome/") || strings.Contains(ua, "CriOS/"):
		if kind != "server's headless Chrome" {
			kind += " Chrome"
		}
	case strings.Contains(ua, "Safari/"):
		kind += " Safari"
	}
	if r.Header.Get("X-Forwarded-Host") != "" {
		kind += ", via https"
	}
	return kind
}

func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback()
}

// shortUA labels a push subscription so the log says "Android Chrome", not a 200-char UA.
func shortUA(ua string) string {
	platform, browser := "", ""
	switch {
	case strings.Contains(ua, "Android"):
		platform = "Android"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"):
		platform = "iOS"
	case strings.Contains(ua, "Mac OS X"):
		platform = "Mac"
	case strings.Contains(ua, "Windows"):
		platform = "Windows"
	}
	switch {
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "Chrome/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	return strings.TrimSpace(platform + " " + browser)
}

// shortID is enough of a long Google device id to tell cameras apart in the log.
func shortID(id string) string {
	if len(id) > 12 {
		return id[len(id)-8:]
	}
	return id
}
