// SPDX-License-Identifier: AGPL-3.0-only

// Package withingsday recognizes current and legacy getactivity day totals.
package withingsday

import (
	"strings"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/civil"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Activity reports whether the connector emits day totals for this type.
func Activity(qt string) bool {
	switch qt {
	case model.QTStepCount, model.QTDistanceWalkingRunning, model.QTActiveEnergyBurned, model.QTTotalEnergyBurned,
		model.QTLightActivityTime, model.QTModerateActivityTime, model.QTVigorousActivityTime:
		return true
	}
	return false
}

// Span verifies the original provider date, type, device and inclusive
// last second. Return the correct half-open span even for the old mapper,
// which added a day to a midnight normalized into the previous evening.
func Span(id, qt, device string, start, end time.Time, loc *time.Location) (time.Time, time.Time, bool) {
	suffix := "_" + qt
	if device != "" {
		suffix += "_" + device
	}
	date, ok := strings.CutSuffix(id, suffix)
	if !ok || !Activity(qt) {
		return time.Time{}, time.Time{}, false
	}
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	y, m, d := day.Date()
	first, next := civil.Start(y, m, d, loc), civil.Start(y, m, d+1, loc)
	if first.Equal(start) && next.Equal(end.Add(time.Second)) {
		return first, next, true
	}
	old := time.Date(y, m, d, 0, 0, 0, 0, loc)
	return first, next, old.Equal(start) && old.AddDate(0, 0, 1).Equal(end.Add(time.Second))
}
