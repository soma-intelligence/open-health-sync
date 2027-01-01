// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
)

// Two bodies that name the same people in opposite orders must lock them in
// the same order, and one user's notices keep the order they came in.
func TestSortGrantEvents(t *testing.T) {
	in := []connector.InboundEvent{
		{ProviderUserID: "b", Grant: connector.GrantPaused},
		{ProviderUserID: "a", Grant: connector.GrantRevoked},
		{ProviderUserID: "b", Grant: connector.GrantResumed},
		{ProviderUserID: "a", Grant: connector.GrantPaused},
	}
	got := sortGrantEvents(in)
	want := []connector.InboundEvent{
		{ProviderUserID: "a", Grant: connector.GrantRevoked},
		{ProviderUserID: "a", Grant: connector.GrantPaused},
		{ProviderUserID: "b", Grant: connector.GrantPaused},
		{ProviderUserID: "b", Grant: connector.GrantResumed},
	}
	assert.Equal(t, want, got)
	assert.Equal(t, "b", in[0].ProviderUserID, "the caller's slice is not reordered")
}
