package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const DefaultTimezone = "Asia/Taipei"

// LoadLocation loads an IANA timezone name with a built-in fallback for
// Asia/Taipei (UTC+8) in case minimal containers lack tzdata.
func LoadLocation(tz string) (*time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		tz = DefaultTimezone
	}
	loc, err := time.LoadLocation(tz)
	if err == nil {
		return loc, nil
	}
	if tz == "Asia/Taipei" || tz == "Asia/Shanghai" || tz == "Asia/Hong_Kong" || tz == "UTC+8" {
		return time.FixedZone(tz, 8*3600), nil
	}
	if tz == "UTC" || tz == "Etc/UTC" {
		return time.UTC, nil
	}
	return nil, fmt.Errorf("invalid timezone %q: %w", tz, err)
}

// ParseRunAt parses a one-shot target time in RFC3339, local datetime
// ("2006-01-02 15:04" / "2006-01-02 15:04:05"), or relative duration
// ("+10m", "+2h30m") relative to now in loc.
func ParseRunAt(raw string, now time.Time, loc *time.Location) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, fmt.Errorf("empty run_at")
	}
	if loc == nil {
		loc, _ = LoadLocation(DefaultTimezone)
	}
	if strings.HasPrefix(s, "+") {
		d, err := time.ParseDuration(strings.TrimPrefix(s, "+"))
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid relative run_at %q: %w", raw, err)
		}
		if d <= 0 {
			return time.Time{}, fmt.Errorf("relative run_at must be positive")
		}
		return now.Add(d).In(loc), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(loc), nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid run_at %q (use RFC3339, 'YYYY-MM-DD HH:MM', or '+30m')", raw)
}

// CronSpec is a parsed 5-field cron expression (minute hour dom month dow).
type CronSpec struct {
	minutes [60]bool
	hours   [24]bool
	doms    [32]bool // 1..31
	months  [13]bool // 1..12
	dows    [7]bool  // 0=Sun..6=Sat
	domAny  bool
	dowAny  bool
}

// ParseCron parses standard 5-field cron expressions and @hourly/@daily/@weekly/@monthly.
func ParseCron(expr string) (*CronSpec, error) {
	expr = strings.TrimSpace(expr)
	switch strings.ToLower(expr) {
	case "@hourly":
		expr = "0 * * * *"
	case "@daily", "@midnight":
		expr = "0 0 * * *"
	case "@weekly":
		expr = "0 0 * * 0"
	case "@monthly":
		expr = "0 0 1 * *"
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have 5 fields (min hour dom month dow), got %d", len(fields))
	}
	spec := &CronSpec{
		domAny: fields[2] == "*",
		dowAny: fields[4] == "*",
	}
	if err := parseCronField(fields[0], 0, 59, false, func(v int) { spec.minutes[v] = true }); err != nil {
		return nil, fmt.Errorf("cron minute: %w", err)
	}
	if err := parseCronField(fields[1], 0, 23, false, func(v int) { spec.hours[v] = true }); err != nil {
		return nil, fmt.Errorf("cron hour: %w", err)
	}
	if err := parseCronField(fields[2], 1, 31, false, func(v int) { spec.doms[v] = true }); err != nil {
		return nil, fmt.Errorf("cron day-of-month: %w", err)
	}
	if err := parseCronField(fields[3], 1, 12, false, func(v int) { spec.months[v] = true }); err != nil {
		return nil, fmt.Errorf("cron month: %w", err)
	}
	if err := parseCronField(fields[4], 0, 6, true, func(v int) { spec.dows[v] = true }); err != nil {
		return nil, fmt.Errorf("cron day-of-week: %w", err)
	}
	return spec, nil
}

func parseCronField(field string, minVal, maxVal int, allowSevenAsZero bool, set func(int)) error {
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty item in %q", field)
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			sp := strings.Split(part, "/")
			if len(sp) != 2 {
				return fmt.Errorf("invalid step in %q", part)
			}
			n, err := strconv.Atoi(sp[1])
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid step value %q", sp[1])
			}
			step = n
			rangePart = sp[0]
		}
		var start, end int
		switch {
		case rangePart == "*":
			start, end = minVal, maxVal
		case strings.Contains(rangePart, "-"):
			rp := strings.Split(rangePart, "-")
			if len(rp) != 2 {
				return fmt.Errorf("invalid range %q", rangePart)
			}
			a, err1 := parseCronNum(rp[0], minVal, maxVal, allowSevenAsZero)
			b, err2 := parseCronNum(rp[1], minVal, maxVal, allowSevenAsZero)
			if err1 != nil || err2 != nil || a > b {
				return fmt.Errorf("invalid range %q", rangePart)
			}
			start, end = a, b
		default:
			v, err := parseCronNum(rangePart, minVal, maxVal, allowSevenAsZero)
			if err != nil {
				return err
			}
			start = v
			if strings.Contains(part, "/") {
				end = maxVal
			} else {
				end = v
			}
		}
		for v := start; v <= end; v += step {
			set(v)
		}
	}
	return nil
}

func parseCronNum(s string, minVal, maxVal int, allowSevenAsZero bool) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", s)
	}
	if allowSevenAsZero && v == 7 {
		return 0, nil
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d,%d]", v, minVal, maxVal)
	}
	return v, nil
}

// Next returns the next time strictly after 'after' matching the cron spec in loc.
// Returns zero time if no match exists within 5 years (e.g. Feb 31).
func (c *CronSpec) Next(after time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc, _ = LoadLocation(DefaultTimezone)
	}
	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for !t.After(limit) {
		if !c.months[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		domMatch := c.doms[t.Day()]
		dowMatch := c.dows[int(t.Weekday())]
		var dayOK bool
		switch {
		case c.domAny && c.dowAny:
			dayOK = true
		case c.domAny:
			dayOK = dowMatch
		case c.dowAny:
			dayOK = domMatch
		default:
			// Standard Vixie cron: if both dom and dow are restricted, match either.
			dayOK = domMatch || dowMatch
		}
		if !dayOK {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.hours[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !c.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
