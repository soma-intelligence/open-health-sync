// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/polar"
	"github.com/soma-intelligence/open-health-sync/connectors/ultrahuman"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/restate"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

var datesOnly = []restateStep{{"dates", restateDates}}

// again asks for a new pass and makes it.
func (e *env) again() {
	e.t.Helper()
	require.NoError(e.t, restate.Request(context.Background(), e.pool, e.tenant, e.user))
	require.Equal(e.t, 1, e.pass())
}

// filedIn gives the stored samples the zone an older release wrote with them, and derives their days in it: a
// date at midnight UTC is then on the day before in the west.
func (e *env) filedIn(zone string) {
	e.t.Helper()
	e.exec(`UPDATE ohs_data.quantity_samples SET tz = nullif($2, '') WHERE user_id = $1`, e.user, zone)
	_, err := e.restater().pass(context.Background(), []restateStep{{"days", restateDays}})
	require.NoError(e.t, err)
	e.exec(`DELETE FROM ohs_sync.restates WHERE user_id = $1`, e.user)
}

// allVersions is versions with the daily summaries.
func (e *env) allVersions() string { return e.versions() + e.rowVersions(tDaily) }

// span is a day of steps of a provider that sends dates, from midnight in loc, as it is stored.
func span(provider, date string, loc *time.Location, v float64) model.QuantitySample {
	day, err := time.ParseInLocation(time.DateOnly, date, loc)
	if err != nil {
		panic(err)
	}
	return model.QuantitySample{Provider: provider, SourceSlug: provider, QuantityType: model.QTStepCount, Value: v, Unit: "count",
		ExternalID: date + "_step_count", StartDate: day.UTC(), EndDate: day.AddDate(0, 0, 1).Add(-time.Second).UTC(),
		Replaceable: true, ContentHash: provider + "-" + date}
}

func (e *env) spans(captured time.Time, samples ...model.QuantitySample) {
	e.t.Helper()
	e.writeAt(captured, &model.MapResult{QuantitySamples: samples})
}

// eachUser runs fn sealed and clear, for each case with a user of its own in one database: the server of
// the tests keeps every database until the end.
func eachUser[C any](t *testing.T, cases map[string]C, fn func(t *testing.T, e *env, c C)) {
	eachMode(t, func(t *testing.T, e *env) {
		e.pass() // the user every env has
		for name, c := range cases {
			t.Run(name, func(t *testing.T) { fn(t, e.another(t), c) })
		}
	})
}

// another is e with a new user and no connector.
func (e *env) another(t *testing.T) *env {
	o := *e
	o.t, o.reg = t, connector.NewRegistry()
	o.user = o.newUser(o.tenant)
	return &o
}

// named are cases that are their own names.
func named(names ...string) map[string]string {
	out := map[string]string{}
	for _, n := range names {
		out[n] = n
	}
	return out
}

func zoneOf(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

// A day stored before the user had a zone goes to that date in the zone, with everything else of its row, its
// hour and its total. Another pass writes nothing, and neither does the day sent again.
func TestRestateDatesMovesADay(t *testing.T) {
	eachUser(t, named("America/Los_Angeles", "Asia/Tokyo", "Asia/Kolkata", "America/St_Johns", "Pacific/Kiritimati"),
		func(t *testing.T, e *env, zone string) {
			e.register("polar", func(r connector.RawRecord) (model.MapResult, error) {
				mr, err := polarDay(9000)(r)
				s := &mr.QuantitySamples[0]
				s.SourceName, s.DeviceModel = "Polar", "Vantage"
				s.Metadata = map[string]any{"date": "2026-05-10", "serial": int64(9007199254740993)}
				return mr, err
			})
			job := e.upload(e.tenant, e.user, "polar", "activity", `{}`)
			e.run(job)
			rest := func() string {
				return e.asStored(`SELECT (to_jsonb(q) - '{start_date,end_date,tz,sealed}'::text[])::text FROM ohs_data.quantity_samples q WHERE tenant_id = $2 AND user_id = $1`, e.user, e.tenant)
			}
			opened := func() string {
				var v string
				require.NoError(t, e.read().QueryRow(context.Background(), `SELECT value || source_name || device_model || metadata::text
						FROM ohs_data.quantity_samples WHERE tenant_id = $2 AND user_id = $1`, e.user, e.tenant).Scan(&v))
				return v
			}
			before, values := rest(), opened()
			e.setZone(zone)
			assert.Equal(t, 1, e.pass())

			loc := zoneOf(t, zone)
			assert.Equal(t, []string{time.Date(2026, 5, 10, 0, 0, 0, 0, loc).UTC().Format(time.RFC3339) + " 9000"}, e.starts())
			assert.Equal(t, time.Date(2026, 5, 10, 23, 59, 59, 0, loc).UTC().Format(time.RFC3339),
				e.asStored(`SELECT to_char(end_date AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM ohs_data.quantity_samples WHERE tenant_id = $2 AND user_id = $1`, e.user, e.tenant))
			assert.Equal(t, map[float64]string{9000: zone}, e.sampleZones())
			assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("polar"))
			assert.Equal(t, before, rest())
			assert.Equal(t, values, opened())
			if !e.clear {
				assert.Equal(t, e.expectedBuckets(), e.storedBuckets("Polar"))
			}
			was := e.allVersions()
			e.again()
			e.run(job)
			assert.Equal(t, was, e.allVersions())
		})
}

// What only looks like a date stays: another provider, a record with a zone or an offset of its own, a real
// measure that starts at midnight UTC, a type the provider sends with its times.
func TestRestateDatesLeavesOtherRecords(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		with := func(s model.QuantitySample, change func(*model.QuantitySample)) model.QuantitySample {
			change(&s)
			s.ContentHash += fmt.Sprint(s.Value)
			return s
		}
		at := func(provider string, v float64) model.QuantitySample {
			return span(provider, "2026-05-10", time.UTC, v)
		}
		none := func(*model.QuantitySample) {}
		e.spans(time.Time{},
			with(at("apple_health", 1), none),
			with(at("garmin", 2), none),
			with(at("polar", 3), func(s *model.QuantitySample) { s.Metadata = map[string]any{MetadataTimezone: "Etc/UTC"} }),
			with(at("polar", 4), func(s *model.QuantitySample) { s.ExternalID = "exercise-7" }),
			with(at("polar", 5), func(s *model.QuantitySample) { s.EndDate = s.StartDate.Add(6 * time.Hour) }),
			with(at("fitbit", 6), func(s *model.QuantitySample) {
				s.StartDate, s.EndDate = s.StartDate.Add(9*time.Hour), s.EndDate.Add(9*time.Hour)
			}),
			with(at("oura", 7), func(s *model.QuantitySample) { s.QuantityType, s.Unit = model.QTRestingHeartRate, "bpm" }),
			with(at("oura", 8), func(s *model.QuantitySample) { s.Metadata = map[string]any{"utc_offset": "+05:20"} }),
			with(at("ultrahuman", 9), func(s *model.QuantitySample) { s.Metadata = map[string]any{"utc_offset_minutes": 320} }),
			with(at("fitbit", 10), func(s *model.QuantitySample) { s.ExternalID = "daily_2026-05-11_step_count" }))
		other := e.newUser(e.tenant)
		e.setZone("America/Los_Angeles")
		was := e.versions()
		_, err := e.restater().pass(context.Background(), datesOnly)
		require.NoError(t, err)
		assert.Equal(t, was, e.versions())
		assert.Zero(t, e.countFor(tQuantity, e.tenant, other))
	})
}

// Dates an older release filed in the zone of the user, a day early in the west, go to their date, whatever the
// zone is now, or without one. So do those already moved to a zone the user left.
func TestRestateDatesFollowsTheZone(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.register("polar", dayMap)
		e.run(e.upload(e.tenant, e.user, "polar", "activity",
			dayLine("2026-01-09", 800), dayLine("2026-01-10", 9000), dayLine("2026-01-11", 700)))
		want := []daySteps{{"2026-01-09", 800}, {"2026-01-10", 9000}, {"2026-01-11", 700}}
		e.filedIn("America/Los_Angeles")
		require.Equal(t, []daySteps{{"2026-01-08", 800}, {"2026-01-09", 9000}, {"2026-01-10", 700}}, e.dailySteps("polar"))
		for _, step := range []struct{ zone, start string }{
			{"Europe/London", "2026-01-10T00:00:00Z"}, // the same instant, another day
			{"Asia/Tokyo", "2026-01-09T15:00:00Z"},
			{"America/Los_Angeles", "2026-01-10T08:00:00Z"},
			{"", "2026-01-10T00:00:00Z"},
			{"Asia/Kathmandu", "2026-01-09T18:15:00Z"},
			{"Etc/GMT+12", "2026-01-10T12:00:00Z"},
			{"Pacific/Kiritimati", "2026-01-09T10:00:00Z"},
		} {
			e.setZone(step.zone)
			e.again()
			assert.Equal(t, step.start+" 9000", e.starts()[1], step.zone)
			assert.Equal(t, want, e.dailySteps("polar"), step.zone)
			assert.Equal(t, 3, e.count(tQuantity), step.zone)
			if !e.clear {
				assert.Equal(t, e.expectedBuckets(), e.storedBuckets(""), step.zone)
			}
			was := e.allVersions()
			e.again()
			assert.Equal(t, was, e.allVersions(), "%s: twice", step.zone)
		}
	})
}

// A user without a zone: a date filed the day before comes back on its date too.
func TestRestateDatesOfAUserWithoutZone(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.register("polar", dayMap)
		e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-01-10", 9000)))
		was := e.allVersions()
		e.again()
		require.Equal(t, was, e.allVersions(), "a day in its place does not move")
		e.filedIn("America/Los_Angeles")
		e.again()
		assert.Equal(t, []string{"2026-01-10T00:00:00Z 9000"}, e.starts())
		assert.Equal(t, map[float64]string{9000: ""}, e.sampleZones())
		assert.Equal(t, []daySteps{{"2026-01-10", 9000}}, e.dailySteps("polar"))
	})
}

// Days of 23 and 25 hours, days without a midnight, the end of a month and of a year: a pass that is cut after
// each month goes on from there, and no day is lost, doubled or added to another.
func TestRestateDatesAcrossMonths(t *testing.T) {
	eachUser(t, named("America/Los_Angeles", "America/Santiago", "Australia/Lord_Howe", "Asia/Beirut"),
		func(t *testing.T, e *env, zone string) {
			e.now = func() time.Time { return time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC) }
			e.register("polar", dayMap)
			var want []daySteps
			var lines []string
			for _, first := range []string{"2026-03-07", "2026-03-28", "2026-04-04", "2026-04-29", "2026-09-05", "2026-10-03", "2026-10-24", "2026-10-31", "2026-12-30"} {
				at, err := time.Parse(time.DateOnly, first)
				require.NoError(t, err)
				for i := range 4 {
					d, v := at.AddDate(0, 0, i).Format(time.DateOnly), 10*len(want)+100
					lines, want = append(lines, dayLine(d, float64(v))), append(want, daySteps{d, v})
				}
			}
			job := e.upload(e.tenant, e.user, "polar", "activity", lines...)
			e.run(job)
			e.filedIn("America/Los_Angeles")
			e.setZone(zone)
			parts := 0
			cut := []restateStep{{"dates", func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
				next, err := restateDates(ctx, tx, sc, after)
				if parts++; err == nil && parts%2 == 0 {
					return "", errors.New("cut")
				}
				return next, err
			}}}
			for i := 0; ; i++ {
				require.Less(t, i, 20)
				e.exec(`UPDATE ohs_sync.restates SET retry_at = NULL`)
				_, err := e.restater().pass(context.Background(), cut)
				assert.Equal(t, len(want), e.count(tQuantity))
				if err == nil {
					break
				}
			}
			require.Greater(t, parts, 8)
			assert.Equal(t, want, e.dailySteps("polar"))
			was := e.allVersions()
			e.exec(`DELETE FROM ohs_sync.restates WHERE user_id = $1`, e.user)
			require.Equal(t, 1, e.pass())
			e.run(job)
			assert.Equal(t, was, e.allVersions())
		})
}

// Two copies of one day: the one captured later stays, on the date in the user's zone, whichever of the two is
// already there and whether one is still clear. Without a capture time the one stored last stays.
func TestRestateDatesKeepsTheLaterCopy(t *testing.T) {
	la, t1, t2 := "America/Los_Angeles", time.Date(2026, 5, 11, 8, 0, 0, 0, time.UTC), time.Date(2026, 5, 12, 8, 0, 0, 0, time.UTC)
	type copies struct {
		utc, there time.Time // when the copy at midnight UTC, and the one in its place, were captured
		want       float64
	}
	cases := map[string]copies{
		"the one in its place": {t1, t2, 9500},
		"the one that moves":   {t2, t1, 9000},
		"captured, unknown":    {t1, time.Time{}, 9000},
		"unknown, captured":    {time.Time{}, t1, 9500},
		"both unknown":         {time.Time{}, time.Time{}, 9500},
		"the same object":      {t1, t1, 9500},
	}
	utc, there := span("polar", "2026-05-10", time.UTC, 9000), span("polar", "2026-05-10", zoneOf(t, la), 9500)
	check := func(t *testing.T, e *env, c copies) {
		e.exec(`UPDATE ohs_data.quantity_samples SET tz = $2 WHERE user_id = $1 AND start_date <> '2026-05-10'`, e.user, la)
		e.setZone(la)
		assert.Equal(t, 1, e.pass())
		assert.Equal(t, []string{fmt.Sprintf("2026-05-10T07:00:00Z %g", c.want)}, e.starts())
		assert.Equal(t, []daySteps{{"2026-05-10", int(c.want)}}, e.dailySteps("polar"))
		if !e.clear {
			assert.Equal(t, e.expectedBuckets(), e.storedBuckets(""))
		}
		was := e.allVersions()
		e.again()
		assert.Equal(t, was, e.allVersions())
	}
	eachUser(t, cases, func(t *testing.T, e *env, c copies) {
		e.spans(c.utc, utc)
		e.spans(c.there, there)
		check(t, e, c)
	})
	t.Run("one still clear", func(t *testing.T) {
		shared := newEnv(t)
		shared.pass()
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				e := shared.another(t)
				e.clear = true
				e.spans(c.utc, utc)
				e.clear = false
				e.spans(c.there, there)
				check(t, e, c)
			})
		}
	})
}

// A record stored twice under one start, and a day that came once without and once with its offset, before the
// connector said that the second replaces the first: one of each stays. Two sources of one id are two records.
func TestRestateDatesOfADayStoredTwice(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.spans(time.Time{}, span("polar", "2026-05-10", time.UTC, 9000))
		cols := e.asStored(`SELECT string_agg(quote_ident(column_name), ', ') FROM information_schema.columns
			WHERE table_schema = 'ohs_data' AND table_name = 'quantity_samples' AND column_name <> 'id'`)
		e.exec(`INSERT INTO ohs_data.quantity_samples (`+cols+`) SELECT `+cols+` FROM ohs_data.quantity_samples WHERE user_id = $1`, e.user)
		tracker, phone := span("fitbit", "2026-05-10", time.UTC, 500), span("fitbit", "2026-05-10", time.UTC, 400)
		tracker.ContentHash, phone.ContentHash = "tracker", "phone"
		tracker.QuantityType, phone.QuantityType = model.QTSkinTemperature, model.QTSkinTemperature
		e.spans(time.Time{}, tracker, phone)
		e.setZone("America/Los_Angeles")
		assert.Equal(t, 1, e.pass())
		assert.Equal(t, []string{"2026-05-10T07:00:00Z 400", "2026-05-10T07:00:00Z 500", "2026-05-10T07:00:00Z 9000"}, e.starts())
		assert.Equal(t, []daySteps{{"2026-05-10", 9000}}, e.dailySteps("polar"))
	})
	at := time.Date(2026, 5, 11, 8, 0, 0, 0, time.UTC)
	eachUser(t, map[string]bool{"offset last": true, "offset first": false}, func(t *testing.T, e *env, zonedLast bool) {
		plain, zoned := span("oura", "2026-05-10", time.UTC, 9000), span("oura", "2026-05-10", zoneOf(t, "Etc/GMT-2"), 9500)
		zoned.Metadata = map[string]any{MetadataTimezone: "Etc/GMT-2", "utc_offset": "+02:00"}
		want, first, second := "2026-05-10T07:00:00Z 9000", zoned, plain
		if zonedLast {
			want, first, second = "2026-05-09T22:00:00Z 9500", plain, zoned
		}
		e.spans(at, first)
		e.spans(at.Add(time.Hour), second)
		e.setZone("America/Los_Angeles")
		assert.Equal(t, 1, e.pass())
		assert.Equal(t, []string{want}, e.starts())
		assert.Equal(t, []daySteps{{"2026-05-10", int(second.Value)}}, e.dailySteps("oura"))
	})
}

// A day filed in Los Angeles, sent again once the zone is UTC, as a date or with the offset 0: after the pass
// only its date has a figure, with the same value and with a new one.
func TestRestateDatesAfterADaySentAgainInUTC(t *testing.T) {
	uh := func(v float64, offset bool) string {
		o := map[string]any{"total": v, "values": []any{}}
		if offset {
			o["day_start_timestamp"] = time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC).Unix()
		}
		return line(map[string]any{"date": "2026-01-10", "body": map[string]any{"data": map[string]any{
			"metric_data": []any{map[string]any{"type": "steps", "object": o}}}}})
	}
	pl := func(v float64, offset bool) string {
		at := "2026-01-10T00:00:00"
		if offset {
			at += "Z"
		}
		return line(map[string]any{"start_time": at, "steps": v})
	}
	type source struct {
		slug, dataType string
		conn           connector.Connector
		line           func(float64, bool) string
	}
	type sent struct {
		source
		offset bool
		v      float64
	}
	cases := map[string]sent{}
	for _, p := range []source{
		{ultrahuman.Slug, ultrahuman.DataTypeMetrics, ultrahuman.New(ultrahuman.Options{}), uh},
		{polar.Slug, polar.DataTypeActivity, polar.New(polar.Options{}), pl},
	} {
		for _, offset := range []bool{true, false} {
			for _, v := range []float64{9000, 9500} {
				cases[fmt.Sprintf("%s/offset %v/%g", p.slug, offset, v)] = sent{p, offset, v}
			}
		}
	}
	eachUser(t, cases, func(t *testing.T, e *env, p sent) {
		e.reg.Register(p.conn)
		e.run(e.upload(e.tenant, e.user, p.slug, p.dataType, p.line(9000, false)))
		e.filedIn("America/Los_Angeles")
		require.Equal(t, []daySteps{{"2026-01-09", 9000}}, e.dailySteps(p.slug))
		e.setZone("UTC")
		e.run(e.upload(e.tenant, e.user, p.slug, p.dataType, p.line(p.v, p.offset)))
		want := []daySteps{{"2026-01-10", int(p.v)}}
		assert.Equal(t, want, e.dailySteps(p.slug), "sent again")
		e.again()
		assert.Equal(t, want, e.dailySteps(p.slug), "after the pass")
		assert.Equal(t, 1, e.count(tQuantity))
	})
}

// A day of a half hour offset an older release stored without a zone was filed the day before for a user who has
// none. Its start is right, so only the zone tells the copy sent again from the stored one.
func TestDateWithHalfHourOffsetGoesToItsDate(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.reg.Register(ultrahuman.New(ultrahuman.Options{}))
		job := e.upload(e.tenant, e.user, ultrahuman.Slug, ultrahuman.DataTypeMetrics, line(map[string]any{"date": "2026-01-10",
			"body": map[string]any{"data": map[string]any{"metric_data": []any{map[string]any{"type": "steps", "object": map[string]any{
				"day_start_timestamp": time.Date(2026, 1, 9, 18, 30, 0, 0, time.UTC).Unix(), "total": 9000, "values": []any{}}}}}}}))
		e.run(job)
		assert.Equal(t, []daySteps{{"2026-01-10", 9000}}, e.dailySteps(ultrahuman.Slug))
		e.filedIn("")
		require.Equal(t, []daySteps{{"2026-01-09", 9000}}, e.dailySteps(ultrahuman.Slug))
		e.run(job)
		assert.Equal(t, []daySteps{{"2026-01-10", 9000}}, e.dailySteps(ultrahuman.Slug))
		assert.Equal(t, 1, e.count(tQuantity))
	})
}

// A record with a time and no zone, sent again after the zone of the user changed, stays on the day it was filed:
// only a source that names its zone moves it.
func TestSupersededSampleWithoutZoneKeepsItsDay(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		at := time.Date(2026, 5, 10, 2, 0, 0, 0, time.UTC)
		e.register("whoop", func(connector.RawRecord) (model.MapResult, error) {
			return model.MapResult{QuantitySamples: []model.QuantitySample{{QuantityType: model.QTStepCount, Value: 100, Unit: "count",
				ExternalID: "c-1_step_count", StartDate: at, EndDate: at.Add(time.Hour), Replaceable: true, SupersedeMoved: true, ContentHash: "c-1"}}}, nil
		})
		e.setZone("America/Los_Angeles")
		job := e.upload(e.tenant, e.user, "whoop", "q", `{}`)
		e.run(job)
		require.Equal(t, []daySteps{{"2026-05-09", 100}}, e.dailySteps("whoop"))
		was := e.rowVersions(tQuantity)
		e.setZone("Asia/Tokyo")
		e.run(job)
		assert.Equal(t, was, e.rowVersions(tQuantity))
		assert.Equal(t, []daySteps{{"2026-05-09", 100}}, e.dailySteps("whoop"))
	})
}

// The day is sent again, or deleted by its provider, while the pass moves it: the new value replaces the moved
// row, and a deleted day does not come back.
func TestRestateDatesBesideAWrite(t *testing.T) {
	type meanwhile struct {
		line string
		want []string
	}
	eachUser(t, map[string]meanwhile{
		"sent again": {dayLine("2026-05-10", 9500), []string{"2026-05-10T07:00:00Z 9500"}},
		"deleted":    {line(map[string]any{"delete": "2026-05-10"}), nil},
	}, func(t *testing.T, e *env, c meanwhile) {
		ctx := context.Background()
		e.register("polar", func(r connector.RawRecord) (model.MapResult, error) {
			if id, ok := r.Fields["delete"].(string); ok {
				return model.MapResult{Deletions: []model.Deletion{{ExternalID: id}}}, nil
			}
			return dayMap(r)
		})
		e.run(e.upload(e.tenant, e.user, "polar", "activity", dayLine("2026-05-10", 9000)))
		e.setZone("America/Los_Angeles")
		job := e.upload(e.tenant, e.user, "polar", "activity", c.line)
		opts := e.opts()
		if e.clear {
			opts = e.clearOpts()
		}
		done := make(chan error, 1)
		_, err := e.restater().pass(ctx, []restateStep{{"dates", func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
			next, err := restateDates(ctx, tx, sc, after)
			if after == "" {
				go func() {
					_, err := ProcessWith(context.Background(), e.pool, e.rs, job, opts)
					done <- err
				}()
				require.Eventually(t, func() bool { return e.stored(`SELECT count(*) FROM pg_locks WHERE NOT granted`) > 0 },
					20*time.Second, 10*time.Millisecond)
			}
			return next, err
		}}})
		require.NoError(t, err)
		require.NoError(t, <-done)
		assert.Equal(t, c.want, e.starts())
		if c.want == nil {
			assert.Empty(t, e.dailySteps("polar"))
		} else {
			assert.Equal(t, []daySteps{{"2026-05-10", 9500}}, e.dailySteps("polar"))
		}
		if !e.clear {
			assert.Equal(t, e.expectedBuckets(), e.storedBuckets(""))
		}
	})
}

// A deletion that has not ended yet when the pass comes to the day: the pass waits for it and finds nothing.
func TestRestateDatesWaitsForADeletion(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		e.spans(time.Time{}, span("polar", "2026-05-10", time.UTC, 9000))
		e.setZone("America/Los_Angeles")
		tx, err := e.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = NewWriter(smallCopy).WriteAccumulated(ctx, tx, e.modeScope(e.user),
			&model.MapResult{Deletions: []model.Deletion{{Provider: "polar", ExternalID: "2026-05-10"}}})
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() {
			_, err := e.restater().pass(ctx, datesOnly)
			done <- err
		}()
		e.waitForLock()
		require.NoError(t, tx.Commit(ctx))
		require.NoError(t, <-done)
		assert.Empty(t, e.starts())
	})
}

// Old days sit in compressed chunks among many other samples: they move, and the rest stays as it is.
func TestRestateDatesInCompressedChunks(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		base := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC) // a chunk start
		many := points(4000, base)
		for i := range 5 {
			many = append(many, span("polar", base.AddDate(0, 0, i).Format(time.DateOnly), time.UTC, float64(1000+i)))
		}
		e.spans(time.Time{}, many...)
		e.compressQuantity()
		e.exec(`DO $$ BEGIN EXECUTE format(
			'ALTER DATABASE %I SET timescaledb.max_tuples_decompressed_per_dml_transaction = 500', current_database()); END $$`)
		e.pool.Reset() // new connections pick up the database setting
		e.setZone("Asia/Tokyo")
		assert.Equal(t, 1, e.pass())
		assert.Equal(t, 4005, e.count(tQuantity))
		assert.Equal(t, 5, e.stored(`SELECT count(*) FROM ohs_data.quantity_samples
			WHERE user_id = $1 AND provider = 'polar' AND tz = 'Asia/Tokyo' AND start_date AT TIME ZONE 'Asia/Tokyo' = (start_date AT TIME ZONE 'Asia/Tokyo')::date`, e.user))
		assert.Equal(t, []daySteps{{"2026-01-08", 1000}, {"2026-01-09", 1001}, {"2026-01-10", 1002}, {"2026-01-11", 1003}, {"2026-01-12", 1004}}, e.dailySteps("polar"))
	})
}

// Next to the cutoff of the retention the days are not derived again, so the dates whose own day is one of them
// stay where they are: no day that is derived loses its figure.
func TestRestateDatesLeavesWhatRetentionCuts(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		var samples []model.QuantitySample
		for i := 1; i <= 6; i++ {
			samples = append(samples, span("polar", fmt.Sprintf("2026-06-%02d", i), time.UTC, float64(100*i)))
		}
		e.spans(time.Time{}, samples...)
		e.filedIn("America/Los_Angeles")
		e.setZone("America/Los_Angeles")
		r := e.restater()
		r.now = func() time.Time { return time.Date(2026, 6, 11, 12, 30, 0, 0, time.UTC) }
		days := 10
		r.RetentionDays = func() int { return days }
		_, err := r.Pass(context.Background())
		require.NoError(t, err)
		assert.Equal(t, []string{"2026-06-01T00:00:00Z 100", "2026-06-02T00:00:00Z 200", "2026-06-03T00:00:00Z 300",
			"2026-06-04T07:00:00Z 400", "2026-06-05T07:00:00Z 500", "2026-06-06T07:00:00Z 600"}, e.starts())
		assert.Equal(t, []daySteps{{"2026-05-31", 100}, {"2026-06-01", 200}, {"2026-06-02", 300}, {"2026-06-03", 400},
			{"2026-06-04", 400}, {"2026-06-05", 500}, {"2026-06-06", 600}}, e.dailySteps("polar"))

		days = 0 // everything is kept
		e.again()
		assert.Equal(t, []daySteps{{"2026-06-01", 100}, {"2026-06-02", 200}, {"2026-06-03", 300}, {"2026-06-04", 400},
			{"2026-06-05", 500}, {"2026-06-06", 600}}, e.dailySteps("polar"))
	})
}

// A row that does not open stays where it is, with the others of its month. The pass goes past the month once a
// key cannot be the cause, and a later one moves it.
func TestRestateDatesLeavesARowThatDoesNotOpen(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.spans(time.Time{}, span("polar", "2026-05-10", time.UTC, 41234), span("polar", "2026-05-12", time.UTC, 200),
		span("polar", "2026-06-10", time.UTC, 300))
	flip := func() {
		e.exec(`UPDATE ohs_data.quantity_samples SET sealed = set_byte(sealed, length(sealed) - 1, get_byte(sealed, length(sealed) - 1) # 255)
			WHERE user_id = $1 AND external_id LIKE '2026-05-10%'`, e.user)
	}
	at := func() string {
		return e.asStored(`SELECT string_agg(to_char(start_date AT TIME ZONE 'UTC', 'MM-DD HH24'), ',' ORDER BY external_id) FROM ohs_data.quantity_samples WHERE user_id = $1`, e.user)
	}
	flip()
	e.setZone("America/Los_Angeles")
	logs := captureLogs(t)
	_, err := e.restater().pass(ctx, datesOnly)
	require.ErrorIs(t, err, vault.ErrOpen)
	assert.NotContains(t, err.Error()+logs.String(), "41234")
	assert.Equal(t, "05-10 00,05-12 00,06-10 00", at())
	e.exec(`UPDATE ohs_sync.restates SET retry_at = NULL, failed_at = failed_at - INTERVAL '11 minutes' WHERE user_id = $1`, e.user)
	_, err = e.restater().pass(ctx, datesOnly)
	require.NoError(t, err)
	assert.Equal(t, "05-10 00,05-12 00,06-10 07", at())
	assert.Equal(t, "dates 2026-05", e.asStored(`SELECT array_to_string(set_aside, ',') FROM ohs_sync.restates WHERE user_id = $1`, e.user))
	assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("restate: part set aside")))

	flip()
	e.again()
	assert.Equal(t, "05-10 07,05-12 07,06-10 07", at())
}

// Dates are moved before anything reads their days: a first zone moves the heart figures too.
func TestRestateDatesMovesTheHeartFigures(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		s := span("polar", "2026-01-10", time.UTC, 42)
		s.QuantityType, s.Unit, s.ExternalID = model.QTHRVRMSSD, "ms", "nightly_recharge_2026-01-10"
		e.spans(time.Time{}, s)
		e.filedIn("America/Los_Angeles")
		days := func() string {
			var v string
			require.NoError(t, e.read().QueryRow(context.Background(), `SELECT coalesce(string_agg(summary_date || ' ' || hrv_avg_ms, ',' ORDER BY summary_date), '')
				FROM ohs_data.daily_summaries WHERE user_id = $1`, e.user).Scan(&v))
			return v
		}
		require.Equal(t, "2026-01-10 42", days(), "Los Angeles counts it by its end, on the 10th at 15:59")
		e.setZone("Asia/Tokyo")
		_, err := e.restater().pass(context.Background(), datesOnly)
		require.NoError(t, err)
		assert.Equal(t, "2026-01-10 42", days())
		assert.Equal(t, []string{"2026-01-09T15:00:00Z 42"}, e.starts())
	})
}

func TestRestateDatesWithingsLegacyMidnight(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		loc := zoneOf(t, "America/Santiago")
		e.setZone("Asia/Tokyo") // never move the provider's date to the account zone
		a, b := span("withings", "2026-09-05", loc, 100), span("withings", "2026-09-06", loc, 200)
		a.Metadata = map[string]any{"timezone": loc.String()}
		b.Metadata = a.Metadata
		e.spans(time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC), a, b)
		e.again()
		assert.Equal(t, []daySteps{{"2026-09-05", 100}, {"2026-09-06", 200}}, e.dailySteps("withings"))
		assert.Equal(t, 2, e.stored(`SELECT count(*) FROM ohs_data.quantity_samples WHERE tenant_id=$1 AND user_id=$2 AND tz=$3 AND (start_date,end_date) IN (('2026-09-05 04:00:00Z'::timestamptz,'2026-09-06 03:59:59Z'::timestamptz),('2026-09-06 04:00:00Z','2026-09-07 02:59:59Z'))`, e.tenant, e.user, loc.String()))
		before := e.allVersions()
		e.again()
		assert.Equal(t, before, e.allVersions())
	})
}
