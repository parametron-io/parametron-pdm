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
	hour, minute, ok := serverconfig.ParseTaskAt(schedule.At)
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
	hour, minute, ok := serverconfig.ParseTaskAt(schedule.At)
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
	offsetSet := map[int]bool{}
	gapBoundary := time.Time{}
	windowStart := nominal.Add(-72 * time.Hour)
	windowEnd := nominal.Add(72 * time.Hour)
	scheduledWall := nominal
	cur := windowStart.In(loc)
	for i := 0; i < 64; i++ {
		_, offset := cur.Zone()
		offsetSet[offset] = true
		_, boundary := cur.ZoneBounds()
		if boundary.IsZero() || boundary.After(windowEnd) {
			break
		}
		if !boundary.After(cur) {
			break
		}
		_, offsetBefore := boundary.Add(-time.Second).In(loc).Zone()
		_, offsetAfter := boundary.In(loc).Zone()
		if offsetAfter == offsetBefore {
			_, offsetAfter = boundary.Add(time.Second).In(loc).Zone()
		}
		if offsetAfter > offsetBefore && gapBoundary.IsZero() {
			beforeLocal := boundary.Add(-time.Second).In(loc)
			afterLocal := boundary.In(loc)
			beforeWall := time.Date(beforeLocal.Year(), beforeLocal.Month(), beforeLocal.Day(), beforeLocal.Hour(), beforeLocal.Minute(), beforeLocal.Second(), 0, time.UTC)
			afterWall := time.Date(afterLocal.Year(), afterLocal.Month(), afterLocal.Day(), afterLocal.Hour(), afterLocal.Minute(), afterLocal.Second(), 0, time.UTC)
			if beforeWall.Before(scheduledWall) && scheduledWall.Before(afterWall) {
				gapBoundary = boundary
			}
		}
		cur = boundary.In(loc)
	}
	candidates := make([]time.Time, 0, 2)
	seen := map[int64]bool{}
	for offset := range offsetSet {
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
	if !gapBoundary.IsZero() {
		return gapBoundary, true
	}
	return time.Time{}, false
}
