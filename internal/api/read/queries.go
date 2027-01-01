// SPDX-License-Identifier: AGPL-3.0-only

// Package read is the query layer behind every read endpoint: the REST API and
// the MCP server both call it, so tenant isolation lives in one place. Every
// function takes the caller's tenant and user, returns ErrNotFound when the
// user (or the parent workout or sleep session) does not belong to that
// tenant or is being deleted, and filters every row on both ids.
//
// Lists are ordered by (time, id), ascending unless Query.Order is
// OrderDesc, and paged by an opaque cursor: base64url of the last row's time
// and id, which a newest first read follows backward. Time windows are half
// open, [Start, End), and a zero bound is open.
package read

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/vault/series"
)

// Page limits.
const (
	DefaultLimit = 100
	MaxLimit     = 1000
)

var (
	// ErrNotFound means the user, or the parent record, is not the tenant's.
	ErrNotFound = errors.New("read: not found")
	// ErrInvalidCursor means the cursor could not be decoded.
	ErrInvalidCursor = errors.New("read: invalid cursor")
)

// QueryError is a caller mistake in a query (the API answers 400 with Msg).
type QueryError struct{ Msg string }

func (e *QueryError) Error() string { return e.Msg }

// Querier is what the queries run on (a *pgxpool.Pool or a pgx.Tx).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Page is one page of records. NextCursor is empty on the last page.
type Page[T any] struct {
	Records    []T
	NextCursor string
}

// Query filters and pages a list.
type Query struct {
	// Type is the canonical type (quantity type, category type or workout
	// activity type). Required for Samples, optional elsewhere.
	Type string
	// Start and End bound the record time, [Start, End). Zero is open.
	Start, End time.Time
	Cursor     string
	// Limit is the page size: 0 means DefaultLimit, at most MaxLimit.
	Limit int
	// View is ViewMerged (the default, also when empty) or ViewAll. It
	// applies to samples, category samples, sleep, workouts, daily summaries
	// and observations.
	View View
	// Policy ranks the user's sources in the merged view; nil reads the
	// user's stored orders over the built-in defaults.
	Policy *fusion.Policy
	// Order is OrderAsc (the default, also when empty) or OrderDesc. A list
	// served oldest first only refuses OrderDesc.
	Order Order
}

type normalized struct {
	Query
	afterT  time.Time
	afterID int64
	paged   bool
}

func (q Query) normalize(typeRequired bool) (normalized, error) {
	n := normalized{Query: q}
	if typeRequired && strings.TrimSpace(q.Type) == "" {
		return n, &QueryError{Msg: "the type parameter is required"}
	}
	if !q.Start.IsZero() && !q.End.IsZero() && q.Start.After(q.End) {
		return n, &QueryError{Msg: "start must not be after end"}
	}
	switch {
	case q.Limit == 0:
		n.Limit = DefaultLimit
	case q.Limit < 0 || q.Limit > MaxLimit:
		return n, &QueryError{Msg: fmt.Sprintf("limit must be between 1 and %d", MaxLimit)}
	}
	if _, err := ParseView(string(q.View)); err != nil {
		return n, err
	}
	var err error
	if n.Order, err = ParseOrder(string(q.Order)); err != nil {
		return n, err
	}
	if q.Cursor != "" {
		t, id, err := DecodeCursor(q.Cursor)
		if err != nil {
			return n, err
		}
		n.afterT, n.afterID, n.paged = t, id, true
	}
	return n, nil
}

// EncodeCursor returns the cursor after a row at t with id.
func EncodeCursor(t time.Time, id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(t.UTC().Format(time.RFC3339Nano) + "|" + strconv.FormatInt(id, 10)))
}

// DecodeCursor reverses EncodeCursor.
func DecodeCursor(c string) (time.Time, int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, 0, ErrInvalidCursor
	}
	ts, idStr, ok := strings.Cut(string(raw), "|")
	if !ok {
		return time.Time{}, 0, ErrInvalidCursor
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, 0, ErrInvalidCursor
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return time.Time{}, 0, ErrInvalidCursor
	}
	return t, id, nil
}

// knownQuantityType refuses a type that is not in the quantity type catalog,
// so a typo is a 400 rather than an empty page. A type outside the catalog
// that this user does have samples of (a connector may emit a metric the
// catalog does not declare yet) is still served.
func knownQuantityType(ctx context.Context, db Querier, tenantID, userID uuid.UUID, qt string) error {
	h := hoist(ctx, tenantID, userID)
	if h != nil {
		defer h.mu.Unlock()
		if h.types[qt] {
			return nil
		}
	}
	var ok bool
	if err := db.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM ohs_data.quantity_codes WHERE canonical_code = $3)
			OR EXISTS (SELECT 1 FROM ohs_data.quantity_samples
				WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = $3)`,
		tenantID, userID, qt).Scan(&ok); err != nil {
		return fmt.Errorf("read: quantity type: %w", err)
	}
	if !ok {
		return &QueryError{Msg: fmt.Sprintf("unknown type %q: not a quantity type of the catalog (snake_case names such as heart_rate or step_count; listed in docs/data-model.md and by the MCP tool list_quantity_types)", qt)}
	}
	if h != nil {
		h.types[qt] = true
	}
	return nil
}

// userExists reports whether user is an active user of tenant. A user being
// deleted reads as absent. Under HoistLookups the answer is asked once.
func userExists(ctx context.Context, db Querier, tenantID, userID uuid.UUID) error {
	h := hoist(ctx, tenantID, userID)
	if h == nil {
		return userActive(ctx, db, tenantID, userID)
	}
	defer h.mu.Unlock()
	if h.user {
		return nil
	}
	if err := userActive(ctx, db, tenantID, userID); err != nil {
		return err
	}
	h.user = true
	return nil
}

func userActive(ctx context.Context, db Querier, tenantID, userID uuid.UUID) error {
	var ok bool
	if err := db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2 AND status = 'active')`,
		tenantID, userID).Scan(&ok); err != nil {
		return fmt.Errorf("read: user: %w", err)
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// list is one paged query over table. timeCol orders and bounds it; it is a
// date column when date is true (bounds and cursor compare as dates).
type list struct {
	table, cols, timeCol, typeCol string
	date                          bool
	// parentCol, parentID add "AND parentCol = parentID" when parentCol is set.
	parentCol string
	parentID  int64
	// typeWhere replaces "typeCol = q.Type" when set: the condition a filter on the type name adds, binding
	// parameters through arg.
	typeWhere func(arg func(any) string, name string) string
	// where adds conditions over the row (alias r), binding parameters
	// through arg, for a read of q. Set, it is the merged view's, and an
	// open-ended read goes through windows (see windowed).
	where func(arg func(any) string, q normalized) []string
}

// typeCondition is the condition of a filter on the type name.
func (l list) typeCondition(arg func(any) string, name string) string {
	if l.typeWhere != nil {
		return l.typeWhere(arg, name)
	}
	return l.typeCol + " = " + arg(name)
}

func run[T any](ctx context.Context, db Querier, tenantID, userID uuid.UUID, l list, q normalized,
	scan func(pgx.Rows) (T, time.Time, int64, error)) (Page[T], error) {
	// The open side is the one the list reads toward: the end oldest first,
	// the start newest first.
	open := q.End.IsZero()
	if q.desc() {
		open = q.Start.IsZero()
	}
	if l.where == nil || !open || l.date {
		return runOnce(ctx, db, tenantID, userID, l, q, scan)
	}
	sets := func() ([]timed, []any) {
		where, args := "tenant_id = $1 AND user_id = $2", []any{tenantID, userID}
		if l.typeCol != "" && q.Type != "" {
			where += " AND " + l.typeCondition(func(v any) string {
				args = append(args, v)
				return "$" + strconv.Itoa(len(args))
			}, q.Type)
		}
		return []timed{{l.table + " WHERE " + where, l.timeCol}}, args
	}
	since, until := q.span()
	if q.desc() {
		last := func(before time.Time) (time.Time, error) {
			s, args := sets()
			return lastBefore(ctx, db, s, args, before)
		}
		return windowedDesc(until, last, func(start, end time.Time) (Page[T], error) {
			wq := q
			wq.Start, wq.End = start, end
			return runOnce(ctx, db, tenantID, userID, l, wq, scan)
		})
	}
	first := func(from time.Time) (time.Time, error) {
		s, args := sets()
		return firstFrom(ctx, db, s, args, from)
	}
	return windowed(since, first, func(end time.Time) (Page[T], error) {
		wq := q
		wq.End = end
		return runOnce(ctx, db, tenantID, userID, l, wq, scan)
	})
}

// mergedWindows are the spans an open-ended read of the merged view tries
// before reading without an end: a read with an end bounds the lookups of a
// better ranked record on both sides, so TimescaleDB plans the chunks of
// the window only instead of every chunk after the page's start (seconds
// per page on a year of data).
var mergedWindows = []time.Duration{2 * 24 * time.Hour, 16 * 24 * time.Hour, 128 * 24 * time.Hour}

// windowed reads a page that starts at since and has no end through
// mergedWindows: read(end) is the page up to end. A window that fills the
// page gives it (its records are the first ones whatever comes after the
// window), as does one after which no record starts. first(t) is the start
// of the earliest record at or after t (zero when none), the start of the
// first window when since is zero.
func windowed[T any](since time.Time, first func(time.Time) (time.Time, error), read func(end time.Time) (Page[T], error)) (Page[T], error) {
	if since.IsZero() {
		t, err := first(time.Time{})
		if err != nil || t.IsZero() {
			if err != nil {
				return Page[T]{}, err
			}
			return read(time.Time{})
		}
		since = t
	}
	for _, w := range mergedWindows {
		end := since.Add(w)
		pg, err := read(end)
		if err != nil || pg.NextCursor != "" {
			return pg, err
		}
		next, err := first(end)
		if err != nil {
			return Page[T]{}, err
		}
		if next.IsZero() {
			return pg, nil
		}
	}
	return read(time.Time{})
}

// timed is a set of rows ("table WHERE conditions") and the SQL time of a
// row.
type timed struct{ rows, time string }

// firstFrom is the earliest time of the rows of sets (args bound as $1...)
// at or after from, or the zero time.
func firstFrom(ctx context.Context, db Querier, sets []timed, args []any, from time.Time) (time.Time, error) {
	parts := make([]string, len(sets))
	n := len(args)
	if !from.IsZero() {
		args = append(args, from)
	}
	for i, s := range sets {
		q := "SELECT " + s.time + " AS t FROM " + s.rows
		if !from.IsZero() {
			q += fmt.Sprintf(" AND %s >= $%d::timestamptz", s.time, n+1)
		}
		parts[i] = "(" + q + " ORDER BY 1 LIMIT 1)"
	}
	var t *time.Time
	if err := db.QueryRow(ctx, "SELECT min(t) FROM ("+strings.Join(parts, " UNION ALL ")+") f", args...).Scan(&t); err != nil {
		return time.Time{}, fmt.Errorf("read: first record: %w", err)
	}
	if t == nil {
		return time.Time{}, nil
	}
	return *t, nil
}

func runOnce[T any](ctx context.Context, db Querier, tenantID, userID uuid.UUID, l list, q normalized,
	scan func(pgx.Rows) (T, time.Time, int64, error)) (Page[T], error) {
	args := []any{tenantID, userID}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	bound := func(t time.Time) string {
		if l.date {
			return arg(t.UTC().Format(time.DateOnly)) + "::date"
		}
		return arg(t)
	}
	where := []string{"tenant_id = $1", "user_id = $2"}
	if l.parentCol != "" {
		where = append(where, l.parentCol+" = "+arg(l.parentID))
	}
	if l.typeCol != "" && q.Type != "" {
		where = append(where, l.typeCondition(arg, q.Type))
	}
	if l.where != nil {
		where = append(where, l.where(arg, q)...)
	}
	if !q.Start.IsZero() {
		where = append(where, l.timeCol+" >= "+bound(q.Start))
	}
	if !q.End.IsZero() {
		where = append(where, l.timeCol+" < "+bound(q.End))
	}
	if q.paged {
		// The scalar bound lets TimescaleDB exclude the chunks the cursor has
		// passed (before it, or after it newest first); the row comparison
		// breaks ties on time by id.
		after := bound(q.afterT)
		if q.desc() {
			where = append(where, l.timeCol+" <= "+after,
				"("+l.timeCol+", id) < ("+after+", "+arg(q.afterID)+")")
		} else {
			where = append(where, l.timeCol+" >= "+after,
				"("+l.timeCol+", id) > ("+after+", "+arg(q.afterID)+")")
		}
	}
	dir := ""
	if q.desc() {
		dir = " DESC"
	}
	sql := "SELECT " + l.cols + " FROM " + l.table + " r WHERE " + strings.Join(where, " AND ") +
		" ORDER BY " + l.timeCol + dir + ", id" + dir + " LIMIT " + arg(q.Limit+1)

	if l.where != nil {
		args = append([]any{customPlan}, args...)
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return Page[T]{}, fmt.Errorf("read: %s: %w", l.table, err)
	}
	defer rows.Close()
	out := Page[T]{Records: []T{}}
	var lastT time.Time
	var lastID int64
	for rows.Next() {
		if len(out.Records) == q.Limit {
			out.NextCursor = EncodeCursor(lastT, lastID)
			break
		}
		rec, t, id, err := scan(rows)
		if err != nil {
			return Page[T]{}, fmt.Errorf("read: %s: scan: %w", l.table, err)
		}
		out.Records = append(out.Records, rec)
		lastT, lastID = t, id
	}
	if err := rows.Err(); err != nil {
		return Page[T]{}, fmt.Errorf("read: %s: %w", l.table, err)
	}
	return out, nil
}

// mergeWhere sets l.where to leave out the records of f a better ranked
// source covers, when q reads the merged view.
func mergeWhere(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q normalized, l *list, f family) error {
	if !q.merged() {
		return nil
	}
	p, err := policy(ctx, db, tenantID, userID, q.Query)
	if err != nil {
		return err
	}
	metric := f.key
	if metric == "" {
		metric = q.Type // "" for category samples of every type
	}
	l.where = func(arg func(any) string, q normalized) []string {
		return []string{"NOT " + f.covered(bindMerge(p, nil, arg).window(q.span()), "r", metric)}
	}
	return nil
}

func utc(t *time.Time) {
	if t != nil {
		*t = t.UTC()
	}
}

// Provenance is carried by every record.
type Provenance struct {
	Provider   string    `json:"provider"`
	Source     *string   `json:"source"` // the vendor that produced the record
	Device     *string   `json:"device"`
	IngestedAt time.Time `json:"ingested_at"`
}

// Sample is one quantity sample.
type Sample struct {
	ID              int64           `json:"id"`
	Type            string          `json:"type"`
	Value           float64         `json:"value"`
	Unit            *string         `json:"unit"`
	StartDate       time.Time       `json:"start_date"`
	EndDate         *time.Time      `json:"end_date"`
	SourceName      *string         `json:"source_name"`
	SourceBundleID  *string         `json:"source_bundle_id"`
	DeviceModel     *string         `json:"device_model"`
	ProductType     *string         `json:"product_type"`
	ExternalID      *string         `json:"external_id"`
	IsPrimarySource *bool           `json:"is_primary_source"`
	WasUserEntered  *bool           `json:"was_user_entered"`
	Metadata        json.RawMessage `json:"metadata"`
	Provenance
}

// Samples lists quantity samples of one type (q.Type is required).
func Samples(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[Sample], error) {
	return samples(ctx, db, tenantID, userID, q, true)
}

// AllSamples lists quantity samples of every type, or of one when q.Type is
// set, by start date then id (the exports read it).
func AllSamples(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[Sample], error) {
	return samples(ctx, db, tenantID, userID, q, false)
}

func samples(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query, typeRequired bool) (Page[Sample], error) {
	n, err := q.normalize(typeRequired)
	if err != nil {
		return Page[Sample]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[Sample]{}, err
	}
	if n.Type != "" {
		if err := knownQuantityType(ctx, db, tenantID, userID, n.Type); err != nil {
			return Page[Sample]{}, err
		}
	}
	if n.merged() {
		return mergedSamples(ctx, db, tenantID, userID, n)
	}
	l := list{table: "ohs_data.quantity_samples", timeCol: "start_date", typeCol: "quantity_type", cols: sampleSel.List("")}
	keys := keysFor(ctx, tenantID, userID)
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (Sample, time.Time, int64, error) {
		var s Sample
		err := sampleSel.Scan(ctx, keys, r, s.dest())
		s.utc()
		return s, s.StartDate, s.ID, err
	})
}

// sampleCols are the columns of a Sample, in the order of Sample.dest.
const sampleCols = `id, quantity_type, value, unit, start_date, end_date, source_name, source_bundle_id,
	device_model, product_type, external_id, is_primary_source, was_user_entered, metadata,
	provider, source_slug, device_id, ingested_at`

func (s *Sample) dest() []any {
	return []any{&s.ID, &s.Type, &s.Value, &s.Unit, &s.StartDate, &s.EndDate, &s.SourceName, &s.SourceBundleID,
		&s.DeviceModel, &s.ProductType, &s.ExternalID, &s.IsPrimarySource, &s.WasUserEntered, &s.Metadata,
		&s.Provider, &s.Source, &s.Device, &s.IngestedAt}
}

func (s *Sample) utc() {
	utc(&s.StartDate)
	utc(s.EndDate)
	utc(&s.IngestedAt)
}

// CategorySample is one categorical event.
type CategorySample struct {
	ID         int64           `json:"id"`
	Type       string          `json:"type"`
	ValueInt   *int            `json:"value_int"`
	ValueLabel *string         `json:"value_label"`
	StartDate  time.Time       `json:"start_date"`
	EndDate    *time.Time      `json:"end_date"`
	SourceName *string         `json:"source_name"`
	ExternalID *string         `json:"external_id"`
	Metadata   json.RawMessage `json:"metadata"`
	Provenance
}

// CategorySamples lists category samples, of one type when q.Type is set.
func CategorySamples(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[CategorySample], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[CategorySample]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[CategorySample]{}, err
	}
	l := list{table: "ohs_data.category_samples", timeCol: "start_date", typeCol: "category_type", cols: categorySel.List("")}
	if err := mergeWhere(ctx, db, tenantID, userID, n, &l, categoryFamily); err != nil {
		return Page[CategorySample]{}, err
	}
	keys := keysFor(ctx, tenantID, userID)
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (CategorySample, time.Time, int64, error) {
		var s CategorySample
		err := categorySel.Scan(ctx, keys, r, []any{&s.ID, &s.Type, &s.ValueInt, &s.ValueLabel, &s.StartDate, &s.EndDate,
			&s.SourceName, &s.ExternalID, &s.Metadata, &s.Provider, &s.Source, &s.Device, &s.IngestedAt})
		s.relabel()
		utc(&s.StartDate)
		utc(s.EndDate)
		utc(&s.IngestedAt)
		return s, s.StartDate, s.ID, err
	})
}

// relabel reads the label of a stand hour from its value: rows stored before the labels were right say
// the opposite.
func (s *CategorySample) relabel() {
	if s.Type != "apple_stand_hour" || s.ValueInt == nil {
		return
	}
	if label := model.StandHourLabel(*s.ValueInt); label != "" {
		s.ValueLabel = &label
	}
}

// categoryCols are the columns of a CategorySample, in the order of its scan.
const categoryCols = `id, category_type, value_int, value_label, start_date, end_date, source_name, external_id, metadata,
	provider, source_slug, device_id, ingested_at`

// SleepSession is one night (or nap).
type SleepSession struct {
	ID                int64           `json:"id"`
	BedtimeStart      time.Time       `json:"bedtime_start"`
	BedtimeEnd        *time.Time      `json:"bedtime_end"`
	TotalSleepSeconds *int            `json:"total_sleep_seconds"`
	DeepSleepSeconds  *int            `json:"deep_sleep_seconds"`
	REMSleepSeconds   *int            `json:"rem_sleep_seconds"`
	LightSleepSeconds *int            `json:"light_sleep_seconds"`
	AwakeSeconds      *int            `json:"awake_seconds"`
	SleepScore        *float64        `json:"sleep_score"`
	HRVAvgMs          *float64        `json:"hrv_avg_ms"`
	RestingHR         *float64        `json:"resting_hr"`
	RespiratoryRate   *float64        `json:"respiratory_rate"`
	SpO2Avg           *float64        `json:"spo2_avg"`
	ExternalID        *string         `json:"external_id"`
	Metadata          json.RawMessage `json:"metadata"`
	Provenance

	// asleep says that the light phases of the night are sleep without a stage (asleepOnly sets it).
	asleep bool
}

// Sleep lists sleep sessions by bedtime start.
func Sleep(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[SleepSession], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[SleepSession]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[SleepSession]{}, err
	}
	l := list{table: "ohs_data.sleep_sessions", timeCol: "bedtime_start", cols: sleepSel.List("")}
	if err := mergeWhere(ctx, db, tenantID, userID, n, &l, sleepFamily); err != nil {
		return Page[SleepSession]{}, err
	}
	keys := keysFor(ctx, tenantID, userID)
	page, err := run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (SleepSession, time.Time, int64, error) {
		var s SleepSession
		err := sleepSel.Scan(ctx, keys, r, s.dest())
		s.utc()
		return s, s.BedtimeStart, s.ID, err
	})
	if err != nil {
		return Page[SleepSession]{}, err
	}
	// A page is read, then corrected: the test looks at the nights around the page.
	ss := make([]*SleepSession, len(page.Records))
	for i := range page.Records {
		ss[i] = &page.Records[i]
	}
	if err := asleepOnly(ctx, db, keys, tenantID, userID, ss); err != nil {
		return Page[SleepSession]{}, err
	}
	return page, nil
}

// sleepCols are the columns of a SleepSession, in the order of its dest.
const sleepCols = `id, bedtime_start, bedtime_end, total_sleep_seconds, deep_sleep_seconds, rem_sleep_seconds,
	light_sleep_seconds, awake_seconds, sleep_score, hrv_avg_ms, resting_hr, respiratory_rate, spo2_avg,
	external_id, metadata, provider, source_slug, device_id, ingested_at`

func (s *SleepSession) dest() []any {
	return []any{&s.ID, &s.BedtimeStart, &s.BedtimeEnd, &s.TotalSleepSeconds, &s.DeepSleepSeconds,
		&s.REMSleepSeconds, &s.LightSleepSeconds, &s.AwakeSeconds, &s.SleepScore, &s.HRVAvgMs, &s.RestingHR,
		&s.RespiratoryRate, &s.SpO2Avg, &s.ExternalID, &s.Metadata, &s.Provider, &s.Source, &s.Device, &s.IngestedAt}
}

func (s *SleepSession) utc() {
	utc(&s.BedtimeStart)
	utc(s.BedtimeEnd)
	utc(&s.IngestedAt)
}

// SleepPhase is one stage of a sleep session. Its provenance is the session's.
type SleepPhase struct {
	ID        int64      `json:"id"`
	SessionID int64      `json:"session_id"`
	Phase     string     `json:"phase"`
	StartDate time.Time  `json:"start_date"`
	EndDate   *time.Time `json:"end_date"`
	DurationS int        `json:"duration_s"`
	Provenance
}

// SleepPhases lists the phases of one session of the user.
func SleepPhases(ctx context.Context, db Querier, tenantID, userID uuid.UUID, sessionID int64, q Query) (Page[SleepPhase], error) {
	if _, err := q.normalize(false); err != nil {
		return Page[SleepPhase]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[SleepPhase]{}, err
	}
	s, err := sleepSession(ctx, db, keysFor(ctx, tenantID, userID), tenantID, userID, sessionID)
	if err != nil {
		return Page[SleepPhase]{}, err
	}
	return SleepPhasesOf(ctx, db, tenantID, userID, s, q)
}

// SleepPhasesOf lists the phases of a session that Sleep listed for the user. The light phases of a night
// that reads as sleep without a stage are "asleep": the list has made that test for its whole page, so a
// read of many sessions does not make it again for each.
func SleepPhasesOf(ctx context.Context, db Querier, tenantID, userID uuid.UUID, session SleepSession, q Query) (Page[SleepPhase], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[SleepPhase]{}, err
	}
	keys := keysFor(ctx, tenantID, userID)
	l := list{table: "ohs_data.sleep_phases", timeCol: "start_date", parentCol: "session_id", parentID: session.ID,
		cols: phaseSel.List("")}
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (SleepPhase, time.Time, int64, error) {
		s := SleepPhase{Provenance: session.Provenance}
		err := phaseSel.Scan(ctx, keys, r, []any{&s.ID, &s.SessionID, &s.Phase, &s.StartDate, &s.EndDate, &s.DurationS, &s.IngestedAt})
		if session.asleep && s.Phase == model.SleepStageLight {
			s.Phase = model.SleepStageAsleep
		}
		utc(&s.StartDate)
		utc(s.EndDate)
		utc(&s.IngestedAt)
		return s, s.StartDate, s.ID, err
	})
}

// Workout is one workout session.
type Workout struct {
	ID               int64           `json:"id"`
	ActivityType     string          `json:"activity_type"`
	StartDate        time.Time       `json:"start_date"`
	EndDate          *time.Time      `json:"end_date"`
	DurationS        *int            `json:"duration_s"`
	ActiveEnergyKcal *float64        `json:"active_energy_kcal"`
	DistanceM        *float64        `json:"distance_m"`
	AvgHeartRate     *float64        `json:"avg_heart_rate"`
	MaxHeartRate     *float64        `json:"max_heart_rate"`
	AvgSpeedMps      *float64        `json:"avg_speed_mps"`
	ElevationGainM   *float64        `json:"elevation_gain_m"`
	VO2Max           *float64        `json:"vo2_max"`
	ExternalID       *string         `json:"external_id"`
	Metadata         json.RawMessage `json:"metadata"`
	Provenance
}

// Workouts lists workouts, of one activity type when q.Type is set.
func Workouts(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[Workout], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[Workout]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[Workout]{}, err
	}
	l := list{table: "ohs_data.workouts", timeCol: "start_date", typeCol: "activity_type", cols: workoutSel.List(""),
		typeWhere: workoutTypeWhere}
	if err := mergeWhere(ctx, db, tenantID, userID, n, &l, workoutFamily); err != nil {
		return Page[Workout]{}, err
	}
	keys := keysFor(ctx, tenantID, userID)
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (Workout, time.Time, int64, error) {
		var w Workout
		err := workoutSel.Scan(ctx, keys, r, w.dest())
		w.utc()
		w.rename()
		return w, w.StartDate, w.ID, err
	})
}

// rename gives the workout the listed name of its sport.
func (w *Workout) rename() {
	w.ActivityType = model.CanonicalActivity(w.Provider, w.ActivityType)
}

// workoutTypeWhere is the filter on a sport: the rows stored under any of its names. Apple Health stored
// its transition between two sports as swimming_open_water, so that provider's rows of that name belong to
// transition and not to the swim.
func workoutTypeWhere(arg func(any) string, name string) string {
	n := model.CanonicalActivity("", name)
	stored := model.ActivityAliases(n)
	if !slices.Contains(stored, name) {
		stored = append(stored, name) // a name stored in mixed case
	}
	names := arg(stored)
	switch n {
	case "transition":
		return "(activity_type = ANY(" + names + ") OR (activity_type = 'swimming_open_water' AND provider = 'apple_health'))"
	case "swimming_open_water":
		return "(activity_type = ANY(" + names + ") AND provider <> 'apple_health')"
	}
	return "activity_type = ANY(" + names + ")"
}

// workoutCols are the columns of a Workout, in the order of its dest.
const workoutCols = `id, activity_type, start_date, end_date, duration_s, active_energy_kcal, distance_m, avg_heart_rate,
	max_heart_rate, avg_speed_mps, elevation_gain_m, vo2_max, external_id, metadata,
	provider, source_slug, device_id, ingested_at`

func (w *Workout) dest() []any {
	return []any{&w.ID, &w.ActivityType, &w.StartDate, &w.EndDate, &w.DurationS, &w.ActiveEnergyKcal,
		&w.DistanceM, &w.AvgHeartRate, &w.MaxHeartRate, &w.AvgSpeedMps, &w.ElevationGainM, &w.VO2Max,
		&w.ExternalID, &w.Metadata, &w.Provider, &w.Source, &w.Device, &w.IngestedAt}
}

func (w *Workout) utc() {
	utc(&w.StartDate)
	utc(w.EndDate)
	utc(&w.IngestedAt)
}

// RoutePoint is one GPS fix of a workout. Its provenance is the workout's.
type RoutePoint struct {
	ID        int64     `json:"id"`
	WorkoutID int64     `json:"workout_id"`
	Timestamp time.Time `json:"timestamp"`
	Latitude  float64   `json:"latitude"`
	Longitude float64   `json:"longitude"`
	AltitudeM *float64  `json:"altitude_m"`
	SpeedMps  *float64  `json:"speed_mps"`
	CourseDeg *float64  `json:"course_deg"`
	Provenance
}

// WorkoutRoute lists the route points of one workout of the user.
func WorkoutRoute(ctx context.Context, db Querier, tenantID, userID uuid.UUID, workoutID int64, q Query) (Page[RoutePoint], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[RoutePoint]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[RoutePoint]{}, err
	}
	keys := keysFor(ctx, tenantID, userID)
	prov, err := parentProvenance(ctx, db, keys, "workouts", tenantID, userID, workoutID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Page[RoutePoint]{}, ErrNotFound
	}
	if err != nil {
		return Page[RoutePoint]{}, err
	}
	blobs, err := readBlobs(ctx, db, tenantID, userID, series.Route, "parent = $3", "", strconv.FormatInt(workoutID, 10))
	if err != nil {
		return Page[RoutePoint]{}, err
	}
	if len(blobs) > 0 {
		return routeOfBlob(blobs[0], workoutID, prov, n), nil
	}
	l := list{table: "ohs_data.route_points", timeCol: `"timestamp"`, parentCol: "workout_id", parentID: workoutID,
		cols: routeSel.List("")}
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (RoutePoint, time.Time, int64, error) {
		p := RoutePoint{Provenance: prov}
		err := routeSel.Scan(ctx, keys, r, []any{&p.ID, &p.WorkoutID, &p.Timestamp, &p.Latitude, &p.Longitude, &p.AltitudeM,
			&p.SpeedMps, &p.CourseDeg, &p.IngestedAt})
		utc(&p.Timestamp)
		utc(&p.IngestedAt)
		return p, p.Timestamp, p.ID, err
	})
}

// routeOfBlob pages the route of a workout held by a blob. A point's id is
// its position in the route, from 1, which is also its order among points
// that share a time: the cursor (time, id) pages it as it pages rows, newest
// first when q says so.
func routeOfBlob(b seriesBlob, workoutID int64, prov Provenance, q normalized) Page[RoutePoint] {
	out := Page[RoutePoint]{Records: []RoutePoint{}}
	for k := range b.points {
		i := k
		if q.desc() {
			i = len(b.points) - 1 - k
		}
		pt := b.points[i]
		id, at := int64(i+1), pt.Time()
		if (!q.Start.IsZero() && at.Before(q.Start)) || (!q.End.IsZero() && !at.Before(q.End)) {
			continue
		}
		if q.paged && q.desc() && (at.After(q.afterT) || (at.Equal(q.afterT) && id >= q.afterID)) {
			continue
		}
		if q.paged && !q.desc() && (at.Before(q.afterT) || (at.Equal(q.afterT) && id <= q.afterID)) {
			continue
		}
		if len(out.Records) == q.Limit {
			last := out.Records[len(out.Records)-1]
			out.NextCursor = EncodeCursor(last.Timestamp, last.ID)
			break
		}
		p := RoutePoint{ID: id, WorkoutID: workoutID, Timestamp: at,
			AltitudeM: pt.Value(series.RouteAltitude), SpeedMps: pt.Value(series.RouteSpeed),
			CourseDeg: pt.Value(series.RouteCourse), Provenance: prov}
		p.Latitude, p.Longitude = pt.V[series.RouteLatitude], pt.V[series.RouteLongitude]
		p.IngestedAt = b.ingested
		out.Records = append(out.Records, p)
	}
	return out
}

// NutritionLog is one meal or food entry.
type NutritionLog struct {
	ID         int64           `json:"id"`
	StartDate  time.Time       `json:"start_date"`
	EndDate    *time.Time      `json:"end_date"`
	MealType   *string         `json:"meal_type"`
	EnergyKcal *float64        `json:"energy_kcal"`
	ProteinG   *float64        `json:"protein_g"`
	CarbsG     *float64        `json:"carbs_g"`
	FatG       *float64        `json:"fat_g"`
	FiberG     *float64        `json:"fiber_g"`
	SugarG     *float64        `json:"sugar_g"`
	SodiumMg   *float64        `json:"sodium_mg"`
	Nutrients  json.RawMessage `json:"nutrients"`
	ExternalID *string         `json:"external_id"`
	Metadata   json.RawMessage `json:"metadata"`
	Provenance
}

const nutritionCols = `id, start_date, end_date, meal_type, energy_kcal, protein_g, carbs_g, fat_g, fiber_g, sugar_g,
	sodium_mg, nutrients_json, external_id, metadata,
	provider, source_slug, device_id, ingested_at`

func (x *NutritionLog) dest() []any {
	return []any{&x.ID, &x.StartDate, &x.EndDate, &x.MealType, &x.EnergyKcal, &x.ProteinG, &x.CarbsG,
		&x.FatG, &x.FiberG, &x.SugarG, &x.SodiumMg, &x.Nutrients, &x.ExternalID, &x.Metadata,
		&x.Provider, &x.Source, &x.Device, &x.IngestedAt}
}

// utc puts the times in UTC; a log with no nutrient list reads as the JSON
// null.
func (x *NutritionLog) utc() {
	if x.Nutrients == nil {
		x.Nutrients = json.RawMessage("null")
	}
	utc(&x.StartDate)
	utc(x.EndDate)
	utc(&x.IngestedAt)
}

// Nutrition lists nutrition logs.
func Nutrition(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[NutritionLog], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[NutritionLog]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[NutritionLog]{}, err
	}
	l := list{table: "ohs_data.nutrition_logs", timeCol: "start_date", cols: nutritionSel.List("")}
	keys := keysFor(ctx, tenantID, userID)
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (NutritionLog, time.Time, int64, error) {
		var x NutritionLog
		err := nutritionSel.Scan(ctx, keys, r, x.dest())
		x.utc()
		return x, x.StartDate, x.ID, err
	})
}

// DailySummary is one provider's figures for one local calendar day.
type DailySummary struct {
	ID             int64           `json:"id"`
	Date           string          `json:"date"` // YYYY-MM-DD, the user's local day
	ReadinessScore *float64        `json:"readiness_score"`
	ActivityScore  *float64        `json:"activity_score"`
	SleepScore     *float64        `json:"sleep_score"`
	RecoveryScore  *float64        `json:"recovery_score"`
	StrainScore    *float64        `json:"strain_score"`
	StepCount      *int            `json:"step_count"`
	ActiveKcal     *float64        `json:"active_kcal"`
	TotalKcal      *float64        `json:"total_kcal"`
	DistanceM      *float64        `json:"distance_m"`
	FloorsClimbed  *int            `json:"floors_climbed"`
	RestingHR      *float64        `json:"resting_hr"`
	HRVAvgMs       *float64        `json:"hrv_avg_ms"`
	Metadata       json.RawMessage `json:"metadata"`
	// Sources names, in the merged view, the source each figure comes from
	// (keyed by the figure's JSON name). Absent in the all view, where the
	// row is one source's.
	Sources map[string]string `json:"sources,omitempty"`
	Provenance
}

// Daily lists daily summaries. Start and End compare as calendar dates. The
// merged view (the default) has one summary per day, each figure from the
// best ranked source that has it; the all view has one per source per day.
func Daily(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q Query) (Page[DailySummary], error) {
	n, err := q.normalize(false)
	if err != nil {
		return Page[DailySummary]{}, err
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Page[DailySummary]{}, err
	}
	if n.merged() {
		p, err := policy(ctx, db, tenantID, userID, n.Query)
		if err != nil {
			return Page[DailySummary]{}, err
		}
		return dailyMerged(ctx, db, tenantID, userID, n, p)
	}
	l := list{table: "ohs_data.daily_summaries", timeCol: "summary_date", date: true, cols: dailySel.List("")}
	keys := keysFor(ctx, tenantID, userID)
	return run(ctx, db, tenantID, userID, l, n, func(r pgx.Rows) (DailySummary, time.Time, int64, error) {
		var d DailySummary
		var day time.Time
		err := dailySel.Scan(ctx, keys, r, d.dest(&day))
		day = d.finish(day)
		return d, day, d.ID, err
	})
}

// dailyCols are the columns of a DailySummary, in the order of its dest.
const dailyCols = `id, summary_date, readiness_score, activity_score, sleep_score, recovery_score, strain_score,
	step_count, active_kcal, total_kcal, distance_m, floors_climbed, resting_hr, hrv_avg_ms, metadata,
	provider, source_slug, NULL::text, ingested_at`

// dest scans the date into day; finish sets Date from it.
func (d *DailySummary) dest(day *time.Time) []any {
	return []any{&d.ID, day, &d.ReadinessScore, &d.ActivityScore, &d.SleepScore, &d.RecoveryScore,
		&d.StrainScore, &d.StepCount, &d.ActiveKcal, &d.TotalKcal, &d.DistanceM, &d.FloorsClimbed,
		&d.RestingHR, &d.HRVAvgMs, &d.Metadata, &d.Provider, &d.Source, &d.Device, &d.IngestedAt}
}

// finish sets Date from the scanned day and returns the day at midnight UTC.
func (d *DailySummary) finish(day time.Time) time.Time {
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	d.Date = day.Format(time.DateOnly)
	utc(&d.IngestedAt)
	return day
}

// CoverageQuery bounds a coverage report: [Start, End) as calendar dates,
// zero is open; Provider filters when set.
type CoverageQuery struct {
	Provider   string
	Start, End time.Time
}

// CoverageDay is, for one provider and one local day, the size of the largest upload or pull.
// It is not a count of stored records: see writeCoverage in internal/etl.
type CoverageDay struct {
	Provider     string           `json:"provider"`
	Date         string           `json:"date"`
	Records      int64            `json:"records"`
	Metrics      map[string]int64 `json:"metrics"`
	LastSyncedAt time.Time        `json:"last_synced_at"`
}

// Coverage is what the ETL has landed for a user and what it still has to do.
type Coverage struct {
	// PendingJobs counts the user's work not finished yet: ETL jobs and
	// provider pulls (backfill, scheduled or notified) pending or running.
	// Zero means every accepted upload and every queued pull has been
	// processed.
	PendingJobs int64 `json:"pending_jobs"`
	// ParkedJobs counts ETL jobs that exhausted their attempts.
	ParkedJobs int64 `json:"parked_jobs"`
	// RejectedRecords counts the user's lines the ETL could not store (a bad
	// value, a missing field, an unknown unit) and has not recovered since,
	// each line once; an object that failed as a whole counts as one.
	// A job can finish with some of its lines rejected: pending_jobs 0 does
	// not mean every line landed.
	RejectedRecords int64         `json:"rejected_records"`
	Days            []CoverageDay `json:"days"`
	// Truncated is true when more than MaxCoverageDays rows matched: Days
	// holds the earliest ones.
	Truncated bool `json:"truncated"`
}

// MaxCoverageDays bounds one coverage report; past it the report is
// truncated (Coverage.Truncated) and the caller narrows start and end. A
// variable so tests can lower it.
var MaxCoverageDays = 10000

// UserCoverage reports, for each provider and local day, the size of the largest
// upload or pull (from ohs_sync.pull_coverage), the user's unfinished ETL jobs and pulls, and the
// lines the ETL rejected.
func UserCoverage(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q CoverageQuery) (Coverage, error) {
	if !q.Start.IsZero() && !q.End.IsZero() && q.Start.After(q.End) {
		return Coverage{}, &QueryError{Msg: "start must not be after end"}
	}
	if err := userExists(ctx, db, tenantID, userID); err != nil {
		return Coverage{}, err
	}
	c := Coverage{Days: []CoverageDay{}}
	// A pull lands its data through ETL jobs it queues when it ends, so a
	// connection's backfill counts as pending until it is pulled. Parked pulls
	// are not counted: a pull is parked when its connection is disconnected
	// or needs reauthorization, which freshness reports.
	if err := db.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE status IN ('pending', 'running')) + (SELECT count(*) FROM ohs_sync.pull_jobs p
				WHERE p.tenant_id = $1 AND p.user_id = $2 AND p.status IN ('pending', 'running')),
			count(*) FILTER (WHERE status = 'parked')
		FROM ohs_sync.etl_jobs WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID).
		Scan(&c.PendingJobs, &c.ParkedJobs); err != nil {
		return Coverage{}, fmt.Errorf("read: etl jobs: %w", err)
	}
	// One per rejected line (raw_key, line_number): a replay of an object can
	// leave several rows for one line. A job-level row (no line number)
	// stands for a whole object and counts only when that object has no line
	// rows of its own.
	if err := db.QueryRow(ctx, `SELECT count(*) FROM (
			SELECT DISTINCT f.raw_key, f.line_number FROM ohs_data.failed_records f
			WHERE f.tenant_id = $1 AND f.user_id = $2 AND f.status <> 'recovered'
			  AND (f.line_number IS NOT NULL OR NOT EXISTS (
				SELECT 1 FROM ohs_data.failed_records l
				WHERE l.tenant_id = f.tenant_id AND l.user_id = f.user_id AND l.raw_key = f.raw_key
				  AND l.line_number IS NOT NULL AND l.status <> 'recovered'))
		) rejected`, tenantID, userID).
		Scan(&c.RejectedRecords); err != nil {
		return Coverage{}, fmt.Errorf("read: failed records: %w", err)
	}

	args := []any{tenantID, userID}
	where := "tenant_id = $1 AND user_id = $2"
	if q.Provider != "" {
		args = append(args, q.Provider)
		where += " AND provider = $" + strconv.Itoa(len(args))
	}
	if !q.Start.IsZero() {
		args = append(args, q.Start.UTC().Format(time.DateOnly))
		where += " AND date >= $" + strconv.Itoa(len(args)) + "::date"
	}
	if !q.End.IsZero() {
		args = append(args, q.End.UTC().Format(time.DateOnly))
		where += " AND date < $" + strconv.Itoa(len(args)) + "::date"
	}
	rows, err := db.Query(ctx, `SELECT provider, date, sum(records_count)::bigint,
			jsonb_object_agg(metric, records_count), max(last_synced_at)
		FROM ohs_sync.pull_coverage WHERE `+where+`
		GROUP BY provider, date ORDER BY date, provider LIMIT `+strconv.Itoa(MaxCoverageDays+1), args...)
	if err != nil {
		return Coverage{}, fmt.Errorf("read: coverage: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if len(c.Days) == MaxCoverageDays {
			c.Truncated = true
			break
		}
		var d CoverageDay
		var day time.Time
		if err := rows.Scan(&d.Provider, &day, &d.Records, &d.Metrics, &d.LastSyncedAt); err != nil {
			return Coverage{}, fmt.Errorf("read: coverage: scan: %w", err)
		}
		d.Date = day.Format(time.DateOnly)
		utc(&d.LastSyncedAt)
		c.Days = append(c.Days, d)
	}
	if err := rows.Err(); err != nil {
		return Coverage{}, fmt.Errorf("read: coverage: %w", err)
	}
	return c, nil
}
