package service

import (
	"sort"
	"time"

	"parametron/internal/pdm/serverconfig"
)

// TaskScheduleLocation resolves the company time zone (UTC when no company or
// invalid/missing value is stored).
func TaskScheduleLocation(settings serverconfig.Settings) *time.Location {
	if settings.Company != nil {
		if loc, err := time.LoadLocation(settings.Company.TimeZone); err == nil && loc != nil {
			return loc
		}
	}
	return time.UTC
}

// NextTaskOccurrence returns the first wall-clock occurrence strictly after
// after for a mutable task schedule. A DST-skipped time runs once at the first
// valid instant after the gap; a repeated time runs once (the earliest
// occurrence on that local date).
func NextTaskOccurrence(after time.Time, schedule serverconfig.TaskSchedule, loc *time.Location) (time.Time, bool) {
	if schedule.Every == "never" || schedule.Every == "" {
		return time.Time{}, false
	}
	if loc == nil {
		loc = time.UTC
	}
	hour, minute, ok := parseScheduleAt(schedule.At)
	if !ok {
		return time.Time{}, false
	}
	local := after.In(loc)
	baseDate := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	limit := 14
	if schedule.Every == "sunday" {
		limit = 21
	}
	for i := 0; i <= limit; i++ {
		date := baseDate.AddDate(0, 0, i)
		if schedule.Every == "sunday" && date.Weekday() != time.Sunday {
			continue
		}
		occurrence, exists := taskOccurrenceOnDate(date.Year(), date.Month(), date.Day(), hour, minute, loc)
		if exists && occurrence.After(after) {
			return occurrence, true
		}
	}
	return time.Time{}, false
}

// LatestTaskOccurrence returns the most recent wall-clock occurrence at or
// before at for a mutable task schedule.
func LatestTaskOccurrence(at time.Time, schedule serverconfig.TaskSchedule, loc *time.Location) (time.Time, bool) {
	if schedule.Every == "never" || schedule.Every == "" {
		return time.Time{}, false
	}
	if loc == nil {
		loc = time.UTC
	}
	hour, minute, ok := parseScheduleAt(schedule.At)
	if !ok {
		return time.Time{}, false
	}
	local := at.In(loc)
	baseDate := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	limit := 14
	if schedule.Every == "sunday" {
		limit = 21
	}
	for i := 0; i <= limit; i++ {
		date := baseDate.AddDate(0, 0, -i)
		if schedule.Every == "sunday" && date.Weekday() != time.Sunday {
			continue
		}
		occurrence, exists := taskOccurrenceOnDate(date.Year(), date.Month(), date.Day(), hour, minute, loc)
		if exists && !occurrence.After(at) {
			return occurrence, true
		}
	}
	return time.Time{}, false
}

func parseScheduleAt(at string) (int, int, bool) {
	if len(at) != 5 || at[2] != ':' {
		return 0, 0, false
	}
	hour := int(at[0]-'0')*10 + int(at[1]-'0')
	minute := int(at[3]-'0')*10 + int(at[4]-'0')
	if at[0] < '0' || at[0] > '9' || at[1] < '0' || at[1] > '9' || at[3] < '0' || at[3] > '9' || at[4] < '0' || at[4] > '9' {
		return 0, 0, false
	}
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, false
	}
	return hour, minute, true
}

func sameLocalDate(value time.Time, year int, month time.Month, day int) bool {
	return value.Year() == year && value.Month() == month && value.Day() == day
}

func localWallMinutes(value time.Time) int {
	return value.Hour()*60 + value.Minute()
}

// taskOccurrenceOnDate finds the single occurrence for one local date:
// earliest instant when the wall time exists, or the DST transition instant
// when the wall time is skipped.
func taskOccurrenceOnDate(year int, month time.Month, day, hour, minute int, loc *time.Location) (time.Time, bool) {
	nominal := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	dayStartLocal := time.Date(year, month, day, 0, 0, 0, 0, loc)
	limit := dayStartLocal.Add(60 * time.Hour)
	offsets := map[int]bool{}
	cur := dayStartLocal.Add(-36 * time.Hour)
	for i := 0; i < 32; i++ {
		_, offset := cur.Zone()
		offsets[offset] = true
		_, end := cur.ZoneBounds()
		if end.IsZero() || end.After(limit) {
			break
		}
		cur = end
	}
	candidates := make([]time.Time, 0, 2)
	seen := map[int64]bool{}
	for offset := range offsets {
		candidate := nominal.Add(-time.Duration(offset) * time.Second)
		local := candidate.In(loc)
		if !sameLocalDate(local, year, month, day) || local.Hour() != hour || local.Minute() != minute {
			continue
		}
		if !seen[candidate.Unix()] {
			seen[candidate.Unix()] = true
			candidates = append(candidates, candidate)
		}
	}
	if len(candidates) > 0 {
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].Before(candidates[j]) })
		return candidates[0], true
	}

	// No valid instant: the wall time was skipped by a forward clock change.
	// Run once at the transition instant where the clock jumps past it.
	dayEndLocal := dayStartLocal.AddDate(0, 0, 1)
	for cur := dayStartLocal; cur.Before(dayEndLocal); {
		_, offsetBefore := cur.Zone()
		_, boundary := cur.ZoneBounds()
		if boundary.IsZero() || !boundary.Before(dayEndLocal) {
			break
		}
		_, offsetAfter := boundary.Add(time.Second).In(loc).Zone()
		if offsetAfter > offsetBefore {
			beforeLocal := boundary.Add(-time.Second).In(loc)
			afterLocal := boundary.In(loc)
			scheduled := hour*60 + minute
			if sameLocalDate(beforeLocal, year, month, day) && sameLocalDate(afterLocal, year, month, day) &&
				localWallMinutes(beforeLocal) < scheduled && scheduled < localWallMinutes(afterLocal) {
				return boundary, true
			}
		}
		cur = boundary
	}
	return time.Time{}, false
}
