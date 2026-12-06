// Package cron evaluates the cron expressions of automatic backups with the semantics of
// Python's croniter (which the Python server used): five fields, an optional sixth for
// seconds and seventh for the year, @-macros, names, ranges (wrapping when reversed),
// steps, `L` (last day of month), `n#k` (k-th weekday of the month), and day-of-month OR
// day-of-week when both are restricted. Prev is croniter's get_prev: the latest fire time
// strictly before `now`.
package cron

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed expression.
type Schedule struct {
	sec, min, hour, dom, month, dow, year set
	domLast                               bool     // `L` in day-of-month
	nth                                   [][2]int // `weekday#k` entries
	domStar, dowStar                      bool     // field was * or ?
	hasSeconds                            bool
}

type set map[int]bool

var macros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

var monthNames = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
var dowNames = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}

var errInvalid = errors.New("invalid cron expression")

type field struct {
	lo, hi int
	names  map[string]int
}

func (f field) value(s string) (int, error) {
	if v, ok := f.names[strings.ToLower(s)]; ok {
		return v, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < f.lo || n > f.hi {
		return 0, errInvalid
	}
	return n, nil
}

// parseField fills a set; star reports a bare * or ?.
func parseField(expr string, f field, allowQ bool) (set, bool, error) {
	out := set{}
	if expr == "*" || (allowQ && expr == "?") {
		for v := f.lo; v <= f.hi; v++ {
			out[v] = true
		}
		return out, true, nil
	}
	for _, item := range strings.Split(expr, ",") {
		rng, stepStr, hasStep := strings.Cut(item, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return nil, false, errInvalid
			}
			step = n
		}
		var lo, hi int
		switch {
		case rng == "*" || (allowQ && rng == "?"):
			lo, hi = f.lo, f.hi
		case strings.Contains(rng, "-"):
			a, b, _ := strings.Cut(rng, "-")
			var err error
			if lo, err = f.value(a); err != nil {
				return nil, false, err
			}
			if hi, err = f.value(b); err != nil {
				return nil, false, err
			}
		default:
			v, err := f.value(rng)
			if err != nil {
				return nil, false, err
			}
			lo, hi = v, v
			if hasStep {
				hi = f.hi
			}
		}
		if lo <= hi {
			for v := lo; v <= hi; v += step {
				out[v] = true
			}
		} else { // a reversed range wraps around
			width := f.hi - f.lo + 1
			span := (hi - lo + width) % width
			for off := 0; off <= span; off += step {
				v := lo + off
				if v > f.hi {
					v -= width
				}
				out[v] = true
			}
		}
	}
	return out, false, nil
}

// Parse reads an expression.
func Parse(expr string) (*Schedule, error) {
	expr = strings.TrimSpace(expr)
	if m, ok := macros[strings.ToLower(expr)]; ok {
		expr = m
	}
	parts := strings.Fields(expr)
	if len(parts) < 5 || len(parts) > 7 {
		return nil, errInvalid
	}
	s := &Schedule{}
	var err error
	if s.min, _, err = parseField(parts[0], field{0, 59, nil}, false); err != nil {
		return nil, err
	}
	if s.hour, _, err = parseField(parts[1], field{0, 23, nil}, false); err != nil {
		return nil, err
	}
	// Day of month: plain values plus `L`.
	domItems := []string{}
	for _, it := range strings.Split(parts[2], ",") {
		if strings.EqualFold(it, "L") {
			s.domLast = true
		} else {
			domItems = append(domItems, it)
		}
	}
	s.dom = set{}
	if len(domItems) > 0 {
		if s.dom, s.domStar, err = parseField(strings.Join(domItems, ","), field{1, 31, nil}, true); err != nil {
			return nil, err
		}
	}
	if s.month, _, err = parseField(parts[3], field{1, 12, monthNames}, false); err != nil {
		return nil, err
	}
	// Day of week: plain values plus `weekday#k`; 7 is Sunday.
	dowItems := []string{}
	for _, it := range strings.Split(parts[4], ",") {
		if wd, k, ok := strings.Cut(it, "#"); ok {
			w, err1 := (field{0, 7, dowNames}).value(wd)
			n, err2 := strconv.Atoi(k)
			if err1 != nil || err2 != nil || n < 1 || n > 5 {
				return nil, errInvalid
			}
			s.nth = append(s.nth, [2]int{w % 7, n})
		} else {
			dowItems = append(dowItems, it)
		}
	}
	s.dow = set{}
	if len(dowItems) > 0 {
		raw, star, err := parseField(strings.Join(dowItems, ","), field{0, 7, dowNames}, true)
		if err != nil {
			return nil, err
		}
		for v := range raw {
			s.dow[v%7] = true
		}
		s.dowStar = star
	}
	s.sec = set{0: true}
	if len(parts) >= 6 {
		s.hasSeconds = true
		if s.sec, _, err = parseField(parts[5], field{0, 59, nil}, false); err != nil {
			return nil, err
		}
	}
	if len(parts) == 7 {
		if s.year, _, err = parseField(parts[6], field{1970, 2099, nil}, false); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Valid is croniter.is_valid.
func Valid(expr string) bool {
	_, err := Parse(expr)
	return err == nil
}

func lastDay(t time.Time) int {
	return time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, t.Location()).Day()
}

func (s *Schedule) dayMatches(t time.Time) bool {
	day, wd := t.Day(), int(t.Weekday())
	domOK := s.dom[day] || (s.domLast && day == lastDay(t))
	dowOK := s.dow[wd]
	for _, n := range s.nth {
		if n[0] == wd && (day-1)/7+1 == n[1] {
			dowOK = true
		}
	}
	domRestricted := !s.domStar
	dowRestricted := !s.dowStar
	switch {
	case domRestricted && dowRestricted:
		return domOK || dowOK
	case domRestricted:
		return domOK
	case dowRestricted:
		return dowOK
	}
	return true
}

// Prev is the latest fire time strictly before now (zero when none within ten years).
func (s *Schedule) Prev(now time.Time) time.Time {
	unit := time.Minute
	if s.hasSeconds {
		unit = time.Second
	}
	t := now.Truncate(unit)
	if t.Equal(now) {
		t = t.Add(-unit)
	}
	limit := now.AddDate(-10, 0, 0)
	for t.After(limit) {
		if s.year != nil && !s.year[t.Year()] {
			t = time.Date(t.Year(), 1, 1, 0, 0, 0, 0, t.Location()).Add(-time.Second).Truncate(unit)
			continue
		}
		if !s.month[int(t.Month())] {
			t = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location()).Add(-time.Second).Truncate(unit)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()).Add(-time.Second).Truncate(unit)
			continue
		}
		if !s.hour[t.Hour()] {
			t = t.Truncate(time.Hour).Add(-time.Second).Truncate(unit)
			continue
		}
		if !s.min[t.Minute()] {
			t = t.Truncate(time.Minute).Add(-time.Second).Truncate(unit)
			continue
		}
		if !s.sec[t.Second()] {
			t = t.Add(-time.Second)
			continue
		}
		return t
	}
	return time.Time{}
}
