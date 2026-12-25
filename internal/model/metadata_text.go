// SPDX-License-Identifier: AGPL-3.0-only

package model

import (
	"bytes"
	"encoding/json"
)

// MetadataText is metadata->>key: a string as it is, another JSON value as its JSON text, false for a missing
// key or a JSON null. metadata is the map a writer holds, or the JSON of a stored row.
func MetadataText(metadata any, key string) (string, bool) {
	var v any
	switch m := metadata.(type) {
	case map[string]any:
		v = m[key]
	case json.RawMessage:
		// The hourly buckets ask every sample of an hour for a key few have.
		if !bytes.Contains(m, []byte(key)) {
			return "", false
		}
		var all map[string]any
		if json.Unmarshal(m, &all) != nil {
			return "", false
		}
		v = all[key]
	}
	switch v := v.(type) {
	case nil:
		return "", false
	case string:
		return v, true
	}
	b, err := json.Marshal(v)
	return string(b), err == nil
}
