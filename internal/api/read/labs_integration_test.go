// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package read

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
)

// The codes of lab results are told apart whatever the collation of the
// database: one of a language ignores punctuation at first, and puts
// "lab:loinc:..." after "lab;".
func TestLabCodesInALanguageCollation(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, db.TestDB(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	for code, want := range map[string]bool{
		"lab:loinc:2093-3": true, "lab:local:ldl": true, "lab": false, "lab;": false, "label": false, "heart_rate": false,
	} {
		for _, collation := range []string{"C", "en-US-x-icu"} {
			var bare, on bool
			require.NoError(t, pool.QueryRow(ctx, `SELECT `+labCond+`, `+labCondOn("o")+
				` FROM (SELECT $1::text COLLATE "`+collation+`" AS canonical_code) o`, code).Scan(&bare, &on))
			assert.Equal(t, want, bare, "%s in %s", code, collation)
			assert.Equal(t, want, on, "%s in %s", code, collation)
		}
	}
}
