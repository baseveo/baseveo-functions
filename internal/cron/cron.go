// Package cron reads the five fields of a schedule: minute, hour, day of month, month, day of week.
package cron

import (
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// Schedule tells which minutes a schedule names.
type Schedule struct {
	minute, hour, day, month, weekday uint64
	// When both days are restricted, one of them is enough, as in every cron.
	anyDay, anyWeekday bool
}

var (
	months   = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
	weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
)

// Parse reads an expression such as "*/5 8-18 * * mon-fri".
func Parse(expression string) (Schedule, error) {
	fields := strings.Fields(strings.ToLower(expression))
	if len(fields) != 5 {
		return Schedule{}, errors.New("a schedule has five fields: minute hour day month weekday")
	}
	var schedule Schedule
	for index, field := range []struct {
		name             string
		into             *uint64
		minimum, maximum int
		names            []string
	}{
		{"minute", &schedule.minute, 0, 59, nil},
		{"hour", &schedule.hour, 0, 23, nil},
		{"day", &schedule.day, 1, 31, nil},
		{"month", &schedule.month, 1, 12, months},
		{"weekday", &schedule.weekday, 0, 7, weekdays},
	} {
		set, err := parseField(fields[index], field.minimum, field.maximum, field.names)
		if err != nil {
			return Schedule{}, fmt.Errorf("%s: %w", field.name, err)
		}
		*field.into = set
	}
	if schedule.weekday&(1<<7) != 0 {
		schedule.weekday |= 1 // 7 is Sunday too.
	}
	schedule.anyDay, schedule.anyWeekday = strings.HasPrefix(fields[2], "*"), strings.HasPrefix(fields[4], "*")
	if !schedule.possible() {
		return Schedule{}, errors.New("this day does not exist in these months")
	}
	return schedule, nil
}

func parseField(field string, minimum, maximum int, names []string) (uint64, error) {
	var set uint64
	for part := range strings.SplitSeq(field, ",") {
		values, stepText, stepped := strings.Cut(part, "/")
		step := 1
		if stepped {
			var err error
			if step, err = strconv.Atoi(stepText); err != nil || step < 1 {
				return 0, fmt.Errorf("%q is not a step", stepText)
			}
		}
		first, last := minimum, maximum
		if values != "*" {
			from, to, ranged := strings.Cut(values, "-")
			var err error
			if first, err = parseValue(from, minimum, maximum, names); err != nil {
				return 0, err
			}
			switch {
			case ranged:
				if last, err = parseValue(to, minimum, maximum, names); err != nil {
					return 0, err
				}
			case !stepped:
				last = first
			}
			if last < first {
				return 0, fmt.Errorf("%q ends before it starts", values)
			}
		} else if maximum == 7 {
			last = 6
		}
		for value := first; value <= last; value += step {
			set |= 1 << value
		}
	}
	return set, nil
}

func parseValue(text string, minimum, maximum int, names []string) (int, error) {
	for index, name := range names {
		if text == name {
			return index + minimum, nil
		}
	}
	value, err := strconv.Atoi(text)
	if err != nil || value < minimum || value > maximum {
		return 0, fmt.Errorf("%q is not between %d and %d", text, minimum, maximum)
	}
	return value, nil
}

// possible refuses the 31st of February, which would never come.
func (schedule Schedule) possible() bool {
	if schedule.anyDay || !schedule.anyWeekday {
		return true
	}
	firstDay := bits.TrailingZeros64(schedule.day)
	for month, days := range []int{31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31} {
		if schedule.month&(1<<(month+1)) != 0 && firstDay <= days {
			return true
		}
	}
	return false
}

// Matches tells whether the schedule names the minute of moment, in moment's time zone. The hour
// that a zone skips in spring has no call; the one it repeats in autumn has them twice, unless the
// schedule names its hour: see Due.
func (schedule Schedule) Matches(moment time.Time) bool {
	if schedule.minute&(1<<moment.Minute()) == 0 || schedule.hour&(1<<moment.Hour()) == 0 || schedule.month&(1<<int(moment.Month())) == 0 {
		return false
	}
	day, weekday := schedule.day&(1<<moment.Day()) != 0, schedule.weekday&(1<<int(moment.Weekday())) != 0
	if schedule.anyDay || schedule.anyWeekday {
		return day && weekday
	}
	return day || weekday
}

// Due gives the last minute the schedule names after "after" and up to "until", in zone. Several
// missed minutes are one call.
func (schedule Schedule) Due(after, until time.Time, zone *time.Location) (time.Time, bool) {
	const everyHour = 1<<24 - 1
	for minute := until.Truncate(time.Minute); minute.After(after); minute = minute.Add(-time.Minute) {
		local := minute.In(zone)
		if !schedule.Matches(local) {
			continue
		}
		// "Every day at 2:30" is once, also on the night that has 2:30 twice.
		if earlier := minute.Add(-time.Hour).In(zone); schedule.hour != everyHour && earlier.Hour() == local.Hour() {
			continue
		}
		return minute, true
	}
	return time.Time{}, false
}
