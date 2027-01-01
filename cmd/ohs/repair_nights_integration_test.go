// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/db"
)

// The command runs with the settings of the server, says what it found, and refuses a raw store that is not
// there instead of calling every file gone. What it repairs is tested in internal/etl.
func TestAdminRepairNights(t *testing.T) {
	t.Setenv("OHS_DATABASE_URL", db.TestDB(t))
	t.Setenv("OHS_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	t.Setenv("OHS_RAW_STORE", "file://"+t.TempDir())
	var out bytes.Buffer
	require.NoError(t, run([]string{"admin", "repair-nights"}, &out))
	assert.Contains(t, out.String(), "0 user(s) looked at; nights stored twice: 0 would repair")
	out.Reset()
	require.NoError(t, run([]string{"admin", "repair-nights", "--apply"}, &out))
	assert.Contains(t, out.String(), "0 repaired")

	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	t.Setenv("OHS_RAW_STORE", "file://"+file+"/raw")
	out.Reset()
	require.Error(t, run([]string{"admin", "repair-nights"}, &out))
	assert.Empty(t, out.String())
}
