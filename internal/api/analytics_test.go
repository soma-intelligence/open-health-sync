// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/api/read"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
)

// observedRead is one ObserveRead call, without its time.
type observedRead struct {
	tenant                      uuid.UUID
	status                      int
	complete, project, nonempty bool
}

type observedReads struct{ got []observedRead }

func (o *observedReads) ObserveRead(id uuid.UUID, _ time.Time, status int, complete, project, nonempty bool) {
	o.got = append(o.got, observedRead{id, status, complete, project, nonempty})
}

func (o *observedReads) Dropped() int64 { return 7 }

// take returns what was observed since the last call.
func (o *observedReads) take() []observedRead {
	got := o.got
	o.got = nil
	return got
}

type interruptedResponse struct{ http.ResponseWriter }

func (interruptedResponse) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestHostedRead(t *testing.T) {
	key, hash := newKey(t, auth.PrefixSecretKey)
	p := auth.Principal{TenantID: uuid.New(), KeyID: uuid.NewString()}
	known := map[string]auth.Principal{hash: p}
	var sink observedReads
	user := uuid.New()
	path := "/v1/users/" + user.String() + "/samples"
	var (
		rows     []any
		queryErr error
		abort    bool
		leaves   bool // the client disconnects during the query
	)
	// The real middleware and samples handler, over a query the test decides.
	var leave context.CancelFunc
	serve := func(tweak ...func(*Deps)) func(method, key string, w http.ResponseWriter) {
		g := newGuardServer(t, known, append(tweak, func(d *Deps) { d.HostedReads = &sink })...)
		mux := http.NewServeMux()
		g.s.userRoute(mux, auth.UserRead, samplesPattern, listRoute(g.s, func(context.Context, read.Querier, uuid.UUID, uuid.UUID, read.Query) (read.Page[any], error) {
			if abort {
				panic(http.ErrAbortHandler)
			}
			if leaves {
				leave()
			}
			return read.Page[any]{Records: rows}, queryErr
		}))
		h := g.s.instrument(compress(mux))
		return func(method, key string, w http.ResponseWriter) {
			var ctx context.Context
			ctx, leave = context.WithCancel(t.Context())
			defer leave()
			r := httptest.NewRequestWithContext(ctx, method, path, nil)
			if key != "" {
				r.Header.Set("Authorization", "Bearer "+key)
			}
			r.Header.Set("Accept-Encoding", "gzip")
			r.Header.Set("X-External", "true")
			h.ServeHTTP(w, r)
		}
	}
	send := serve()
	one := func(want observedRead) {
		t.Helper()
		require.Equal(t, []observedRead{want}, sink.take())
	}
	project := func(status int) observedRead { return observedRead{tenant: p.TenantID, status: status, project: true} }

	// A complete answer is a success, empty or not.
	send("GET", key, httptest.NewRecorder())
	one(observedRead{p.TenantID, 200, true, true, false})
	rows = []any{struct{}{}}
	send("GET", key, httptest.NewRecorder())
	one(observedRead{p.TenantID, 200, true, true, true})
	// HEAD reads nothing.
	send("HEAD", key, httptest.NewRecorder())
	require.Empty(t, sink.take())
	// A body that does not reach the socket, or does not encode, is a 200
	// that is no success.
	send("GET", key, interruptedResponse{httptest.NewRecorder()})
	one(project(200))
	rows = []any{make(chan int)}
	send("GET", key, httptest.NewRecorder())
	one(project(200))
	rows = nil
	// An aborted response is neither a success nor a counted class.
	abort = true
	require.PanicsWithValue(t, http.ErrAbortHandler, func() { send("GET", key, httptest.NewRecorder()) })
	require.Empty(t, sink.take())
	abort = false
	queryErr = io.ErrShortBuffer
	send("GET", key, httptest.NewRecorder())
	one(project(500))
	// The query of a client that left fails, and nobody got that 500: it is
	// not the project's. Its other answers are.
	leaves = true
	w := httptest.NewRecorder()
	send("GET", key, w)
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Empty(t, sink.take())
	queryErr = nil
	send("GET", key, httptest.NewRecorder())
	one(project(200))
	leaves = false

	// Neither the instance admin nor the console is a project that reads its
	// data; they are not anonymous either.
	for name, change := range map[string]func(*auth.Principal){
		"admin key":          func(p *auth.Principal) { p.Admin, p.AdminTenant = true, true },
		"admin's user token": func(p *auth.Principal) { p.UserID, p.Scopes, p.AdminTenant = &user, []string{"read"}, true },
		"acting tenant":      func(p *auth.Principal) { p.ActorTenantID = uuid.New() },
		"console session":    func(p *auth.Principal) { p.SessionID = uuid.New() },
	} {
		actor := p
		change(&actor)
		known[hash] = actor
		w := httptest.NewRecorder()
		send("GET", key, w)
		require.Empty(t, sink.take(), name)
		require.Equal(t, http.StatusOK, w.Code, name)
	}

	// A user token is the project's app reading: it counts like a key,
	// without a word about the user.
	for _, c := range []struct {
		user   uuid.UUID
		scopes []string
		want   observedRead
	}{
		{user, []string{"read"}, observedRead{p.TenantID, 200, true, true, false}},
		{uuid.New(), []string{"read"}, project(404)},
		{user, []string{"upload"}, project(403)},
	} {
		known[hash] = auth.Principal{TenantID: p.TenantID, UserID: &c.user, Scopes: c.scopes}
		send("GET", key, httptest.NewRecorder())
		one(c.want)
	}

	// Refusals: the project's own, then those of nobody.
	p.KeyScopes = []string{}
	known[hash] = p
	send("GET", key, httptest.NewRecorder())
	one(project(403))
	p.KeyScopes = nil
	known[hash] = p
	send("GET", "", httptest.NewRecorder())
	one(observedRead{status: 401})
	unknown, _ := newKey(t, auth.PrefixSecretKey)
	send("GET", unknown, httptest.NewRecorder())
	one(observedRead{status: 401})

	limited := serve(func(d *Deps) { d.RateLimitAPI = RateLimit{Rate: 0.001, Burst: 1} })
	limited("GET", key, httptest.NewRecorder())
	limited("GET", key, httptest.NewRecorder())
	require.Equal(t, []observedRead{{p.TenantID, 200, true, true, false}, project(429)}, sink.take())

	// The other routes tell the recorder nothing.
	g := newGuardServer(t, known, func(d *Deps) { d.HostedReads = &sink })
	for _, other := range []string{"/healthz", "/mcp", "/v1/users", "/v1/users/" + uuid.NewString() + "/samples/stats",
		"/v1/admin/tenants/" + p.TenantID.String() + "/users/" + uuid.NewString() + "/samples"} {
		g.get(other, key, "")
		g.get(other, "", "")
	}
	require.Empty(t, sink.take())
}

// The reads a recorder dropped are a metric while it is on, and no metric at
// all on an instance without it.
func TestHostedReadsDroppedMetric(t *testing.T) {
	render := func(tweak ...func(*Deps)) string {
		var b strings.Builder
		renderMetrics(&b, newGuardServer(t, nil, tweak...).s.metrics, nil)
		return b.String()
	}
	require.NotContains(t, render(), "hosted")
	require.Contains(t, render(func(d *Deps) { d.HostedReads = &observedReads{} }), "\nohs_hosted_reads_dropped_total 7\n")
}
