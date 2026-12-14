package config

import (
	"fmt"
	"time"
	_ "time/tzdata"
)

const (
	DNDNormal = "normal"
	DNDSilent = "silent"
	DNDDigest = "digest"
	DNDDefer  = "defer"
	DNDIgnore = "ignore"
)

type DNDPeriod struct {
	Start string `yaml:"start" json:"start"`
	End   string `yaml:"end" json:"end"`
}

type DNDConfig struct {
	Enabled  bool        `yaml:"enabled" json:"enabled"`
	Timezone string      `yaml:"timezone" json:"timezone"`
	Periods  []DNDPeriod `yaml:"periods" json:"periods"`
	SMS      string      `yaml:"sms" json:"sms"`
	System   string      `yaml:"system" json:"system"`
}

func (d *DNDConfig) ApplyDefaults() {
	if d.Timezone == "" {
		d.Timezone = "Asia/Shanghai"
	}
	if d.Periods == nil {
		d.Periods = []DNDPeriod{{Start: "23:00", End: "08:00"}}
	}
	if d.SMS == "" {
		d.SMS = DNDDigest
	}
	if d.System == "" {
		d.System = DNDDigest
	}
}

// DNDSchedule holds the union of daily wall-clock periods in the chosen zone.
type DNDSchedule struct {
	Location *time.Location
	minutes  [1440]bool
}

func (d DNDConfig) Schedule() (*DNDSchedule, error) {
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return nil, fmt.Errorf("timezone: %w", err)
	}
	for _, mode := range []string{d.SMS, d.System} {
		switch mode {
		case DNDNormal, DNDSilent, DNDDigest, DNDDefer, DNDIgnore:
		default:
			return nil, fmt.Errorf("策略 %q 无效，可选 normal、silent、digest、defer、ignore", mode)
		}
	}
	s := &DNDSchedule{Location: loc}
	for i, period := range d.Periods {
		start, end := clockMinute(period.Start), clockMinute(period.End)
		if start < 0 || end < 0 || start == end {
			return nil, fmt.Errorf("时段 %d 无效，请使用 HH:MM，开始和结束时间不能相同", i+1)
		}
		for m := start; m != end; m = (m + 1) % 1440 {
			s.minutes[m] = true
		}
	}
	for _, active := range s.minutes {
		if !active {
			return s, nil
		}
	}
	return nil, fmt.Errorf("免打扰时段不能覆盖全天，否则无法自动补推")
}

func clockMinute(raw string) int {
	t, err := time.Parse("15:04", raw)
	if err != nil || len(raw) != 5 {
		return -1
	}
	return t.Hour()*60 + t.Minute()
}

func (s *DNDSchedule) Active(now time.Time) bool {
	t := now.In(s.Location)
	return s.minutes[t.Hour()*60+t.Minute()]
}

// End includes a temporary override and walks real minutes across DST changes.
func (s *DNDSchedule) End(now time.Time, enabled bool, until time.Time) time.Time {
	if until.After(now) {
		now = until
	} else if !enabled || !s.Active(now) {
		return time.Time{}
	}
	if !enabled || !s.Active(now) {
		return now
	}
	for t := now.Truncate(time.Minute).Add(time.Minute); ; t = t.Add(time.Minute) {
		if !s.Active(t) {
			return t
		}
	}
}
