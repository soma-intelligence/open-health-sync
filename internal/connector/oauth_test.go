// SPDX-License-Identifier: AGPL-3.0-only

package connector

import (
	"errors"
	"testing"
)

func TestClientRejected(t *testing.T) {
	for body, want := range map[string]bool{
		`{"error":"invalid_client"}`:                                                     true,
		`{"error":"invalid_client","error_description":"unknown client"}`:                true,
		`{"errors":[{"resource":"Application","field":"","code":"invalid"}]}`:            true,
		`{"errors":[{"resource":"Application","field":"rate limit","code":"exceeded"}]}`: false,
		`{"error":"invalid_grant"}`:                                                      false,
		`{"error":"unauthorized_client"}`:                                                true,
		`{"errors":[{"resource":"RefreshToken","code":"invalid"}]}`:                      false,
		`{"error":{"code":"invalid_client"}}`:                                            false,
		`{"errors":"invalid_client"}`:                                                    false,
		`{"message":"invalid_client"}`:                                                   false,
		`{}`:                                                                             false,
		`null`:                                                                           false,
		`invalid_client`:                                                                 false,
		``:                                                                               false,
	} {
		err := ClientRejected([]byte(body))
		if got := errors.Is(err, ErrClientRejected); got != want {
			t.Errorf("%s: rejected = %v, want %v", body, got, want)
		}
		if errors.Is(err, ErrNeedsReauth) {
			t.Errorf("%s: must not ask the user to reconnect", body)
		}
	}
}
