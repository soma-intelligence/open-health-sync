// SPDX-License-Identifier: AGPL-3.0-only

package collect

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPublicHTTPS(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://ohs.example.org":      true,
		"https://ohs.example.org:8443": true,
		"http://ohs.example.org":       false,
		"https://localhost":            false,
		"https://127.0.0.1":            false,
		"https://192.168.1.20":         false,
		"https://[::1]":                false,
		"":                             false,
	} {
		assert.Equal(t, want, publicHTTPS(raw), raw)
	}
}
