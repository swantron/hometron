package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestWeatherAlerts(t *testing.T) {
	dir := t.TempDir()
	w := &Weather{alertsPath: filepath.Join(dir, "weather-alerts.json"), seenAlerts: map[string]time.Time{}}
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	parse := func(s string) nwsAlerts {
		var a nwsAlerts
		if err := json.Unmarshal([]byte(s), &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	first := parse(`{"features":[
	  {"properties":{"id":"urn:a1","event":"Winter Storm Warning","severity":"Severe","status":"Actual","messageType":"Alert","ends":"2026-12-23T00:00:00Z"}},
	  {"properties":{"id":"urn:b1","event":"Wind Chill Advisory","severity":"Moderate","status":"Actual","messageType":"Alert","expires":"2026-12-22T00:00:00Z"}},
	  {"properties":{"id":"urn:t1","event":"Test Message","status":"Test","messageType":"Alert"}}]}`)
	posts := w.takeAlerts(first, now)
	if len(posts) != 1 || posts[0].Kind != "weather" || posts[0].DeviceID != "nws:Winter Storm Warning" {
		t.Fatalf("posts = %+v", posts)
	}
	if len(w.alerts) != 2 || !w.alerts[0].Loud || w.alerts[1].Loud {
		t.Errorf("active = %+v", w.alerts)
	}
	if again := w.takeAlerts(first, now.Add(10*time.Minute)); len(again) != 0 {
		t.Errorf("same alerts reposted: %+v", again)
	}
	// NWS re-issues the warning with a new id that references the old one: no new post.
	update := parse(`{"features":[{"properties":{"id":"urn:a2","event":"Winter Storm Warning","severity":"Severe","status":"Actual",
	  "messageType":"Update","references":[{"identifier":"urn:a1"}]}}]}`)
	if p := w.takeAlerts(update, now.Add(time.Hour)); len(p) != 0 {
		t.Errorf("update reposted: %+v", p)
	}
	// Survives a restart.
	w2 := &Weather{alertsPath: w.alertsPath, seenAlerts: map[string]time.Time{}}
	_ = readJSON(w2.alertsPath, &w2.seenAlerts)
	if p := w2.takeAlerts(first, now.Add(2*time.Hour)); len(p) != 0 {
		t.Errorf("restart reposted: %+v", p)
	}
}
