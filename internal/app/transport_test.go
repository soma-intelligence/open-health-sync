// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/internal/config"
)

func TestDatabaseTransport(t *testing.T) {
	for _, c := range []struct {
		name, url, want string
	}{
		{"this host", "postgres://ohs:secretpw@127.0.0.1:5432/ohs?sslmode=disable", ""},
		{"localhost", "postgres://ohs:secretpw@localhost/ohs", ""},
		{"ipv6 loopback", "postgres://ohs:secretpw@[::1]:5432/ohs?sslmode=disable", ""},
		{"unix socket", "postgres:///ohs?host=/var/run/postgresql", ""},
		{"compose service", "postgres://ohs:secretpw@postgres:5432/ohs?sslmode=disable&pool_max_conns=20", ""},
		{"platform private network", "postgres://ohs:secretpw@ohs-db.railway.internal:5432/ohs?sslmode=disable", ""},
		{"verified", "postgres://ohs:secretpw@db.example.org/ohs?sslmode=verify-full", ""},
		{"disable", "postgres://ohs:secretpw@db.example.org/ohs?sslmode=disable", "in clear"},
		{"private address", "postgres://ohs:secretpw@10.0.0.5/ohs?sslmode=disable", "in clear"},
		{"default is prefer", "postgres://ohs:secretpw@db.example.org/ohs", "falls back to clear"},
		{"allow", "postgres://ohs:secretpw@db.example.org/ohs?sslmode=allow", "falls back to clear"},
		{"require", "postgres://ohs:secretpw@db.example.org/ohs?sslmode=require", "not checked"},
		{"one host of two", "postgres://ohs:secretpw@127.0.0.1,db.example.org/ohs?sslmode=disable", "db.example.org"},
		{"keywords", "host=db.example.org user=ohs password=secretpw dbname=ohs sslmode=disable", "in clear"},
		{"does not parse", "postgres://ohs:secretpw@db.example.org:notaport/ohs", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Join(transportWarnings(config.Config{DatabaseURL: c.url, RawStore: "file:///raw", PublicURL: "https://h.example.org"}), "\n")
			require.NotContains(t, got, "secretpw")
			if c.want == "" {
				require.Empty(t, got)
				return
			}
			require.Contains(t, got, c.want)
			require.Contains(t, got, "OHS_DATABASE_URL")
			require.Contains(t, got, "sslmode=verify-full")
		})
	}
}

func TestOtherTransports(t *testing.T) {
	base := func() config.Config {
		return config.Config{DatabaseURL: "postgres://ohs@127.0.0.1/ohs", RawStore: "file:///raw", PublicURL: "https://h.example.org"}
	}
	require.Empty(t, transportWarnings(base()))

	c := base()
	c.Vault = config.Vault{Provider: "hashicorp", HashiCorpAddr: "http://vault.example.org:8200"}
	require.Len(t, transportWarnings(c), 1)
	require.Contains(t, transportWarnings(c)[0], "OHS_VAULT_HASHICORP_ADDR")
	c.Vault.HashiCorpAddr = "https://vault.example.org:8200"
	require.Empty(t, transportWarnings(c))
	c.Vault.HashiCorpAddr = "http://127.0.0.1:8200"
	require.Empty(t, transportWarnings(c))

	c = base()
	c.RawStore = "s3://bucket?endpoint=http://s3.example.org&path_style=true"
	require.Len(t, transportWarnings(c), 1)
	require.Contains(t, transportWarnings(c)[0], "OHS_RAW_STORE")
	c.RawStore = "s3://bucket?endpoint=http://minio:9000&path_style=true"
	require.Empty(t, transportWarnings(c))
	c.RawStore = "s3://bucket?region=eu-west-3"
	require.Empty(t, transportWarnings(c))

	c = base()
	c.PublicURL = "http://health.example.org"
	require.Len(t, transportWarnings(c), 1)
	require.Contains(t, transportWarnings(c)[0], "OHS_PUBLIC_URL")
	c.PublicURL = "http://localhost:8080"
	require.Empty(t, transportWarnings(c))
	c.PublicURL = "http://nas.local:8080"
	require.Len(t, transportWarnings(c), 1)
}

func TestDoctorWarnsOfClearTransport(t *testing.T) {
	m := map[string]string{
		"OHS_DATABASE_URL":   "postgres://ohs:secretpw@db.invalid:1/ohs?sslmode=disable",
		"OHS_ENCRYPTION_KEY": goodKey(),
		"OHS_RAW_STORE":      "file://" + t.TempDir(),
	}
	out, _ := runDoctorT(t, m, false, nil)
	require.Contains(t, out, "warn  transport: OHS_DATABASE_URL")
	require.NotContains(t, out, "secretpw")
	quick, _ := runDoctorT(t, m, true, nil)
	require.NotContains(t, quick, "transport", "the container healthcheck stays about what is down")
	m["OHS_DATABASE_URL"] = "postgres://ohs:secretpw@db.invalid:1/ohs?sslmode=verify-full"
	out, _ = runDoctorT(t, m, false, nil)
	require.Contains(t, out, "ok    transport")
}
