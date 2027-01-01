// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// Sealed hourly buckets (docs/specs/vault.md, "Aggregates move to Go").
//
// ohs_data.quantity_hourly_sealed holds, per user, quantity type and hour, the
// count, sum, minimum and maximum of the samples, grouped as the continuous
// aggregate of migration 0035 groups them: provider, source, slug, worn and
// unit. The source is the keyed source_key (vault.UserVault.SourceKey of the
// same stream string), worn says that the device is worn on the body
// (model.Worn, which knows more than the aggregate's watch test), and a missing
// unit is ''. n, sum, min and max are sealed together.
//
// The writer recomputes, inside the job's transaction, every hour the job
// touched: the hours of the samples it wrote or met again, and of the samples
// a deletion or a supersede removed. An hour is recomputed whole from its
// opened samples, so the bucket is exact whatever happened before; an hour
// left without samples loses its buckets, and a bucket whose plaintext did
// not change is not rewritten (content_mac). A provider erasure deletes the
// provider's buckets with its other rows (deletion.planProvider: the table
// has a provider column), and retention prunes them by bucket.
//
// Without keys nothing is written: the continuous aggregate still serves the
// users who are not sealed yet.
//
// source_key and content_mac are computed under the user's newest index key.
// After a user key rotation, a recomputed hour gets the new source_key (its
// buckets under the old one are deleted as stale), but an hour no job has
// touched since keeps the old one: one source can carry two source_keys
// across a range of hours until its buckets are rebuilt.

// HourKey is one hour of one quantity type of a user. Bucket is truncated to
// the hour, in UTC, as time_bucket('1 hour', start_date) is.
type HourKey struct {
	QuantityType string
	Bucket       time.Time
}

// hourBatch bounds the hours one read covers, so a year of imported history
// is read in slices.
const hourBatch = 500

// hourSet collects the hours a write touches, per quantity type, as hours
// since the Unix epoch: eight bytes an hour, so the set of a part that
// touches a different hour with every sample stays small beside the part. A
// nil set collects nothing.
type hourSet map[string]map[int64]struct{}

// add records the hour of a sample of quantityType starting at start.
func (h hourSet) add(quantityType string, start time.Time) {
	if h == nil {
		return
	}
	hours, ok := h[quantityType]
	if !ok {
		hours = map[int64]struct{}{}
		h[quantityType] = hours
	}
	hours[hourOf(start).Unix()/3600] = struct{}{}
}

// len is the number of hours in the set.
func (h hourSet) len() int {
	n := 0
	for _, hours := range h {
		n += len(hours)
	}
	return n
}

// keys returns the hours of the set.
func (h hourSet) keys() []HourKey {
	out := make([]HourKey, 0, h.len())
	for qt, hours := range h {
		for hour := range hours {
			out = append(out, HourKey{QuantityType: qt, Bucket: time.Unix(hour*3600, 0).UTC()})
		}
	}
	return out
}

// batches yields the hours of the set by quantity type, then hour, in slices
// of at most hourBatch. Only one type's hours are sorted at a time.
func (h hourSet) batches(yield func([]HourKey) error) error {
	types := make([]string, 0, len(h))
	for qt := range h {
		types = append(types, qt)
	}
	slices.Sort(types)
	batch := make([]HourKey, 0, hourBatch)
	for _, qt := range types {
		hours := make([]int64, 0, len(h[qt]))
		for hour := range h[qt] {
			hours = append(hours, hour)
		}
		slices.Sort(hours)
		for _, hour := range hours {
			batch = append(batch, HourKey{QuantityType: qt, Bucket: time.Unix(hour*3600, 0).UTC()})
			if len(batch) == hourBatch {
				if err := yield(batch); err != nil {
					return err
				}
				batch = batch[:0]
			}
		}
	}
	if len(batch) > 0 {
		return yield(batch)
	}
	return nil
}

// hourOf is the hour a sample starting at t falls in.
func hourOf(t time.Time) time.Time { return t.UTC().Truncate(time.Hour) }

// hourGroup is the identity of one bucket within a user: the primary key of
// quantity_hourly_sealed after user_id.
type hourGroup struct {
	quantityType, provider string
	sourceKey              string // bytes
	slug                   string
	worn                   bool
	unit                   string
	bucket                 int64 // UnixMicro
}

// hourStats are the sealed statistics of one bucket.
type hourStats struct {
	n             int64
	sum, min, max float64
	seen          bool // a value was folded in (min and max are set)
}

func (s *hourStats) fold(v float64, ok bool) {
	s.n++
	if !ok {
		return
	}
	if !s.seen {
		s.min, s.max, s.seen = v, v, true
	} else {
		s.min, s.max = math.Min(s.min, v), math.Max(s.max, v)
	}
	s.sum += v
}

// hourSamples reads the samples of the hours ($3 types, $4 buckets, one
// element per hour) of a user, bounded by $5 and $6 so a hypertable reads
// only those chunks. It selects the identity, the sealed value and the clear
// columns a row not converted yet holds.
//
// OFFSET 0 keeps the planner from turning the lookups, one index range per
// hour, into a join of every hour with every sample of the user. It does so
// while it has no statistics about a table that a first import is filling.
const hourSamples = `SELECT q.*
	FROM unnest($3::text[], $4::timestamptz[]) AS h(quantity_type, bucket)
	CROSS JOIN LATERAL (
		SELECT q.content_hash, q.start_date, q.sealed, q.quantity_type, q.provider, q.source_slug, q.unit,
			q.value, q.source_name, q.source_bundle_id, q.device_id, q.device_model, q.product_type, q.metadata
		FROM ohs_data.quantity_samples q
		WHERE q.tenant_id = $1 AND q.user_id = $2 AND q.quantity_type = h.quantity_type
		  AND q.start_date >= h.bucket AND q.start_date < h.bucket + INTERVAL '1 hour'
		  AND q.start_date >= $5 AND q.start_date < $6
		OFFSET 0) q`

// hourStale deletes the buckets of the hours ($3, $4) that are not among the
// groups ($7 to $13) the samples gave ($14 are the types, once each), and
// hourUpsert writes those groups, leaving a bucket whose content_mac did not
// change as it is.
//
// Both tests of hourStale look the bucket up in a hash. Written as a join, or
// as NOT EXISTS, the planner may compare every bucket of the range with every
// hour and every group: IS TRUE keeps the IN out of the joins, and NOT IN (no
// column is ever NULL) never is one.
const (
	hourStale = `DELETE FROM ohs_data.quantity_hourly_sealed b
	WHERE b.tenant_id = $1 AND b.user_id = $2 AND b.quantity_type = ANY($14) AND b.bucket >= $5 AND b.bucket < $6
	  AND ((b.quantity_type, b.bucket) IN (SELECT * FROM unnest($3::text[], $4::timestamptz[]))) IS TRUE
	  AND (b.quantity_type, b.provider, b.source_key, b.slug, b.worn, b.unit, b.bucket) NOT IN (
	      SELECT * FROM unnest($7::text[], $8::text[], $9::bytea[], $10::text[], $11::bool[], $12::text[], $13::timestamptz[]))`
	hourUpsert = `INSERT INTO ohs_data.quantity_hourly_sealed AS b
		(tenant_id, user_id, quantity_type, provider, source_key, slug, worn, unit, bucket, sealed, content_mac)
	SELECT $1, $2, g.* FROM unnest($3::text[], $4::text[], $5::bytea[], $6::text[], $7::bool[], $8::text[], $9::timestamptz[], $10::bytea[], $11::bytea[])
	    AS g(quantity_type, provider, source_key, slug, worn, unit, bucket, sealed, content_mac)
	ON CONFLICT (tenant_id, user_id, quantity_type, provider, source_key, slug, worn, unit, bucket)
	DO UPDATE SET sealed = EXCLUDED.sealed, content_mac = EXCLUDED.content_mac
	WHERE b.content_mac IS DISTINCT FROM EXCLUDED.content_mac`
)

// RecomputeHours recomputes, in tx, the sealed buckets of the given hours of
// a user from the user's samples of those hours, opened under uv. It takes
// the user's quantity_samples lock (the writer's, so it is already held in an
// ETL job), which serializes it with every other write of the user's samples:
// two jobs cannot each sum an hour without the other's samples. A caller
// outside the writer takes that lock in the writer's order, after the user
// row and the aliases and before the other merged tables. With uv nil (no
// vault configured) it writes nothing.
func RecomputeHours(ctx context.Context, tx TxLike, uv *vault.UserVault, tenant, user uuid.UUID, hours []HourKey) error {
	if uv == nil || len(hours) == 0 {
		return nil
	}
	set := hourSet{}
	for _, h := range hours {
		set.add(h.QuantityType, h.Bucket)
	}
	return recomputeHourSet(ctx, tx, scope{tenant: tenant, user: user, uv: uv}, set)
}

// recomputeHourSet is RecomputeHours over a set of hours, for the keys of sc.
// The hours are read hourBatch at a time, by quantity type, then hour.
func recomputeHourSet(ctx context.Context, tx TxLike, sc scope, set hourSet) error {
	if sc.uv == nil || set.len() == 0 {
		return nil
	}
	sc = scope{tenant: sc.tenant, user: sc.user, uv: sc.uv}
	if err := lockUserTable(ctx, tx, tQuantity, sc); err != nil {
		return err
	}
	return set.batches(func(hours []HourKey) error {
		return recomputeBatch(ctx, tx, sc, hours)
	})
}

// recomputeBatch is RecomputeHours over one slice of hours.
func recomputeBatch(ctx context.Context, tx TxLike, sc scope, hours []HourKey) error {
	t := vault.Schema["quantity_hourly_sealed"]
	types := make([]string, len(hours))
	buckets := make([]time.Time, len(hours))
	lo, hi := hours[0].Bucket, hours[0].Bucket
	for i, h := range hours {
		types[i], buckets[i] = h.QuantityType, h.Bucket
		lo, hi = minTime(lo, h.Bucket), maxTime(hi, h.Bucket)
	}
	hi = hi.Add(time.Hour)

	stats := map[hourGroup]*hourStats{}
	var order []hourGroup
	for r, err := range openRows(ctx, tx, sc.uv, tQuantity, hourSamples, []any{sc.tenant, sc.user, types, buckets, lo, hi}) {
		if err != nil {
			return fmt.Errorf("hourly buckets: %w", err)
		}
		start, _ := r["start_date"].(time.Time)
		provider := r.text("provider")
		slug := provider
		if s, ok := r["source_slug"].(string); ok {
			slug = s
		}
		// The source expression of migration 0035.
		source := firstNonEmpty(r["source_bundle_id"], r["source_name"], r["device_id"])
		g := hourGroup{
			quantityType: r.text("quantity_type"),
			provider:     provider,
			sourceKey:    string(sc.uv.SourceKey(source)),
			slug:         slug,
			worn:         quantityWorn(slug, r["metadata"], func(c string) any { return r[c] }),
			unit:         r.text("unit"),
			bucket:       hourOf(start).UnixMicro(),
		}
		s, ok := stats[g]
		if !ok {
			s = &hourStats{}
			stats[g] = s
			order = append(order, g)
		}
		v, ok := r.float("value")
		s.fold(v, ok)
	}

	n := len(order)
	gTypes, gProviders, gSlugs, gUnits := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	gSources, gSealed, gMACs := make([][]byte, n), make([][]byte, n), make([][]byte, n)
	gWorn := make([]bool, n)
	gBuckets := make([]time.Time, n)
	for i, g := range order {
		s := stats[g]
		gTypes[i], gProviders[i], gSlugs[i], gUnits[i] = g.quantityType, g.provider, g.slug, g.unit
		gSources[i], gWorn[i], gBuckets[i] = []byte(g.sourceKey), g.worn, time.UnixMicro(g.bucket).UTC()
		vals := []any{s.n, nil, nil, nil}
		if s.seen {
			vals[1], vals[2], vals[3] = s.sum, s.min, s.max
		}
		id, err := rowIdentity(t, func(c string) any {
			switch c {
			case "quantity_type":
				return g.quantityType
			case "provider":
				return g.provider
			case "source_key":
				return gSources[i]
			case "slug":
				return g.slug
			case "worn":
				return g.worn
			case "unit":
				return g.unit
			case "bucket":
				return gBuckets[i]
			}
			return nil
		})
		if err != nil {
			return err
		}
		if gSealed[i], err = sc.uv.SealRow(t, id, vals); err != nil {
			return fmt.Errorf("seal %s row: %w", t.Name, err)
		}
		gMACs[i] = sc.uv.ContentMAC(t, vals)
	}

	if _, err := tx.Exec(ctx, hourStale, sc.tenant, sc.user, types, buckets, lo, hi,
		gTypes, gProviders, gSources, gSlugs, gWorn, gUnits, gBuckets, slices.Compact(slices.Sorted(slices.Values(types)))); err != nil {
		return fmt.Errorf("delete stale hourly buckets: %w", err)
	}
	if n == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, hourUpsert, sc.tenant, sc.user,
		gTypes, gProviders, gSources, gSlugs, gWorn, gUnits, gBuckets, gSealed, gMACs); err != nil {
		return fmt.Errorf("write hourly buckets: %w", err)
	}
	return nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
