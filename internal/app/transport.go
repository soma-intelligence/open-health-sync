// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/config"
)

// transportWarnings lists the connections of cfg that may carry health data,
// keys or credentials in clear over a network, one sentence each: the
// database, the key provider, the raw store and the address clients use. It
// reads the configuration only and never repeats a credential.
//
// A connection that stays on this host, or goes to a name only a private
// network resolves (a compose service, a platform's .internal name), is left
// out: the bundled compose file and the platform templates are made of those.
func transportWarnings(cfg config.Config) []string {
	out := databaseTransport(cfg.DatabaseURL)
	if cfg.Vault.Provider == "hashicorp" && clearURL(cfg.Vault.HashiCorpAddr) {
		out = append(out, "OHS_VAULT_HASHICORP_ADDR is http: the Vault token and the tenant keys cross the network in clear; use https")
	}
	if u, err := url.Parse(cfg.RawStore); err == nil && u.Scheme == "s3" && clearURL(u.Query().Get("endpoint")) {
		out = append(out, "OHS_RAW_STORE has an http endpoint: object names and what is not sealed cross the network in clear; use https")
	}
	if clearURL(cfg.PublicURL) {
		out = append(out, "OHS_PUBLIC_URL is http: API keys, tokens and health data cross the network in clear; "+
			"terminate TLS at a reverse proxy and use its https address")
	}
	return out
}

// databaseTransport is the part of transportWarnings about OHS_DATABASE_URL.
// pgx resolves sslmode, its environment variables included, into the
// attempts it makes in turn, so an attempt without TLS after one with it is
// what sslmode=prefer (the default) and allow come to.
func databaseTransport(dbURL string) []string {
	pc, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil
	}
	type seen struct{ clear, unverified, encrypted bool }
	hosts := map[string]*seen{}
	var order []string
	note := func(host string, t *tls.Config) {
		if privateHost(host) {
			return
		}
		s, ok := hosts[host]
		if !ok {
			s = &seen{}
			hosts[host] = s
			order = append(order, host)
		}
		switch {
		case t == nil:
			s.clear = true
		case t.InsecureSkipVerify && t.VerifyPeerCertificate == nil && t.VerifyConnection == nil:
			s.encrypted, s.unverified = true, true
		default:
			s.encrypted = true
		}
	}
	note(pc.ConnConfig.Host, pc.ConnConfig.TLSConfig)
	for _, f := range pc.ConnConfig.Fallbacks {
		note(f.Host, f.TLSConfig)
	}
	var out []string
	for _, h := range order {
		var what string
		switch s := hosts[h]; {
		case s.clear && s.encrypted:
			what = "falls back to clear when the server, or someone in between, refuses TLS"
		case s.clear:
			what = "is in clear"
		case s.unverified:
			what = "is encrypted, but the server's certificate is not checked: anyone in between can pose as it"
		default:
			continue
		}
		out = append(out, fmt.Sprintf("OHS_DATABASE_URL: the connection to %s %s; use sslmode=verify-full (with sslrootcert for a private CA)", h, what))
	}
	return out
}

// clearURL reports whether raw is a plain http URL to a host off this
// machine and off a private network.
func clearURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "http" && u.Hostname() != "" && !privateHost(u.Hostname())
}

// privateHost reports whether traffic to host stays on this machine (a unix
// socket, a loopback address, localhost) or goes to a name with no meaning
// outside a private network: a single label, as compose names a service, or
// one under .internal, the top level domain reserved for private use.
func privateHost(host string) bool {
	if strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") {
		return true
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return ip.IsLoopback()
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return !strings.Contains(host, ".") || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal")
}
