// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package db

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Migration 0061 drops the clear value columns. Its guard refuses while
// anything is still stored clear, with a message naming the command and
// the schema left at the version before, not dirty; once the data is ready the same run
// passes, and down then up again leaves the sealed rows in place.
func TestVaultDropClearGuard(t *testing.T) {
	cases := []struct {
		name  string
		setup string // run before the migration, with $1 the tenant and $2 the user
		want  string // in the refusal; "" when the migration runs
	}{
		{"nothing stored", ``, ""},
		{"sealed rows only", `INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, start_date, content_hash, sealed)
			VALUES ($1, $2, 'oura', 'heart_rate', now(), 'h', '\x02'::bytea)`, ""},
		{"a clear sample", `INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, start_date, content_hash, value)
			VALUES ($1, $2, 'oura', 'heart_rate', now(), 'h', 61)`, "quantity_samples 1"},
		{"a clear time tag", `INSERT INTO ohs_data.time_tags (tenant_id, user_id, start_at, kind) VALUES ($1, $2, now(), 'illness')`, "time_tags 1"},
		{"a per-point row", `INSERT INTO ohs_data.heartbeat_samples (tenant_id, user_id, provider, series_id, "timestamp", content_hash, sealed)
			VALUES ($1, $2, 'apple', 's', now(), 'h', '\x02'::bytea)`, "heartbeat_samples 1"},
		{"a clear share label", `INSERT INTO ohs_sync.shares (id, tenant_id, user_id, manifest_hash, label, categories, data_start, data_end,
			expires_at, file_bytes, observations)
			VALUES (gen_random_uuid(), $1, $2, 'm', 'for my GP', '{}', now() - interval '1 day', now(), now() + interval '1 day', 1, 1)`, "share labels 1"},
		{"a clear idempotent response", `INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
			VALUES ($1, 'k', 'h', 201, '{"note":"x"}'::bytea)`, "idempotent responses 1"},
		{"a pending idempotent request", `INSERT INTO ohs_core.idempotency_keys (tenant_id, key, request_hash, status_code, response_body)
			VALUES ($1, 'k', 'h', 0, ''::bytea)`, ""},
		{"user metadata", `UPDATE ohs_core.end_users SET metadata = '{"team":"a"}' WHERE tenant_id = $1 AND id = $2`, "metadata"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			before := beforeVaultDrop(t)
			url := TestDBAt(t, before)
			pool, err := Open(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			var tenant, user string
			if err := pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('t') RETURNING id::text`).Scan(&tenant); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, `INSERT INTO ohs_core.end_users (tenant_id) VALUES ($1) RETURNING id::text`, tenant).Scan(&user); err != nil {
				t.Fatal(err)
			}
			if tc.setup != "" {
				args := []any{tenant, user}
				if !strings.Contains(tc.setup, "$2") {
					args = args[:1]
				}
				if _, err := pool.Exec(ctx, tc.setup, args...); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			err = Migrate(url, "up")
			v, dirty, verr := Version(url)
			if verr != nil {
				t.Fatal(verr)
			}
			if tc.want == "" {
				if err != nil {
					t.Fatalf("migrate up: %v", err)
				}
				latest, _ := LatestVersion()
				if v != latest || dirty {
					t.Fatalf("version %d dirty %v, want %d", v, dirty, latest)
				}
				if err := MigrateTo(url, before); err != nil {
					t.Fatalf("down to %d: %v", before, err)
				}
				return
			}
			if !errors.Is(err, ErrGuard) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("migrate up: %v, want a guard refusal naming %q", err, tc.want)
			}
			if tc.want != "metadata" && !strings.Contains(err.Error(), "ohs vault seal") {
				t.Fatalf("the refusal does not name the command: %v", err)
			}
			if v != before || dirty {
				t.Fatalf("after the refusal: version %d dirty %v, want %d clean", v, dirty, before)
			}
		})
	}
}

// After 0061 a row has no clear value column left, and must be sealed.
// Down brings the columns back, empty, and up drops them again.
func TestVaultDropClearDownUp(t *testing.T) {
	ctx := context.Background()
	url := TestDB(t)
	pool, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var tenant, user string
	if err := pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('t') RETURNING id::text`).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO ohs_core.end_users (tenant_id) VALUES ($1) RETURNING id::text`, tenant).Scan(&user); err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO ohs_data.quantity_samples (tenant_id, user_id, provider, quantity_type, start_date, content_hash, sealed)
		VALUES ($1, $2, 'oura', 'heart_rate', now(), $3, $4)`
	if _, err := pool.Exec(ctx, insert, tenant, user, "a", nil); err == nil {
		t.Fatal("a row with no sealed value must be refused")
	}
	if _, err := pool.Exec(ctx, insert, tenant, user, "b", []byte{2}); err != nil {
		t.Fatal(err)
	}
	columns := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema = 'ohs_data' AND table_name = 'quantity_samples' AND column_name IN ('value', 'metadata')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := columns(); n != 0 {
		t.Fatalf("%d clear columns left", n)
	}
	if err := MigrateTo(url, beforeVaultDrop(t)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if n := columns(); n != 2 {
		t.Fatalf("after down: %d clear columns, want 2", n)
	}
	if err := Migrate(url, "up"); err != nil {
		t.Fatalf("up again: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ohs_data.quantity_samples`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after down and up: %d, %v", n, err)
	}
}

// beforeVaultDrop is the schema version VaultDropClear starts from.
func beforeVaultDrop(t *testing.T) uint {
	t.Helper()
	v, err := VersionBefore(VaultDropClear)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
