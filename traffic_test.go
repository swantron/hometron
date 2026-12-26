package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestByDate(t *testing.T) {
	today := time.Now().Format("2006-01-02")
	old := time.Now().AddDate(0, 0, -(trafficDays - 1)).Format("2006-01-02")
	tooOld := time.Now().AddDate(0, 0, -trafficDays).Format("2006-01-02")
	in := []struct {
		d string
		v float64
	}{{today, 5}, {today, 2}, {old, 3}, {tooOld, 9}, {"garbage", 1}}
	got := byDate(len(in), func(i int) (string, float64) { return in[i].d, in[i].v })
	if len(got) != trafficDays || got[trafficDays-1] != 7 || got[0] != 3 || sum(got) != 10 {
		t.Fatalf("byDate = %v", got)
	}
}

func TestAddTo(t *testing.T) {
	a := addTo(nil, []float64{1, 2})
	a = addTo(a, []float64{3, 4})
	if a[0] != 4 || a[1] != 6 {
		t.Fatalf("addTo = %v", a)
	}
}

func TestSearchDetail(t *testing.T) {
	queries := []scRow{
		{Keys: []string{"rare"}, Impressions: 1},
		{Keys: []string{"swantron"}, Clicks: 2, Impressions: 40, Position: 1.04},
		{Keys: []string{"joe blog"}, Impressions: 90, Position: 12.36},
		{Keys: []string{""}, Impressions: 500},
	}
	pages := []scRow{
		{Keys: []string{"https://www.example.com/"}, Impressions: 5},
		{Keys: []string{"https://example.com/posts/a?x=1"}, Clicks: 1, Impressions: 3},
		{Keys: []string{"https://other.example.org/b"}, Impressions: 9},
	}
	d := searchDetail("example.com", queries, pages)
	var got []string
	for _, q := range d.Queries {
		got = append(got, q.Key)
	}
	if strings.Join(got, ",") != "swantron,joe blog,rare" {
		t.Errorf("queries in order = %v", got)
	}
	if d.Queries[1].Position != 12.4 {
		t.Errorf("position rounded = %v", d.Queries[1].Position)
	}
	got = nil
	for _, p := range d.Pages {
		got = append(got, p.Key)
	}
	if strings.Join(got, ",") != "/posts/a?x=1,other.example.org/b,/" {
		t.Errorf("pages = %v", got)
	}

	var many []scRow
	for i := 0; i < 30; i++ {
		many = append(many, scRow{Keys: []string{fmt.Sprint("q", i)}, Impressions: float64(i)})
	}
	if d := searchDetail("example.com", many, nil); len(d.Queries) != searchTop || d.Queries[0].Key != "q29" {
		t.Errorf("top = %d rows starting %q", len(d.Queries), d.Queries[0].Key)
	}
	if searchDetail("example.com", nil, nil) != nil {
		t.Error("no rows should mean no detail")
	}
}

func TestPins(t *testing.T) {
	dir := t.TempDir()
	f := &Fleet{pinsPath: filepath.Join(dir, "traffic-pins.json")}
	f.loadPins()
	if err := f.Pin("tronswan.com", true); err != nil {
		t.Fatal(err)
	}
	f.Pin("a.example.com", true)
	f.Pin("tronswan.com", false)
	f.Pin("swantron.com", true)

	g := &Fleet{pinsPath: f.pinsPath}
	g.loadPins()
	if got := strings.Join(g.pinnedLocked(), ","); got != "a.example.com,swantron.com" {
		t.Errorf("pins after reload = %q", got)
	}
	for s, ok := range map[string]bool{"swantron.com": true, "": false, "a/b": false, "Tronswan.com": false, "x y": false} {
		if validPinSite(s) != ok {
			t.Errorf("validPinSite(%q) = %v", s, !ok)
		}
	}
}
