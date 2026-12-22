// SPDX-License-Identifier: AGPL-3.0-only

package connector

import (
	"encoding/json"
	"errors"
)

// ErrClientRejected is returned by Exchange and Refresh when the provider
// refuses the client id or secret of the instance. The operator has to fix
// the keys: the users' grants are intact, so it must never be reported as
// ErrNeedsReauth, which would send every user to connect again.
var ErrClientRejected = errors.New("token endpoint: the provider refused the client id or secret of this instance")

// ClientRejected returns ErrClientRejected when body, the answer of a token
// endpoint, says that the client credentials are wrong, and nil otherwise.
// Providers answer it with the same HTTP 401 as a refused grant, so a
// connector asks here before it reads a 401 as ErrNeedsReauth. It knows the
// OAuth error codes invalid_client and unauthorized_client (RFC 6749 section
// 5.2) and Strava's {"errors":[{"resource":"Application","code":"invalid"}]};
// Strava names the same resource, with the code "exceeded", when the rate
// limit is spent.
func ClientRejected(body []byte) error {
	var answer struct {
		Error  json.RawMessage `json:"error"`
		Errors json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return nil
	}
	var code string
	if json.Unmarshal(answer.Error, &code) == nil && (code == "invalid_client" || code == "unauthorized_client") {
		return ErrClientRejected
	}
	var list []struct {
		Resource string `json:"resource"`
		Code     string `json:"code"`
	}
	if json.Unmarshal(answer.Errors, &list) == nil {
		for _, e := range list {
			if e.Resource == "Application" && e.Code == "invalid" {
				return ErrClientRejected
			}
		}
	}
	return nil
}
