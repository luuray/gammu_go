package config

import (
	"testing"
	"time"
)

func TestDNDSchedule(t *testing.T) {
	var d DNDConfig
	d.ApplyDefaults()
	d.Periods = append(d.Periods, DNDPeriod{"07:30", "09:00"}, DNDPeriod{"09:00", "09:30"})
	s, err := d.Schedule()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC) // Shanghai 23:00
	end := start.Add(10*time.Hour + 30*time.Minute)
	if s.Active(start.Add(-time.Second)) || !s.Active(start) || s.Active(end) || !s.End(start, true, time.Time{}).Equal(end) {
		t.Fatal("expected a single half-open overnight period")
	}
	if !s.End(start, d.Enabled, time.Time{}).IsZero() || !s.End(start.Add(-time.Hour), true, start.Add(time.Hour)).Equal(end) {
		t.Fatal("disabled or temporary override calculation failed")
	}
	for _, periods := range [][]DNDPeriod{
		{{"7:00", "08:00"}}, {{"00:00", "24:00"}}, {{"12:00", "12:00"}}, {{"00:00", "12:00"}, {"12:00", "00:00"}},
	} {
		d.Periods = periods
		if _, err := d.Schedule(); err == nil {
			t.Errorf("accepted invalid periods %+v", periods)
		}
	}
}
