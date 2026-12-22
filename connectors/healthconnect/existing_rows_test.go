// SPDX-License-Identifier: AGPL-3.0-only

package healthconnect_test

import (
	"testing"

	"github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/synth"
	synthhealthconnect "github.com/soma-intelligence/open-health-sync/internal/synth/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/synth/synthtest"
)

// TestExistingRowsDoNotChange pins the rows of every type the mapper stores
// today: a later change that maps more types must leave these untouched.
func TestExistingRowsDoNotChange(t *testing.T) {
	rows := synthtest.ExistingRows(t, healthconnect.New(), synthhealthconnect.Lines, synth.PersonaDiabetic, synth.PersonaCycle)
	synthtest.CheckExistingRows(t, "testdata/existing_rows.json", rows)
}
