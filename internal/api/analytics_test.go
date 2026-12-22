// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
)

type observedReads struct {
	status  []int
	results []bool
	tenant  uuid.UUID
	gaps    int
}

func (o *observedReads) ObserveRead(id uuid.UUID, _ time.Time, status int, complete, external, nonempty bool) {
	o.status = append(o.status, status)
	if status == 200 && complete && external {
		o.tenant = id
		o.results = append(o.results, nonempty)
	}
}

func (o *observedReads) Gap() { o.gaps++ }

type interruptedResponse struct{ http.ResponseWriter }

func (interruptedResponse) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestHostedRead(t *testing.T) {
	key, hash := newKey(t, auth.PrefixSecretKey)
	p := auth.Principal{TenantID: uuid.New(), KeyID: uuid.NewString(), HostedExternal: new(true)}
	known := map[string]auth.Principal{hash: p}
	var got observedReads
	g := newGuardServer(t, known, func(d *Deps) { d.HostedReads = &got })
	path := "/v1/users/" + uuid.NewString() + "/samples"
	var rows []any
	var queryErr error
	mux := http.NewServeMux()
	g.s.tenantRoute(mux, "GET /v1/users/{id}/samples", listRoute(g.s, func(context.Context, read.Querier, uuid.UUID, uuid.UUID, read.Query) (read.Page[any], error) {
		return read.Page[any]{Records: rows}, queryErr
	}))
	h := g.s.instrument(compress(mux))
	send := func(method string, w http.ResponseWriter) {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Accept-Encoding", "gzip")
		r.Header.Set("X-External", "true")
		h.ServeHTTP(w, r)
	}
	send("GET", httptest.NewRecorder())
	rows = []any{struct{}{}}
	send("GET", httptest.NewRecorder())
	send("HEAD", httptest.NewRecorder())
	send("GET", interruptedResponse{httptest.NewRecorder()})
	rows = []any{make(chan int)}
	send("GET", httptest.NewRecorder())
	require.Equal(t, p.TenantID, got.tenant)
	require.Equal(t, []bool{false, true}, got.results)
	require.Equal(t, []int{200, 200, 200, 200}, got.status)
	rows = nil
	for _, change := range []func(*auth.Principal){
		func(p *auth.Principal) { p.Admin = true },
		func(p *auth.Principal) { p.SessionID = uuid.New() },
		func(p *auth.Principal) { p.ActorTenantID = uuid.New() },
		func(p *auth.Principal) { p.HostedExternal = new(false) },
		func(p *auth.Principal) { p.HostedExternal = nil },
	} {
		actor := p
		change(&actor)
		known[hash] = actor
		send("GET", httptest.NewRecorder())
	}
	g.get("/healthz", "", "")
	g.get("/mcp", "", "")
	require.Len(t, got.status, 4)
	require.Equal(t, 1, got.gaps)
	known[hash] = p
	g.get(path, "", "")
	queryErr = io.ErrShortBuffer
	send("GET", httptest.NewRecorder())
	p.KeyScopes = []string{}
	known[hash] = p
	g.get(path, key, "")
	g = newGuardServer(t, known, func(d *Deps) {
		d.HostedReads = &got
		d.RateLimitAPI = RateLimit{Rate: 0.001, Burst: 1}
	})
	g.get(path, key, "")
	g.get(path, key, "")
	require.Equal(t, []int{401, 500, 403, 403, 429}, got.status[4:])
	require.Len(t, got.results, 2)
}
