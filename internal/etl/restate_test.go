// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// The rest holds the share of the time whatever the work took, a long month
// included.
func TestRestPause(t *testing.T) {
	for _, c := range []struct {
		share float64
		took  time.Duration
		want  time.Duration
	}{
		{0.5, time.Second, time.Second},
		{0.25, time.Second, 3 * time.Second},
		{0.5, 2 * time.Minute, 2 * time.Minute},
		{1, time.Second, 0},
		{0.5, 0, 0},
	} {
		assert.Equal(t, c.want, restPause(c.share, c.took), "share %v of %v", c.share, c.took)
	}
}
