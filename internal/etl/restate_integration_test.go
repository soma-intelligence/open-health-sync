// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package etl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/restate"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

func (e *env) restater() *Restater {
	r := &Restater{Pool: e.pool, Vault: e.v, Share: 1, Delay: time.Millisecond, Every: time.Millisecond, Retry: time.Nanosecond}
	if e.clear {
		r.Vault = nil
	}
	return r
}

// pass makes a pass with the steps of this version.
func (e *env) pass() int {
	e.t.Helper()
	n, err := e.restater().Pass(context.Background())
	require.NoError(e.t, err)
	return n
}

// hcSteps is one Health Connect Steps record from an application and a device.
func hcSteps(id, start, end string, count float64, origin, device string) string {
	return line(map[string]any{"recordType": "Steps", "startTime": start, "endTime": end, "count": count,
		"metadata": map[string]any{"id": id, "dataOrigin": origin, "lastModifiedTime": end, "device": map[string]any{"type": device}}})
}

// hcSession is one Health Connect sleep or exercise session from a band.
func hcSession(kind, id, start, end string) string {
	f := map[string]any{"recordType": kind, "startTime": start, "endTime": end,
		"metadata": map[string]any{"id": id, "dataOrigin": "com.example.band", "lastModifiedTime": end, "device": map[string]any{"type": "fitness_band"}}}
	if kind == "ExerciseSession" {
		f["exerciseType"] = "running"
	} else {
		f["stages"] = []any{map[string]any{"startTime": start, "endTime": end, "stage": "light"}}
	}
	return line(f)
}

// asStored is one text read from the tables as they are stored, "" for NULL.
func (e *env) asStored(sql string, args ...any) string {
	e.t.Helper()
	var v *string
	require.NoError(e.t, e.pool.QueryRow(context.Background(), sql, args...).Scan(&v))
	if v == nil {
		return ""
	}
	return *v
}

// versions is what tells a rewritten row from an untouched one, over the tables
// the pass writes.
func (e *env) versions() string {
	e.t.Helper()
	var out string
	for _, table := range []string{tQuantity, tSleep, tWorkouts, "quantity_hourly_sealed"} {
		s := e.asStored(`SELECT string_agg(xmin::text || ctid::text, ',' ORDER BY xmin::text, ctid) FROM ohs_data.`+table+
			` WHERE user_id = $1`, e.user)
		out += table + ":" + s + "\n"
	}
	return out
}

// wornOf are the worn columns of a table's rows, by time.
func (e *env) wornOf(table string) string {
	e.t.Helper()
	return e.asStored(`SELECT string_agg(coalesce(worn::text, 'null'), ' ' ORDER BY `+sealTime[table]+`, external_id)
		FROM ohs_data.`+table+` WHERE user_id = $1`, e.user)
}

// A band's record stored as "not worn" is worn after the pass, and its hour with it; nothing else moves.
func TestRestateWorn(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(healthconnect.New())
	e.process(e.upload(e.tenant, e.user, "health_connect", "records",
		hcSteps("s-1", "2026-03-02T10:00:00Z", "2026-03-02T10:10:00Z", 400, "com.example.band", "fitness_band"),
		hcSteps("s-2", "2026-03-02T10:00:00Z", "2026-03-02T10:10:00Z", 300, "com.example.phone", "phone")))
	want := e.storedBuckets("com.example.band", "com.example.phone")
	// As version 0.6.0 stored them.
	e.exec(`UPDATE ohs_data.quantity_samples SET worn = false WHERE user_id = $1`, e.user)
	e.exec(`DELETE FROM ohs_data.quantity_hourly_sealed WHERE user_id = $1`, e.user)

	assert.Equal(t, 1, e.pass())
	assert.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM ohs_data.quantity_samples WHERE user_id = $1 AND worn`, e.user))
	assert.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM ohs_data.quantity_hourly_sealed WHERE user_id = $1 AND worn`, e.user))
	assert.Equal(t, 2, e.count("quantity_samples"))
	assert.Equal(t, want, e.storedBuckets("com.example.band", "com.example.phone"))

	assert.Zero(t, e.pass(), "a user who is up to date is not visited")
}

// A ring's day stored half before and half after the ring counted as worn is two streams, of which the merged
// statistics list one. The pass makes them one again.
func TestRestateWornJoinsTheDayOfARing(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.reg.Register(healthconnect.New())
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	breaths := func(id, at string, rate float64) string {
		return line(map[string]any{"recordType": "RespiratoryRate", "time": at, "rate": rate, "metadata": map[string]any{"id": id,
			"dataOrigin": "com.example.ring", "lastModifiedTime": at, "device": map[string]any{"type": "ring"}}})
	}
	e.process(e.upload(e.tenant, e.user, "health_connect", "records", breaths("r-1", "2026-03-02T10:00:00Z", 18)))
	e.exec(`UPDATE ohs_data.quantity_samples SET worn = false WHERE user_id = $1`, e.user)
	e.breathsBucketNotWorn("health_connect", "com_example_ring", "com.example.ring", at, 18)
	e.process(e.upload(e.tenant, e.user, "health_connect", "records", breaths("r-2", "2026-03-02T12:00:00Z", 14)))
	require.Equal(t, "false true", e.wornOf(tQuantity))

	sum := func() float64 {
		st, err := read.SampleStats(vault.NewContext(ctx, e.v), e.pool, e.tenant, e.user, read.StatsQuery{Type: model.QTRespiratoryRate,
			Interval: read.IntervalDay, Start: at, End: at.Add(time.Hour)})
		require.NoError(t, err)
		require.Len(t, st.Buckets, 1)
		return st.Buckets[0].Sum
	}
	require.EqualValues(t, 14, sum(), "before the pass, the half that is worn")
	assert.Equal(t, 1, e.pass())
	assert.EqualValues(t, 32, sum())
}

// Records of several months and of the three tables, clear and sealed, in chunks
// that are compressed: each is corrected whichever way it was wrong, and a second
// pass over them writes nothing.
func TestRestateWornEveryTable(t *testing.T) {
	eachMode(t, func(t *testing.T, e *env) {
		e.reg.Register(healthconnect.New())
		e.run(e.upload(e.tenant, e.user, "health_connect", "records",
			hcSteps("s-1", "2025-11-30T23:50:00Z", "2025-12-01T00:10:00Z", 400, "com.example.band", "fitness_band"),
			hcSteps("s-2", "2026-01-01T00:00:00Z", "2026-01-01T00:10:00Z", 300, "com.example.watchface", "phone"),
			hcSteps("s-3", "2026-03-02T10:00:00Z", "2026-03-02T10:10:00Z", 200, "com.example.band", "ring"),
			hcSession("SleepSession", "n-1", "2026-02-01T22:00:00Z", "2026-02-02T06:00:00Z"),
			hcSession("ExerciseSession", "w-1", "2026-04-02T10:00:00Z", "2026-04-02T11:00:00Z")))
		e.exec(`UPDATE ohs_data.quantity_samples SET worn = NOT worn WHERE user_id = $1`, e.user)
		e.exec(`UPDATE ohs_data.sleep_sessions SET worn = NULL WHERE user_id = $1`, e.user)
		e.exec(`UPDATE ohs_data.workouts SET worn = false WHERE user_id = $1`, e.user)
		require.Equal(t, "false true false", e.wornOf(tQuantity))
		e.exec(`SELECT compress_chunk(c, true) FROM show_chunks('ohs_data.quantity_samples') c`)

		assert.Equal(t, 1, e.pass())
		assert.Equal(t, "true false true", e.wornOf(tQuantity))
		assert.Equal(t, "true", e.wornOf(tSleep))
		assert.Equal(t, "true", e.wornOf(tWorkouts))
		if !e.clear {
			assert.Equal(t, e.expectedBuckets(), e.storedBuckets("com.example.band", "com.example.watchface"))
		}

		// The row versions cannot be read in a compressed chunk.
		e.exec(`SELECT decompress_chunk(c, true) FROM show_chunks('ohs_data.quantity_samples') c`)
		was := e.versions()
		require.NoError(t, restate.Request(context.Background(), e.pool, e.tenant, e.user))
		assert.Equal(t, 1, e.pass())
		assert.Equal(t, was, e.versions(), "a second pass writes nothing")
	})
}

// A pass that is cut goes on where it stopped; a request that comes during the turn
// of its user gives them another one.
func TestRestateResumes(t *testing.T) {
	e := newEnv(t)
	calls := []string{}
	fail, asks := true, true
	steps := []restateStep{{"one", func(_ context.Context, _ pgx.Tx, _ scope, after string) (string, error) {
		calls = append(calls, "one:"+after)
		switch after {
		case "":
			return "a", nil
		case "a":
			if fail {
				fail = false
				return "", errors.New("cut")
			}
			if asks {
				asks = false
				return "", restate.Request(context.Background(), e.pool, e.tenant, e.user)
			}
		}
		return "", nil
	}}}
	r := e.restater()
	_, err := r.pass(context.Background(), steps)
	require.Error(t, err)
	n, err := r.pass(context.Background(), steps)
	require.NoError(t, err)
	assert.Equal(t, 2, n, "one turn to end the pass that was cut, one for the request")
	assert.Equal(t, []string{"one:", "one:a", "one:a", "one:", "one:a"}, calls)
	n, err = r.pass(context.Background(), steps)
	require.NoError(t, err)
	assert.Zero(t, n)
}

// A request that comes while a cut pass waits to go on concerns the part that is
// done too: the user gets a pass of its own after it.
func TestRestateRequestBetweenTwoParts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var calls []string
	cut := true
	steps := []restateStep{
		{"one", func(_ context.Context, _ pgx.Tx, _ scope, after string) (string, error) {
			calls = append(calls, "one:"+after)
			return "", nil
		}},
		{"two", func(_ context.Context, _ pgx.Tx, _ scope, after string) (string, error) {
			calls = append(calls, "two:"+after)
			if cut {
				return "", errors.New("cut")
			}
			return "", nil
		}},
	}
	r := e.restater()
	_, err := r.pass(ctx, steps)
	require.Error(t, err)
	cut = false
	require.NoError(t, restate.Request(ctx, e.pool, e.tenant, e.user))
	for _, want := range []int{2, 0} {
		n, err := r.pass(ctx, steps)
		require.NoError(t, err)
		assert.Equal(t, want, n)
	}
	assert.Equal(t, []string{"one:", "two:", "two:", "one:", "two:"}, calls)
}

// A pass cut under older rules starts again: the newer ones may have a step before
// the one it had reached.
func TestRestateStartsAgainUnderNewRules(t *testing.T) {
	e := newEnv(t)
	e.exec(`INSERT INTO ohs_sync.restates (tenant_id, user_id, pass_rules, started_at, step, after)
		VALUES ($1, $2, $3, now(), 'two', 'b')`, e.tenant, e.user, restateRules-1)
	var calls []string
	step := func(name string) restateStep {
		return restateStep{name, func(_ context.Context, _ pgx.Tx, _ scope, after string) (string, error) {
			calls = append(calls, name+":"+after)
			return "", nil
		}}
	}
	n, err := e.restater().pass(context.Background(), []restateStep{step("one"), step("two")})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"one:", "two:"}, calls)
}

// The work of a part and its place are one transaction: a part that fails leaves
// neither.
func TestRestateFailedPartLeavesNothing(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(healthconnect.New())
	e.process(e.upload(e.tenant, e.user, "health_connect", "records",
		hcSteps("s-1", "2026-02-02T10:00:00Z", "2026-02-02T10:10:00Z", 400, "com.example.band", "fitness_band"),
		hcSteps("s-2", "2026-03-02T10:00:00Z", "2026-03-02T10:10:00Z", 300, "com.example.band", "fitness_band")))
	e.exec(`UPDATE ohs_data.quantity_samples SET worn = false WHERE user_id = $1`, e.user)
	cut := []restateStep{{"worn", func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
		next, err := restateWorn(ctx, tx, sc, after)
		if err == nil && after != "" {
			err = errors.New("cut")
		}
		return next, err
	}}}
	_, err := e.restater().pass(context.Background(), cut)
	require.Error(t, err)
	assert.Equal(t, "true false", e.wornOf(tQuantity))
	assert.Equal(t, "worn 2026-02", e.asStored(`SELECT step || ' ' || after FROM ohs_sync.restates WHERE user_id = $1`, e.user))

	assert.Equal(t, 1, e.pass())
	assert.Equal(t, "true true", e.wornOf(tQuantity))
	assert.Equal(t, 2, e.count("quantity_samples"))
}

// Two processes at once: the second does nothing, and neither fails.
func TestRestateOneProcessAtATime(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	inside := false
	steps := []restateStep{{"one", func(context.Context, pgx.Tx, scope, string) (string, error) {
		inside = true
		n, err := e.restater().Pass(ctx)
		assert.NoError(t, err)
		assert.Zero(t, n)
		return "", nil
	}}}
	n, err := e.restater().pass(ctx, steps)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.True(t, inside)
}

// A process that lost the lock leaves the user to the one that went on: its place
// does not come back over a pass that ended.
func TestRestateLeavesAUserAnotherProcessFinished(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	steps := []restateStep{{"one", func(_ context.Context, _ pgx.Tx, _ scope, after string) (string, error) {
		switch after {
		case "":
			return "a", nil
		case "b":
			return "", nil
		}
		e.exec(`UPDATE ohs_sync.restates SET rules = $2, step = '', after = '', started_at = NULL WHERE user_id = $1`, e.user, restateRules)
		return "b", nil
	}}}
	n, err := e.restater().pass(ctx, steps)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, fmt.Sprintf("%d||", restateRules), e.asStored(`SELECT rules || '|' || step || '|' || after FROM ohs_sync.restates WHERE user_id = $1`, e.user))
}

// A user under deletion is left alone, whether the deletion started before the
// pass or between two parts of it, and nothing of the pass is left of them.
func TestRestateLeavesADeletedUserAlone(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	gone, late := e.newUser(e.tenant), e.newUser(e.tenant)
	e.exec(`UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, gone)
	// Their keys go first, as the deletion worker does.
	e.exec(`DELETE FROM ohs_core.vault_keys WHERE user_id = $1`, gone)
	var seen []uuid.UUID
	steps := []restateStep{{"one", func(_ context.Context, _ pgx.Tx, sc scope, after string) (string, error) {
		seen = append(seen, sc.user)
		if after == "" {
			return "a", nil
		}
		return "", nil
	}}, {"two", func(_ context.Context, _ pgx.Tx, sc scope, _ string) (string, error) {
		seen = append(seen, sc.user)
		return "", nil
	}}}
	// The deletion of late ends while the first user is treated: after the list,
	// before the turn of late.
	first := steps[0].run
	steps[0].run = func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
		if sc.user == e.user && after == "" {
			e.exec(`DELETE FROM ohs_core.vault_keys WHERE user_id = $1`, late)
			e.exec(`DELETE FROM ohs_core.end_users WHERE id = $1`, late)
		}
		return first(ctx, tx, sc, after)
	}
	n, err := e.restater().pass(ctx, steps)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []uuid.UUID{e.user, e.user, e.user}, seen)
	assert.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM ohs_sync.restates`))

	// A deletion that starts while a part runs waits for it, and the next part
	// finds the user gone.
	require.NoError(t, restate.Request(ctx, e.pool, e.tenant, e.user))
	seen = nil
	deleted := make(chan error, 1)
	steps[0].run = func(_ context.Context, _ pgx.Tx, sc scope, _ string) (string, error) {
		seen = append(seen, sc.user)
		go func() {
			_, err := e.pool.Exec(ctx, `UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, sc.user)
			deleted <- err
		}()
		require.Eventually(t, func() bool {
			return e.stored(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE 'UPDATE ohs_core.end_users%'
				AND datname = current_database()`) == 1
		}, 20*time.Second, 5*time.Millisecond)
		return "a", nil
	}
	n, err = e.restater().pass(ctx, steps)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, []uuid.UUID{e.user}, seen)
	require.NoError(t, <-deleted)

	require.NoError(t, restate.Request(ctx, e.pool, e.tenant, gone))
	assert.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM ohs_sync.restates`), "a request writes nothing for them")
}

// A user who misses their keys fails, is named in one log line without anything of
// their records, and does not keep the next user from their turn.
func TestRestateGoesOnPastAUserWithoutKeys(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(healthconnect.New())
	broken := e.user
	record := hcSteps("s-1", "2026-03-02T10:00:00Z", "2026-03-02T10:10:00Z", 41234, "com.example.band", "fitness_band")
	e.process(e.upload(e.tenant, broken, "health_connect", "records", record))
	e.exec(`DELETE FROM ohs_core.vault_keys WHERE user_id = $1`, broken)
	e.user = e.newUser(e.tenant)
	e.process(e.upload(e.tenant, e.user, "health_connect", "records", record))
	e.exec(`UPDATE ohs_data.quantity_samples SET worn = false`)

	logs := captureLogs(t)
	// A vault without the keys of the user in its cache, as after a start.
	r := e.restater()
	r.Vault = e.freshVault()
	n, err := r.Pass(context.Background())
	require.ErrorIs(t, err, errRestateUsers)
	assert.Equal(t, 1, n)
	assert.Equal(t, "true", e.wornOf(tQuantity))
	assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("restate: user failed")))
	assert.Contains(t, logs.String(), broken.String())
	assert.Contains(t, logs.String(), "step="+restateSteps[0].name, "the step they are at, although nothing could start")
	assert.NotContains(t, logs.String(), "41234")
	assert.NotContains(t, logs.String(), "com.example.band")
}

// An upload of the same hour processed while the pass has the user's samples waits
// for it, and both counts are in the bucket.
func TestRestateBesideAnUpload(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(healthconnect.New())
	ctx := context.Background()
	steps := func(id string, minute int, n float64) string {
		return hcSteps(id, fmt.Sprintf("2026-03-02T10:%02d:00Z", minute), fmt.Sprintf("2026-03-02T10:%02d:00Z", minute+5), n, "com.example.band", "fitness_band")
	}
	e.process(e.upload(e.tenant, e.user, "health_connect", "records", steps("s-1", 0, 400)))
	e.exec(`UPDATE ohs_data.quantity_samples SET worn = false WHERE user_id = $1`, e.user)
	job := e.upload(e.tenant, e.user, "health_connect", "records", steps("s-2", 20, 50))

	done := make(chan error, 1)
	beside := []restateStep{{"worn", func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
		next, err := restateWorn(ctx, tx, sc, after)
		if after == "" {
			go func() {
				_, err := ProcessWith(context.Background(), e.pool, e.rs, job, e.opts())
				done <- err
			}()
			// The upload is at the lock of the samples before this part ends.
			require.Eventually(t, func() bool {
				return e.stored(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`) > 0
			}, 20*time.Second, 10*time.Millisecond)
		}
		return next, err
	}}}
	n, err := e.restater().pass(ctx, beside)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.NoError(t, <-done)
	assert.Equal(t, "true true", e.wornOf(tQuantity))
	got := e.storedBuckets("com.example.band")
	assert.Equal(t, e.expectedBuckets(), got)
	require.Len(t, got, 1)
	for _, s := range got {
		assert.Equal(t, 450.0, s.sum)
	}
}

// The zone learnt from an upload asks for a pass when it is the first, and only then.
func TestFirstZoneAsksForAPass(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sc := scope{tenant: e.tenant, user: e.user}
	requested := func() bool {
		return e.stored(`SELECT count(*) FROM ohs_sync.restates WHERE user_id = $1 AND requested_at IS NOT NULL`, e.user) == 1
	}
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	require.NoError(t, learnUserZone(ctx, e.pool, sc, zoneSeen{name: "Europe/Paris", at: at}))
	assert.True(t, requested())
	assert.Equal(t, 1, e.pass())
	assert.False(t, requested())
	require.NoError(t, learnUserZone(ctx, e.pool, sc, zoneSeen{name: "Asia/Tokyo", at: at.Add(time.Hour)}))
	zone, _ := e.userZone()
	assert.Equal(t, "Asia/Tokyo", zone)
	assert.False(t, requested())
}

// Run goes on until its context ends, and takes the requests that come meanwhile.
func TestRestateRun(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.restater().Run(ctx) }()
	upToDate := func() bool {
		return e.stored(`SELECT count(*) FROM ohs_sync.restates WHERE user_id = $1 AND rules = $2 AND requested_at IS NULL`, e.user, restateRules) == 1
	}
	require.Eventually(t, upToDate, 20*time.Second, 10*time.Millisecond)
	require.NoError(t, restate.Request(ctx, e.pool, e.tenant, e.user))
	require.Eventually(t, upToDate, 20*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
}

// captureLogs collects what is logged until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	var logs bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	return &logs
}

// A record that does not open keeps its part from being done. Once that lasted
// longer than a key can be cached, the part is set aside, noted, and the pass goes
// on. The next pass tries it again.
func TestRestateSetsAsideAPartThatDoesNotOpen(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.reg.Register(healthconnect.New())
	e.process(e.upload(e.tenant, e.user, "health_connect", "records",
		hcSteps("s-1", "2026-02-02T10:00:00Z", "2026-02-02T10:10:00Z", 400, "com.example.band", "fitness_band"),
		hcSteps("s-2", "2026-03-02T10:00:00Z", "2026-03-02T10:10:00Z", 300, "com.example.band", "fitness_band")))
	e.exec(`UPDATE ohs_data.quantity_samples SET worn = false WHERE user_id = $1`, e.user)
	flip := func() {
		e.exec(`UPDATE ohs_data.quantity_samples SET sealed = set_byte(sealed, length(sealed) - 1, get_byte(sealed, length(sealed) - 1) # 255)
			WHERE user_id = $1 AND start_date < '2026-03-01'`, e.user)
	}
	aside := func() string {
		return e.asStored(`SELECT array_to_string(set_aside, ',') FROM ohs_sync.restates WHERE user_id = $1`, e.user)
	}
	flip()

	logs := captureLogs(t)
	// The step of the days finds the same record, after the one of worn.
	for _, before := range []string{"", "worn 2026-02"} {
		for range 2 {
			_, err := e.restater().Pass(ctx)
			require.ErrorIs(t, err, vault.ErrOpen, "the key can still be an old one from the cache")
			require.Equal(t, before, aside())
			e.exec(`UPDATE ohs_sync.restates SET retry_at = NULL WHERE user_id = $1`, e.user)
		}
		e.exec(`UPDATE ohs_sync.restates SET failed_at = failed_at - INTERVAL '11 minutes' WHERE user_id = $1`, e.user)
		if before == "" {
			_, err := e.restater().Pass(ctx)
			require.ErrorIs(t, err, vault.ErrOpen)
			e.exec(`UPDATE ohs_sync.restates SET retry_at = NULL WHERE user_id = $1`, e.user)
		}
	}
	assert.Equal(t, 1, e.pass())
	assert.Equal(t, "worn 2026-02,days health_connect|2026-02", aside())
	assert.Equal(t, "false true", e.wornOf(tQuantity))
	assert.Equal(t, 2, bytes.Count(logs.Bytes(), []byte("restate: part set aside")))
	assert.NotContains(t, logs.String(), "2026-02 ")
	assert.Zero(t, e.pass(), "the user is up to date")

	flip()
	require.NoError(t, restate.Request(ctx, e.pool, e.tenant, e.user))
	assert.Equal(t, 1, e.pass())
	assert.Empty(t, aside())
	assert.Equal(t, "true true", e.wornOf(tQuantity))
}

// Any other failure is tried again later and later, and its part never set aside.
// A request tries at once.
func TestRestateBacksOff(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	calls := 0
	steps := []restateStep{{"one", func(context.Context, pgx.Tx, scope, string) (string, error) {
		calls++
		return "", errors.New("cut")
	}}}
	r := e.restater()
	r.Retry = time.Hour
	wait := func() time.Duration {
		var d time.Duration
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT retry_at - clock_timestamp() FROM ohs_sync.restates WHERE user_id = $1`, e.user).Scan(&d))
		return d
	}
	for i, want := range []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour} {
		_, err := r.pass(ctx, steps)
		require.Error(t, err)
		require.InDelta(t, want.Seconds(), wait().Seconds(), 60)
		n, err := r.pass(ctx, steps)
		require.NoError(t, err)
		require.Zero(t, n)
		require.Equal(t, i+1, calls, "not before its time")
		e.exec(`UPDATE ohs_sync.restates SET retry_at = now(), failed_at = failed_at - INTERVAL '1 day' WHERE user_id = $1`, e.user)
	}
	_, err := r.pass(ctx, steps)
	require.Error(t, err)
	require.NoError(t, restate.Request(ctx, e.pool, e.tenant, e.user))
	_, err = r.pass(ctx, steps)
	require.Error(t, err)
	assert.Equal(t, 7, calls)
	assert.Equal(t, "0", e.asStored(`SELECT cardinality(set_aside)::text FROM ohs_sync.restates WHERE user_id = $1`, e.user))
}

// A user the first pass has not reached yet does not wait for their place in it when they ask, and is then no
// longer due. Asking again gives them the turn of the list too, no more.
func TestRestateServesARequestBeforeTheFirstTurn(t *testing.T) {
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("again %t", again), func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			second, asks := e.newUser(e.tenant), e.newUser(e.tenant)
			var seen []uuid.UUID
			steps := []restateStep{{"one", func(_ context.Context, _ pgx.Tx, sc scope, _ string) (string, error) {
				seen = append(seen, sc.user)
				if again || len(seen) == 1 {
					return "", restate.Request(ctx, e.pool, e.tenant, asks)
				}
				return "", nil
			}}}
			r := e.restater()
			r.page = 1
			_, err := r.pass(ctx, steps)
			require.NoError(t, err)
			want := []uuid.UUID{e.user, asks, second}
			if again {
				want = append(want, asks)
			}
			assert.Equal(t, want, seen)
		})
	}
}

// A user who only asked for a pass does not wait for the end of a first pass over
// everyone: their turn comes before the next page. One who asks again and again gets
// one such turn, and the one of the list of everyone, so the pass ends.
func TestRestateServesRequestsBetweenPages(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	second, asks := e.newUser(e.tenant), e.newUser(e.tenant)
	e.exec(`INSERT INTO ohs_sync.restates (tenant_id, user_id, rules) VALUES ($1, $2, $3)`, e.tenant, asks, restateRules)
	var seen []uuid.UUID
	steps := []restateStep{{"one", func(_ context.Context, _ pgx.Tx, sc scope, _ string) (string, error) {
		seen = append(seen, sc.user)
		return "", restate.Request(ctx, e.pool, e.tenant, asks)
	}}}
	r := e.restater()
	r.page = 1
	n, err := r.pass(ctx, steps)
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Equal(t, []uuid.UUID{e.user, asks, second, asks}, seen)

	// They asked again meanwhile: before the first page too.
	seen = nil
	e.exec(`UPDATE ohs_sync.restates SET rules = $2 WHERE user_id <> $1`, asks, restateRules-1)
	n, err = r.pass(ctx, steps)
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Equal(t, []uuid.UUID{asks, e.user, second, asks}, seen)
}

// A user whose turn in a first pass is over and who then saves a new order does not
// wait for the end of the pass.
func TestRestateServesARequestAfterTheTurn(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	second, third := e.newUser(e.tenant), e.newUser(e.tenant)
	var seen []uuid.UUID
	r := e.restater()
	r.page = 1
	n, err := r.pass(ctx, []restateStep{{"one", func(_ context.Context, _ pgx.Tx, sc scope, _ string) (string, error) {
		seen = append(seen, sc.user)
		if sc.user == second {
			return "", restate.Request(ctx, e.pool, e.tenant, e.user)
		}
		return "", nil
	}}})
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Equal(t, []uuid.UUID{e.user, second, e.user, third}, seen)
}

// After a request for everyone, a user who saves an order comes before those who
// only wait for the request of the operator, and nobody has a turn for nothing.
func TestRestateServesTheLatestRequestFirst(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	users := []uuid.UUID{e.user, e.newUser(e.tenant), e.newUser(e.tenant), e.newUser(e.tenant)}
	_, err := restate.RequestAll(ctx, e.pool)
	require.NoError(t, err)
	for i, u := range users {
		e.exec(`UPDATE ohs_sync.restates SET rules = $2, requested_at = clock_timestamp() - make_interval(mins => $3) WHERE user_id = $1`,
			u, restateRules, 10-i)
	}
	saves := users[2]
	var seen []uuid.UUID
	r := e.restater()
	r.page = 1
	n, err := r.pass(ctx, []restateStep{{"one", func(_ context.Context, _ pgx.Tx, sc scope, _ string) (string, error) {
		if seen = append(seen, sc.user); len(seen) == 1 {
			return "", restate.Request(ctx, e.pool, e.tenant, saves)
		}
		return "", nil
	}}})
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	// Each page has one who asked, latest first, then one of the list of everyone.
	assert.Equal(t, []uuid.UUID{users[3], users[0], saves, users[1]}, seen)
}

// A user who failed waits for the next pass, also when they ask again.
func TestRestateFailedUserHasOneTurn(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	second, third := e.newUser(e.tenant), e.newUser(e.tenant)
	var seen []uuid.UUID
	r := e.restater()
	r.page = 1
	n, err := r.pass(ctx, []restateStep{{"one", func(_ context.Context, _ pgx.Tx, sc scope, _ string) (string, error) {
		seen = append(seen, sc.user)
		if sc.user == e.user {
			return "", errors.New("broken")
		}
		e.exec(`UPDATE ohs_sync.restates SET rules = $2 WHERE user_id = $1`, e.user, restateRules)
		return "", restate.Request(ctx, e.pool, e.tenant, e.user)
	}}})
	require.ErrorIs(t, err, errRestateUsers)
	assert.Equal(t, 2, n)
	assert.Equal(t, []uuid.UUID{e.user, second, third}, seen)
}

// closedPart is a step whose part does not open.
func closedPart(part *string, before func()) []restateStep {
	return []restateStep{{"one", func(context.Context, pgx.Tx, scope, string) (string, error) {
		before()
		return "", asideOnOpen(vault.ErrOpen, *part, "")
	}}}
}

// failure is what the row of e.user says of the last failure.
func (e *env) failure() string {
	e.t.Helper()
	return e.asStored(`SELECT concat_ws('/', attempts, failed_part, failed_at IS NOT NULL, retry_at IS NOT NULL, array_to_string(set_aside, ','))
		FROM ohs_sync.restates WHERE user_id = $1`, e.user)
}

// The time a part has not opened for is that of the part: another one that fails
// next, for a key that rotated, has a time of its own.
func TestRestateTimesEachPartThatDoesNotOpen(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	part := "2026-03"
	steps := closedPart(&part, func() {})
	_, err := e.restater().pass(ctx, steps)
	require.ErrorIs(t, err, vault.ErrOpen)
	assert.Equal(t, "1/one 2026-03/t/t/", e.failure())
	e.exec(`UPDATE ohs_sync.restates SET failed_at = failed_at - INTERVAL '11 minutes' WHERE user_id = $1`, e.user)

	part = "2026-02"
	_, err = e.restater().pass(ctx, steps)
	require.ErrorIs(t, err, vault.ErrOpen, "the part fails for the first time")
	assert.Equal(t, "2/one 2026-02/t/t/", e.failure())

	e.exec(`UPDATE ohs_sync.restates SET failed_at = failed_at - INTERVAL '11 minutes' WHERE user_id = $1`, e.user)
	n, err := e.restater().pass(ctx, steps)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "0//f/f/one 2026-02", e.failure())
}

// A process that lost the lock notes no failure on a user another one finished or
// started over.
func TestRestateNotesNoFailureOnAUserTaken(t *testing.T) {
	for name, started := range map[string]string{"finished": "NULL", "started over": "clock_timestamp()"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			part := "2026-03"
			n, err := e.restater().pass(context.Background(), closedPart(&part, func() {
				e.exec(`UPDATE ohs_sync.restates SET rules = $2, step = '', after = '', started_at = `+started+` WHERE user_id = $1`,
					e.user, restateRules)
			}))
			require.NoError(t, err, "the user is left to the other process")
			assert.Zero(t, n)
			assert.Equal(t, "0//f/f/", e.failure())
		})
	}
}

// The keys of an attempt are those of its start: a long one that starts while an old
// key can still be cached sets nothing aside, however late it ends.
func TestRestateTimesAnAttemptFromItsStart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	part, before := "2026-03", func() {}
	steps := closedPart(&part, func() { before() })
	_, err := e.restater().pass(ctx, steps)
	require.ErrorIs(t, err, vault.ErrOpen)

	before = func() {
		e.exec(`UPDATE ohs_sync.restates SET failed_at = clock_timestamp() - make_interval(secs => $2) WHERE user_id = $1`,
			e.user, (e.v.CacheTTL() - 500*time.Millisecond).Seconds())
		time.Sleep(time.Second)
	}
	_, err = e.restater().pass(ctx, steps)
	require.ErrorIs(t, err, vault.ErrOpen, "the key was read before the time was over")

	before = func() {}
	n, err := e.restater().pass(ctx, steps)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "0//f/f/one 2026-03", e.failure())
}

// A month with many samples is done in days, so that no transaction holds too much.
func TestRestateWornCutsADenseMonth(t *testing.T) {
	e := newEnv(t)
	e.reg.Register(healthconnect.New())
	var lines []string
	for i, at := range []string{"2026-03-01T10", "2026-03-01T11", "2026-03-05T10", "2026-03-05T23", "2026-03-31T23", "2026-04-02T10"} {
		lines = append(lines, hcSteps(fmt.Sprintf("s-%d", i), at+":00:00Z", at+":10:00Z", 100, "com.example.band", "fitness_band"))
	}
	e.process(e.upload(e.tenant, e.user, "health_connect", "records", lines...))
	e.exec(`UPDATE ohs_data.quantity_samples SET worn = false WHERE user_id = $1`, e.user)
	was := wornDense
	wornDense = 2
	t.Cleanup(func() { wornDense = was })
	var parts []string
	n, err := e.restater().pass(context.Background(), []restateStep{{"worn", func(ctx context.Context, tx pgx.Tx, sc scope, after string) (string, error) {
		next, err := restateWorn(ctx, tx, sc, after)
		parts = append(parts, next)
		return next, err
	}}})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"2026-03-01", "2026-03-05", "2026-03", "2026-04", ""}, parts)
	assert.Equal(t, "true true true true true true", e.wornOf(tQuantity))
	assert.Equal(t, e.expectedBuckets(), e.storedBuckets("com.example.band"))
}
