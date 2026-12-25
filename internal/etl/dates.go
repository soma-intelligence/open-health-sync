// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Dates without a time zone (QuantitySample.DateOnly).
//
// Some providers send the figure of a day with its date and no time zone. The
// mapper gives it midnight UTC of the date. For a user in Los Angeles that is
// the evening of the day before, so the writer moves the sample to the same
// clock time in the user's zone (anchorDates). A user without a zone keeps
// midnight UTC, which is the date in the zone such a day is read in.
//
// The start of a sample is part of its identity in the table and the zone is
// not, so the same day sent again once the zone is known, or after it changed,
// has another start than the stored copy. The content hash holds the date and
// stays the same: the writer finds the stored copy by it and replaces it
// (supersedeAnchored).

// anchorReach is how far apart two starts of one date can be: from UTC+14 to
// UTC-12.
const anchorReach = 26 * time.Hour

// anchored returns q at its date in the user's zone, when q is a date without
// a zone and the user has one.
func (s scope) anchored(q model.QuantitySample) model.QuantitySample {
	if !q.DateOnly || s.zone == nil {
		return q
	}
	if _, ok := ownZone(q.Metadata); ok {
		return q
	}
	q.StartDate = sameClock(q.StartDate, s.zone)
	if !q.EndDate.IsZero() {
		q.EndDate = sameClock(q.EndDate, s.zone)
	}
	return q
}

// sameClock is the instant at which a clock in loc shows what t shows in UTC.
// When the clocks skip that time (a day that starts at 01:00), it is the
// moment they change, so the date stays.
func sameClock(t time.Time, loc *time.Location) time.Time {
	t = t.UTC()
	at := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
	_, offset := at.Zone()
	shown := at.Add(time.Duration(offset) * time.Second)
	switch {
	case shown.Before(t):
		_, at = at.ZoneBounds()
	case shown.After(t):
		at, _ = at.ZoneBounds()
	}
	return at.UTC()
}

// anchorDates moves the samples of acc that are dates without a zone to their
// date in the user's zone. It replaces acc.QuantitySamples and leaves the
// slice it was given as it was: a second attempt at the write starts from what
// the mapper gave. DateOnly stays set, for supersedeAnchored. Calling it twice
// on one acc would move the samples twice.
func anchorDates(sc scope, acc *model.MapResult) {
	if sc.zone == nil || !hasDates(acc.QuantitySamples) {
		return
	}
	acc.QuantitySamples = slices.Clone(acc.QuantitySamples)
	for i, s := range acc.QuantitySamples {
		acc.QuantitySamples[i] = sc.anchored(s)
	}
}

func hasDates(samples []model.QuantitySample) bool {
	return slices.ContainsFunc(samples, func(s model.QuantitySample) bool { return s.DateOnly })
}

// anchoredFind finds the stored copies of dates ($3 to $6: position, content
// hash, quantity type and start) under another start. The date is in the hash,
// so a copy within anchorReach ($7) is the same day of the same source. $8 and
// $9 bound every start of the statement, so chunks outside them are excluded
// when it is planned. OFFSET 0 keeps one index range per date, as in
// hourSamples. It is a SELECT for the reason quantitySupersedeFind is one.
const anchoredFind = `SELECT n.i, q.*
	FROM unnest($3::int[], $4::text[], $5::text[], $6::timestamptz[]) AS n(i, hash, quantity_type, start_date)
	CROSS JOIN LATERAL (
		SELECT q.id, q.start_date, q.provider, q.tz, q.captured_at, q.content_hash FROM ohs_data.quantity_samples q
		WHERE q.tenant_id = $1 AND q.user_id = $2 AND q.quantity_type = n.quantity_type
		  AND q.start_date BETWEEN n.start_date - $7::interval AND n.start_date + $7::interval
		  AND q.start_date BETWEEN $8 AND $9
		OFFSET 0) q
	WHERE q.content_hash = n.hash AND q.start_date <> n.start_date`

// anchoredCopy is one stored copy anchoredFind found.
type anchoredCopy struct {
	I        int32
	ID       int64
	Start    time.Time
	Provider string
	Zone     *string
	Captured *time.Time
	Hash     string
}

// anchoredCopies returns the stored copies of the dates among samples under
// another start than theirs. The samples carry stored hashes, or plain ones to
// find rows still stored clear.
func anchoredCopies(ctx context.Context, tx TxLike, sc scope, samples []model.QuantitySample) ([]anchoredCopy, error) {
	var idx []int32
	var hashes, types []string
	var starts []time.Time
	var wd window
	for i, s := range samples {
		if !s.DateOnly || s.ContentHash == "" {
			continue
		}
		idx, hashes = append(idx, int32(i)), append(hashes, s.ContentHash)
		types, starts = append(types, s.QuantityType), append(starts, s.StartDate)
		wd.extend(s.StartDate)
	}
	if len(idx) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, anchoredFind, sc.tenant, sc.user, idx, hashes, types, starts,
		anchorReach, wd.lo.Add(-anchorReach), wd.hi.Add(anchorReach))
	if err != nil {
		return nil, fmt.Errorf("look up moved dates: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[anchoredCopy])
	if err != nil {
		return nil, fmt.Errorf("look up moved dates: %w", err)
	}
	if len(found) > 0 {
		// Each copy is reached through its own start, but the copies of a
		// long history can sit in many compressed batches.
		if err := liftDecompressionCap(ctx, tx); err != nil {
			return nil, err
		}
	}
	return found, nil
}

// convertAnchoredLegacy converts the clear rows that hold a date of samples
// (plain hashes) under another start, so supersedeAnchored finds them by their
// keyed hash. Without keys it does nothing.
func convertAnchoredLegacy(ctx context.Context, tx TxLike, sc scope, samples []model.QuantitySample) error {
	if sc.uv == nil {
		return nil
	}
	found, err := anchoredCopies(ctx, tx, sc, samples)
	if err != nil || len(found) == 0 {
		return err
	}
	ids, starts := make([]int64, len(found)), make([]time.Time, len(found))
	var wd window
	for i, f := range found {
		ids[i], starts[i] = f.ID, f.Start
		wd.extend(f.Start)
	}
	return convertLegacy(ctx, tx, sc, tQuantity, `r.start_date BETWEEN $5 AND $6
		AND (r.start_date, r.id) IN (SELECT * FROM unnest($3::timestamptz[], $4::bigint[]))`, starts, ids, wd.lo, wd.hi)
}

// supersedeAnchored settles, before the upsert, the dates among samples whose
// stored copy has another start. A copy from an object captured later keeps
// its place and the sample is dropped; any other copy is deleted, its hour
// goes to sc.hours and, for an additive type, its local day to sc.stale. It
// returns the samples left to write and how many it dropped. The caller holds
// the user's lock on the table.
func supersedeAnchored(ctx context.Context, tx TxLike, sc scope, samples []model.QuantitySample) ([]model.QuantitySample, int, error) {
	found, err := anchoredCopies(ctx, tx, sc, samples)
	if err != nil || len(found) == 0 {
		return samples, 0, err
	}
	drop := map[int]bool{}
	for _, f := range found {
		if !sc.captured.IsZero() && f.Captured != nil && f.Captured.After(sc.captured) {
			drop[int(f.I)] = true
		}
	}
	for _, f := range found {
		if drop[int(f.I)] {
			continue
		}
		if _, err := tx.Exec(ctx, quantitySupersedeDelete, sc.tenant, sc.user, f.Start, f.ID); err != nil {
			return nil, 0, fmt.Errorf("replace moved date: %w", err)
		}
		qt := samples[f.I].QuantityType
		sc.hours.add(qt, f.Start)
		if sc.stale != nil && isAdditive(qt) {
			// The day it was filed under, in the zone stored with it.
			md := map[string]any{}
			if f.Zone != nil {
				md[MetadataTimezone] = *f.Zone
			}
			k := dayKey{provider: f.Provider, day: localDate(f.Start, md)}
			if _, ok := sc.stale[k]; !ok {
				sc.stale[k] = sampleLocation(md)
			}
		}
	}
	return dropPositions(samples, drop), len(drop), nil
}
