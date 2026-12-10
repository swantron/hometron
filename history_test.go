package main

import "testing"
import "time"

func TestDailyHeat(t *testing.T) {
	day := time.Date(2026, 12, 8, 0, 0, 0, 0, time.Local)
	out := 20.0
	samples := []Sample{
		{T: day.Add(time.Hour), Hvac: "HEATING", OutF: &out},
		{T: day.Add(2 * time.Hour), Hvac: "OFF"},
	}
	now := day.Add(26 * time.Hour) // Dec 9, 02:00
	days := Daily(samples, 2, now)
	if len(days) != 2 {
		t.Fatalf("len = %d", len(days))
	}
	if days[0].Date != "2026-12-08" || days[0].HeatMin != 60 {
		t.Errorf("day = %+v", days[0])
	}
	if days[0].OutLo == nil || *days[0].OutLo != 20 || *days[0].OutHi != 20 {
		t.Errorf("outdoor = %+v", days[0])
	}
	if days[1].Date != "2026-12-09" || days[1].HeatMin != 0 || days[1].OutLo != nil {
		t.Errorf("today = %+v", days[1])
	}
}
