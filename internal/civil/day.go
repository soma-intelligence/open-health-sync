// SPDX-License-Identifier: AGPL-3.0-only

// Package civil resolves calendar boundaries in a time zone.
package civil

import "time"

// Start returns the first instant of the given date. A missing midnight
// starts at the clock change. Of two midnights, use the earlier one.
func Start(y int, m time.Month, d int, loc *time.Location) time.Time {
	at := time.Date(y, m, d, 0, 0, 0, 0, loc)
	from, until := at.ZoneBounds()
	_, offset := at.Zone()
	wall := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	shown := at.Add(time.Duration(offset) * time.Second)
	if shown.Before(wall) {
		return until
	}
	if shown.After(wall) {
		return from
	}
	if !from.IsZero() && at.Sub(from) < 24*time.Hour {
		_, before := from.Add(-time.Nanosecond).Zone()
		earlier := wall.Add(-time.Duration(before) * time.Second).In(loc)
		if earlier.Before(at) && earlier.Before(from) {
			return earlier
		}
	}
	return at
}

// Parse resolves a date-only bound without first normalizing it in loc.
func Parse(value string, loc *time.Location) (time.Time, error) {
	date, err := time.Parse(time.DateOnly, value)
	if err != nil {
		return time.Time{}, err
	}
	return Start(date.Year(), date.Month(), date.Day(), loc), nil
}
