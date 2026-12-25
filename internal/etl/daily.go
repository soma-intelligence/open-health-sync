// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// Derived daily summaries.
//
// The read API serves daily summaries without TimescaleDB continuous
// aggregates, so the ETL writes them. A provider that ships its own daily
// summary keeps it, and gets a derived row beside it only for the resting heart
// rate or the HRV that summary lacks (dayfigures.go). For every other day an
// object touches, the day has these two figures too, and the records of each
// additive quantity type are merged per user, provider and LOCAL calendar day,
// source by source as /samples merges them (daymerge.go), and the totals are
// upserted as one derived row (latest wins), computed again from the stored
// samples so a later upload for the same day corrects them. The row says which
// sources are behind each total, in metadata.totals. Some providers send steps,
// energy and distance by the interval, under types of their own: a day without any
// record of the daily type takes the total of those (intradayOf).
//
// The local day comes from the sample's "timezone" metadata (an IANA name,
// the key connectors set), then from the user's time zone (end_users.timezone,
// set through the API or learnt from device uploads), then UTC. The zone a
// sample's day was attributed in is stored in its tz column, so a later change
// of the user's zone moves no stored sample to another day. Each record counts
// on its own local date, so on a day of travel the records of two zones add up,
// and a daylight saving transition gives a 23 or 25 hour day.

// MetadataTimezone is the metadata key connectors set to the IANA time zone a
// sample was recorded in.
const MetadataTimezone = "timezone"

// metaTotals is the metadata key of a derived day that holds the DayTotal of each
// quantity type.
const metaTotals = "totals"

// derivedKind is the identity of the derived activity row of a day.
const derivedKind = "derived_activity"

// additiveTypes are the quantity types a daily sum is meaningful for.
var additiveTypes = []string{
	model.QTStepCount,
	model.QTActiveEnergyBurned,
	model.QTBasalEnergyBurned,
	model.QTTotalEnergyBurned,
	model.QTDistanceWalkingRunning,
	"distance_cycling",
	model.QTFlightsClimbed,
}

// intradayOf names, for an additive type, the type a provider sends the same figure
// under by the interval. The two are never added: a day of a provider without any
// record of the first is the sum of the second (derivedTotals).
var intradayOf = map[string]string{
	model.QTStepCount:              model.QTStepCountIntraday,
	model.QTActiveEnergyBurned:     model.QTActiveEnergyIntraday,
	model.QTDistanceWalkingRunning: model.QTDistanceWalkRunIntday,
}

// intradayTypes are the types of intradayOf, dayTypes every type a daily total is
// made of.
var (
	intradayTypes = slices.Sorted(maps.Values(intradayOf))
	dayTypes      = slices.Concat(additiveTypes, intradayTypes)
)

// feedsDay reports whether the records of a type count in the total of a day.
func feedsDay(qt string) bool { return slices.Contains(dayTypes, qt) }

// zoneCache holds the zones loadZone has loaded, by name. LoadLocation reads
// and parses tzdata on every call and nearly every sample of a batch names the
// same zone. Only zones that load are kept, so the cache is bounded by the tz
// database, whatever names the metadata carries.
var zoneCache sync.Map // string -> *time.Location

// loadZone returns the IANA zone called name. "" and "Local" (the server's
// own zone) name no zone of the user's.
func loadZone(name string) (*time.Location, bool) {
	if name == "" || name == "Local" {
		return nil, false
	}
	if loc, ok := zoneCache.Load(name); ok {
		return loc.(*time.Location), true
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	zoneCache.Store(name, loc)
	return loc, true
}

// ownZone returns the zone a record's metadata names, when it names one that
// loads.
func ownZone(md map[string]any) (*time.Location, bool) {
	name, _ := md[MetadataTimezone].(string)
	return loadZone(name)
}

// sampleLocation returns the time zone named in metadata, or UTC. "Local" (the
// server's own zone) names no zone of the user's and reads as UTC too. It is
// the zone of a stored row, whose tz column already holds the zone its day
// was attributed in; a record being written goes through scope.location.
func sampleLocation(md map[string]any) *time.Location {
	if loc, ok := ownZone(md); ok {
		return loc
	}
	return time.UTC
}

// location is the zone a record's local day is attributed in: the zone its
// metadata names, else the user's zone (scope.zone), else UTC.
func (s scope) location(md map[string]any) *time.Location {
	if loc, ok := ownZone(md); ok {
		return loc
	}
	if s.zone != nil {
		return s.zone
	}
	return time.UTC
}

// tzColumn is the tz column of a written row: the zone its metadata names
// when that zone loads; else the zone a stored row already holds (a row keeps
// the zone its day was attributed in); else the user's zone; else what the
// metadata says, as before there was a user zone. It is the name of the zone
// scope.location attributes the record's day in, so a deletion that reads tz
// back finds the same day.
func (s scope) tzColumn(md, stored any) any {
	own := metaText(md, MetadataTimezone)
	if name, _ := own.(string); name != "" {
		if _, ok := loadZone(name); ok {
			return own
		}
	}
	if st := textOf(stored); st != "" {
		return st
	}
	if s.zone != nil {
		return s.zone.String()
	}
	return own
}

// localDate is the calendar day of t in the zone named by md, as midnight UTC.
func localDate(t time.Time, md map[string]any) time.Time {
	return dateOnly(t.In(sampleLocation(md)))
}

// dayKey is one (provider, local calendar day) a job touched.
type dayKey struct {
	provider string
	day      time.Time // calendar date as midnight UTC
}

// touchedDays collects the days the batch touches: the local days of every
// additive sample, from the one it starts on to the one of its last instant, the
// date of every sample of dayMeans, and the day of every provider summary, which
// leaves nothing to derive but the heart figures it lacks.
// The local day of a sample is its day in scope.location: its own zone, else the
// user's, else UTC. The first zone seen for a day goes with it, as a hint for the
// read of the day (derivedTotals).
func touchedDays(sc scope, acc *model.MapResult) map[dayKey]*time.Location {
	days := map[dayKey]*time.Location{}
	for _, s := range acc.QuantitySamples {
		if feedsDay(s.QuantityType) {
			addDaySpan(days, sc.providerOr(s.Provider), s.StartDate, s.EndDate, sc.location(s.Metadata), 0)
		}
		if dayMeans[s.QuantityType] != "" {
			loc := sc.location(s.Metadata)
			addDay(days, dayKey{provider: sc.providerOr(s.Provider),
				day: meanDate(s.StartDate, s.EndDate, metaDate(s.Metadata, model.MetadataSummaryDate), loc)}, loc)
		}
	}
	for _, d := range acc.DailySummaries {
		addDay(days, dayKey{provider: sc.providerOr(d.Provider), day: dateOnly(d.SummaryDate)}, sc.location(nil))
	}
	return days
}

// addDay adds k to days, with loc when it is new.
func addDay(days map[dayKey]*time.Location, k dayKey, loc *time.Location) {
	if _, ok := days[k]; !ok {
		days[k] = loc
	}
}

// removedSample is a quantity sample that is no longer stored as it was, with the
// clear columns its days depend on. SummaryDate is YYYY-MM-DD.
type removedSample struct {
	SummaryDate  *string
	QuantityType string
	StartDate    time.Time
	EndDate      *time.Time
	Timezone     *string
}

// addDays adds to days those of provider the sample may have counted in or changed.
func (r removedSample) addDays(days map[dayKey]*time.Location, provider string) {
	if feedsDay(r.QuantityType) {
		goneDays(days, provider, r.StartDate, r.EndDate, r.Timezone)
	}
	if dayMeans[r.QuantityType] == "" {
		return
	}
	var end time.Time
	if r.EndDate != nil {
		end = *r.EndDate
	}
	var named any
	if d := parseSummaryDays([]*string{r.SummaryDate}); len(d) > 0 {
		named = d[0]
	}
	loc := sampleLocation(zoneMetadata(r.Timezone))
	addDay(days, dayKey{provider: provider, day: meanDate(r.StartDate, end, named, loc)}, loc)
	if !isDayFigure(r.QuantityType, r.StartDate, end) {
		return
	}
	// The shorter records it took are free: each has a date in its own zone.
	from, until := figureReach(r.StartDate, end)
	last := dateOnly(until.Add(figureSpan + zoneAhead).UTC())
	for day := dateOnly(from.Add(-zoneBehind).UTC()); !day.After(last); day = day.AddDate(0, 0, 1) {
		addDay(days, dayKey{provider: provider, day: day}, loc)
	}
}

// goneDays adds to days those an additive sample that is no longer stored under
// this time or zone may have changed. Nothing says any more what it was next to,
// so the day before and the day after go with its own: a record that crosses
// midnight, or of another zone, can have been hidden by it.
func goneDays(days map[dayKey]*time.Location, provider string, start time.Time, end *time.Time, tz *string) {
	last := start
	if end != nil {
		last = *end
	}
	addDaySpan(days, provider, start, last, sampleLocation(zoneMetadata(tz)), 1)
}

// addDaySpan adds the local days a record hides others on, from its start to
// its last instant or dayMaxSpan later, and beside days more on each side.
func addDaySpan(days map[dayKey]*time.Location, provider string, start, end time.Time, loc *time.Location, beside int) {
	last := start
	if end.After(start) {
		last = end.Add(-time.Microsecond)
		if far := start.Add(dayMaxSpan); last.After(far) {
			last = far
		}
	}
	until := dateOnly(last.In(loc)).AddDate(0, 0, beside)
	for day := dateOnly(start.In(loc)).AddDate(0, 0, -beside); !day.After(until); day = day.AddDate(0, 0, 1) {
		addDay(days, dayKey{provider: provider, day: day}, loc)
	}
}

// derivedHash is the content hash of the derived row of one day (keyed with
// keys). It leaves the values out, so a recompute hits the same row and
// replaces it.
func derivedHash(sc scope, provider string, day time.Time) string {
	return sc.hash(derivedPlainHash(sc, provider, day))
}

// derivedPlainHash is derivedHash without keys, the hash of a derived row
// stored clear.
func derivedPlainHash(sc scope, provider string, day time.Time) string {
	return model.ComputeContentHash(map[string]string{
		"tenant_id":    sc.tenant.String(),
		"user_id":      sc.user.String(),
		"provider":     provider,
		"summary_date": day.Format("2006-01-02"),
		"kind":         derivedKind,
	})
}

// derivedOwn returns the summaries the provider sent for the days $3 to $6 (position,
// provider, day, content hash of the derived row): the daily_summaries rows of that
// provider and day under another content hash.
const derivedOwn = `SELECT d.i, s.content_hash, s.summary_date, s.sealed, s.resting_hr, s.hrv_avg_ms
	FROM unnest($3::int[], $4::text[], $5::date[], $6::text[]) AS d(i, provider, day, hash)
	JOIN ohs_data.daily_summaries s ON s.provider = d.provider AND s.summary_date = d.day AND s.content_hash <> d.hash
	WHERE s.tenant_id = $1 AND s.user_id = $2`

// ownFigures returns the days of keys that have a summary of the provider's own, with
// the columns of dayMeans it holds.
func ownFigures(ctx context.Context, tx TxLike, sc scope, keys []dayKey) (map[dayKey]map[string]bool, error) {
	n := len(keys)
	idx, providers, dates, hashes := make([]int32, n), make([]string, n), make([]time.Time, n), make([]string, n)
	for i, k := range keys {
		idx[i], providers[i], dates[i], hashes[i] = int32(i), k.provider, k.day, derivedHash(sc, k.provider, k.day)
	}
	out := map[dayKey]map[string]bool{}
	for r, err := range openRows(ctx, tx, sc.uv, tDaily, derivedOwn, []any{sc.tenant, sc.user, idx, providers, dates, hashes}) {
		if err != nil {
			return nil, err
		}
		i, _ := r.int("i")
		k := keys[i]
		if out[k] == nil {
			out[k] = map[string]bool{}
		}
		for _, column := range dayMeans {
			if _, ok := r.float(column); ok {
				out[k][column] = true
			}
		}
	}
	return out, nil
}

// derivedDrop deletes the derived rows of the days in $3 (content hash) and
// $4 (day).
const derivedDrop = `DELETE FROM ohs_data.daily_summaries s
	USING unnest($3::text[], $4::date[]) AS d(hash, day)
	WHERE s.tenant_id = $1 AND s.user_id = $2 AND s.content_hash = d.hash AND s.summary_date = d.day
	RETURNING s.summary_date`

// derivedLegacy picks the derived rows of the days in $3 (plain content hash)
// and $4 (day) that are still stored clear, for convertLegacy; $5 and $6
// bound the days.
const derivedLegacy = `r.summary_date BETWEEN $5 AND $6
	AND (r.content_hash, r.summary_date) IN (SELECT * FROM unnest($3::text[], $4::date[]))`

// derivedUpsertTail is the conflict clause of the derived rows written clear:
// the row of a day is replaced when any figure or its metadata changed.
// derivedUpsertTailSealed is the one of the rows written sealed: every figure
// and the metadata are in the sealed value, so the row is replaced when its
// content MAC differs.
var (
	derivedUpsertTail = `
	ON CONFLICT (tenant_id, user_id, content_hash, summary_date) DO UPDATE SET ` + derivedSet() + `
	WHERE (` + derivedCols("daily_summaries.") + `) IS DISTINCT FROM (` + derivedCols("EXCLUDED.") + `)`
	derivedUpsertTailSealed = `
	ON CONFLICT (tenant_id, user_id, content_hash, summary_date) DO UPDATE SET ` +
		strings.Join(dailyShape.sealedSet("EXCLUDED", nil), ", ") + `
	WHERE ` + dailyShape.sealedDistinct("daily_summaries", "EXCLUDED", nil)
)

// derivedBatch bounds the rows of one derived upsert, far under the 65535
// parameter ceiling.
const derivedBatch = 500

func derivedSet() string {
	set := make([]string, 0, len(dailyFigures)+1)
	for _, f := range append(append([]string{}, dailyFigures...), "metadata", "derived") {
		set = append(set, f+" = EXCLUDED."+f)
	}
	return strings.Join(set, ", ")
}

func derivedCols(prefix string) string {
	cols := make([]string, 0, len(dailyFigures)+1)
	for _, f := range append(append([]string{}, dailyFigures...), "metadata") {
		cols = append(cols, prefix+f)
	}
	return strings.Join(cols, ", ")
}

// sortedDays returns the keys of days by provider, then day.
func sortedDays(days map[dayKey]*time.Location) []dayKey {
	keys := make([]dayKey, 0, len(days))
	for k := range days {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].provider != keys[j].provider {
			return keys[i].provider < keys[j].provider
		}
		return keys[i].day.Before(keys[j].day)
	})
	return keys
}

// deriveDailySummaries recomputes the derived row of every touched day from
// the stored samples, inside the job's transaction (so it sees what the job
// just wrote). A day with a provider summary of its own gets a derived row for the
// heart figures that summary lacks, and nothing else. A day with nothing to derive
// loses the row written earlier (every sample deleted, or a summary that came
// since). A day beside them, whose records those of a touched day hide or take, follows
// (dayTotals.near).
//
// The work is done per set of days, not per day: one lookup of the days that
// have a provider summary, one read of the samples and one of the heart records per
// derivedReadDays days, one delete and one upsert per derivedBatch rows. The samples
// may be sealed, so Go merges them (derivedTotals, derivedFigures); with keys the
// rows are written sealed.
//
// The order of sources is read here, once the daily locks are held: a job that
// read an order before it was changed holds them before the change commits, so the
// background pass the change asks for waits for it, before it looks for the days
// there are (lockDays). A configured scorer
// (fusion.Scorer) is not asked: nothing in this repository implements one.
func deriveDailySummaries(ctx context.Context, tx TxLike, sc scope, days map[dayKey]*time.Location) (written, skipped int, err error) {
	days = sc.keptDays(days)
	if len(days) == 0 {
		return 0, 0, nil
	}

	// Serialize derivations of one (tenant, user, provider): a concurrent job
	// writing samples for the same day either commits before this read (and is
	// seen) or reads after this commit (and sees these rows). Without it two
	// jobs each merge without the other's rows and the last upsert loses data.
	// Keys are sorted, so locks are taken in a stable order. The lock of the user,
	// shared here, is the one the background pass takes alone.
	locked := map[string]bool{}
	for _, k := range sortedDays(days) {
		if locked[k.provider] {
			continue
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0)), pg_advisory_xact_lock(hashtextextended($2, 0))`,
			dailyLock(sc), dailyLock(sc)+"|"+k.provider); err != nil {
			return 0, 0, fmt.Errorf("lock daily derivation: %w", err)
		}
		locked[k.provider] = true
	}
	orders, err := fusion.LoadPriorities(ctx, tx, sc.tenant, sc.user)
	if err != nil {
		return 0, 0, err
	}
	pol := fusion.NewPolicy(orders, nil)
	written, skipped, near, err := deriveDays(ctx, tx, sc, days, pol)
	near = sc.keptDays(near)
	if err != nil || len(near) == 0 {
		return written, skipped, err
	}
	// Their records did not change, so they change no other day.
	n, k, _, err := deriveDays(ctx, tx, sc, near, pol)
	return written + n, skipped + k, err
}

// dailyLock is the advisory lock of the derived days of a user.
func dailyLock(sc scope) string { return "ohs_daily|" + sc.tenant.String() + "|" + sc.user.String() }

// lockDays waits for every derivation of the user under way, and keeps new ones
// waiting until the transaction ends. A transaction that takes it takes no lock
// of the writer before it, which could be waiting for this one.
func lockDays(ctx context.Context, tx TxLike, sc scope) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, dailyLock(sc)); err != nil {
		return fmt.Errorf("lock daily derivations: %w", err)
	}
	return nil
}

// keptDays is days without those that can count or be hidden by a sample from
// before s.kept: they start up to zoneAhead before midnight UTC, and what hides
// their records up to dayMaxSpan earlier.
func (s scope) keptDays(days map[dayKey]*time.Location) map[dayKey]*time.Location {
	if s.kept.IsZero() {
		return days
	}
	out := map[dayKey]*time.Location{}
	for k, loc := range days {
		if s.keepsDay(k.day) {
			out[k] = loc
		}
	}
	return out
}

// keepsDay reports whether day is one keptDays keeps.
func (s scope) keepsDay(day time.Time) bool {
	return s.kept.IsZero() || !day.Add(-zoneAhead-dayMaxSpan).Before(s.kept)
}

// rewrite runs a statement that returns the day of every derived row it wrote or
// dropped, notes them (scope.derived) and returns how many there are.
func (s scope) rewrite(ctx context.Context, tx TxLike, sql string, args ...any) (int, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	days, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return 0, err
	}
	if s.derived != nil {
		for _, day := range days {
			s.derived.extend(day)
		}
	}
	return len(days), nil
}

// deriveDays is deriveDailySummaries for days, under the locks it took and the
// order of sources pol. It returns the days beside them to derive too.
func deriveDays(ctx context.Context, tx TxLike, sc scope, days map[dayKey]*time.Location, pol fusion.Policy) (written, skipped int, near map[dayKey]*time.Location, err error) {
	keys := sortedDays(days)
	dates := make([]time.Time, len(keys))
	hashes := make([]string, len(keys))
	plain := make([]string, len(keys))
	var span window
	for i, k := range keys {
		plain[i] = derivedPlainHash(sc, k.provider, k.day)
		dates[i], hashes[i] = k.day, sc.hash(plain[i])
		span.extend(k.day)
	}
	// The derived rows stored clear are converted first, in one pass, or the
	// lookup below would take them for provider summaries.
	if err := convertLegacy(ctx, tx, sc, tDaily, derivedLegacy, plain, dates, span.lo, span.hi); err != nil {
		return 0, 0, nil, err
	}
	own, err := ownFigures(ctx, tx, sc, keys)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("look up provider summary: %w", err)
	}

	ownDays := map[dayKey]bool{}
	for k := range own {
		ownDays[k] = true
	}
	totals, err := derivedTotals(ctx, tx, sc, days, ownDays, pol)
	if err != nil {
		return 0, 0, nil, err
	}
	figures, err := derivedFigures(ctx, tx, sc, days, own, totals.near, pol)
	if err != nil {
		return 0, 0, nil, err
	}
	if err := dropRefused(ctx, tx, sc, totals, figures); err != nil {
		return 0, 0, nil, err
	}

	// A day with neither a total nor a heart figure loses its derived row; every
	// other day gets one.
	var dropHashes []string
	var dropDays []time.Time
	rows := make([][]any, 0, len(totals.of))
	for i, k := range keys {
		if len(totals.of[k])+len(figures[k]) == 0 {
			dropHashes, dropDays = append(dropHashes, hashes[i]), append(dropDays, k.day)
			continue
		}
		loc := totals.zone[k]
		if loc == nil {
			loc = zoneOfFigures(figures[k])
		}
		row, err := dailyShape.finish(sc, derivedRow(sc, k, loc, hashes[i], totals.of[k], figures[k]))
		if err != nil {
			return 0, 0, nil, err
		}
		rows = append(rows, row)
	}
	if len(dropHashes) > 0 {
		if _, err := sc.rewrite(ctx, tx, derivedDrop, sc.tenant, sc.user, dropHashes, dropDays); err != nil {
			return 0, 0, nil, fmt.Errorf("drop derived summary: %w", err)
		}
	}
	columns := dailyShape.columns(sc)
	head, tail := insertHead(tDaily, columns), derivedUpsertTail
	if sc.uv != nil {
		tail = derivedUpsertTailSealed
	}
	for i := 0; i < len(rows); i += derivedBatch {
		batch := rows[i:min(i+derivedBatch, len(rows))]
		args := make([]any, 0, len(batch)*len(columns))
		phs := make([]string, 0, len(batch))
		for j, r := range batch {
			phs = append(phs, placeholders(j*len(columns)+1, len(columns)))
			args = append(args, r...)
		}
		n, err := sc.rewrite(ctx, tx, head+strings.Join(phs, ", ")+tail+` RETURNING summary_date`, args...)
		if err != nil {
			return written, skipped, nil, fmt.Errorf("upsert derived summary: %w", err)
		}
		written, skipped = written+n, skipped+len(batch)-n
	}
	return written, skipped, totals.near, nil
}

// derivedRow builds the daily_summaries row of one derived day, in
// dailyColumns order, with loc the zone of its first record. Figures without
// samples stay NULL.
func derivedRow(sc scope, k dayKey, loc *time.Location, hash string, totals map[string]DayTotal, figures map[string]DayFigure) []any {
	f := func(qt string) *float64 {
		if t, ok := totals[qt]; ok {
			return &t.Value
		}
		return nil
	}
	i := func(qt string) *int {
		if t, ok := totals[qt]; ok {
			n := int(math.Round(t.Value))
			return &n
		}
		return nil
	}
	active, basal := f(model.QTActiveEnergyBurned), f(model.QTBasalEnergyBurned)
	// A source's own total wins; otherwise basal plus active energy, when
	// the basal part is known.
	total := f(model.QTTotalEnergyBurned)
	if total == nil && basal != nil {
		t := *basal
		if active != nil {
			t += *active
		}
		total = &t
	}
	mean := func(column string) *float64 {
		if f, ok := figures[column]; ok {
			return &f.value
		}
		return nil
	}
	md := map[string]any{"derived": true, MetadataTimezone: loc.String()}
	if len(totals) > 0 {
		md[metaTotals] = totals
	}
	if len(figures) > 0 {
		md[metaFigures] = figures
	}
	if v := f(model.QTBasalEnergyBurned); v != nil {
		md["basal_kcal"] = *v
	}
	if v := f("distance_cycling"); v != nil {
		md["distance_cycling_m"] = *v
	}
	return []any{
		sc.tenant, sc.user, k.provider, sourceSlugOrProvider("", k.provider), k.day,
		nil, nil, nil, nil, nil, // readiness, activity, sleep, recovery, strain
		i(model.QTStepCount), active, total, f(model.QTDistanceWalkingRunning), i(model.QTFlightsClimbed),
		mean("resting_hr"), mean("hrv_avg_ms"),
		hash, md,
		nil, // captured_at: a derived row comes from no one object
	}
}
