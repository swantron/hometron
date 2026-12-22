package main

import (
	"strings"
	"testing"
	"time"
)

func fp(v float64) *float64 { return &v }

func testCfg() FurnaceConfig { var c FurnaceConfig; c.defaults(); return c }

func TestFurnaceSlow(t *testing.T) {
	cfg := testCfg()
	now := time.Date(2026, 12, 21, 3, 0, 0, 0, time.Local)
	run := func(startTemp, nowTemp float64, ran time.Duration) (string, string) {
		samples := []Sample{
			{T: now.Add(-ran - 10*time.Minute), TempF: fp(startTemp), Hvac: "OFF"},
			{T: now.Add(-ran), TempF: fp(startTemp), Hvac: "HEATING"},
			{T: now.Add(-ran / 2), TempF: fp(startTemp), Hvac: "HEATING"},
		}
		d := deviceView{Online: true, Mode: "HEAT", Hvac: "HEATING", TempF: fp(nowTemp), HeatF: fp(68)}
		return furnaceLevel(cfg, samples, d, time.Time{}, "HEAT", now)
	}
	if lvl, words := run(64, 64, 75*time.Minute); lvl != furnaceSlow || !strings.Contains(words, "1h 15m") {
		t.Errorf("flat for 75m: %q %q", lvl, words)
	}
	if lvl, _ := run(64, 64, 40*time.Minute); lvl != furnaceOK {
		t.Errorf("only 40m in: %q", lvl)
	}
	if lvl, _ := run(62, 64, 75*time.Minute); lvl != furnaceOK {
		t.Errorf("warming up: %q", lvl)
	}
	if lvl, _ := run(67, 67, 75*time.Minute); lvl != furnaceOK {
		t.Errorf("within 2° of setpoint (long run in a cold snap): %q", lvl)
	}
}

func TestFurnaceFreezeAndOffline(t *testing.T) {
	cfg := testCfg()
	now := time.Now()
	if lvl, _ := furnaceLevel(cfg, nil, deviceView{Online: true, Mode: "OFF", TempF: fp(47)}, time.Time{}, "OFF", now); lvl != furnaceFreeze {
		t.Errorf("47° inside = %q", lvl)
	}
	off := deviceView{Online: false}
	if lvl, _ := furnaceLevel(cfg, nil, off, now.Add(-45*time.Minute), "HEAT", now); lvl != furnaceOffline {
		t.Errorf("offline 45m in winter = %q", lvl)
	}
	if lvl, _ := furnaceLevel(cfg, nil, off, now.Add(-10*time.Minute), "HEAT", now); lvl != furnaceOK {
		t.Errorf("offline 10m = %q", lvl)
	}
	if lvl, _ := furnaceLevel(cfg, nil, off, now.Add(-3*time.Hour), "COOL", now); lvl != furnaceOK {
		t.Errorf("offline in summer = %q", lvl)
	}
}

func TestFurnaceTransitions(t *testing.T) {
	f := &Furnace{}
	now := time.Now()
	if ev := f.transition(furnaceSlow, "slow", now); ev == nil || ev.Kind != "furnace" {
		t.Fatalf("first problem should post: %+v", ev)
	}
	if ev := f.transition(furnaceSlow, "slow", now.Add(5*time.Minute)); ev != nil {
		t.Errorf("same problem reposted: %+v", ev)
	}
	if ev := f.transition(furnaceFreeze, "cold", now.Add(10*time.Minute)); ev == nil || ev.Device != "cold" {
		t.Errorf("escalation should post: %+v", ev)
	}
	if ev := f.transition(furnaceFreeze, "cold", now.Add(2*time.Hour+time.Minute)); ev == nil || !strings.HasPrefix(ev.Device, "Still: ") {
		t.Errorf("2h reminder: %+v", ev)
	}
	if ev := f.transition(furnaceOK, "", now.Add(3*time.Hour)); ev != nil {
		t.Errorf("one good reading shouldn't clear it: %+v", ev)
	}
	ev := f.transition(furnaceOK, "", now.Add(3*time.Hour+5*time.Minute))
	if ev == nil || !strings.HasPrefix(ev.Device, "Heat is working again") || f.level != furnaceOK {
		t.Errorf("recovery: %+v level=%q", ev, f.level)
	}
}

func TestHeatTrend(t *testing.T) {
	var days []DayHeat
	for i := 0; i < 15; i++ { // 14 full days + today
		lo, hi := 10.0, 30.0 // 45 degree-days
		heat := 450          // 10 min per degree-day
		if i >= 7 {
			heat = 540 // this week: 12
		}
		days = append(days, DayHeat{HeatMin: heat, OutLo: &lo, OutHi: &hi})
	}
	tr := heatTrend(days)
	if tr == nil || tr.ThisWeek != 12 || tr.LastWeek != 10 || tr.HoursPerDay != 9 || tr.DegreeDays != 315 {
		t.Fatalf("trend = %+v", tr)
	}
	if heatTrend(days[12:]) != nil {
		t.Errorf("two days of data shouldn't make a trend")
	}
}
