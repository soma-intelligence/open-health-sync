// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/auth"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault/vaulttest"
)

func TestSeedDemo(t *testing.T) {
	url := db.TestDB(t)
	t.Setenv("OHS_DATABASE_URL", url)
	t.Setenv("OHS_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32)))
	t.Setenv("OHS_URL", "")
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var buf bytes.Buffer
	if err := run([]string{"seed", "--demo", "--days", "14"}, &buf); err != nil {
		t.Fatalf("seed: %v\n%s", err, buf.String())
	}
	out := buf.String()
	key := regexp.MustCompile(`ohs_sk_[0-9A-Za-z]{43}`).FindString(out)
	if key == "" {
		t.Fatalf("no API key printed:\n%s", out)
	}
	if _, err := tenant.New(pool).LookupKey(ctx, auth.Hash(key)); err != nil {
		t.Fatalf("printed key does not authenticate: %v", err)
	}
	tenantID := regexp.MustCompile(`tenant  ([0-9a-f-]{36})`).FindStringSubmatch(out)[1]
	userID := regexp.MustCompile(`user    ([0-9a-f-]{36})`).FindStringSubmatch(out)[1]
	if !strings.Contains(out, "OHS_URL=http://localhost:8080") || !strings.Contains(out, "$OHS_URL/v1/users/"+userID+"/daily") {
		t.Fatalf("no curl examples:\n%s", out)
	}

	counts := func() map[string]int {
		t.Helper()
		got := map[string]int{}
		for _, table := range []string{"quantity_samples", "sleep_sessions", "sleep_phases", "workouts",
			"series_blobs", "daily_summaries"} {
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM ohs_data.`+table+
				` WHERE tenant_id = $1 AND user_id = $2`, tenantID, userID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			got[table] = n
		}
		return got
	}
	first := counts()
	for table, n := range first {
		if n == 0 {
			t.Errorf("%s: no rows", table)
		}
	}
	// The rows are sealed: read them through the instance's vault.
	v, err := seedVault(ctx, pool)
	if err != nil || v == nil {
		t.Fatalf("vault: %v", err)
	}
	tid, uid := uuid.MustParse(tenantID), uuid.MustParse(userID)
	providers, unmarked := map[any]bool{}, 0
	for _, r := range vaulttest.Rows(t, pool, v, tid, uid, "quantity_samples", "provider, metadata", "") {
		providers[r["provider"]] = true
		var md map[string]any
		if raw, ok := r["metadata"].(json.RawMessage); ok {
			_ = json.Unmarshal(raw, &md)
		}
		if md["synthetic"] != true {
			unmarked++
		}
	}
	if len(providers) != 6 || unmarked != 0 {
		t.Fatalf("%d providers, %d samples not marked synthetic", len(providers), unmarked)
	}
	derived := 0
	for _, r := range vaulttest.Rows(t, pool, v, tid, uid, "daily_summaries", "step_count", "r.provider = 'fitbit'") {
		if n, ok := r["step_count"].(int64); ok && n > 0 {
			derived++
		}
	}
	if derived < 13 {
		t.Fatalf("%d derived fitbit days, want 14", derived)
	}

	// A second run reuses the tenant and the user and adds nothing.
	buf.Reset()
	if err := run([]string{"seed", "--demo", "--days", "14"}, &buf); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if strings.Contains(buf.String(), "ohs_sk_") || !strings.Contains(buf.String(), "\n0 rows written") ||
		!strings.Contains(buf.String(), userID) {
		t.Fatalf("second run:\n%s", buf.String())
	}
	if again := counts(); !equalCounts(first, again) {
		t.Fatalf("second run changed the rows: %v -> %v", first, again)
	}

	// --tenant with another external ref: another user of the same tenant.
	buf.Reset()
	if err := run([]string{"seed", "--demo", "--days", "2", "--tenant", tenantID, "--external-ref", "other"}, &buf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "ohs_sk_") || strings.Contains(buf.String(), "user    "+userID) {
		t.Fatalf("--tenant run:\n%s", buf.String())
	}
	if err := run([]string{"seed", "--demo", "--tenant", uuid.NewString()}, &buf); err == nil ||
		!strings.Contains(err.Error(), "no tenant") {
		t.Fatalf("unknown tenant: %v", err)
	}
}

func equalCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Without a key provider configured, an instance that already holds vault
// keys refuses a demo seed: its rows would be written clear. Nothing is
// written.
func TestSeedDemoRefusesClearWritesOnceKeysExist(t *testing.T) {
	url := db.TestDB(t)
	t.Setenv("OHS_DATABASE_URL", url)
	t.Setenv("OHS_ENCRYPTION_KEY", "")
	t.Setenv("OHS_URL", "")
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var tn uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('other') RETURNING id`).Scan(&tn); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ohs_core.vault_keys (tenant_id, version, wrapped, parent_version)
		VALUES ($1, 1, '\x00', 'v1')`, tn); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err = run([]string{"seed", "--demo", "--days", "2"}, &buf)
	if err == nil || !strings.Contains(err.Error(), "OHS_VAULT_") || !strings.Contains(err.Error(), "OHS_ENCRYPTION_KEY") {
		t.Fatalf("seed = %v, want the key provider refusal", err)
	}
	for _, q := range []string{`SELECT count(*) FROM ohs_data.quantity_samples`, `SELECT count(*) FROM ohs_core.end_users`,
		`SELECT count(*) FROM ohs_core.tenants WHERE id <> $1`} {
		var n int
		args := []any{}
		if strings.Contains(q, "$1") {
			args = append(args, tn)
		}
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s: %d, want nothing written", q, n)
		}
	}
}

// Without a key provider configured, even an instance that holds no vault key
// yet refuses a demo seed: the tables hold sealed values only.
func TestSeedDemoNeedsAKeyProvider(t *testing.T) {
	url := db.TestDB(t)
	t.Setenv("OHS_DATABASE_URL", url)
	t.Setenv("OHS_ENCRYPTION_KEY", "")
	t.Setenv("OHS_URL", "")
	var buf bytes.Buffer
	if err := run([]string{"seed", "--demo", "--days", "2"}, &buf); !errors.Is(err, errSeedNeedsKey) {
		t.Fatalf("seed = %v, want errSeedNeedsKey", err)
	}
}
