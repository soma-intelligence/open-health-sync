// SPDX-License-Identifier: AGPL-3.0-only

package all_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/soma-intelligence/open-health-sync/connectors/sandbox"
	"github.com/soma-intelligence/open-health-sync/connectors/smartfhir"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/labs"
	"github.com/soma-intelligence/open-health-sync/internal/selfreport"
)

// A new connector gets a place in the built-in orders: without one its records rank last. The records of the
// invented sources, of the person and of a clinic have none.
func TestEveryConnectorHasAPlaceInTheOrders(t *testing.T) {
	none := []string{sandbox.Slug, "example_scale", labs.Slug, selfreport.Slug, smartfhir.Slug}
	for _, c := range connector.All() {
		if slices.Contains(none, c.Slug()) {
			continue
		}
		assert.Contains(t, fusion.Defaults()[fusion.All], c.Slug())
	}
}
