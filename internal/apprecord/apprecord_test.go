// SPDX-License-Identifier: AGPL-3.0-only

package apprecord

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckCollection(t *testing.T) {
	for _, ok := range []string{"journal", "a", "mood_logs", "v2_notes", strings.Repeat("a", 64)} {
		assert.NoError(t, CheckCollection(ok), ok)
	}
	for _, bad := range []string{"", "1", "_a", "Journal", "mood-logs", "a b", "é", "a\n", strings.Repeat("a", 65)} {
		var ie *InvalidError
		assert.ErrorAs(t, CheckCollection(bad), &ie, bad)
	}
}

// Two texts of one document are stored as the same bytes, so a push sent
// again by another JSON encoder is still the same change.
func TestCanonicalIsOneTextPerDocument(t *testing.T) {
	a, err := canonical(json.RawMessage(`{"note":"café","n":1e2,"tags":["x"],"deep":{"b":2,"a":1}}`))
	require.NoError(t, err)
	b, err := canonical(json.RawMessage(` { "deep":{"a":1,"b":2}, "tags":[ "x" ], "n":100, "note":"café" } `))
	require.NoError(t, err)
	assert.Equal(t, string(a), string(b))
	assert.JSONEq(t, `{"note":"café","n":100,"tags":["x"],"deep":{"b":2,"a":1}}`, string(a))
}

func TestCanonicalRefusesWhatCannotBeStored(t *testing.T) {
	nested := func(n int) string { return strings.Repeat(`{"a":`, n) + "1" + strings.Repeat("}", n) }
	for name, c := range map[string]struct{ doc, reason string }{
		"absent":           {``, "required"},
		"null":             {`null`, "JSON object"},
		"an array":         {`[1]`, "JSON object"},
		"a string":         {`"private words"`, "JSON object"},
		"broken":           {`{"a":`, "not valid JSON"},
		"two values":       {`{} {}`, "more than one"},
		"a NUL":            {`{"a":["private words\u0000"]}`, "NUL"},
		"a NUL name":       {`{"a\u0000":1}`, "NUL"},
		"a huge number":    {`{"a":1e400}`, "range of a double"},
		"a tiny number":    {`{"a":1e-5000}`, "range of a double"},
		"too deep":         {nested(MaxDepth + 1), "deeper"},
		"too large":        {`{"a":"` + strings.Repeat("x", MaxPayload) + `"}`, "larger"},
		"large once plain": {`{"a":[1` + strings.Repeat(",1e300", 1000) + `]}`, "larger"},
	} {
		_, err := canonical(json.RawMessage(c.doc))
		if assert.Error(t, err, name) {
			assert.Contains(t, err.Error(), c.reason, name)
			assert.NotContains(t, err.Error(), "private words", "%s: the reason never quotes the document", name)
		}
	}
	_, err := canonical(json.RawMessage(nested(MaxDepth)))
	assert.NoError(t, err)
}
