// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/polar"
	"github.com/soma-intelligence/open-health-sync/connectors/ultrahuman"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/queue"
)

// dayMap maps {"date", "value"} lines to a day's step count as Polar sends
// it: a date and no zone. A line with "instant" set is the same record as the
// writer took it before it knew of dates.
func dayMap(r connector.RawRecord) (model.MapResult, error) {
	date, _ := r.Fields["date"].(string)
	at, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return model.MapResult{}, err
	}
	instant, _ := r.Fields["instant"].(bool)
	return model.MapResult{QuantitySamples: []model.QuantitySample{{UserID: r.UserID, Provider: r.Provider,
		QuantityType: model.QTStepCount, Value: r.Fields["value"].(float64), Unit: "count",
		StartDate: at, EndDate: at.Add(24*time.Hour - time.Second), ExternalID: date + "_step_count",
		Replaceable: true, DateOnly: !instant, ContentHash: "polar-" + date}}}, nil
}

func dayLine(date string, v float64) string {
	return line(map[string]any{"date": date, "value": v})
}

// polarDay is a mapper that gives v steps on 2026-05-10, whatever the line.
func polarDay(v float64) func(connector.RawRecord) (model.MapResult, error) {
	return func(r connector.RawRecord) (model.MapResult, error) {
		r.Fields = map[string]any{"date": "2026-05-10", "value": v}
		return dayMap(r)
	}
}

// run processes a job as the env's mode says: with the keys, or clear.
func (e *env) run(job queue.ETLJob) Counts {
	e.t.Helper()
	opts := e.opts()
	if e.clear {
		opts = e.clearOpts()
	}
	c, err := ProcessWith(context.Background(), e.pool, e.rs, job, opts)
	require.NoError(e.t, err)
	return c
}

// starts are the stored samples of the env's user as "start value", in time
// order.
func (e *env) starts() []string {
	e.t.Helper()
	rows, err := e.read().Query(context.Background(), `SELECT start_date, value FROM ohs_data.quantity_samples
		WHERE tenant_id = $1 AND user_id = $2 ORDER BY start_date, value`, e.tenant, e.user)
	require.NoError(e.t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var at time.Time
		var v float64
		require.NoError(e.t, rows.Scan(&at, &v))
		out = append(out, fmt.Sprintf("%s %g", at.UTC().Format(time.RFC3339), v))
	}
	require.NoError(e.t, rows.Err())
	return out
}

func TestDateWithoutZoneStaysOnItsDate(t *testing.T) {
	for _, zone := range []string{"America/Los_Angeles", "Asia/Tokyo", "Pacific/Auckland"} {
		t.Run(zone, func(t *testing.T) {
			eachMode(t, func(t *testing.T, e *env) {
				e.setZone(zone)
				e.register("polar", polarDay(9000))
				e.run(e.upload(e.tenant, e.user, "polar", "activity", `{}`))
				assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("polar"))
				assert.Equal(t, []string{"2026-05-10"}, e.coverageDays())
				assert.Equal(t, map[float64]string{9000: zone}, e.sampleZones())
				loc, err := time.LoadLocation(zone)
				require.NoError(t, err)
				var start, end time.Time
				require.NoError(t, e.read().QueryRow(context.Background(), `SELECT start_date, end_date FROM ohs_data.quantity_samples
					WHERE user_id = $1`, e.user).Scan(&start, &end))
				assert.True(t, time.Date(2026, 5, 10, 0, 0, 0, 0, loc).Equal(start))
				assert.True(t, time.Date(2026, 5, 10, 23, 59, 59, 0, loc).Equal(end))
			})
		})
	}
}

// Without a zone, or with one that does not load, the day stays a UTC day.
func TestDateWithoutZoneOfAUserWithoutZone(t *testing.T) {
	for _, zone := range []string{"", "Not/AZone"} {
		e := newEnv(t)
		e.setZone(zone)
		e.register("polar", dayMap)
		e.process(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9000)))
		e.process(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9500)))
		assert.Equal(t, []string{"2026-05-10T00:00:00Z 9500"}, e.starts())
		assert.Equal(t, []daySteps{{"2026-05-10", 9500}}, e.dailySteps("polar"))
	}
}

// The user had no zone when the day came first: the copy that comes after
// takes its place, with the same value or a new one. The same holds when the
// zone changes, and when it is cleared.
func TestDateWithoutZoneIsNotStoredTwice(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.register("polar", dayMap)
		for i, step := range []struct {
			zone  string
			value float64
			start string
		}{
			{"", 9000, "2026-05-10T00:00:00Z"},
			{"America/Los_Angeles", 9000, "2026-05-10T07:00:00Z"},
			{"America/Los_Angeles", 9500, "2026-05-10T07:00:00Z"},
			{"Asia/Tokyo", 9600, "2026-05-09T15:00:00Z"},
			{"Etc/GMT+12", 9700, "2026-05-10T12:00:00Z"},
			{"Pacific/Kiritimati", 9800, "2026-05-09T10:00:00Z"},
			{"", 9900, "2026-05-10T00:00:00Z"},
		} {
			e.setZone(step.zone)
			c := e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", step.value)))
			assert.Equal(t, TableCount{Written: 1}, c[tQuantity], "step %d", i)
			assert.Equal(t, []string{fmt.Sprintf("%s %g", step.start, step.value)}, e.starts(), "step %d", i)
			assert.Equal(t, []daySteps{{"2026-05-10", int(step.value)}}, e.dailySteps("polar"), "step %d", i)
			if !e.clear {
				assert.Equal(t, e.expectedBuckets(), e.storedBuckets(""), "step %d: the hour it left has no bucket", i)
			}
		}
	})
}

// Days next to each other in one file, first without a zone and then with
// one, across a change of the clocks: each keeps its own total.
func TestDateWithoutZoneOnNeighbouringDays(t *testing.T) {
	for _, zone := range []string{"America/Los_Angeles", "America/Santiago", "Pacific/Auckland"} {
		t.Run(zone, func(t *testing.T) {
			eachMode(t, func(t *testing.T, e *env) {
				e.now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
				e.register("polar", dayMap)
				var want []daySteps
				var lines []string
				for _, first := range []string{"2026-03-07", "2026-04-04", "2026-09-05", "2026-09-26", "2026-10-31"} {
					at, err := time.Parse(time.DateOnly, first)
					require.NoError(t, err)
					for i := range 3 {
						d, v := at.AddDate(0, 0, i).Format(time.DateOnly), 1000*len(want)+100
						lines, want = append(lines, dayLine(d, float64(v))), append(want, daySteps{d, v})
					}
				}
				job := e.upload(e.tenant, e.user, "polar", "activity", lines...)
				e.run(job)
				assert.Equal(t, want, e.dailySteps("polar"))
				e.setZone(zone)
				e.run(job)
				assert.Equal(t, want, e.dailySteps("polar"))
				assert.Equal(t, len(want), e.count(tQuantity))
				e.run(job)
				assert.Equal(t, want, e.dailySteps("polar"))
				assert.Equal(t, len(want), e.count(tQuantity))
			})
		})
	}
}

// A file captured earlier than the stored copy changes nothing, although the
// zone is known now.
func TestDateWithoutZoneOlderFileChangesNothing(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.register("polar", dayMap)
		at := time.Date(2026, 5, 11, 8, 0, 0, 0, time.UTC)
		older := e.uploadedAt(at, "polar", dayLine("2026-05-10", 4000))
		newer := e.uploadedAt(at.Add(time.Hour), "polar", dayLine("2026-05-10", 9000))
		e.run(newer)
		samples, days := e.rowVersions(tQuantity), e.rowVersions(tDaily)
		e.setZone("America/Los_Angeles")
		c := e.run(older)
		assert.Equal(t, TableCount{Skipped: 1}, c[tQuantity])
		assert.Equal(t, samples, e.rowVersions(tQuantity))
		assert.Equal(t, days, e.rowVersions(tDaily))
		assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("polar"))

		// The newer file read again does move the day.
		e.run(newer)
		assert.Equal(t, []string{"2026-05-10T07:00:00Z 9000"}, e.starts())
		assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("polar"))
	})
}

// A copy written before dates were known, at midnight UTC but on the day
// before in the user's zone, leaves that day when the date comes again.
func TestDateWithoutZoneLeavesTheDayBefore(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.register("polar", dayMap)
		e.setZone("America/Los_Angeles")
		e.run(e.upload(e.tenant, e.user, "polar", "activity", line(map[string]any{"date": "2026-05-10", "value": 9000.0, "instant": true})))
		require.Equal(t, []daySteps{{"2026-05-09", 9000}}, e.dailySteps("polar"))
		e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9000)))
		assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("polar"))
		assert.Equal(t, 1, e.count(tQuantity))
	})
}

// A copy stored clear, before the vault, is found by a job with keys.
func TestDateWithoutZoneReplacesAClearCopy(t *testing.T) {
	e := newEnv(t)
	e.register("polar", dayMap)
	e.clear = true
	e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9000)))
	e.clear = false
	e.setZone("America/Los_Angeles")
	e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9500)))
	assert.Equal(t, []string{"2026-05-10T07:00:00Z 9500"}, e.starts())
	assert.Equal(t, []daySteps{{"2026-05-10", 9500}}, e.dailySteps("polar"))
}

// Two sources of one provider share an external id: only the copy of the same
// source is replaced, and another user's day is not read.
func TestDateWithoutZoneKeepsOtherRecords(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
		e.register("fitbit", func(r connector.RawRecord) (model.MapResult, error) {
			src, _ := r.Fields["source"].(string)
			return model.MapResult{QuantitySamples: []model.QuantitySample{{QuantityType: model.QTRestingHeartRate,
				Value: r.Fields["value"].(float64), Unit: "bpm", ExternalID: "rhr_2026-05-10", SourceName: src,
				StartDate: at, EndDate: at.Add(24*time.Hour - time.Second),
				Replaceable: true, DateOnly: true, ContentHash: "rhr-2026-05-10-" + src}}}, nil
		})
		day := func(src string, v float64) string { return line(map[string]any{"source": src, "value": v}) }
		e.run(e.upload(e.tenant, e.user, "fitbit", "rhr", day("tracker", 55), day("phone", 60)))
		other := e.newUser(e.tenant)
		e.run(e.upload(e.tenant, other, "fitbit", "rhr", day("tracker", 70)))
		e.setZone("America/Los_Angeles")
		e.run(e.upload(e.tenant, e.user, "fitbit", "rhr", day("tracker", 56)))
		assert.Equal(t, []string{"2026-05-10T00:00:00Z 60", "2026-05-10T07:00:00Z 56"}, e.starts())
		assert.Equal(t, 1, e.countFor(tQuantity, e.tenant, other))
	})
}

// The copies of old days sit in compressed chunks among many other samples of
// the type: moving them does not meet the decompression limit.
func TestDateWithoutZoneMovesCompressedDays(t *testing.T) {
	e := newEnv(t)
	base := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC) // a chunk start
	var lines []string
	for i := range 5 {
		lines = append(lines, dayLine(base.AddDate(0, 0, i).Format(time.DateOnly), float64(1000+i)))
	}
	e.register("polar", dayMap)
	job := e.upload(e.tenant, e.user, "polar", "activity", lines...)
	e.process(job)
	many := points(4000, base)
	for i := range many {
		many[i].QuantityType, many[i].Unit = model.QTStepCount, "count"
	}
	e.write(smallCopy, &model.MapResult{QuantitySamples: many})
	e.compressQuantity()
	e.exec(`DO $$ BEGIN EXECUTE format(
		'ALTER DATABASE %I SET timescaledb.max_tuples_decompressed_per_dml_transaction = 500', current_database()); END $$`)
	e.pool.Reset() // new connections pick up the database setting
	e.setZone("Asia/Tokyo")
	e.process(job)
	assert.Equal(t, 4005, e.count(tQuantity))
	var moved int
	require.NoError(t, e.pool.QueryRow(context.Background(), `SELECT count(*) FROM ohs_data.quantity_samples
		WHERE user_id = $1 AND provider = 'polar' AND start_date AT TIME ZONE 'Asia/Tokyo' = (start_date AT TIME ZONE 'Asia/Tokyo')::date`, e.user).Scan(&moved))
	assert.Equal(t, 5, moved)
}

// The old writer filed a date at midnight UTC under the day before. When the
// zone is then at UTC, or cleared, both copies start at the same instant: the
// day still moves to its date, and a second run changes nothing. In every case
// the new start is within the day before as Los Angeles counts it, which must
// not keep the total.
func TestDateWithoutZoneSameStartOtherDay(t *testing.T) {
	for name, tc := range map[string]struct{ zone, start string }{
		"winter in London": {"Europe/London", "2026-01-10T00:00:00Z"},
		"cleared":          {"", "2026-01-10T00:00:00Z"},
		"moved to Tokyo":   {"Asia/Tokyo", "2026-01-09T15:00:00Z"},
	} {
		zone := tc.zone
		t.Run(name, func(t *testing.T) {
			eachMode(t, func(t *testing.T, e *env) {
				e.register("polar", dayMap)
				e.setZone("America/Los_Angeles")
				e.run(e.upload(e.tenant, e.user, "polar", "activity", line(map[string]any{"date": "2026-01-10", "value": 9000.0, "instant": true})))
				require.Equal(t, []daySteps{{"2026-01-09", 9000}}, e.dailySteps("polar"))
				e.setZone(zone)
				job := e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-01-10", 9000))
				e.run(job)
				assert.Equal(t, map[float64]string{9000: zone}, e.sampleZones())
				assert.Equal(t, []string{tc.start + " 9000"}, e.starts())
				assert.Equal(t, []daySteps{{"2026-01-10", 9000}}, e.dailySteps("polar"))
				before := e.rowVersions(tQuantity)
				e.run(job)
				assert.Equal(t, before, e.rowVersions(tQuantity))
			})
		})
	}
}

// The same hash under another provider is another record.
func TestDateWithoutZoneKeepsOtherProviders(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.register("polar", dayMap)
		e.register("suunto", dayMap)
		e.run(e.upload(e.tenant, e.user, "suunto", "activity", dayLine("2026-05-10", 7000)))
		e.setZone("America/Los_Angeles")
		e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9000)))
		assert.Equal(t, []string{"2026-05-10T00:00:00Z 7000", "2026-05-10T07:00:00Z 9000"}, e.starts())
	})
}

// A day that comes once with its offset and once without is one record,
// whichever comes first, and a file older than the stored copy changes nothing.
func TestDateWithAndWithoutOffsetIsStoredOnce(t *testing.T) {
	uh := func(v float64, offset bool) string {
		o := map[string]any{"total": v, "values": []any{}}
		if offset {
			o["day_start_timestamp"] = time.Date(2026, 5, 10, 7, 0, 0, 0, time.UTC).Unix()
		}
		return line(map[string]any{"date": "2026-05-10", "body": map[string]any{"data": map[string]any{
			"metric_data": []any{map[string]any{"type": "steps", "object": o}}}}})
	}
	pl := func(v float64, offset bool) string {
		at := "2026-05-10T00:00:00"
		if offset {
			at += "-07:00"
		}
		return line(map[string]any{"start_time": at, "steps": v})
	}
	for _, p := range []struct {
		slug, dataType string
		conn           connector.Connector
		line           func(float64, bool) string
	}{
		{ultrahuman.Slug, ultrahuman.DataTypeMetrics, ultrahuman.New(ultrahuman.Options{}), uh},
		{polar.Slug, polar.DataTypeActivity, polar.New(polar.Options{}), pl},
	} {
		for _, zone := range []string{"", "Asia/Tokyo"} {
			for _, first := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/zone %q/offset first %v", p.slug, zone, first), func(t *testing.T) {
					eachMode(t, func(t *testing.T, e *env) {
						e.reg.Register(p.conn)
						e.setZone(zone)
						now := time.Date(2026, 5, 11, 8, 0, 0, 0, time.UTC)
						up := func(after time.Duration, l string) queue.ETLJob {
							job := e.upload(e.tenant, e.user, p.slug, p.dataType, l)
							e.exec(`UPDATE ohs_sync.raw_objects SET created_at = $2 WHERE key = $1`, job.Key, now.Add(after))
							return job
						}
						older, newer := up(0, p.line(4000, first)), up(time.Hour, p.line(9000, !first))
						want := []daySteps{{"2026-05-10", 9000}}
						e.run(older)
						e.run(newer)
						assert.Equal(t, 1, e.count(tQuantity))
						assert.Equal(t, want, e.dailySteps(p.slug))
						samples, days := e.rowVersions(tQuantity), e.rowVersions(tDaily)
						e.run(older)
						assert.Equal(t, samples, e.rowVersions(tQuantity))
						assert.Equal(t, days, e.rowVersions(tDaily))
						assert.Equal(t, want, e.dailySteps(p.slug))
					})
				})
			}
		}
	}
}

// A day filed under the wrong date by the old writer leaves it when the day
// comes with its offset.
func TestDateWithOffsetLeavesTheDayBefore(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		moved := func(instant bool) func(connector.RawRecord) (model.MapResult, error) {
			return func(r connector.RawRecord) (model.MapResult, error) {
				r.Fields = map[string]any{"date": "2026-05-10", "value": 9000.0, "instant": true}
				mr, err := dayMap(r)
				s := &mr.QuantitySamples[0]
				s.ExternalID = "2026-05-10_step_count"
				if !instant {
					s.StartDate, s.SupersedeMoved = s.StartDate.Add(7*time.Hour), true
					s.Metadata = map[string]any{MetadataTimezone: "Etc/GMT+7"}
				}
				return mr, err
			}
		}
		e.setZone("America/Los_Angeles")
		e.register("old", moved(true))
		e.run(e.upload(e.tenant, e.user, "old", "activity", `{}`))
		require.Equal(t, []daySteps{{"2026-05-09", 9000}}, e.dailySteps("old"))
		e.reg = connector.NewRegistry()
		e.register("old", moved(false))
		e.run(e.upload(e.tenant, e.user, "old", "activity", `{}`))
		assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("old"))
		assert.Equal(t, 1, e.count(tQuantity))
	})
}

// The provider deletes a record whose row moved with the zone: the row, its
// day and its hour go, and an old file does not bring them back.
func TestDateWithoutZoneDeletedAfterItMoved(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.register("polar", func(r connector.RawRecord) (model.MapResult, error) {
			if id, ok := r.Fields["delete"].(string); ok {
				return model.MapResult{Deletions: []model.Deletion{{ExternalID: id}}}, nil
			}
			mr, err := dayMap(r)
			if err == nil {
				mr.QuantitySamples[0].ExternalID = "day-1_step_count"
			}
			return mr, err
		})
		first := e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9000))
		e.run(first)
		e.setZone("America/Los_Angeles")
		e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9500)))
		require.Equal(t, []string{"2026-05-10T07:00:00Z 9500"}, e.starts())
		e.run(e.upload(e.tenant, e.user, "polar", "activity", line(map[string]any{"delete": "day-1"})))
		e.run(first)
		assert.Empty(t, e.starts())
		assert.Empty(t, e.dailySteps("polar"))
		assert.Empty(t, e.storedBuckets(""))
	})
}
