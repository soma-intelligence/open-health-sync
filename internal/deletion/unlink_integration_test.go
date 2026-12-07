// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package deletion_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/deletion"
	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/timetag"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
	"github.com/soma-intelligence/open-health-sync/internal/vault/vaulttest"
)

func (e *env) requestDeleteMode(t *testing.T, userID uuid.UUID, mode string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/v1/users/"+userID.String()+"?mode="+mode, nil)
	req.Header.Set("Authorization", "Bearer "+e.key)
	rec := httptest.NewRecorder()
	e.del.ServeHTTP(rec, req)
	return rec
}

// unlinkWorker is the worker as the etl role runs it.
func (e *env) unlinkWorker() *deletion.Worker {
	return deletion.NewWorker(e.pool, e.raw, nil).WithVault(e.vault).WithRows(etl.Sealer{}).WithBackoff(0)
}

type accepted struct {
	JobID string `json:"job_id"`
	Mode  string `json:"mode"`
}

func (e *env) subjects(t *testing.T) []uuid.UUID {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT id FROM ohs_core.end_users
		WHERE tenant_id = $1 AND status = 'unlinked' ORDER BY id`, e.tenant.ID)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return ids
}

// values reads the opened quantity values of a user, sorted.
func (e *env) values(t *testing.T, user uuid.UUID) []string {
	t.Helper()
	var out []string
	for _, r := range vaulttest.Rows(t, e.pool, e.vault, e.tenant.ID, user, "quantity_samples",
		"quantity_type, value, start_date", "") {
		out = append(out, fmt.Sprint(r["quantity_type"], r["value"], r["start_date"].(time.Time).UTC()))
	}
	slices.Sort(out)
	return out
}

// rawBodies opens every raw object of a user, sorted.
func (e *env) rawBodies(t *testing.T, user uuid.UUID) []string {
	t.Helper()
	ctx := context.Background()
	uv, err := e.vault.ForUser(ctx, e.tenant.ID, user)
	require.NoError(t, err)
	var out []string
	for _, k := range e.rawFiles(t, user) {
		rc, err := e.raw.Get(ctx, k)
		require.NoError(t, err)
		stored, err := io.ReadAll(rc)
		require.NoError(t, rc.Close())
		require.NoError(t, err)
		_, body, err := vault.OpenObject(bytes.NewReader(stored), uv.Keys)
		require.NoError(t, err, k)
		b, err := io.ReadAll(body)
		require.NoError(t, err)
		out = append(out, string(b))
	}
	slices.Sort(out)
	return out
}

// The default deletion removes the person and keeps their health data under
// a new random subject: the same values, sealed under the subject's keys,
// the raw objects under the subject's prefix, and nothing stored that leads
// from the person to the subject.
func TestUnlinkKeepsTheDataUnderARandomSubject(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	a, b := e.newUser(t, "a"), e.newUser(t, "b")
	e.ingest(t, a)
	e.ingest(t, b)
	_, err := e.pool.Exec(ctx, `INSERT INTO ohs_sync.connections (tenant_id, user_id, provider) VALUES ($1, $2, 'withings')`, e.tenant.ID, a.id)
	require.NoError(t, err)
	_, err = timetag.Create(vault.NewContext(ctx, e.vault), e.pool, e.tenant.ID, a.id, timetag.Fields{Kind: "illness",
		StartAt: time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC), Note: ptr("a note that could name someone")})
	require.NoError(t, err)

	before := e.rowsFor(t, a.id)
	beforeB := e.rowsFor(t, b.id)
	values := e.values(t, a.id)
	bodies := e.rawBodies(t, a.id)
	require.NotEmpty(t, values)
	require.NotEmpty(t, bodies)

	rec := e.requestDelete(t, a.id)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var acc accepted
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &acc))
	assert.Equal(t, deletion.ModeUnlink, acc.Mode, "unlink is the default")

	n, err := e.unlinkWorker().Pass(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	// The person is gone.
	assert.Empty(t, e.rowsFor(t, a.id))
	assert.Empty(t, e.rawFiles(t, a.id))
	_, err = e.store.GetUser(ctx, e.tenant.ID, a.id)
	require.ErrorIs(t, err, tenant.ErrNotFound)
	assert.Zero(t, e.keys(t, a.id), "the person's keys are shredded")

	// Their data is under one new subject, which carries nothing of them.
	subjects := e.subjects(t)
	require.Len(t, subjects, 1)
	s := subjects[0]
	assert.NotEqual(t, a.id, s)
	var ref, zone *string
	var created time.Time
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT external_ref, timezone, created_at FROM ohs_core.end_users WHERE id = $1`, s).
		Scan(&ref, &zone, &created))
	assert.Nil(t, ref)
	assert.Nil(t, zone)
	assert.Equal(t, created.UTC().Truncate(24*time.Hour), created.UTC(), "created at the start of a day")
	after := e.rowsFor(t, s)
	for _, tbl := range []string{"ohs_data.quantity_samples", "ohs_data.daily_summaries", "ohs_sync.raw_objects", "ohs_sync.pull_coverage"} {
		require.NotZero(t, before[tbl], tbl)
		assert.Equal(t, before[tbl], after[tbl], tbl)
	}
	for _, tbl := range []string{"ohs_data.time_tags", "ohs_sync.connections", "ohs_sync.etl_jobs", "ohs_sync.sync_log"} {
		assert.Zero(t, after[tbl], "%s is not moved", tbl)
	}
	assert.Equal(t, values, e.values(t, s), "the same values, opened under the subject's keys")
	assert.Equal(t, bodies, e.rawBodies(t, s), "the same raw payloads, sealed to the subject")
	for _, k := range e.rawFiles(t, s) {
		assert.True(t, strings.HasPrefix(k, fmt.Sprintf("raw/%s/%s/", e.tenant.ID, s)), k)
	}

	// No stored link back: the job forgot the subject, and no row of the
	// audit log, the job or a delivery names it.
	var job struct {
		subject *uuid.UUID
		mode    string
	}
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT subject_id, mode FROM ohs_core.deletion_jobs WHERE id = $1`, acc.JobID).
		Scan(&job.subject, &job.mode))
	assert.Nil(t, job.subject)
	assert.Equal(t, deletion.ModeUnlink, job.mode)
	for _, q := range []string{
		`SELECT count(*) FROM ohs_core.audit_events WHERE user_id = $1 OR detail::text LIKE '%' || $1::text || '%'`,
		`SELECT count(*) FROM ohs_core.deletion_jobs WHERE subject_id = $1 OR user_id = $1`,
		`SELECT count(*) FROM ohs_core.webhook_deliveries WHERE user_id = $1 OR payload::text LIKE '%' || $1::text || '%'`,
	} {
		var n int
		require.NoError(t, e.pool.QueryRow(ctx, q, s).Scan(&n))
		assert.Zero(t, n, q)
	}
	var detail map[string]any
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT detail FROM ohs_core.audit_events
		WHERE user_id = $1 AND action = 'user.erased'`, a.id).Scan(&detail))
	assert.Equal(t, "unlink", detail["mode"])
	assert.Positive(t, detail["rows_moved"])

	// The subject is no user of the API: not listed, not active.
	_, err = e.store.GetActiveUser(ctx, e.tenant.ID, s)
	require.ErrorIs(t, err, tenant.ErrNotFound)
	users, _, err := e.store.ListUsers(ctx, e.tenant.ID, tenant.UserFilter{}, "", 100)
	require.NoError(t, err)
	for _, u := range users {
		assert.NotEqual(t, s, u.ID)
	}
	assert.Equal(t, http.StatusNotFound, e.requestDelete(t, s).Code, "a subject cannot be deleted through the API")

	// The other user is untouched.
	assert.Equal(t, beforeB, e.rowsFor(t, b.id))
}

// mode=erase removes the data too, as before: no subject is made.
func TestEraseModeRemovesTheData(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	a := e.newUser(t, "a")
	e.ingest(t, a)
	rec := e.requestDeleteMode(t, a.id, "erase")
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var acc accepted
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &acc))
	assert.Equal(t, deletion.ModeErase, acc.Mode)

	n, err := e.unlinkWorker().Pass(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Empty(t, e.rowsFor(t, a.id))
	assert.Empty(t, e.subjects(t))
	var rows int
	for _, tbl := range e.userTables(t) {
		var c int
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE tenant_id = $1`, e.tenant.ID).Scan(&c))
		rows += c
	}
	assert.Zero(t, rows, "nothing of the tenant's only user is left anywhere")
	keys, err := e.raw.List(ctx, fmt.Sprintf("raw/%s/", e.tenant.ID))
	require.NoError(t, err)
	assert.Empty(t, keys)
}

// A mode other than unlink or erase is 400 and queues nothing; asking again
// while the job is unfinished returns it in the mode it was queued with.
func TestDeleteModeParameter(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	a := e.newUser(t, "a")
	assert.Equal(t, http.StatusBadRequest, e.requestDeleteMode(t, a.id, "shred").Code)
	got, err := e.store.GetActiveUser(ctx, e.tenant.ID, a.id)
	require.NoError(t, err, "still active")
	assert.Equal(t, "active", got.Status)

	var first, again accepted
	rec := e.requestDeleteMode(t, a.id, "erase")
	require.Equal(t, http.StatusAccepted, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &first))
	rec = e.requestDelete(t, a.id)
	require.Equal(t, http.StatusAccepted, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &again))
	assert.Equal(t, first, again, "the same job, still an erase")
}

// A job cut short after the move started resumes into the same subject.
func TestUnlinkResumesIntoTheSameSubject(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	a := e.newUser(t, "a")
	e.ingest(t, a)
	values := e.values(t, a.id)
	require.Equal(t, http.StatusAccepted, e.requestDelete(t, a.id).Code)

	// The raw store fails on the subject's prefix: the rows moved, the raw
	// objects did not, and the job stays pending.
	failing := &putFailingStore{Store: e.raw}
	n, err := deletion.NewWorker(e.pool, failing, nil).WithVault(e.vault).WithRows(etl.Sealer{}).WithBackoff(0).Pass(ctx)
	require.Error(t, err)
	assert.Zero(t, n)
	subjects := e.subjects(t)
	require.Len(t, subjects, 1)
	assert.NotEmpty(t, e.rowsFor(t, subjects[0])["ohs_data.quantity_samples"])
	assert.NotZero(t, e.keys(t, a.id), "the keys stay until the move is done")

	n, err = e.unlinkWorker().Pass(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, subjects, e.subjects(t), "the same subject")
	assert.Equal(t, values, e.values(t, subjects[0]))
	assert.NotEmpty(t, e.rawFiles(t, subjects[0]))
	assert.Empty(t, e.rowsFor(t, a.id))
}

type putFailingStore struct{ rawstore.Store }

func (f *putFailingStore) Put(context.Context, string, io.Reader) error {
	return fmt.Errorf("store full")
}
