// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v3"

	spec "github.com/soma-intelligence/open-health-sync/api"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
)

// userTokenRoutes are the data routes a person's own app calls with a user
// token, by the token scope each takes.
var userTokenRoutes = map[string]auth.Scope{
	"GET /v1/users/{id}/samples":                     auth.UserRead,
	"GET /v1/users/{id}/samples/stats":               auth.UserRead,
	"GET /v1/users/{id}/category-samples":            auth.UserRead,
	"GET /v1/users/{id}/sleep":                       auth.UserRead,
	"GET /v1/users/{id}/sleep/{session_id}/phases":   auth.UserRead,
	"GET /v1/users/{id}/workouts":                    auth.UserRead,
	"GET /v1/users/{id}/workouts/{workout_id}/route": auth.UserRead,
	"GET /v1/users/{id}/nutrition":                   auth.UserRead,
	"GET /v1/users/{id}/daily":                       auth.UserRead,
	"GET /v1/users/{id}/rr-intervals":                auth.UserRead,
	"GET /v1/users/{id}/hrv":                         auth.UserRead,
	"GET /v1/users/{id}/menstrual-cycles":            auth.UserRead,
	"GET /v1/users/{id}/ecg":                         auth.UserRead,
	"GET /v1/users/{id}/ecg/{ecg_id}":                auth.UserRead,
	"GET /v1/users/{id}/coverage":                    auth.UserRead,
	"GET /v1/users/{id}/twin/daily":                  auth.UserRead,
	"GET /v1/users/{id}/twin/glucose":                auth.UserRead,
	"GET /v1/users/{id}/twin/accuracy":               auth.UserRead,
	"GET /v1/users/{id}/labs":                        auth.UserRead,
	"GET /v1/users/{id}/labs/reports/{report_id}":    auth.UserRead,
	"GET /v1/users/{id}/tags":                        auth.UserRead,
	"GET /v1/users/{id}/tags/{tag_id}":               auth.UserRead,
	"POST /v1/users/{id}/tags":                       auth.UserUpload,
	"PATCH /v1/users/{id}/tags/{tag_id}":             auth.UserUpload,
	"DELETE /v1/users/{id}/tags/{tag_id}":            auth.UserUpload,
	"GET /v1/users/{id}/app-records/{collection}":    auth.UserRead,
	"POST /v1/users/{id}/app-records/{collection}":   auth.UserUpload,
}

// A user token reaches its own user only, on every one of these routes:
// another user is a 404 before any handler runs, and a token without the
// scope is a 403.
func TestUserTokenReachesItsOwnUserOnly(t *testing.T) {
	tenantID, own, mate := uuid.New(), uuid.New(), uuid.New()
	secrets := map[auth.Scope]string{}
	principals := map[string]auth.Principal{}
	for _, sc := range []auth.Scope{auth.UserRead, auth.UserUpload, auth.UserConnect} {
		secret, hash := newKey(t, auth.PrefixUserToken)
		secrets[sc] = secret
		principals[hash] = auth.Principal{TenantID: tenantID, UserID: &own, Scopes: []string{string(sc)}, KeyID: "aaaa"}
	}
	g := newGuardServer(t, principals, everyRoute(t))
	call := func(route string, user string, secret string) (int, string) {
		method, path, _ := strings.Cut(route, " ")
		path = strings.Replace(path, "{id}", user, 1)
		path = pathValue.ReplaceAllString(path, "1")
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		g.h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	for route, want := range userTokenRoutes {
		for sc, secret := range secrets {
			code, body := call(route, own.String(), secret)
			if sc != want {
				assert.Equal(t, http.StatusForbidden, code, "%s with scope %s: %s", route, sc, body)
				continue
			}
			assert.NotEqual(t, http.StatusForbidden, code, "%s with scope %s: %s", route, sc, body)
			assert.NotContains(t, body, "user not found", "%s, own user", route)

			for _, other := range []string{mate.String(), "not-a-uuid"} {
				code, body = call(route, other, secret)
				assert.Equal(t, http.StatusNotFound, code, "%s, user %s: %s", route, other, body)
				assert.Contains(t, body, "user not found", "%s, user %s", route, other)
			}
		}
	}
}

// The spec names the user token on exactly the operations that take one.
func TestSpecNamesTheUserTokenRoutes(t *testing.T) {
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(spec.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	for route, want := range userTokenRoutes {
		method, path, _ := strings.Cut(route, " ")
		var op struct {
			Security []map[string][]string `yaml:"security"`
		}
		node := doc.Paths[path][strings.ToLower(method)]
		if err := node.Decode(&op); err != nil {
			t.Fatal(route, err)
		}
		assert.Equal(t, []map[string][]string{{"tenantKey": {}}, {"userToken": {string(want)}}}, op.Security, route)
	}
}
