// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/crypto"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/settings"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
	"github.com/soma-intelligence/open-health-sync/internal/vault"
)

// syncBuffer is a log sink safe for concurrent writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func testConfig(t *testing.T, url string) config.Config {
	return config.Config{
		DatabaseURL:     url,
		RawStore:        "file://" + t.TempDir(),
		Listen:          freeAddr(t),
		LogLevel:        "info",
		BootstrapTenant: "dev",
		Roles:           map[string]bool{"api": true, "etl": true},
		Metrics:         true,
		EncryptionKey:   make([]byte, 32),
		Vault:           testVault(t),
	}
}

// testVault is the local provider with the root key Load derives from the
// zero encryption key of testConfig.
func testVault(t *testing.T) config.Vault {
	root, err := config.DeriveVaultRootKey(make([]byte, 32))
	require.NoError(t, err)
	return config.Vault{Provider: "local", RootKey: root, RootDerived: true}
}

// start runs the app until the test ends and waits for /healthz.
func start(t *testing.T, cfg config.Config, logs *syncBuffer) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, logs) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := http.Get("http://" + cfg.Listen + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case err := <-done:
			cancel()
			t.Fatalf("app stopped early: %v\n%s", err, logs)
		default:
		}
		require.True(t, time.Now().Before(deadline), "app never became healthy:\n%s", logs)
		time.Sleep(50 * time.Millisecond)
	}
	var once sync.Once
	var stopErr error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case stopErr = <-done:
			case <-time.After(30 * time.Second):
				stopErr = context.DeadlineExceeded
			}
		})
		return stopErr
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func bootstrapKeys(t *testing.T, logs string) []string {
	t.Helper()
	var keys []string
	sc := bufio.NewScanner(strings.NewReader(logs))
	for sc.Scan() {
		var line map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &line), "every log line is JSON: %q", sc.Text())
		if k, ok := line["api_key"].(string); ok {
			assert.Equal(t, "WARN", line["level"])
			keys = append(keys, k)
		}
	}
	return keys
}

func TestRunServesAndBootstraps(t *testing.T) {
	url := db.TestDB(t)
	cfg := testConfig(t, url)
	logs := &syncBuffer{}
	stop := start(t, cfg, logs)

	keys := bootstrapKeys(t, logs.String())
	require.Len(t, keys, 1, "the bootstrap key is logged once:\n%s", logs)
	req, _ := http.NewRequest("GET", "http://"+cfg.Listen+"/v1/providers", nil)
	req.Header.Set("Authorization", "Bearer "+keys[0])
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)

	get := func(addr, p string) int {
		t.Helper()
		res, err := http.Get("http://" + addr + p)
		require.NoError(t, err)
		res.Body.Close()
		return res.StatusCode
	}
	assert.Equal(t, http.StatusOK, get(cfg.Listen, "/readyz"))
	assert.Equal(t, http.StatusForbidden, get(cfg.Listen, "/metrics"), "no metrics token, no scrape")
	require.NoError(t, stop(), "graceful shutdown")

	// A second start finds the tenant: no new key, nothing logged. It
	// serves /metrics on an address of its own.
	cfg.Listen = freeAddr(t)
	cfg.MetricsListen = freeAddr(t)
	logs2 := &syncBuffer{}
	stop2 := start(t, cfg, logs2)
	assert.Equal(t, http.StatusOK, get(cfg.MetricsListen, "/metrics"))
	assert.Equal(t, http.StatusNotFound, get(cfg.Listen, "/metrics"))
	require.NoError(t, stop2())
	assert.Empty(t, bootstrapKeys(t, logs2.String()))
	assert.NotContains(t, logs2.String(), keys[0])

	pool, err := db.Open(context.Background(), url)
	require.NoError(t, err)
	defer pool.Close()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM ohs_core.tenants WHERE name = 'dev'`).Scan(&n))
	assert.Equal(t, 1, n)
}

func TestRunETLOnlyHasNoListener(t *testing.T) {
	cfg := testConfig(t, db.TestDB(t))
	cfg.Roles = map[string]bool{"etl": true}
	cfg.BootstrapTenant = ""
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, &syncBuffer{}) }()
	time.Sleep(500 * time.Millisecond)
	_, err := http.Get("http://" + cfg.Listen + "/healthz")
	assert.Error(t, err, "the etl role alone does not listen")
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("etl role did not stop")
	}
}

func TestRunFailsFast(t *testing.T) {
	cfg := testConfig(t, db.TestDB(t))
	cfg.LogLevel = "loud"
	err := run(context.Background(), cfg, &syncBuffer{})
	assert.ErrorContains(t, err, "OHS_LOG_LEVEL")

	cfg = testConfig(t, "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	err = run(context.Background(), cfg, &syncBuffer{})
	assert.Error(t, err)

	// The listen address is taken: Run returns the error instead of hanging.
	l, lerr := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, lerr)
	defer l.Close()
	cfg = testConfig(t, db.TestDB(t))
	cfg.Listen = l.Addr().String()
	errc := make(chan error, 1)
	go func() { errc <- run(context.Background(), cfg, &syncBuffer{}) }()
	select {
	case err := <-errc:
		assert.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not fail on a taken port")
	}
}

// blockingStore hangs every Get: until the read context ends when honour is
// true, forever otherwise (a stuck driver call).
type blockingStore struct {
	rawstore.Store
	honour  bool
	entered chan struct{}
}

func (b blockingStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return nil, b.block(ctx)
}

// DeletePrefix hangs like Get (a stuck deletion job).
func (b blockingStore) DeletePrefix(ctx context.Context, prefix string) error {
	return b.block(ctx)
}

func (b blockingStore) block(ctx context.Context) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	if b.honour {
		<-ctx.Done()
		return ctx.Err()
	}
	select {} // never returns
}

// queueStuckJob registers one raw object for a fresh user and queues its job.
func queueStuckJob(t *testing.T, url string) {
	t.Helper()
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	require.NoError(t, err)
	defer pool.Close()
	st := tenant.New(pool)
	ten, _, err := st.CreateTenant(ctx, "stuck")
	require.NoError(t, err)
	u, err := st.CreateUser(ctx, ten.ID, "")
	require.NoError(t, err)
	key := rawstore.Key(ten.ID, u.ID, "apple_health", time.Now().UTC(), "b", 0)
	_, err = pool.Exec(ctx, `INSERT INTO ohs_sync.raw_objects (tenant_id, user_id, provider, key, content_hash, size_bytes, batch, part, data_type)
		VALUES ($1, $2, 'apple_health', $3, 'h', 1, 'b', 0, 'HKQuantityTypeIdentifierHeartRate')`, ten.ID, u.ID, key)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO ohs_sync.etl_jobs (tenant_id, user_id, provider, key, tier) VALUES ($1, $2, 'apple_health', $3, 'high_freq')`,
		ten.ID, u.ID, key)
	require.NoError(t, err)
}

// queueStuckDeletion queues a deletion job for a fresh user.
func queueStuckDeletion(t *testing.T, url string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	require.NoError(t, err)
	defer pool.Close()
	st := tenant.New(pool)
	ten, _, err := st.CreateTenant(ctx, "stuck")
	require.NoError(t, err)
	u, err := st.CreateUser(ctx, ten.ID, "")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE ohs_core.end_users SET status = 'deleting' WHERE id = $1`, u.ID)
	require.NoError(t, err)
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO ohs_core.deletion_jobs (tenant_id, user_id) VALUES ($1, $2) RETURNING id`, ten.ID, u.ID).Scan(&id))
	return id
}

func TestRunShutdownBoundedByGrace(t *testing.T) {
	type tc struct {
		job    string // "etl" or "deletion"
		honour bool
	}
	for _, c := range []tc{{"etl", true}, {"etl", false}, {"deletion", true}, {"deletion", false}} {
		honour := c.honour
		name := c.job + " " + map[bool]string{true: "job honours cancel", false: "job ignores cancel"}[honour]
		t.Run(name, func(t *testing.T) {
			url := db.TestDB(t)
			var deletionJob uuid.UUID
			if c.job == "etl" {
				queueStuckJob(t, url)
			} else {
				deletionJob = queueStuckDeletion(t, url)
			}
			cfg := testConfig(t, url)
			cfg.BootstrapTenant = ""
			entered := make(chan struct{}, 1)
			opts := options{
				grace:  500 * time.Millisecond,
				margin: 500 * time.Millisecond,
				wrapRaw: func(s rawstore.Store) rawstore.Store {
					return blockingStore{Store: s, honour: honour, entered: entered}
				},
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runWith(ctx, cfg, &syncBuffer{}, opts) }()
			select {
			case <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("the job never started")
			}
			start := time.Now()
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("run did not return within the shutdown grace")
			}
			took := time.Since(start)
			assert.Less(t, took, 2500*time.Millisecond)
			if honour {
				assert.GreaterOrEqual(t, took, opts.grace, "the job in flight got its grace")
			}
			if c.job == "deletion" && honour {
				pool, err := db.Open(context.Background(), url)
				require.NoError(t, err)
				defer pool.Close()
				var status string
				require.NoError(t, pool.QueryRow(context.Background(),
					`SELECT status FROM ohs_core.deletion_jobs WHERE id = $1`, deletionJob).Scan(&status))
				assert.Equal(t, "pending", status, "a deletion cut short stays pending")
			}
		})
	}
}

func TestRunDeletesUserThroughWorker(t *testing.T) {
	url := db.TestDB(t)
	cfg := testConfig(t, url)
	logs := &syncBuffer{}
	start(t, cfg, logs)
	keys := bootstrapKeys(t, logs.String())
	require.Len(t, keys, 1)
	client := &http.Client{Timeout: 10 * time.Second}
	call := func(method, path, body string) (int, []byte) {
		req, err := http.NewRequest(method, "http://"+cfg.Listen+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+keys[0])
		res, err := client.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}
	code, b := call("POST", "/v1/users", `{"external_ref":"bye"}`)
	require.Equal(t, http.StatusCreated, code, string(b))
	var u struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(b, &u))

	code, b = call("DELETE", "/v1/users/"+u.ID, "")
	require.Equal(t, http.StatusAccepted, code, string(b))
	var job struct {
		JobID string `json:"job_id"`
	}
	require.NoError(t, json.Unmarshal(b, &job))
	require.NotEmpty(t, job.JobID)
	code, _ = call("GET", "/v1/users/"+u.ID, "")
	assert.Equal(t, http.StatusNotFound, code)

	pool, err := db.Open(context.Background(), url)
	require.NoError(t, err)
	defer pool.Close()
	require.Eventually(t, func() bool {
		var n int
		err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM ohs_core.end_users WHERE id = $1`, u.ID).Scan(&n)
		return err == nil && n == 0
	}, 20*time.Second, 100*time.Millisecond, "the etl role's worker finishes the job:\n%s", logs)
	var status string
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT status FROM ohs_core.deletion_jobs WHERE id = $1`, job.JobID).Scan(&status))
	assert.Equal(t, "done", status)
}

// A read's audit event waits in the batch writer; stopping the process
// writes it, after the HTTP server has stopped and before the pool closes.
func TestRunFlushesAuditAtShutdown(t *testing.T) {
	url := db.TestDB(t)
	cfg := testConfig(t, url)
	logs := &syncBuffer{}
	stop := start(t, cfg, logs)
	keys := bootstrapKeys(t, logs.String())
	require.Len(t, keys, 1)
	const reads = 5
	for range reads {
		req, _ := http.NewRequest("GET", "http://"+cfg.Listen+"/v1/providers", nil)
		req.Header.Set("Authorization", "Bearer "+keys[0])
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
	}
	require.NoError(t, stop(), "graceful shutdown")
	assert.NotContains(t, logs.String(), "audit: batch not written")
	assert.NotContains(t, logs.String(), "audit: flush at shutdown")

	pool, err := db.Open(context.Background(), url)
	require.NoError(t, err)
	defer pool.Close()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ohs_core.audit_events WHERE action = 'config.read'`).Scan(&n))
	assert.Equal(t, reads, n, "every read is in the audit log once the process has stopped")
}

// A level saved in the console reaches the running process without a
// restart: after a reload a debug line is written, before it none.
func TestLiveSettingsApplyWithoutRestart(t *testing.T) {
	url := db.TestDB(t)
	cfg := testConfig(t, url)
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	opts := options{
		grace: time.Second, margin: time.Second,
		// The environment a reload resolves the stored rows over.
		lookup: func(k string) (string, bool) {
			v, ok := map[string]string{
				"OHS_DATABASE_URL":   url,
				"OHS_ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
			}[k]
			return v, ok
		},
		environ:     []string{},
		reloadEvery: 200 * time.Millisecond,
	}
	go func() { done <- runWith(ctx, cfg, logs, opts) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Logf("run stopped: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("run did not stop")
		}
	})
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "ohs started") },
		30*time.Second, 50*time.Millisecond)

	slog.Debug("probe before")
	require.NotContains(t, logs.String(), "probe before", "info level: no debug line")

	pool, err := db.Open(ctx, url)
	require.NoError(t, err)
	defer pool.Close()
	box, err := crypto.NewKeyring(cfg.EncryptionKey)
	require.NoError(t, err)
	_, err = settings.NewPG(pool, box).Apply(ctx, 0, settings.Change{
		By: uuid.New(), Put: map[string]string{"OHS_LOG_LEVEL": "debug"},
	})
	require.NoError(t, err)

	// Within two reload intervals (and the test's own slack for a slow CI).
	ok := assert.Eventually(t, func() bool {
		slog.Debug("probe after")
		return strings.Contains(logs.String(), "probe after")
	}, 5*time.Second, 50*time.Millisecond)
	if !ok {
		t.Log(logs.String())
	}
}

// An instance upgraded from a version without the vault seals what that
// version stored, without a command: the etl role converts it in the
// background and says when nothing is left.
func TestRunSealsOlderDataByItself(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	url := db.TestDB(t)
	pool, err := db.Open(ctx, url)
	require.NoError(t, err)
	defer pool.Close()
	var tn, user uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_core.tenants (name) VALUES ('old') RETURNING id`).Scan(&tn))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO ohs_core.end_users (tenant_id, external_ref) VALUES ($1, 'u') RETURNING id`, tn).Scan(&user))
	_, err = pool.Exec(ctx, `INSERT INTO ohs_data.quantity_samples
		(tenant_id, user_id, provider, quantity_type, value, unit, start_date, end_date, content_hash, metadata)
		SELECT $1, $2, 'dev', 'heart_rate', 60, 'bpm', t, t, 'h' || t, '{}'
		FROM generate_series(now() - interval '30 days', now() - interval '1 day', interval '1 hour') t`, tn, user)
	require.NoError(t, err)

	cfg := testConfig(t, url)
	cfg.Vault.AutoSeal = true
	logs := &syncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- runWith(ctx, cfg, logs, options{grace: ShutdownGrace, margin: shutdownMargin, sealDelay: time.Millisecond})
	}()
	require.Eventually(t, func() bool {
		st, err := vault.Status(ctx, pool)
		return err == nil && st.Sealed()
	}, 60*time.Second, 50*time.Millisecond, "%s", logs)
	var clear int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ohs_data.quantity_samples WHERE value IS NOT NULL`).Scan(&clear))
	assert.Zero(t, clear)
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "vault: sealing pass done") }, 10*time.Second, 20*time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("the server stopped with the sealer: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	require.NoError(t, <-done)
}
