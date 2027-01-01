// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
)

// View says whether a read merges overlapping sources.
type View string

// Views.
const (
	// ViewMerged, the default, leaves out a record that a better ranked
	// source covers (see package fusion), so nothing is counted twice.
	ViewMerged View = "merged"
	// ViewAll returns every stored record of every source.
	ViewAll View = "all"
)

// ParseView reads a view parameter; empty is ViewMerged.
func ParseView(v string) (View, error) {
	switch View(v) {
	case "", ViewMerged:
		return ViewMerged, nil
	case ViewAll:
		return ViewAll, nil
	}
	return "", &QueryError{Msg: "view must be merged or all"}
}

// customPlan, passed first among a query's arguments, has Postgres plan
// the statement for its parameters at every run. A merged read needs it:
// once a prepared statement turns generic, its window bounds are unknown to
// the planner, which then scans whole chunks for each lookup of a better
// ranked record instead of reading an index range (a page of 1,000 recent
// samples went from 0.2 s to 1.3 s).
const customPlan = pgx.QueryExecModeExec

// merged reports whether q reads the merged view.
func (q Query) merged() bool { return q.View != ViewAll }

// mergeParams bind the SQL parameters of a merged read on first use
// (Postgres refuses a parameter the statement does not use). Each is read
// through an uncorrelated scalar subquery, which Postgres evaluates once per
// statement rather than once per row.
type mergeParams struct {
	p       fusion.Policy
	metrics []string
	arg     func(any) string
	orders  map[string]string
	lists   map[string]string
	// since and until, when set, bound the start of the records the
	// statement ranks: at or after since, before until. The lookups of a
	// better ranked record then carry constant bounds, so TimescaleDB plans
	// only the chunks near the page instead of every chunk of the user.
	since, until time.Time
	bounds       map[string]string
}

// window bounds the records of the statement to start in [since, until);
// a zero time bounds nothing on that side.
func (mp *mergeParams) window(since, until time.Time) *mergeParams {
	mp.since, mp.until = since, until
	return mp
}

// reach is the largest tolerance and span of metric's rule, or of the rule
// of any metric of the statement when metric is "".
func (mp *mergeParams) reach(metric string) time.Duration {
	if metric != "" {
		r := fusion.RuleFor(metric)
		return r.Tolerance + r.MaxSpan
	}
	r := fusion.RuleFor("")
	most := r.Tolerance + r.MaxSpan
	for _, m := range mp.metrics {
		r := fusion.RuleFor(m)
		most = max(most, r.Tolerance+r.MaxSpan)
	}
	return most
}

// near is the condition that col, the start of a record that can match one
// starting in the window, lies within reach of the window: a match starts at
// most span + tolerance before the record, and, a record lasting at most
// span, at most span + tolerance after its start. A record that is hops
// matches away lies within as many reaches. cast types the bounds.
func (mp *mergeParams) near(col, metric, cast string, hops int) string {
	var out string
	reach := time.Duration(hops) * mp.reach(metric)
	if !mp.since.IsZero() {
		out += " AND " + col + " >= " + mp.at(mp.since.Add(-reach), cast)
	}
	if !mp.until.IsZero() {
		out += " AND " + col + " <= " + mp.at(mp.until.Add(reach), cast)
	}
	return out
}

// at binds t as a constant of type cast, once per value; a date is t's UTC
// day.
func (mp *mergeParams) at(t time.Time, cast string) string {
	var v any = t
	if cast == "date" {
		v = t.UTC().Format(time.DateOnly)
	}
	k := fmt.Sprint(v) + "::" + cast
	if ref, ok := mp.bounds[k]; ok {
		return ref
	}
	if mp.bounds == nil {
		mp.bounds = map[string]string{}
	}
	ref := mp.arg(v) + "::" + cast
	mp.bounds[k] = ref
	return ref
}

// order is the SQL text[] of metric's order of sources.
func (mp *mergeParams) order(metric string) string {
	o := mp.p.Order(metric)
	k := strings.Join(o, "\x00")
	if ref, ok := mp.orders[k]; ok {
		return ref
	}
	ref := "(SELECT " + mp.arg(o) + "::text[])"
	mp.orders[k] = ref
	return ref
}

// list is the SQL text[] of a set of metric names.
func (mp *mergeParams) list(metrics []string) string {
	k := strings.Join(metrics, "\x00")
	if ref, ok := mp.lists[k]; ok {
		return ref
	}
	// The cast makes ANY take the array, not the subquery's rows.
	ref := "(SELECT " + mp.arg(metrics) + "::text[])::text[]"
	mp.lists[k] = ref
	return ref
}

// policy returns the user's policy: q.Policy, or the stored one (loaded once
// under HoistLookups).
func policy(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (fusion.Policy, error) {
	if q.Policy != nil {
		return *q.Policy, nil
	}
	h := hoist(ctx, tenantID, userID)
	if h != nil {
		defer h.mu.Unlock()
		if h.policy != nil {
			return *h.policy, nil
		}
	}
	p, err := fusion.Load(ctx, db, tenantID, userID, nil)
	if err != nil {
		return fusion.Policy{}, fmt.Errorf("read: %w", err)
	}
	if h != nil {
		h.policy = &p
	}
	return p, nil
}

// bindMerge returns the parameters of p, bound through arg when used. A
// statement over records of several metrics resolves the order and the rule
// of each of metrics, of every known metric and of every key the user set;
// any other metric takes the '*' order and the strict rule.
func bindMerge(p fusion.Policy, metrics []string, arg func(any) string) *mergeParams {
	all := append(append(fusion.KnownMetrics(), p.Keys()...), metrics...)
	slices.Sort(all)
	return &mergeParams{p: p, metrics: slices.Compact(all), arg: arg, orders: map[string]string{}, lists: map[string]string{}}
}

// family describes a table of records the merged view ranks.
type family struct {
	// key is the metric of every record of the table, when it has one.
	key        string
	table      string
	start, end string
	// metric is the SQL metric key of a record of alias x.
	metric func(x string) string
	// same is the extra condition for b to be the same metric as a.
	same func(a, b string) string
	// stream is the SQL key of the stream of x inside its provider (a phone
	// and a watch behind one provider are two streams).
	stream func(x string) string
	// wear is 0 for a stream worn on the body, 1 otherwise: it breaks a tie
	// between two streams of one source.
	wear func(x string) string
	// holds, when set, is 0 for a record that has what the family is read
	// for, 1 for an empty one: it ranks before the order of sources, so an
	// empty record never covers a full one.
	holds func(x string) string
	// chain is how many records in a row the lookup follows to know whether
	// the better ranked record is listed itself: a record that is left out
	// covers nothing. 0 does not look. A family with a chain has a key.
	chain int
}

// sessionChain is the chain of sleep sessions and workouts. It falls short only
// when five sources or more follow one another, in one night or in workouts that
// run into each other, each matching the next and better ranked: the last one can
// then be left out although it is not covered.
const sessionChain = 3

var (
	quantityFamily = family{
		table: "ohs_data.quantity_samples", start: "start_date", end: "end_date",
		metric: func(x string) string { return x + ".quantity_type" },
		same:   func(a, b string) string { return b + ".quantity_type = " + a + ".quantity_type" },
		stream: func(x string) string {
			return sealedOr(x, "coalesce(nullif("+x+".source_bundle_id, ''), nullif("+x+".source_name, ''), nullif("+
				x+".device_id, ''), '')", sourceKeyText(x))
		},
		wear: func(x string) string {
			return sealedOr(x, wearRank(model.WornSQL(slugOf(x), x+".metadata->>'device_type'",
				x+".product_type", x+".device_model", x+".source_name")), storedWear(x))
		},
	}
	categoryFamily = family{
		table: "ohs_data.category_samples", start: "start_date", end: "end_date",
		metric: func(x string) string { return x + ".category_type" },
		same:   func(a, b string) string { return b + ".category_type = " + a + ".category_type" },
		// A sealed category sample has no clear stream key (the table has no
		// source_key column): the sealed records of one provider rank as one
		// stream, which never covers itself.
		stream: func(x string) string {
			return sealedOr(x, "coalesce(nullif("+x+".source_name, ''), nullif("+x+".device_id, ''), '')", "''")
		},
		wear: func(string) string { return "0" },
	}
	sleepFamily = family{
		key:   fusion.MetricSleep,
		table: "ohs_data.sleep_sessions", start: "bedtime_start", end: "bedtime_end",
		metric: func(string) string { return "'" + fusion.MetricSleep + "'" },
		same:   func(string, string) string { return "TRUE" },
		stream: parentStream,
		wear:   parentWear,
		holds:  holdsSleep,
		chain:  sessionChain,
	}
	workoutFamily = family{
		key:   fusion.MetricWorkouts,
		table: "ohs_data.workouts", start: "start_date", end: "end_date",
		metric: func(string) string { return "'" + fusion.MetricWorkouts + "'" },
		same:   func(string, string) string { return "TRUE" },
		stream: parentStream,
		wear:   parentWear,
		chain:  sessionChain,
	}
)

// parentStream is the stream of a sleep session or a workout. These tables
// have no source column: Apple Health keeps the app that wrote the record
// (the watch, the phone, a sleep app) in metadata. Without it every Apple
// Health night was one stream, which never covers itself, so a night that
// two apps recorded counted twice.
func parentStream(x string) string {
	return sealedOr(x, "coalesce(nullif("+x+".device_id, ''), nullif("+x+".metadata->>'sourceBundleId', ''), nullif("+
		x+".metadata->>'sourceName', ''), '')", sourceKeyText(x))
}

// parentWear puts the record of a worn device first among the streams of one
// source. For a time in bed that holds the stages of another source
// (stages_source_name, etl/sleep_plan.go), that source decides, by its key when
// it has no name: the phone's time in bed with the watch's stages is the watch's
// night. The device of the time in bed itself then says nothing.
func parentWear(x string) string {
	stages := "coalesce(nullif(" + x + ".metadata->>'stages_source_name', ''), nullif(" + x + ".metadata->>'stages_source', ''))"
	return sealedOr(x, wearRank(model.WornSQL(slugOf(x), "CASE WHEN "+stages+" IS NULL THEN "+x+".metadata->>'device_type' END",
		"coalesce("+stages+", "+x+".metadata->>'sourceName')")), storedWear(x))
}

// holdsSleep puts the sessions that hold sleep first: a phone's time in bed
// without a stage says nothing of the sleep, and must not hide the session
// that has it. A total without stages is sleep. A sealed row stored before
// the column has_sleep (migration 0068) does not say: it ranks as one that
// holds sleep, which is where it ranked before, until the ETL reads its night
// again.
func holdsSleep(x string) string {
	return sealedOr(x, "CASE WHEN greatest("+x+".total_sleep_seconds, "+x+".deep_sleep_seconds, "+x+".rem_sleep_seconds, "+
		x+".light_sleep_seconds) > 0 THEN 0 ELSE 1 END", "(CASE WHEN "+x+".has_sleep IS FALSE THEN 1 ELSE 0 END)")
}

// The source and device columns the merged view ranks streams by are sealed
// on a sealed row. The writer leaves two clear columns in their place
// (docs/specs/vault.md, "What stays in clear"): source_key, the keyed hash
// of the same stream string, and worn (model.Worn). A sealed row ranks by
// those, a row still clear by its own columns.
//
// source_key keeps streams apart exactly as the clear string does; what it
// changes is the order of two streams of one source that are both worn or
// both not, which was the order of their names and is now the order of their
// keyed hashes: stable, and the same in the paged reads, the export sweep
// and the statistics.

// sealedOr is clear for a row of alias x that is not sealed and sealed for
// one that is.
func sealedOr(x, clear, sealed string) string {
	return "(CASE WHEN " + x + ".sealed IS NULL THEN " + clear + " ELSE " + sealed + " END)"
}

// sourceKeyText is the stream key of a sealed row of alias x.
func sourceKeyText(x string) string {
	return "coalesce(encode(" + x + ".source_key, 'hex'), '')"
}

// wearRank is 0 where the condition worn holds, 1 otherwise.
func wearRank(worn string) string { return "(CASE WHEN " + worn + " THEN 0 ELSE 1 END)" }

// storedWear is the wear rank of a sealed row of alias x.
func storedWear(x string) string {
	return wearRank(model.StoredWornSQL(x+".provider", slugOf(x), x+".worn"))
}

// slugOf is the source of x, the provider when the record names none.
func slugOf(x string) string { return "coalesce(" + x + ".source_slug, " + x + ".provider)" }

// rank is the SQL rank of x's source in an order (lower is better); a
// source missing from it ranks after every listed one.
func rank(order, x string) string {
	return "coalesce(array_position(" + order + ", " + slugOf(x) + "), 1000000)"
}

// orderBy is the order of sources (text[]) of the SQL expression metric: a
// CASE over the metrics grouped by their order.
func (mp *mergeParams) orderBy(metric string) string {
	groups := map[string][]string{}
	var keys []string
	for _, m := range mp.metrics {
		k := strings.Join(mp.p.Order(m), "\x00")
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], m)
	}
	var b strings.Builder
	b.WriteString("(CASE")
	for _, k := range keys {
		ms := groups[k]
		b.WriteString(" WHEN " + metric + " = ANY(" + mp.list(ms) + ") THEN " + mp.order(ms[0]))
	}
	b.WriteString(" ELSE " + mp.order(fusion.All) + " END)")
	return b.String()
}

// ruleBy is the rule of the SQL expression metric: tolerance, max span and
// min share, each a CASE over the metrics grouped by rule.
func (mp *mergeParams) ruleBy(metric string) (tol, span, share string) {
	groups := map[fusion.Rule][]string{}
	var rules []fusion.Rule
	for _, m := range mp.metrics {
		r := fusion.RuleFor(m)
		if _, ok := groups[r]; !ok {
			rules = append(rules, r)
		}
		groups[r] = append(groups[r], m)
	}
	strict := fusion.RuleFor("")
	pick := func(lit func(fusion.Rule) string) string {
		var b strings.Builder
		b.WriteString("(CASE")
		for _, r := range rules {
			b.WriteString(" WHEN " + metric + " = ANY(" + mp.list(groups[r]) + ") THEN " + lit(r))
		}
		b.WriteString(" ELSE " + lit(strict) + " END)")
		return b.String()
	}
	return pick(func(r fusion.Rule) string { return seconds(r.Tolerance) }),
		pick(func(r fusion.Rule) string { return seconds(r.MaxSpan) }),
		pick(func(r fusion.Rule) string { return strconv.FormatFloat(r.MinShare, 'f', -1, 64) })
}

// seconds is d as an SQL interval literal.
func seconds(d time.Duration) string {
	return fmt.Sprintf("interval '%d seconds'", int64(d.Seconds()))
}

// covered is a SQL condition true when a better ranked source has a listed record
// that matches the record of alias a under its metric's rule. metric names
// the metric of every record of the statement when there is one (a list of
// one type, sleep, workouts): its rule and order are then inlined, which
// lets Postgres plan the lookup as one index range per record.
func (f family) covered(mp *mergeParams, a, metric string) string {
	if f.chain > 0 {
		return f.coveredInChain(mp, a)
	}
	b, p := a+"_cover", a+"_rule"
	var tol, span, share, order string
	if metric != "" {
		r := fusion.RuleFor(metric)
		tol, span = seconds(r.Tolerance), seconds(r.MaxSpan)
		share = strconv.FormatFloat(r.MinShare, 'f', -1, 64)
		order = mp.order(metric)
	} else {
		// Resolved once per record, in the subquery p below, rather than for
		// every record it is compared with.
		tol, span, share, order = p+".tol", p+".span", p+".share", p+".ord"
	}
	// b's stream ranks before a's: by source, then worn on the body first,
	// then by stream key, so every pair of streams is ordered and a stream
	// never covers itself.
	better := "(" + rank(order, b) + ", " + f.wear(b) + ", " + f.streamKey(b) + ") < (" +
		rank(order, a) + ", " + f.wear(a) + ", " + f.streamKey(a) + ")"
	aS, bS := a+"."+f.start, b+"."+f.start
	aE, bE := "coalesce("+a+"."+f.end+", "+aS+")", "coalesce("+b+"."+f.end+", "+bS+")"
	// A scalar subquery with LIMIT, not EXISTS: Postgres would turn NOT
	// EXISTS into an anti join, hashed on the metric, that compares every
	// pair of the user's records; this runs per record on the index range
	// and stops at the first match.
	sql := "coalesce((SELECT true FROM " + f.table + " " + b + " WHERE " +
		b + ".tenant_id = " + a + ".tenant_id AND " + b + ".user_id = " + a + ".user_id AND " + f.same(a, b) +
		// The two bounds on b's start are the index range.
		" AND " + bS + " >= " + aS + " - " + span + " - " + tol + " AND " + bS + " <= " + aE + " + " + tol +
		mp.near(bS, metric, "timestamptz", 1) +
		" AND " + matches(aS, aE, bS, bE, tol, share) +
		" AND " + better + " LIMIT 1), false)"
	if metric != "" {
		return sql
	}
	t, sp, sh := mp.ruleBy(f.metric(a))
	return "(SELECT " + sql + " FROM (SELECT " + mp.orderBy(f.metric(a)) + " AS ord, " + t + " AS tol, " +
		sp + " AS span, " + sh + " AS share) " + p + ")"
}

// streamKey orders the streams of one source and tells them apart.
func (f family) streamKey(x string) string { return x + ".provider || '|' || " + f.stream(x) }

// matches is the SQL condition that the intervals [aS, aE] and [bS, bE] match
// under a rule, b starting at most tol after a's end.
func matches(aS, aE, bS, bE, tol, share string) string {
	return bE + " >= " + aS + " - " + tol +
		// With no tolerance, two intervals that only touch (9:00-9:10 and
		// 9:10-9:20) do not match; two points at one time do.
		" AND NOT (" + tol + " = interval '0' AND " + aS + " < " + aE + " AND " + bS + " < " + bE +
		" AND (" + bS + " = " + aE + " OR " + bE + " = " + aS + "))" +
		" AND (" + share + " = 0 OR extract(epoch FROM least(" + aE + ", " + bE + ") - greatest(" + aS + ", " + bS + ")) >= " +
		share + " * least(extract(epoch FROM " + aE + " - " + aS + "), extract(epoch FROM " + bE + " - " + bS + ")))"
}

// coveredInChain is covered for a family whose records cover only while they
// are listed: a session that a watch hides does not hide a third one, whose
// hours the watch may not have. Whether b is listed depends on the records
// that match b, and so on f.chain times. All of them are read at once, in one
// index range, and compared in memory.
func (f family) coveredInChain(mp *mergeParams, a string) string {
	near, self := a+"_near", a+"_self"
	r := fusion.RuleFor(f.key)
	tol, share := seconds(r.Tolerance), strconv.FormatFloat(r.MinShare, 'f', -1, 64)
	reach := seconds(time.Duration(f.chain+1) * (r.Tolerance + r.MaxSpan))
	// The place of x: full records first, then by source, then worn on the
	// body first, then by stream key (see covered).
	fields := func(x string) string {
		at, holds := x+"."+f.start, "0"
		if f.holds != nil {
			holds = f.holds(x)
		}
		return at + " AS s, coalesce(" + x + "." + f.end + ", " + at + ") AS e, " + holds + " AS holds, " +
			rank(mp.order(f.key), x) + " AS src, " + f.wear(x) + " AS wear, " + f.streamKey(x) + " AS stream"
	}
	var hidden func(x string, hop int) string
	hidden = func(x string, hop int) string {
		b := a + "_c" + strconv.Itoa(hop)
		sql := "EXISTS (SELECT 1 FROM " + near + " " + b + " WHERE (" + b + ".holds, " + b + ".src, " + b + ".wear, " + b + ".stream) < (" +
			x + ".holds, " + x + ".src, " + x + ".wear, " + x + ".stream) AND " + b + ".s >= " + x + ".s - " + seconds(r.MaxSpan) + " - " + tol +
			" AND " + b + ".s <= " + x + ".e + " + tol + " AND " + matches(x+".s", x+".e", b+".s", b+".e", tol, share)
		if hop <= f.chain {
			sql += " AND NOT " + hidden(b, hop+1)
		}
		return sql + ")"
	}
	x := a + "_x"
	start := x + "." + f.start
	return "(WITH " + near + " AS MATERIALIZED (SELECT " + fields(x) + " FROM " + f.table + " " + x +
		" WHERE " + x + ".tenant_id = " + a + ".tenant_id AND " + x + ".user_id = " + a + ".user_id" +
		" AND " + start + " >= " + a + "." + f.start + " - " + reach +
		" AND " + start + " <= coalesce(" + a + "." + f.end + ", " + a + "." + f.start + ") + " + reach +
		mp.near(start, f.key, "timestamptz", f.chain+1) + ")" +
		" SELECT " + hidden(self, 1) + " FROM (SELECT " + fields(a) + ") " + self + ")"
}

// dailyFields maps each figure of a daily summary to the metric whose order
// ranks it, in the order of the summary's columns.
var dailyFields = []struct{ col, json, metric string }{
	{"readiness_score", "readiness_score", "readiness_score"},
	{"activity_score", "activity_score", "activity_score"},
	{"sleep_score", "sleep_score", "sleep_score"},
	{"recovery_score", "recovery_score", "recovery_score"},
	{"strain_score", "strain_score", "strain"},
	{"step_count", "step_count", "step_count"},
	{"active_kcal", "active_kcal", "active_energy_burned"},
	{"total_kcal", "total_kcal", "total_energy_burned"},
	{"distance_m", "distance_m", "distance_walking_running"},
	{"floors_climbed", "floors_climbed", "flights_climbed"},
	{"resting_hr", "resting_hr", "resting_heart_rate"},
	{"hrv_avg_ms", "hrv_avg_ms", "hrv_rmssd"},
}
