// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
	"github.com/soma-intelligence/open-health-sync/internal/withingsday"
)

// --- dates ---
//
// The rows of providers that send a date without a time zone, brought to the rule
// of dates.go. An older release stored such a day at midnight UTC of its date,
// under the zone the user had, if any; this one puts it in the zone of the user at
// the time, which can have changed since. Both go to the same date in the user's
// zone of today.

// dateOnlySources are the providers that send dates without a time zone, with the
// quantity types they send that way. It holds what the mappers mark DateOnly; those of Oura but the first four have a date alone only when their
// document came without its timestamp (sentByDate).
var dateOnlySources = map[string][]string{
	"polar": {
		model.QTStepCount, model.QTActiveEnergyBurned, model.QTDistanceWalkingRunning, model.QTTotalEnergyBurned,
		model.QTHRVRMSSD, model.QTRespiratoryRate,
	},
	"fitbit": {
		model.QTRestingHeartRate, model.QTHRVRMSSD, model.QTHRVSDNN, model.QTOxygenSaturation, model.QTRespiratoryRate,
		"vo2_max", model.QTSkinTemperature, model.QTBodyTemperatureDeviation,
	},
	"intervals_icu": {
		"body_mass", model.QTRestingHeartRate, model.QTHRVRMSSD, model.QTHRVSDNN, model.QTSleepScore, model.QTStepCount,
		model.QTOxygenSaturation, model.QTRespiratoryRate, "body_fat_percentage", "vo2_max", "blood_pressure_systolic",
		"blood_pressure_diastolic",
	},
	"ultrahuman": {
		model.QTStepCount, model.QTRestingHeartRate, model.QTHRVRMSSD, model.QTBodyTemperatureDeviation, "vo2_max",
		"ultrahuman_recovery_index", "ultrahuman_movement_index", "ultrahuman_metabolic_score",
	},
	"oura": {
		model.QTOxygenSaturation, "breathing_disturbance_index", model.QTStressHighTime, model.QTRecoveryHighTime,
		model.QTStepCount, model.QTActiveEnergyBurned, model.QTDistanceWalkingRunning, model.QTTotalEnergyBurned,
		model.QTVigorousActivityTime, model.QTModerateActivityTime, model.QTLightActivityTime, model.QTSedentaryTime,
		model.QTReadinessScore, model.QTReadinessHRVBalance, model.QTBodyTemperatureDeviation, model.QTSleepScore, "vo2_max",
	},
}

// The dates pass also repairs Withings activity spans in their provider zone.
// All their quantity types already occur among the date-only sources.
var dateProviders, dateTypes = func() (providers, types []string) {
	providers = append(providers, "withings")
	for p, of := range dateOnlySources {
		providers, types = append(providers, p), append(types, of...)
	}
	slices.Sort(providers)
	slices.Sort(types)
	return providers, slices.Compact(types)
}()

var dateInID = regexp.MustCompile(`(?:^|_)(\d{4}-\d{2}-\d{2})(?:_|$)`)

// namedDate is the date in the external id of a figure of a day, as midnight UTC.
// Every provider of dateOnlySources has it there.
func namedDate(externalID string) (time.Time, bool) {
	m := dateInID.FindStringSubmatch(externalID)
	if m == nil {
		return time.Time{}, false
	}
	day, err := time.Parse(time.DateOnly, m[1])
	return day, err == nil
}

// sentByDate reports whether a figure of a whole day came as a date without a time
// zone. A zone or an offset its provider sent with it is in its metadata.
func sentByDate(provider, quantityType string, md any) bool {
	if !slices.Contains(dateOnlySources[provider], quantityType) {
		return false
	}
	if _, zoned := loadZone(textOf(metaText(md, MetadataTimezone))); zoned {
		return false
	}
	switch provider {
	case "oura":
		return metaText(md, "utc_offset") == nil
	case "ultrahuman":
		return metaTrue(md, "local_date_as_utc")
	}
	return true
}

const (
	// datesNext is the start of the first row from $4 on that can be such a day. The
	// shortest day, one of 23 hours counted to its last second, has 22 whole hours.
	datesNext = `SELECT start_date FROM ohs_data.quantity_samples
	WHERE tenant_id = $1 AND user_id = $2 AND provider = ANY($3) AND quantity_type = ANY($5) AND start_date >= $4
	  AND external_id IS NOT NULL AND end_date >= start_date + INTERVAL '22 hours'
	ORDER BY start_date LIMIT 1`
	// datesFind are the rows in [$4, $5] that can be such days, sealed or not, without
	// what only a key reads.
	datesFind = `SELECT id, provider, quantity_type, external_id, content_hash, sealed IS NULL, start_date, end_date, tz,
		to_char(summary_date, 'YYYY-MM-DD'), captured_at, ingested_at FROM ohs_data.quantity_samples
	WHERE tenant_id = $1 AND user_id = $2 AND provider = ANY($3) AND quantity_type = ANY($6) AND start_date BETWEEN $4 AND $5
	  AND external_id IS NOT NULL AND end_date >= start_date + INTERVAL '22 hours'`
	// datesOpen reads some of them whole ($3 and $4: start and id).
	datesOpen = `SELECT * FROM ohs_data.quantity_samples q
	WHERE q.tenant_id = $1 AND q.user_id = $2 AND q.start_date BETWEEN $5 AND $6
	  AND (q.start_date, q.id) IN (SELECT * FROM unnest($3::timestamptz[], $4::bigint[]))`
	datesDelete = `DELETE FROM ohs_data.quantity_samples
	WHERE tenant_id = $1 AND user_id = $2 AND start_date = $3 AND id = ANY($4)`
	datesRefile = `UPDATE ohs_data.quantity_samples SET end_date = $5, tz = $6
	WHERE tenant_id = $1 AND user_id = $2 AND start_date = $3 AND id = $4`
)

// datesInsert copies rows ($3 and $4: id and start) to another start, with their new
// end, zone and sealed value ($5 to $8; no sealed value for a clear row). Everything
// else of a row goes along as it is stored, its id included. It is an insert because a
// row cannot change its start in place: that is what its chunk is chosen by.
var datesInsert = func() string {
	t := vault.Schema[tQuantity]
	var cols, vals []string
	for _, c := range t.Clear {
		v := "q." + c
		switch c {
		case "start_date", "end_date", "tz":
			v = "m." + c
		case "sealed":
			v = "coalesce(m.sealed, q.sealed)"
		}
		cols, vals = append(cols, c), append(vals, v)
	}
	for _, c := range t.Sealed {
		cols, vals = append(cols, c.Name), append(vals, "q."+c.Name)
	}
	return `INSERT INTO ohs_data.quantity_samples (` + strings.Join(cols, ", ") + `)
	SELECT ` + strings.Join(vals, ", ") + `
	FROM unnest($3::bigint[], $4::timestamptz[], $5::timestamptz[], $6::timestamptz[], $7::text[], $8::bytea[])
		AS m(id, old, start_date, end_date, tz, sealed)
	CROSS JOIN LATERAL (SELECT * FROM ohs_data.quantity_samples q
		WHERE q.tenant_id = $1 AND q.user_id = $2 AND q.id = m.id AND q.start_date = m.old
		  AND q.start_date BETWEEN $9 AND $10 OFFSET 0) q`
}()

// datedRow is a stored row that can be the figure of a date.
type datedRow struct {
	ID         int64
	Provider   string
	Type       string
	ExternalID string
	Hash       string
	Clear      bool
	Start, End time.Time
	Zone       *string
	Date       *string // the date its provider names
	Captured   *time.Time
	Ingested   time.Time
}

func (r datedRow) removed() removedSample {
	return removedSample{r.Date, r.Type, r.Start, &r.End, r.Zone}
}

// dateSpan is the start and the end of a day: the end is the start of the next one,
// or one second before it when the source counts days so (to is midnight UTC of the
// next date, or that second).
func dateSpan(day, to time.Time, loc *time.Location) (time.Time, time.Time) {
	return sameClock(day, loc), sameClockEnd(to, loc)
}

// spans reports whether r lasts from midnight to midnight of day, in UTC or in the
// zone stored with it, and returns the end of the day it uses, for dateSpan.
func (r datedRow) spans(day time.Time) (to time.Time, ok bool) {
	next := day.AddDate(0, 0, 1)
	for _, loc := range []*time.Location{time.UTC, sampleLocation(zoneMetadata(r.Zone))} {
		for _, to := range []time.Time{next.Add(-time.Second), next} {
			if start, end := dateSpan(day, to, loc); r.Start.Equal(start) && r.End.Equal(end) {
				return to, true
			}
		}
	}
	return time.Time{}, false
}

// withingsRepair selects only spans produced by the old mapper around a
// midnight change. Verify the sealed provider metadata and device before moving.
func (r datedRow) withingsRepair(day time.Time) (datedMove, bool) {
	loc, ok := loadZone(textOf(r.Zone))
	if !ok || !withingsday.Activity(r.Type) {
		return datedMove{}, false
	}
	y, m, d := day.Date()
	old := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if !old.Equal(r.Start) || !old.AddDate(0, 0, 1).Add(-time.Second).Equal(r.End) {
		return datedMove{}, false
	}
	start, end := dateSpan(day, day.AddDate(0, 0, 1).Add(-time.Second), loc)
	return datedMove{row: r, start: start, end: end}, dateOnly(start.In(loc)).Equal(day) && (!start.Equal(r.Start) || !end.Equal(r.End))
}

// datedMove is a row and where it goes.
type datedMove struct {
	row        datedRow
	start, end time.Time
}

// restateDates moves the dates of a month that were sent without a time zone to
// their date in the user's zone of today, midnight UTC for a user who has none, and
// computes the hours and the days they leave and reach again. after is the last
// month done; a row belongs to the month of its date.
//
// Of several copies of one date the one captured last stays, as the writer settles
// them (supersedeAnchored). A row in its place is not opened, so a pass that finds
// everything there only reads. The dates that are not derived again because of the
// retention stay with the figure they gave (scope.kept).
func restateDates(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
	var month time.Time
	if after != "" {
		last, err := time.Parse(monthLayout, after)
		if err != nil {
			return "", fmt.Errorf("etl: restate: a part that is not a month: %w", err)
		}
		month = last.AddDate(0, 1, 0)
	}
	// The lock of every write to the table, before the first read: a deletion or an
	// upload under way ends first, and the next one meets the row where it goes.
	if err := lockUserTable(ctx, tx, tQuantity, sc); err != nil {
		return "", fmt.Errorf("etl: restate: %w", err)
	}
	from := time.Time{}
	if !month.IsZero() {
		from = month.Add(-zoneAhead)
	}
	var first time.Time
	err := tx.QueryRow(ctx, datesNext, sc.tenant, sc.user, dateProviders, from, dateTypes).Scan(&first)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("etl: restate: next dates: %w", err)
	}
	// The earliest date a row that starts there can have.
	first = first.UTC().Add(-zoneBehind)
	month = maxTime(month, time.Date(first.Year(), first.Month(), 1, 0, 0, 0, 0, time.UTC))
	part := month.Format(monthLayout)
	if err := restateDatesOf(ctx, tx, sc, month); err != nil {
		return "", asideOnOpen(fmt.Errorf("etl: restate: dates: %w", err), part, part)
	}
	return part, nil
}

// restateDatesOf is restateDates for the dates of one month. The caller holds the
// user's lock on the table.
func restateDatesOf(ctx context.Context, tx pgx.Tx, sc scope, month time.Time) error {
	rows, err := tx.Query(ctx, datesFind, sc.tenant, sc.user, dateProviders,
		month.Add(-zoneAhead), month.AddDate(0, 1, 0).Add(zoneBehind), dateTypes)
	if err != nil {
		return err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[datedRow])
	if err != nil {
		return err
	}
	// The copies of one figure of one date, which the hash says.
	type figure struct {
		provider, quantityType, hash string
		day                          time.Time
	}
	copies := map[figure][]datedRow{}
	var open []datedRow
	var repairs []datedMove
	for _, r := range found {
		day, ok := namedDate(r.ExternalID)
		if !ok ||
			day.Year() != month.Year() || day.Month() != month.Month() || !sc.keepsDay(day) {
			continue
		}
		if r.Provider == "withings" {
			if m, ok := r.withingsRepair(day); ok {
				repairs = append(repairs, m)
				open = append(open, r)
			}
			continue
		}
		if !slices.Contains(dateOnlySources[r.Provider], r.Type) {
			continue
		}
		hash := r.Hash
		if r.Clear {
			hash = sc.hash(hash)
		}
		k := figure{r.Provider, r.Type, hash, day}
		copies[k] = append(copies[k], r)
	}
	zone := time.UTC
	if sc.zone != nil {
		zone = sc.zone
	}
	inPlace := func(r datedRow, day time.Time) bool {
		to, ok := r.spans(day)
		if !ok {
			return false
		}
		start, end := dateSpan(day, to, zone)
		return r.Start.Equal(start) && r.End.Equal(end) && localDate(start, zoneMetadata(r.Zone)).Equal(day)
	}
	for k, rs := range copies {
		if len(rs) == 1 && inPlace(rs[0], k.day) {
			delete(copies, k)
			continue
		}
		open = append(open, rs...)
	}
	opened, err := openDated(ctx, tx, sc, open)
	if err != nil || len(opened) == 0 {
		return err
	}

	var moves []datedMove
	for _, m := range repairs {
		// An unzoned activity uses UTC even if the account has a zone.
		row := opened[m.row.ID]
		loc, ok := loadZone(textOf(metaText(row["metadata"], MetadataTimezone)))
		if !ok || loc.String() != textOf(m.row.Zone) {
			continue
		}
		if _, _, ok := withingsday.Span(m.row.ExternalID, m.row.Type, row.text("device_id"), m.row.Start, m.row.End, loc); ok {
			moves = append(moves, m)
		}
	}
	var gone []datedRow
	for k, rs := range copies {
		byDate := func(r datedRow) bool {
			_, whole := r.spans(k.day)
			return whole && sentByDate(r.Provider, r.Type, opened[r.ID]["metadata"])
		}
		if !slices.ContainsFunc(rs, byDate) {
			continue
		}
		keep := slices.MaxFunc(rs, func(a, b datedRow) int {
			return cmp.Or(deref0(a.Captured).Compare(deref0(b.Captured)), a.Ingested.Compare(b.Ingested),
				compareBool(inPlace(a, k.day), inPlace(b, k.day)), cmp.Compare(a.ID, b.ID))
		})
		for _, r := range rs {
			if r.ID != keep.ID || !r.Start.Equal(keep.Start) {
				gone = append(gone, r)
			}
		}
		// A copy with a zone of its own is where its provider says.
		if !byDate(keep) || inPlace(keep, k.day) {
			continue
		}
		to, _ := keep.spans(k.day)
		m := datedMove{row: keep}
		m.start, m.end = dateSpan(k.day, to, zone)
		// A date the zone skipped has no place in it.
		if dateOnly(m.start.In(zone)).Equal(k.day) {
			moves = append(moves, m)
		}
	}
	if len(moves)+len(gone) == 0 {
		return nil
	}
	sc.stale = map[dayKey]*time.Location{}
	if sc.uv != nil {
		sc.hours = hourSet{}
	}
	if err := moveDated(ctx, tx, sc, moves, opened); err != nil {
		return err
	}
	for _, m := range moves {
		gone = append(gone, m.row)
	}
	if err := deleteDated(ctx, tx, sc, gone, moves); err != nil {
		return err
	}
	if err := recomputeHourSet(ctx, tx, sc, sc.hours); err != nil {
		return err
	}
	_, _, err = deriveDailySummaries(ctx, tx, sc, sc.stale)
	return err
}

// openDated reads rows whole, by id. An id is that of one row: the copy of a row that
// moves keeps it, and the row goes in the same transaction.
func openDated(ctx context.Context, tx pgx.Tx, sc scope, rows []datedRow) (map[int64]Row, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	starts, ids := make([]time.Time, len(rows)), make([]int64, len(rows))
	var wd window
	for i, r := range rows {
		starts[i], ids[i] = r.Start, r.ID
		wd.extend(r.Start)
	}
	out := make(map[int64]Row, len(rows))
	for r, err := range openRows(ctx, tx, sc.uv, tQuantity, datesOpen, []any{sc.tenant, sc.user, starts, ids, wd.lo, wd.hi}) {
		if err != nil {
			return nil, err
		}
		id, _ := r.int("id")
		out[id] = r
	}
	if len(out) != len(rows) {
		return nil, errDatedGone
	}
	return out, nil
}

// errDatedGone is a row that went between two statements of the step, as the
// retention may take it: the month is done again later.
var errDatedGone = errors.New("a row went meanwhile")

// moveDated writes the rows of moves in their new place, and leaves the old rows of
// those whose start changes for deleteDated. It notes the hours and the days the new
// places are in.
func moveDated(ctx context.Context, tx pgx.Tx, sc scope, moves []datedMove, opened map[int64]Row) error {
	t := vault.Schema[tQuantity]
	var userZone *string
	if sc.zone != nil {
		name := sc.zone.String()
		userZone = &name
	}
	var (
		ids               []int64
		olds, starts, end []time.Time
		zones             []*string
		sealed            [][]byte
		wd                window
	)
	for _, m := range moves {
		tz := userZone
		if m.row.Provider == "withings" {
			tz = m.row.Zone
		}
		to := m.row
		to.Start, to.End, to.Zone = m.start, m.end, tz
		sc.removed(to.Provider, to.removed())
		r := opened[m.row.ID]
		hash := m.row.Hash
		if sc.uv != nil && m.row.Clear {
			hash = sc.hash(hash)
			if err := convertRow(ctx, tx, sc, tQuantity, r, hash); err != nil {
				return err
			}
		}
		if m.row.Start.Equal(m.start) {
			tag, err := tx.Exec(ctx, datesRefile, sc.tenant, sc.user, m.start, m.row.ID, m.end, tz)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return errDatedGone
			}
			continue
		}
		var blob []byte
		if sc.uv != nil {
			// The start is part of what a sealed value is bound to.
			r["content_hash"], r["start_date"] = hash, m.start
			vals, err := sealedValues(t, r)
			if err != nil {
				return err
			}
			id, err := rowIdentity(t, func(c string) any { return r[c] })
			if err != nil {
				return err
			}
			if blob, err = sc.uv.SealRow(t, id, vals); err != nil {
				return fmt.Errorf("seal %s row: %w", tQuantity, err)
			}
		}
		ids, olds, starts, end = append(ids, m.row.ID), append(olds, m.row.Start), append(starts, m.start), append(end, m.end)
		zones, sealed = append(zones, tz), append(sealed, blob)
		wd.extend(m.row.Start)
	}
	if len(ids) == 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, datesInsert, sc.tenant, sc.user, ids, olds, starts, end, zones, sealed, wd.lo, wd.hi)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(ids)) {
		return errDatedGone
	}
	return nil
}

// deleteDated deletes rows, but not those of moves that stayed under their start, and
// notes the hours and the days all of them were in.
func deleteDated(ctx context.Context, tx pgx.Tx, sc scope, rows []datedRow, moves []datedMove) error {
	stayed := map[int64]bool{}
	for _, m := range moves {
		if m.row.Start.Equal(m.start) {
			stayed[m.row.ID] = true
		}
	}
	byStart := map[int64][]int64{}
	for _, r := range rows {
		sc.removed(r.Provider, r.removed())
		if !stayed[r.ID] {
			at := r.Start.UnixMicro()
			byStart[at] = append(byStart[at], r.ID)
		}
	}
	// One start at a time: it leads to the batches that hold it in a compressed chunk.
	for at, ids := range byStart {
		tag, err := tx.Exec(ctx, datesDelete, sc.tenant, sc.user, time.UnixMicro(at).UTC(), ids)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(len(ids)) {
			return errDatedGone
		}
	}
	return nil
}

// deref0 is the time t points to, or the zero time, before every other.
func deref0(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}
