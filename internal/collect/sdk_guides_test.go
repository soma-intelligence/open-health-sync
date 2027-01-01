// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every return address an SDK guide shows is one the server accepts.
func TestSDKGuidesShowAcceptedReturnAddresses(t *testing.T) {
	address := regexp.MustCompile("[a-z][a-z0-9+.-]*://[^\\s\"'`?]*ohs/connected")
	for _, guide := range []string{"swift.md", "kotlin.md", "react-native.md", "flutter.md"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "docs", "sdks", guide))
		require.NoError(t, err)
		found := address.FindAllString(string(b), -1)
		require.NotEmpty(t, found, guide)
		for _, a := range found {
			assert.True(t, validRedirect(a), "%s shows %s, which the server answers with 400", guide, a)
		}
	}
}
