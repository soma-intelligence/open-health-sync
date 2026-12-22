// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package apprecord_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/apprecord"
	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

const journal = "journal"

// env is one user of one tenant. ctx carries the vault when the env has one,
// as a request of the API does.
type env struct {
	t            *testing.T
	ctx          context.Context
	pool         *pgxpool.Pool
	store        *tenant.Store
	tenant, user uuid.UUID
}

func setup(t *testing.T, sealed bool) *env {
	t.Helper()
	ctx := context.Background()
	pool, err := db.Open(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	ts := tenant.New(pool)
	if sealed {
		p, err := vault.OpenProvider(ctx, config.Vault{Provider: "local", RootKey: bytes.Repeat([]byte{3}, 32)})
		require.NoError(t, err)
		v := vault.New(pool, p, vault.Options{CanOpen: true})
		ts = ts.WithVault(v)
		ctx = vault.NewContext(ctx, v)
	}
	ten, _, err := ts.CreateTenant(ctx, "records")
	require.NoError(t, err)
	e := &env{t: t, ctx: ctx, pool: pool, store: ts, tenant: ten.ID}
	e.user = e.newUser("record-user")
	return e
}

func (e *env) newUser(ref string) uuid.UUID {
	e.t.Helper()
	u, err := e.store.CreateUser(e.ctx, e.tenant, ref)
	require.NoError(e.t, err)
	return u.ID
}

func doc(s string) json.RawMessage { return json.RawMessage(s) }

func (e *env) push(collection string, changes ...apprecord.Change) []apprecord.Outcome {
	e.t.Helper()
	out, err := apprecord.Push(e.ctx, e.pool, e.tenant, e.user, collection, changes)
	require.NoError(e.t, err)
	require.Len(e.t, out, len(changes))
	return out
}

func (e *env) list(collection string, q apprecord.Query) apprecord.Page {
	e.t.Helper()
	p, err := apprecord.List(e.ctx, e.pool, e.tenant, e.user, collection, q)
	require.NoError(e.t, err)
	return p
}

func after(n int64) apprecord.Query { return apprecord.Query{After: &n} }

// both runs fn on an instance with no vault and on one with a vault: the
// store answers the same.
func both(t *testing.T, fn func(t *testing.T, e *env)) {
	for name, sealed := range map[string]bool{"clear": false, "sealed": true} {
		t.Run(name, func(t *testing.T) { fn(t, setup(t, sealed)) })
	}
}

func applied(id uuid.UUID, revision int64) apprecord.Outcome {
	return apprecord.Outcome{ID: id, Outcome: apprecord.Applied, Revision: revision}
}

// Two devices of one person: the second to write a record gets the first
// one's version back, writes on top of it, and each reads only what changed.
func TestTwoDevicesStayInStep(t *testing.T) {
	both(t, func(t *testing.T, e *env) {
		a, b := uuid.New(), uuid.New()
		first := e.push(journal,
			apprecord.Change{ID: a, Payload: doc(`{"note":"slept well"}`)},
			apprecord.Change{ID: b, Payload: doc(`{"note":"long run"}`)})
		assert.Equal(t, []apprecord.Outcome{applied(a, 1), applied(b, 2)}, first)

		page := e.list(journal, apprecord.Query{})
		require.Len(t, page.Records, 2)
		assert.Equal(t, a, page.Records[0].ID)
		assert.JSONEq(t, `{"note":"slept well"}`, string(page.Records[0].Payload))
		assert.False(t, page.HasMore)
		assert.EqualValues(t, 2, page.NextAfter)
		assert.Empty(t, e.list(journal, after(2)).Records, "nothing new")
		assert.EqualValues(t, 2, e.list(journal, after(2)).NextAfter, "the cursor stays")

		// The phone edits a; the watch, still at revision 1, edits it too.
		assert.Equal(t, applied(a, 3), e.push(journal, apprecord.Change{ID: a, Base: 1, Payload: doc(`{"note":"slept very well"}`)})[0])
		late := e.push(journal, apprecord.Change{ID: a, Base: 1, Payload: doc(`{"note":"slept badly"}`)})[0]
		assert.Equal(t, apprecord.Conflict, late.Outcome)
		require.NotNil(t, late.Record)
		assert.EqualValues(t, 3, late.Record.Revision)
		assert.JSONEq(t, `{"note":"slept very well"}`, string(late.Record.Payload))
		assert.Equal(t, applied(a, 4), e.push(journal, apprecord.Change{ID: a, Base: 3, Payload: doc(`{"note":"merged"}`)})[0])

		// The other device reads the one record that moved.
		page = e.list(journal, after(2))
		require.Len(t, page.Records, 1)
		assert.EqualValues(t, 4, page.Records[0].Revision)
		assert.JSONEq(t, `{"note":"merged"}`, string(page.Records[0].Payload))
	})
}

// A push whose answer was lost is sent again as it was: every change is
// answered applied at the revision it took, and nothing is written.
func TestAPushSentAgainChangesNothing(t *testing.T) {
	both(t, func(t *testing.T, e *env) {
		a, b := uuid.New(), uuid.New()
		e.push(journal, apprecord.Change{ID: b, Payload: doc(`{"n":1}`)})
		changes := []apprecord.Change{
			{ID: a, Payload: doc(`{"b":1e1,"a":"é"}`)},
			{ID: b, Base: 1, Deleted: true},
		}
		want := []apprecord.Outcome{applied(a, 2), applied(b, 3)}
		assert.Equal(t, want, e.push(journal, changes...))
		changes[0].Payload = doc(`{ "a": "é", "b": 10 }`) // the same document
		assert.Equal(t, want, e.push(journal, changes...))
		assert.EqualValues(t, 3, e.list(journal, apprecord.Query{}).NextAfter)
	})
}

func TestADeletionIsListedWithoutItsDocument(t *testing.T) {
	both(t, func(t *testing.T, e *env) {
		id := uuid.New()
		e.push(journal, apprecord.Change{ID: id, Payload: doc(`{"note":"private"}`)})
		// The document a device sends along with a deletion is not kept.
		assert.Equal(t, applied(id, 2), e.push(journal, apprecord.Change{ID: id, Base: 1, Deleted: true, Payload: doc(`{"note":"private"}`)})[0])
		page := e.list(journal, after(1))
		require.Len(t, page.Records, 1)
		assert.True(t, page.Records[0].Deleted)
		assert.Nil(t, page.Records[0].Payload)
		var payloads int
		require.NoError(t, e.pool.QueryRow(e.ctx, `SELECT count(payload) FROM ohs_data.app_records`).Scan(&payloads))
		assert.Zero(t, payloads)

		// Another device edits the record it has not seen deleted.
		edit := e.push(journal, apprecord.Change{ID: id, Base: 1, Payload: doc(`{"note":"edited"}`)})[0]
		assert.Equal(t, apprecord.Conflict, edit.Outcome)
		assert.True(t, edit.Record.Deleted)
		// On top of the deletion it brings the record back.
		assert.Equal(t, applied(id, 3), e.push(journal, apprecord.Change{ID: id, Base: 2, Payload: doc(`{"note":"edited"}`)})[0])
		assert.False(t, e.list(journal, after(2)).Records[0].Deleted)
	})
}

// A base the server does not have is a conflict with an absent record, at
// revision 0, which the device may then create.
func TestABaseOfAnUnknownRecordIsAConflict(t *testing.T) {
	e := setup(t, false)
	id := uuid.New()
	out := e.push(journal, apprecord.Change{ID: id, Base: 7, Payload: doc(`{}`)})[0]
	assert.Equal(t, apprecord.Outcome{ID: id, Outcome: apprecord.Conflict, Record: &apprecord.Record{ID: id, Deleted: true}}, out)
	assert.Equal(t, applied(id, 1), e.push(journal, apprecord.Change{ID: id, Payload: doc(`{}`)})[0])
}

// One document that cannot be stored is refused alone.
func TestARejectedChangeDoesNotHoldBackTheOthers(t *testing.T) {
	both(t, func(t *testing.T, e *env) {
		bad, good := uuid.New(), uuid.New()
		out := e.push(journal, apprecord.Change{ID: bad, Payload: doc(`{"a":"private words\u0000"}`)},
			apprecord.Change{ID: good, Payload: doc(`{"a":1}`)})
		assert.Equal(t, apprecord.Rejected, out[0].Outcome)
		assert.NotContains(t, out[0].Reason, "private words")
		assert.Equal(t, applied(good, 1), out[1])
		require.Len(t, e.list(journal, apprecord.Query{}).Records, 1)
	})
}

func TestPagesFollowTheRevisions(t *testing.T) {
	both(t, func(t *testing.T, e *env) {
		var want []uuid.UUID
		for i := range 25 {
			id := uuid.New()
			want = append(want, id)
			e.push(journal, apprecord.Change{ID: id, Payload: doc(fmt.Sprintf(`{"n":%d}`, i))})
		}
		var got []uuid.UUID
		q := apprecord.Query{Limit: 10}
		for {
			p := e.list(journal, q)
			for _, r := range p.Records {
				got = append(got, r.ID)
			}
			if !p.HasMore {
				break
			}
			require.Len(t, p.Records, 10)
			q.After = &p.NextAfter
		}
		assert.Equal(t, want, got)
		assert.False(t, e.list(journal, apprecord.Query{Limit: 25}).HasMore, "a full last page is the last")
	})
}

// A page of large documents ends before its limit, and the next one goes on.
func TestALargePageEndsEarly(t *testing.T) {
	e := setup(t, false)
	big := doc(`{"a":"` + strings.Repeat("x", 120<<10) + `"}`)
	for range 5 {
		var changes []apprecord.Change
		for range 8 {
			changes = append(changes, apprecord.Change{ID: uuid.New(), Payload: big})
		}
		e.push(journal, changes...)
	}
	first := e.list(journal, apprecord.Query{Limit: 1000})
	assert.True(t, first.HasMore)
	assert.Less(t, len(first.Records), 40)
	rest := e.list(journal, apprecord.Query{Limit: 1000, After: &first.NextAfter})
	assert.False(t, rest.HasMore)
	assert.Equal(t, 40, len(first.Records)+len(rest.Records))
}

// Devices that write at once get distinct revisions, and one that reads
// while they write never skips a record: a revision is visible only once
// every lower one is.
func TestConcurrentWritersLoseNothing(t *testing.T) {
	e := setup(t, false)
	const writers, each = 6, 15
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				_, err := apprecord.Push(e.ctx, e.pool, e.tenant, e.user, journal, []apprecord.Change{{ID: uuid.New(), Payload: doc(`{}`)}})
				assert.NoError(t, err)
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	var got []int64
	var cursor int64
	for last := false; ; {
		p, err := apprecord.List(e.ctx, e.pool, e.tenant, e.user, journal, after(cursor))
		require.NoError(t, err)
		for _, r := range p.Records {
			got = append(got, r.Revision)
		}
		cursor = p.NextAfter
		if last && !p.HasMore {
			break
		}
		select {
		case <-done:
			last = true
		default:
		}
	}
	var want []int64
	for i := range writers * each {
		want = append(want, int64(i+1))
	}
	assert.Equal(t, want, got)
}

// A tombstone goes after 90 days. A device that saw the deletion goes on; one
// that did not is told to read the collection again.
func TestPurgedTombstonesExpireOldCursors(t *testing.T) {
	both(t, func(t *testing.T, e *env) {
		gone, stays := uuid.New(), uuid.New()
		e.push(journal, apprecord.Change{ID: gone, Payload: doc(`{}`)}, apprecord.Change{ID: stays, Payload: doc(`{}`)})
		e.push(journal, apprecord.Change{ID: gone, Base: 1, Deleted: true})
		e.push("other", apprecord.Change{ID: gone, Payload: doc(`{}`)})

		n, err := apprecord.PurgeTombstones(e.ctx, e.pool, time.Now().Add(apprecord.TombstoneRetention-time.Hour))
		require.NoError(t, err)
		assert.Zero(t, n, "not due yet")
		later := time.Now().Add(apprecord.TombstoneRetention + time.Hour)
		n, err = apprecord.PurgeTombstones(e.ctx, e.pool, later)
		require.NoError(t, err)
		assert.EqualValues(t, 1, n)
		n, err = apprecord.PurgeTombstones(e.ctx, e.pool, later)
		require.NoError(t, err)
		assert.Zero(t, n)

		missed := int64(2)
		_, err = apprecord.List(e.ctx, e.pool, e.tenant, e.user, journal, apprecord.Query{After: &missed})
		assert.ErrorIs(t, err, apprecord.ErrCursorExpired)
		assert.Empty(t, e.list(journal, after(3)).Records, "a device that saw the deletion goes on")
		assert.Len(t, e.list(journal, apprecord.Query{}).Records, 1, "a new device reads what is left")
		one := int64(1)
		assert.Len(t, e.list(journal, apprecord.Query{After: &one, Resync: true}).Records, 1, "a page of a full read never expires")
		assert.Len(t, e.list("other", after(0)).Records, 1, "another collection lost nothing")

		// The revision goes on from where it was.
		assert.Equal(t, applied(gone, 4), e.push(journal, apprecord.Change{ID: gone, Payload: doc(`{}`)})[0])
	})
}

func TestQueriesAreChecked(t *testing.T) {
	e := setup(t, false)
	e.push(journal, apprecord.Change{ID: uuid.New(), Payload: doc(`{}`)})
	neg, past := int64(-1), int64(2)
	var ie *apprecord.InvalidError
	for name, q := range map[string]apprecord.Query{
		"negative": {After: &neg}, "past the end": {After: &past}, "limit": {Limit: apprecord.MaxLimit + 1},
	} {
		_, err := apprecord.List(e.ctx, e.pool, e.tenant, e.user, journal, q)
		assert.ErrorAs(t, err, &ie, name)
	}
	_, err := apprecord.List(e.ctx, e.pool, e.tenant, e.user, "Not One", apprecord.Query{})
	assert.ErrorAs(t, err, &ie)
	for name, changes := range map[string][]apprecord.Change{
		"none": nil, "too many": make([]apprecord.Change, apprecord.MaxChanges+1), "negative base": {{ID: uuid.New(), Base: -1}},
	} {
		_, err := apprecord.Push(e.ctx, e.pool, e.tenant, e.user, journal, changes)
		assert.ErrorAs(t, err, &ie, name)
	}
	assert.Empty(t, e.list("never_written", apprecord.Query{}).Records)
}

// The same id in another collection, another user or another tenant is
// another record, and a user of another tenant does not exist.
func TestRecordsAreIsolated(t *testing.T) {
	both(t, func(t *testing.T, e *env) {
		id := uuid.New()
		e.push(journal, apprecord.Change{ID: id, Payload: doc(`{"who":"first"}`)})
		e.push("check_ins", apprecord.Change{ID: id, Payload: doc(`{"who":"other collection"}`)})
		mate := e.newUser("mate")
		out, err := apprecord.Push(e.ctx, e.pool, e.tenant, mate, journal, []apprecord.Change{{ID: id, Payload: doc(`{"who":"mate"}`)}})
		require.NoError(t, err)
		assert.Equal(t, applied(id, 1), out[0])
		assert.JSONEq(t, `{"who":"first"}`, string(e.list(journal, apprecord.Query{}).Records[0].Payload))
		assert.JSONEq(t, `{"who":"other collection"}`, string(e.list("check_ins", apprecord.Query{}).Records[0].Payload))
		names, err := apprecord.Collections(e.ctx, e.pool, e.tenant, e.user)
		require.NoError(t, err)
		assert.Equal(t, []string{"check_ins", journal}, names)

		other, _, err := e.store.CreateTenant(e.ctx, "other")
		require.NoError(t, err)
		_, err = apprecord.List(e.ctx, e.pool, other.ID, e.user, journal, apprecord.Query{})
		assert.ErrorIs(t, err, apprecord.ErrUserNotFound)
		_, err = apprecord.Push(e.ctx, e.pool, other.ID, e.user, journal, []apprecord.Change{{ID: id, Payload: doc(`{}`)}})
		assert.ErrorIs(t, err, apprecord.ErrUserNotFound)
		_, err = e.pool.Exec(e.ctx, `UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, e.user)
		require.NoError(t, err)
		_, err = apprecord.Push(e.ctx, e.pool, e.tenant, e.user, journal, []apprecord.Change{{ID: id, Payload: doc(`{}`)}})
		assert.ErrorIs(t, err, apprecord.ErrUserNotFound)
	})
}

// Under a vault every document is sealed and bound to its record: nothing of
// it is in the row, and a sealed value moved to another row does not open.
func TestDocumentsAreSealed(t *testing.T) {
	e := setup(t, true)
	a, b := uuid.New(), uuid.New()
	e.push(journal, apprecord.Change{ID: a, Payload: doc(`{"note":"private words"}`)}, apprecord.Change{ID: b, Payload: doc(`{"note":"others"}`)})
	e.push(journal, apprecord.Change{ID: b, Base: 2, Deleted: true})

	rows, err := e.pool.Query(e.ctx, `SELECT payload IS NULL, sealed FROM ohs_data.app_records`)
	require.NoError(t, err)
	defer rows.Close()
	n := 0
	for rows.Next() {
		var (
			clearNull bool
			sealed    []byte
		)
		require.NoError(t, rows.Scan(&clearNull, &sealed))
		assert.True(t, clearNull)
		assert.NotEmpty(t, sealed, "a tombstone too: a row with no sealed value is one left to convert")
		assert.False(t, slices.Contains(strings.Fields(string(sealed)), "private"))
		assert.NotContains(t, string(sealed), "private words")
		n++
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, 2, n)

	_, err = apprecord.List(context.Background(), e.pool, e.tenant, e.user, journal, apprecord.Query{})
	assert.ErrorIs(t, err, vault.ErrNoVault, "without the vault a sealed record is an error, never an empty one")
	_, err = e.pool.Exec(e.ctx, `UPDATE ohs_data.app_records SET sealed = (SELECT sealed FROM ohs_data.app_records WHERE id = $1), deleted = false
		WHERE id = $2`, a, b)
	require.NoError(t, err)
	_, err = apprecord.List(e.ctx, e.pool, e.tenant, e.user, journal, apprecord.Query{})
	assert.ErrorIs(t, err, vault.ErrOpen)
}
