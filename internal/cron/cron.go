// Package cron computes the next occurrence of a five-field cron expression
// or an "every <duration>" interval, as used by automation schedules and
// identity wake schedules.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Next returns the first occurrence of expression strictly after after, in
// timezone (an IANA name; "" means local time).
func Next(expression, timezone string, after time.Time) (time.Time, error) {
	location := time.Local
	if timezone != "" {
		var err error
		location, err = time.LoadLocation(timezone)
		if err != nil {
			return time.Time{}, fmt.Errorf("load timezone %q: %w", timezone, err)
		}
	}
	expression = strings.TrimSpace(expression)
	if strings.HasPrefix(expression, "every ") {
		duration, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(expression, "every ")))
		if err != nil || duration <= 0 {
			return time.Time{}, fmt.Errorf("invalid interval schedule %q", expression)
		}
		return after.Add(duration), nil
	}
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return time.Time{}, fmt.Errorf("schedule must be 'every <duration>' or a five-field cron expression")
	}
	sets := make([]map[int]bool, 5)
	ranges := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}}
	for i := range fields {
		set, err := parseField(fields[i], ranges[i][0], ranges[i][1])
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid cron field %q: %w", fields[i], err)
		}
		sets[i] = set
	}
	candidate := after.In(location).Truncate(time.Minute).Add(time.Minute)
	deadline := candidate.AddDate(5, 0, 0)
	for candidate.Before(deadline) {
		weekday := int(candidate.Weekday())
		dayOfMonth, dayOfWeek := sets[2][candidate.Day()], sets[4][weekday]
		dayMatches := dayOfMonth && dayOfWeek
		if fields[2] != "*" && fields[4] != "*" {
			// Traditional five-field cron treats day-of-month and day-of-week as
			// alternatives when both are restricted.
			dayMatches = dayOfMonth || dayOfWeek
		}
		if sets[0][candidate.Minute()] && sets[1][candidate.Hour()] && dayMatches && sets[3][int(candidate.Month())] {
			return candidate, nil
		}
		candidate = candidate.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("cron expression has no occurrence within five years")
}

func parseField(field string, min, max int) (map[int]bool, error) {
	values := map[int]bool{}
	for _, part := range strings.Split(field, ",") {
		step := 1
		base := part
		if left, right, ok := strings.Cut(part, "/"); ok {
			base = left
			parsed, err := strconv.Atoi(right)
			if err != nil || parsed <= 0 {
				return nil, fmt.Errorf("invalid step")
			}
			step = parsed
		}
		lo, hi := min, max
		if base != "*" {
			if left, right, ok := strings.Cut(base, "-"); ok {
				var err error
				lo, err = strconv.Atoi(left)
				if err != nil {
					return nil, err
				}
				hi, err = strconv.Atoi(right)
				if err != nil {
					return nil, err
				}
			} else {
				value, err := strconv.Atoi(base)
				if err != nil {
					return nil, err
				}
				lo, hi = value, value
			}
		}
		if lo < min || hi > max || lo > hi {
			return nil, fmt.Errorf("value outside %d-%d", min, max)
		}
		for value := lo; value <= hi; value += step {
			values[value] = true
		}
	}
	return values, nil
}
