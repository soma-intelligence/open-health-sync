// SPDX-License-Identifier: AGPL-3.0-only

package docscheck

import (
	"strings"
	"testing"
)

// The coverage figures are the largest upload of a day, not a count of stored
// records (writeCoverage in internal/etl). Every text that presents them says so.
func TestCoverageIsNotCalledARecordCount(t *testing.T) {
	for _, path := range []string{
		"api/openapi.yaml", "docs/api.md", "docs/mcp.md", "docs/how-to/mcp-remote-agent.md",
		"docs-site/content/docs/(guides)/concepts/processing.mdx", "internal/mcp/tools.go",
		"sdks/swift/Sources/OpenHealthSync/OHSClient.swift", "sdks/flutter/lib/src/client.dart",
		"sdks/swift/Sources/OpenHealthSync/Models.swift", "sdks/flutter/lib/src/models.dart",
		"sdks/react-native/src/models.ts", "internal/api/handlers_pipeline.go",
	} {
		text := strings.Join(strings.Fields(string(repoFile(t, path))), " ")
		if !strings.Contains(text, "largest upload or pull") {
			t.Errorf("%s does not say that a coverage figure is that of the largest upload or pull", path)
		}
		for _, wrong := range []string{"Record counts per provider", "returns record counts per provider",
			"records per provider per day", "records per provider per local day",
			"Record counts of one provider", "Record count per metric", "The tenant's records stored from this provider"} {
			if strings.Contains(text, wrong) {
				t.Errorf("%s still says %q", path, wrong)
			}
		}
	}
}
