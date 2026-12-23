// Package cronexpr is a dependency-free, five-field cron expression parser and
// evaluator built on the Go standard library only. It supports the classic
// `minute hour day-of-month month day-of-week` syntax with `*`, `*/step`,
// single values `N`, ranges `A-B`, and stepped ranges `A-B/step`, plus the
// standard Vixie-cron day selection rule: when both day-of-month and
// day-of-week are restricted, a day matches if either field matches; otherwise
// both fields must match.
package cronexpr

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	minutesPerDay = 24 * 60
	// maxSearchYears bounds how far ahead Next searches before giving up and
	// reporting that the schedule never fires (for example Feb 31).
	maxSearchYears = 4
)

// Schedule is a parsed cron expression. Each field is a bitmask of the values
// it matches: minute 0-59, hour 0-23, day-of-month 1-31, month 1-12, and
// day-of-week 0-6 with 7 normalized to 0 (both mean Sunday).
//
// The zero Schedule matches no minute at all; Next on it returns the zero
// time.Time.
type Schedule struct {
	minute uint64 // bits 0-59
	hour   uint64 // bits 0-23
	dom    uint64 // bits 1-31
	month  uint64 // bits 1-12
	dow    uint64 // bits 0-6 (7 normalized to 0 = Sunday)
}

// fieldSpec describes the bounds of one cron field.
type fieldSpec struct {
	name     string
	min, max uint
}

var (
	minuteSpec = fieldSpec{name: "minute", min: 0, max: 59}
	hourSpec   = fieldSpec{name: "hour", min: 0, max: 23}
	domSpec    = fieldSpec{name: "day-of-month", min: 1, max: 31}
	monthSpec  = fieldSpec{name: "month", min: 1, max: 12}
	// Day-of-week accepts 0-7 at parse time; 7 is normalized to 0 (Sunday).
	dowSpec = fieldSpec{name: "day-of-week", min: 0, max: 7}
)

// Parse parses a five-field cron expression (minute hour day-of-month month
// day-of-week). Whitespace around and between fields is ignored. It rejects
// empty expressions, wrong field counts, out-of-range numbers, zero or
// non-numeric steps, inverted ranges, unsupported step targets, and any other
// malformed input.
func Parse(expr string) (Schedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return Schedule{}, fmt.Errorf(
			"cron expression must have exactly 5 fields (minute hour day-of-month month day-of-week), got %d: %q",
			len(fields), expr)
	}
	parsers := []struct {
		spec  fieldSpec
		field string
	}{
		{minuteSpec, fields[0]},
		{hourSpec, fields[1]},
		{domSpec, fields[2]},
		{monthSpec, fields[3]},
		{dowSpec, fields[4]},
	}
	var parsed [5]uint64
	for i, p := range parsers {
		mask, err := parseField(p.spec, p.field)
		if err != nil {
			return Schedule{}, err
		}
		parsed[i] = mask
	}
	return Schedule{
		minute: parsed[0],
		hour:   parsed[1],
		dom:    parsed[2],
		month:  parsed[3],
		dow:    normalizeDow(parsed[4]),
	}, nil
}

// parseField parses one comma-separated cron field into a bitmask over
// spec.min..spec.max.
func parseField(spec fieldSpec, field string) (uint64, error) {
	var mask uint64
	for _, elem := range strings.Split(field, ",") {
		lo, hi, step, err := parseElement(spec, elem)
		if err != nil {
			return 0, err
		}
		for v := lo; v <= hi; v += step {
			mask |= 1 << v
		}
	}
	return mask, nil
}

// parseElement parses a single element of a cron field and returns the
// inclusive value range [lo, hi] enumerated with the given step. Supported
// forms: `*`, `*/step`, `N`, `A-B`, and `A-B/step`.
func parseElement(spec fieldSpec, elem string) (lo, hi, step uint, err error) {
	if elem == "" {
		return 0, 0, 0, fmt.Errorf("empty element in %s field", spec.name)
	}
	rangePart := elem
	step = 1
	if idx := strings.IndexByte(elem, '/'); idx >= 0 {
		rangePart, step = elem[:idx], 0
		stepPart := elem[idx+1:]
		if strings.Contains(stepPart, "/") {
			return 0, 0, 0, fmt.Errorf("multiple steps in %s element %q", spec.name, elem)
		}
		parsed, err := parseNumber(spec, stepPart)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid step in %s element %q: %w", spec.name, elem, err)
		}
		if parsed == 0 {
			return 0, 0, 0, fmt.Errorf("step must be at least 1 in %s element %q", spec.name, elem)
		}
		step = parsed
		// Steps are only valid on `*` or an explicit range, not a single value.
		if rangePart != "*" && !strings.Contains(rangePart, "-") {
			return 0, 0, 0, fmt.Errorf(
				"step is only valid on * or a range in %s element %q", spec.name, elem)
		}
	}

	switch {
	case rangePart == "*":
		return spec.min, spec.max, step, nil
	case strings.Contains(rangePart, "-"):
		bounds := strings.Split(rangePart, "-")
		if len(bounds) != 2 {
			return 0, 0, 0, fmt.Errorf("malformed range in %s element %q", spec.name, elem)
		}
		lo, err := parseNumber(spec, bounds[0])
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid range start in %s element %q: %w", spec.name, elem, err)
		}
		hi, err := parseNumber(spec, bounds[1])
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid range end in %s element %q: %w", spec.name, elem, err)
		}
		if lo > hi {
			return 0, 0, 0, fmt.Errorf("inverted range in %s element %q", spec.name, elem)
		}
		return lo, hi, step, nil
	default:
		// Plain single value; steps were rejected above.
		v, err := parseNumber(spec, rangePart)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid %s value %q: %w", spec.name, rangePart, err)
		}
		return v, v, 1, nil
	}
}

// parseNumber parses a strictly decimal, non-negative integer and verifies it
// lies within the field bounds. It rejects signs, hex or octal prefixes,
// separators, and any other non-digit input.
func parseNumber(spec fieldSpec, s string) (uint, error) {
	if s == "" {
		return 0, fmt.Errorf("empty number in %s field", spec.name)
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%q is not a valid number for the %s field", s, spec.name)
		}
	}
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("%q is not a valid number for the %s field", s, spec.name)
	}
	n := uint(v)
	if n < spec.min || n > spec.max {
		return 0, fmt.Errorf("%d out of range for the %s field (%d-%d)", n, spec.name, spec.min, spec.max)
	}
	return n, nil
}

// normalizeDow maps day-of-week 7 to 0 so both denote Sunday, and clamps the
// mask to the 0-6 bit range.
func normalizeDow(mask uint64) uint64 {
	if mask&(1<<7) != 0 {
		mask |= 1 // 7 is an alias of 0 = Sunday.
	}
	return mask & 0x7F
}

// Next returns the earliest UTC timestamp strictly after `after`, rounded up
// to the next whole minute, at which the schedule fires. It searches at most
// four years ahead and returns the zero time.Time when the schedule never
// fires within that window (for example day 31 of February).
func (s Schedule) Next(after time.Time) time.Time {
	// First candidate minute: strictly after `after`, truncated to the minute.
	from := after.UTC()
	start := time.Date(from.Year(), from.Month(), from.Day(), from.Hour(), from.Minute(), 0, 0, time.UTC)
	start = start.Add(time.Minute)

	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	limit := day.AddDate(maxSearchYears, 0, 0)
	firstDay := true
	for day.Before(limit) {
		if s.month&(1<<uint(day.Month())) != 0 && s.dayMatches(day) {
			minute := 0
			if firstDay {
				// On the first day only consider minutes at or after start.
				minute = start.Hour()*60 + start.Minute()
			}
			for ; minute < minutesPerDay; minute++ {
				if s.hour&(1<<uint(minute/60)) != 0 && s.minute&(1<<uint(minute%60)) != 0 {
					return day.Add(time.Duration(minute) * time.Minute)
				}
			}
		}
		firstDay = false
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}
}

// dayMatches applies the standard cron day selection rule: when both
// day-of-month and day-of-week are restricted, a day matches if either field
// matches; when either field is unrestricted (`*`), both must match.
func (s Schedule) dayMatches(day time.Time) bool {
	domRestricted := s.dom != domAll()
	dowRestricted := s.dow != dowAll()
	domOK := s.dom&(1<<uint(day.Day())) != 0
	dowOK := s.dow&(1<<uint(day.Weekday())) != 0
	if domRestricted && dowRestricted {
		return domOK || dowOK
	}
	return domOK && dowOK
}

// domAll returns the full day-of-month bitmask (days 1-31).
func domAll() uint64 { return (1 << 32) - 2 } // bits 1..31 set, bit 0 clear.

// dowAll returns the full day-of-week bitmask (days 0-6).
func dowAll() uint64 { return (1 << 7) - 1 } // bits 0..6 set.

// ValidateMinInterval parses expr and verifies that its consecutive firing
// times never come closer together than minInterval. It samples 24 consecutive
// occurrences starting from a fixed reference date (2026-01-01T00:00:00Z), so
// the check is deterministic across runs and independent of wall-clock time.
// It returns a descriptive error when the expression is invalid, never fires,
// produces fewer than 24 occurrences within the search window, or any gap
// between consecutive firings is shorter than minInterval.
func ValidateMinInterval(expr string, minInterval time.Duration) error {
	s, err := Parse(expr)
	if err != nil {
		return err
	}
	reference := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := s.Next(reference)
	if first.IsZero() {
		return fmt.Errorf("cron expression %q never fires within %d years, cannot validate minimum interval", expr, maxSearchYears)
	}
	const samples = 24
	occurrences := make([]time.Time, 0, samples)
	occurrences = append(occurrences, first)
	prev := first
	for len(occurrences) < samples {
		next := s.Next(prev)
		if next.IsZero() {
			return fmt.Errorf("cron expression %q produces only %d occurrences within %d years, cannot validate minimum interval",
				expr, len(occurrences), maxSearchYears)
		}
		occurrences = append(occurrences, next)
		prev = next
	}
	for i := 1; i < samples; i++ {
		gap := occurrences[i].Sub(occurrences[i-1])
		if gap < minInterval {
			return fmt.Errorf(
				"cron expression %q produces a %s gap between %s and %s, shorter than the required minimum interval %s",
				expr, gap, occurrences[i-1].Format(time.RFC3339), occurrences[i].Format(time.RFC3339), minInterval)
		}
	}
	return nil
}
