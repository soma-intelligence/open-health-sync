// SPDX-License-Identifier: AGPL-3.0-only

// Package app wires Open Health Sync roles together and hosts the operator
// diagnostics (doctor).
package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/crypto"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
	"github.com/soma-intelligence/open-health-sync/internal/rekey"
	"github.com/soma-intelligence/open-health-sync/internal/settings"
)

// DoctorOptions tunes Doctor.
type DoctorOptions struct {
	// Quick runs the database and raw store checks only (container healthcheck).
	Quick bool
	// Lookup reads one variable; defaults to os.LookupEnv.
	Lookup func(string) (string, bool)
	// Environ is the full KEY=value list; defaults to os.Environ.
	Environ []string
	// Enabled lists enabled connectors; defaults to connector.Enabled.
	Enabled func(map[string]config.ProviderKeys) []connector.Connector
	// All lists every registered connector; defaults to connector.All.
	All func() []connector.Connector
	// Timeout bounds each network check; defaults to 5 seconds.
	Timeout time.Duration
}

// ErrDoctorFailed is returned when at least one check failed.
var ErrDoctorFailed = errors.New("doctor: one or more checks failed")

// NewEncryptionKey returns a fresh base64 encoded 32 byte key.
func NewEncryptionKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// Doctor runs the configuration checks and writes one "ok", "warn", "skip" or
// "fail" line per check to out. It returns ErrDoctorFailed when any check
// failed (a warning does not count). Output never contains secrets other than
// a newly generated encryption key, printed on purpose so the operator can
// paste it.
func Doctor(ctx context.Context, out io.Writer, o DoctorOptions) error {
	if o.Lookup == nil {
		o.Lookup = os.LookupEnv
	}
	if o.Environ == nil {
		o.Environ = os.Environ()
	}
	if o.Enabled == nil {
		o.Enabled = connector.Enabled
	}
	if o.All == nil {
		o.All = connector.All
	}
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Second
	}
	failed := false
	report := func(name string, err error, detail string) {
		if err != nil {
			failed = true
			fmt.Fprintf(out, "fail  %s: %v\n", name, err)
			return
		}
		if detail != "" {
			fmt.Fprintf(out, "ok    %s (%s)\n", name, detail)
			return
		}
		fmt.Fprintf(out, "ok    %s\n", name)
	}
	get := func(name, def string) string {
		if v, ok := o.Lookup(name); ok && v != "" {
			return v
		}
		return def
	}

	cfg, cfgErr := config.Load(o.Lookup, o.Environ)
	if cfgErr != nil && errors.Is(cfgErr, config.ErrEncryptionKey) && get("OHS_ENCRYPTION_KEY", "") == "" && get("OHS_ENCRYPTION_KEY_FILE", "") == "" {
		key, err := NewEncryptionKey()
		if err != nil {
			report("config", err, "")
		} else {
			failed = true
			fmt.Fprintf(out, "fail  config: OHS_ENCRYPTION_KEY is empty. Paste this generated key into your .env:\nOHS_ENCRYPTION_KEY=%s\n", key)
		}
	} else {
		report("config", cfgErr, "")
	}
	if cfgErr == nil {
		if d := secretSources(cfg, get); d != "" {
			report("secrets", nil, d)
		}
		if cfg.Vault.Provider == "local" && cfg.Vault.RootDerived {
			fmt.Fprintln(out, "warn  vault: vault root key is derived from OHS_ENCRYPTION_KEY: one secret guards both "+
				"(set OHS_VAULT_ROOT_KEY or OHS_VAULT_ROOT_KEY_FILE, or use a KMS provider)")
		}
		if !o.Quick {
			warnings := transportWarnings(cfg)
			for _, w := range warnings {
				fmt.Fprintf(out, "warn  transport: %s\n", w)
			}
			if len(warnings) == 0 {
				report("transport", nil, "nothing leaves this host or its private network in clear")
			}
		}
	}

	// Database and raw store use the raw variables so they are still checked
	// when another part of the configuration is invalid.
	dbURL := get("OHS_DATABASE_URL", "")
	dbErr := checkDB(ctx, dbURL, o.Timeout)
	report("database", dbErr, "")
	if dbErr == nil {
		doctorSchema(ctx, out, report, dbURL, o)
	}
	report("raw store", checkRawStore(ctx, get("OHS_RAW_STORE", "file:///var/lib/ohs/raw"), o.Timeout, !o.Quick), "")

	if !o.Quick {
		public := get("OHS_PUBLIC_URL", "http://localhost:8080")
		report("public url", config.CheckPublicURL(public), public)
		if cfgErr == nil {
			doctorConnectors(out, report, o, cfg, strings.TrimRight(public, "/"))
			if dbErr == nil {
				doctorKeys(ctx, out, report, cfg, dbURL, o.Timeout)
				doctorSettings(ctx, out, o, cfg, dbURL)
			}
		}
	}
	if failed {
		return ErrDoctorFailed
	}
	return nil
}

// doctorSchema compares the schema with the one this binary needs. A process
// whose database is behind or half migrated serves nothing, so the container
// healthcheck (Quick) must not pass while `ohs up` still migrates.
func doctorSchema(ctx context.Context, out io.Writer, report func(string, error, string), dbURL string, o DoctorOptions) {
	const name = "schema"
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	st, err := db.ReadSchemaState(ctx, dbURL)
	if err != nil {
		report(name, errors.New(redact(err, dbURL)), "")
		return
	}
	if st.Database == 0 && !st.Dirty && !o.Quick {
		// The full doctor also runs before the first start, to check a .env.
		fmt.Fprintf(out, "skip  %s: the database is not migrated yet (ohs migrate up)\n", name)
		return
	}
	if err := schemaUsable(st); err != nil {
		report(name, err, "")
		return
	}
	if st.Database > st.Binary {
		fmt.Fprintf(out, "warn  %s: %v\n", name, st.Err())
		return
	}
	report(name, nil, fmt.Sprintf("version %d", st.Database))
}

// schemaUsable is st.Err, except for a database a newer release migrated, or
// migrates right now: during a rolling upgrade the processes of the old
// release keep running on it, and a failed probe would kill them.
func schemaUsable(st db.SchemaState) error {
	if st.Database > st.Binary {
		return nil
	}
	return st.Err()
}

func doctorConnectors(out io.Writer, report func(string, error, string), o DoctorOptions, cfg config.Config, public string) {
	enabled := o.Enabled(cfg.Providers)
	on := map[string]bool{}
	for _, c := range enabled {
		on[c.Slug()] = true
	}
	// A keyed connector with some but not all keys set is a mistake worth a
	// failure; one with none is listed as disabled, so the operator sees it
	// exists.
	for _, c := range o.All() {
		k, ok := c.(connector.KeyedConnector)
		if !ok || on[c.Slug()] {
			continue
		}
		var set, missing []string
		for _, f := range k.RequiredKeys() {
			name := fmt.Sprintf("OHS_%s_%s", strings.ToUpper(c.Slug()), f)
			if cfg.Providers[c.Slug()][f] != "" {
				set = append(set, name)
			} else {
				missing = append(missing, name)
			}
		}
		switch {
		case len(set) > 0 && len(missing) > 0:
			report("connector "+c.Slug(), fmt.Errorf("partially configured, missing %s", strings.Join(missing, ", ")), "")
		case len(set) == 0:
			fmt.Fprintf(out, "skip  connector %s: disabled (no keys)\n", c.Slug())
		}
	}
	if len(enabled) == 0 {
		report("connectors", nil, "none enabled")
		return
	}
	for _, c := range enabled {
		slug := c.Slug()
		var missing []string
		if k, ok := c.(connector.KeyedConnector); ok {
			for _, f := range k.RequiredKeys() {
				if cfg.Providers[slug][f] == "" {
					missing = append(missing, fmt.Sprintf("OHS_%s_%s", strings.ToUpper(slug), f))
				}
			}
		}
		if len(missing) > 0 {
			report("connector "+slug, fmt.Errorf("missing %s", strings.Join(missing, ", ")), "")
			continue
		}
		report("connector "+slug, nil, "")
		if _, pw := connector.AsPassword(c); pw {
			fmt.Fprintf(out, "      %s sign-in page: %s/oauth/%s/signin (nothing to register)\n", slug, public, slug)
		} else if _, ok := connector.AsOAuth(c); ok {
			fmt.Fprintf(out, "      %s callback: %s/oauth/%s/callback\n", slug, public, slug)
		}
	}
}

// doctorKeys counts the stored secrets by the key that seals them. None of
// it fails the doctor: a value under a previous key still opens, and one no
// configured key opens is a past loss, only repaired by connecting again.
func doctorKeys(ctx context.Context, out io.Writer, report func(string, error, string), cfg config.Config, dbURL string, timeout time.Duration) {
	const name = "encryption keys"
	box, err := crypto.NewKeyring(cfg.EncryptionKey, cfg.PreviousEncryptionKeys...)
	if err != nil {
		report(name, err, "")
		return
	}
	// Every value is decrypted: allow more than one network round trip.
	ctx, cancel := context.WithTimeout(ctx, 6*timeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, db.ConnURL(dbURL))
	if err != nil {
		report(name, fmt.Errorf("cannot connect: %s", redact(err, dbURL)), "")
		return
	}
	defer conn.Close(context.Background())
	survey, err := rekey.Inspect(ctx, conn, box)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" { // undefined_table
		fmt.Fprintf(out, "skip  %s: the database is not migrated yet (ohs migrate up)\n", name)
		return
	}
	if err != nil {
		report(name, fmt.Errorf("cannot read the sealed values: %s", redact(err, dbURL)), "")
		return
	}
	var total rekey.Survey
	for _, s := range survey {
		total.Current += s.Current
		total.Legacy += s.Legacy
		total.Previous += s.Previous
		total.Unknown += s.Unknown
	}
	if total.Previous > 0 {
		fmt.Fprintf(out, "warn  %s: %d sealed value(s) still use a previous key: run `ohs admin rekey`\n", name, total.Previous)
	}
	if total.Unknown > 0 {
		fmt.Fprintf(out, "warn  %s: %d sealed value(s) open with no configured key: add the key that sealed them to "+
			"OHS_PREVIOUS_ENCRYPTION_KEYS, or connect those providers again and rotate those webhook secrets\n", name, total.Unknown)
	}
	if box.PreviousKeys() > 0 && total.Previous == 0 {
		fmt.Fprintf(out, "warn  %s: no sealed value uses a previous key any more: "+
			"you can remove OHS_PREVIOUS_ENCRYPTION_KEYS once every process runs with the new key\n", name)
	}
	if total.Previous == 0 && total.Unknown == 0 {
		detail := fmt.Sprintf("%d sealed value(s), all under the active key", total.Current+total.Legacy)
		if total.Legacy > 0 {
			detail += fmt.Sprintf("; %d without a key id, which `ohs admin rekey` adds", total.Legacy)
		}
		report(name, nil, detail)
	}
}

// doctorSettings lists the stored settings a process would not use: names no
// release setting reads any more, and values that do not hold. Both are
// warnings, never failures: a process starts without them.
func doctorSettings(ctx context.Context, out io.Writer, o DoctorOptions, cfg config.Config, dbURL string) {
	const name = "settings"
	box, err := crypto.NewKeyring(cfg.EncryptionKey, cfg.PreviousEncryptionKeys...)
	if err != nil {
		return // the encryption keys check already failed
	}
	ctx, cancel := context.WithTimeout(ctx, 6*o.Timeout)
	defer cancel()
	pool, err := db.Open(ctx, dbURL)
	if err != nil {
		fmt.Fprintf(out, "warn  %s: cannot read the stored settings: %s\n", name, redact(err, dbURL))
		return
	}
	defer pool.Close()
	st, err := settings.NewPG(pool, box).Load(ctx)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" { // undefined_table
		fmt.Fprintf(out, "skip  %s: the database is not migrated yet (ohs migrate up)\n", name)
		return
	}
	if err != nil {
		fmt.Fprintf(out, "warn  %s: cannot read the stored settings: %s\n", name, redact(err, dbURL))
		return
	}
	stored := make(map[string]string, len(st.Rows))
	var invalid []settings.Invalid
	for n, r := range st.Rows {
		if r.OpenErr != nil {
			if s, ok := config.LookupSetting(n); ok && s.Apply != config.ApplyBootstrap && !config.EnvSet(o.Lookup, n) {
				invalid = append(invalid, settings.Invalid{Name: n, Message: "the stored value does not open with OHS_ENCRYPTION_KEY or OHS_PREVIOUS_ENCRYPTION_KEYS: save it again"})
			}
			continue
		}
		stored[n] = r.Value
	}
	_, bad, unknown, err := settings.Resolve(o.Lookup, o.Environ, stored)
	if err != nil {
		fmt.Fprintf(out, "warn  %s: the stored settings cannot be checked: %s\n", name, redact(err, dbURL))
		return
	}
	invalid = append(invalid, bad...)
	sort.Slice(invalid, func(i, j int) bool { return invalid[i].Name < invalid[j].Name })
	if len(unknown) > 0 {
		sort.Strings(unknown)
		fmt.Fprintf(out, "warn  %s: stored values no release setting reads any more: %s (remove them with PATCH /v1/admin/settings {%q: null})\n",
			name, strings.Join(unknown, ", "), unknown[0])
	}
	for _, inv := range invalid {
		fmt.Fprintf(out, "warn  %s: stored value skipped: %s: %s\n", name, inv.Name, strings.TrimPrefix(inv.Message, inv.Name+": "))
	}
}

func checkDB(ctx context.Context, dbURL string, timeout time.Duration) error {
	if dbURL == "" {
		return errors.New("OHS_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, db.ConnURL(dbURL))
	if err != nil {
		return fmt.Errorf("cannot connect: %s", redact(err, dbURL))
	}
	defer conn.Close(context.Background())
	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("query failed: %s", redact(err, dbURL))
	}
	return nil
}

// redact strips the connection URL (it holds the password) out of an error.
func redact(err error, dbURL string) string {
	s := err.Error()
	if dbURL != "" {
		s = strings.ReplaceAll(s, dbURL, "<url>")
	}
	if u, perr := url.Parse(dbURL); perr == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			s = strings.ReplaceAll(s, pw, "***")
		}
	}
	return s
}

// checkRawStore opens and lists the store; with write it also writes and
// deletes a probe object (not in --quick: the healthcheck runs every 10 s).
func checkRawStore(ctx context.Context, rawURL string, timeout time.Duration, write bool) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	st, err := rawstore.Open(rawURL)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("open: %w%s", err, writeHint(rawURL))
		}
		return fmt.Errorf("open: %w", err)
	}
	// A walk of an unused prefix proves the store is reachable without
	// reading or writing any data.
	if err := st.Walk(ctx, "raw/.ohs-doctor/", func([]string) error { return nil }); err != nil {
		return fmt.Errorf("list: %w", err)
	}
	if write {
		if err := rawstore.CheckWritable(ctx, st); err != nil {
			return fmt.Errorf("%w%s", err, writeHint(rawURL))
		}
	}
	return nil
}

// writeHint points at the usual cause of an unwritable folder: the image
// runs as the distroless nonroot user (uid 65532), and a bind mounted host
// folder is owned by someone else.
func writeHint(rawURL string) string {
	if strings.HasPrefix(rawURL, "file:") {
		return " (the container runs as uid 65532: a bind mounted folder needs `chown -R 65532:65532 <folder>` on the host)"
	}
	return " (check the bucket exists and the credentials may write to it)"
}

// secretSources says where the encryption key and the setup token came from
// when one of them uses a _FILE variable, without printing either secret.
func secretSources(cfg config.Config, get func(string, string) string) string {
	describe := func(name string, src config.SecretSource) string {
		switch src {
		case config.SourceFile:
			return name + " read from " + get(name+"_FILE", "")
		case config.SourceCreated:
			return name + " generated into " + get(name+"_FILE", "")
		}
		return ""
	}
	var parts []string
	for _, p := range []string{
		describe("OHS_ENCRYPTION_KEY", cfg.EncryptionKeySource),
		describe("OHS_SETUP_TOKEN", cfg.SetupTokenSource),
	} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "; ")
}
