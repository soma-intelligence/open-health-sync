// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/soma-intelligence/open-health-sync/internal/audit"
	"github.com/soma-intelligence/open-health-sync/internal/auth"
	"github.com/soma-intelligence/open-health-sync/internal/config"
	"github.com/soma-intelligence/open-health-sync/internal/crypto"
	"github.com/soma-intelligence/open-health-sync/internal/db"
	"github.com/soma-intelligence/open-health-sync/internal/rekey"
	"github.com/soma-intelligence/open-health-sync/internal/restate"
	"github.com/soma-intelligence/open-health-sync/internal/tenant"
)

const adminUsage = "usage: ohs admin tenant create --name <name> [--admin] | tenant list | " +
	"tenant admin --tenant <id> [--off] | " +
	"tenant delete --tenant <id> [--confirm <name>] [--erase-users] [--dry-run] | " +
	"key create --tenant <id> [--expires-at <time>] [--scopes <a,b>] | key list --tenant <id> | key revoke --tenant <id> --key <key or prefix> | " +
	"personal setup [--person <name>] [--url <url>] | rekey [--batch <rows>] | restate --all | " +
	"repair-nights [--apply] [--tenant <id>] [--user <id>] [--limit <nights>] [--figures]"

// personalTenant is the tenant `ohs admin personal setup` keeps a person's
// own data in.
const personalTenant = "personal"

var personPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// runAdmin handles the tenant and API key commands. A key is printed once,
// when it is created: it is never stored in clear and cannot be shown again.
func runAdmin(rest []string, out io.Writer) error {
	if len(rest) > 0 && rest[0] == "rekey" {
		return runRekey(rest[1:], out)
	}
	if len(rest) > 0 && rest[0] == "restate" {
		return runRestate(rest[1:], out)
	}
	if len(rest) > 0 && rest[0] == "repair-nights" {
		return runRepairNights(rest[1:], out)
	}
	if len(rest) < 2 {
		return usageErr(adminUsage)
	}
	// Each command has its own flags: a flag another command takes is refused.
	fs := flag.NewFlagSet("admin "+rest[0]+" "+rest[1], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var name, tenantFlag, key, person, publicURL, expiresAt, scopesFlag, confirm *string
	var admin, off, eraseUsers, dryRun *bool
	cmd := rest[0] + " " + rest[1]
	switch cmd {
	case "personal setup":
		person = fs.String("person", "me", "who the data belongs to")
		publicURL = fs.String("url", "", "address the tools call (default OHS_PUBLIC_URL)")
	case "tenant create":
		name = fs.String("name", "", "tenant name")
		admin = fs.Bool("admin", false, "make it an instance admin tenant")
	case "tenant admin":
		tenantFlag = fs.String("tenant", "", "tenant id")
		off = fs.Bool("off", false, "clear the admin mark instead")
	case "tenant delete":
		tenantFlag = fs.String("tenant", "", "tenant id")
		confirm = fs.String("confirm", "", "the tenant's name, typed again")
		eraseUsers = fs.Bool("erase-users", false, "erase the tenant's users with it")
		dryRun = fs.Bool("dry-run", false, "count what would go and change nothing")
	case "tenant list":
	case "key create":
		tenantFlag = fs.String("tenant", "", "tenant id")
		expiresAt = fs.String("expires-at", "", "when the key stops working (RFC 3339 time or YYYY-MM-DD, UTC)")
		scopesFlag = fs.String("scopes", "", "what the key may do, comma separated (default *, everything)")
	case "key list":
		tenantFlag = fs.String("tenant", "", "tenant id")
	case "key revoke":
		tenantFlag = fs.String("tenant", "", "tenant id")
		key = fs.String("key", "", "API key, or the prefix key list shows")
	default:
		return usageErr(adminUsage)
	}
	if err := fs.Parse(rest[2:]); err != nil || fs.NArg() != 0 {
		return usageErr(adminUsage)
	}
	var do func(context.Context, *tenant.Store) error
	// record writes an audit event for the commands that change a tenant's
	// credentials; pool is set before do runs.
	var pool *pgxpool.Pool
	record := func(ctx context.Context, tenantID uuid.UUID, action string, detail map[string]any) error {
		return audit.Record(ctx, pool, audit.Event{Tenant: tenantID, ActorType: audit.Admin, ActorID: "ohs admin",
			Action: action, Detail: detail})
	}
	switch cmd {
	case "tenant create":
		n := strings.TrimSpace(*name)
		if n == "" {
			return usageErr(adminUsage)
		}
		do = func(ctx context.Context, s *tenant.Store) error {
			t, k, err := s.CreateTenant(ctx, n)
			if err != nil {
				return err
			}
			if *admin && !t.Admin {
				if err := s.SetAdmin(ctx, t.ID, true); err != nil {
					return err
				}
				t.Admin = true
			}
			if err := record(ctx, t.ID, audit.TenantCreate, map[string]any{"key_prefix": shortKey(k), "admin": t.Admin}); err != nil {
				return err
			}
			role := ""
			if t.Admin {
				role = ", instance admin"
			}
			_, err = fmt.Fprintf(out, "tenant %s created (id %s%s)\nAPI key, shown only this once, store it now:\n%s\n", t.Name, t.ID, role, k)
			return err
		}
	case "tenant admin":
		id, err := uuid.Parse(*tenantFlag)
		if err != nil {
			return fmt.Errorf("--tenant %q is not a tenant id (ohs admin tenant list shows them)", *tenantFlag)
		}
		do = func(ctx context.Context, s *tenant.Store) error {
			err := s.SetAdmin(ctx, id, !*off)
			if errors.Is(err, tenant.ErrNotFound) {
				return fmt.Errorf("no tenant with id %s", id)
			}
			if err != nil {
				return err
			}
			if err := record(ctx, id, audit.TenantAdmin, map[string]any{"admin": !*off}); err != nil {
				return err
			}
			state := "is now an instance admin: its API keys may change instance settings (/v1/admin)"
			if *off {
				state = "is no longer an instance admin"
			}
			_, err = fmt.Fprintf(out, "tenant %s %s\n", id, state)
			return err
		}
	case "tenant delete":
		if *tenantFlag == "" {
			return usageErr(adminUsage)
		}
		id, err := uuid.Parse(*tenantFlag)
		if err != nil {
			return fmt.Errorf("--tenant %q is not a tenant id (ohs admin tenant list shows them)", *tenantFlag)
		}
		if *confirm == "" && !*dryRun {
			return errors.New("--confirm takes the tenant's name, typed again (ohs admin tenant list shows it); --dry-run shows what would go")
		}
		do = func(ctx context.Context, s *tenant.Store) error {
			return deleteTenant(ctx, s, id, tenant.DeleteTenantOptions{Confirm: *confirm, EraseUsers: *eraseUsers,
				DryRun: *dryRun, Protected: os.Getenv("OHS_BOOTSTRAP_TENANT"),
				Event: audit.Event{ActorType: audit.Admin, ActorID: "ohs admin"}}, out)
		}
	case "personal setup":
		if !personPattern.MatchString(*person) {
			return usageErr("--person takes 1 to 64 letters, digits, '.', '_' or '-' (" + adminUsage + ")")
		}
		u := *publicURL
		if u == "" {
			u = os.Getenv("OHS_PUBLIC_URL")
		}
		if u == "" {
			u = "http://localhost:8080"
		}
		if err := config.CheckPublicURL(u); err != nil {
			return fmt.Errorf("--url: %w", err)
		}
		do = func(ctx context.Context, s *tenant.Store) error {
			// The person's user needs vault keys before anything can be
			// stored for them: the store gives them, as the API does.
			v, err := userVault(ctx, s.Pool())
			if err != nil {
				return err
			}
			if v != nil {
				s = s.WithVault(v)
			}
			return personalSetup(ctx, s, *person, strings.TrimRight(u, "/"), out, record)
		}
	case "tenant list":
		do = func(ctx context.Context, s *tenant.Store) error { return listTenants(ctx, s, out) }
	default: // key create, list, revoke
		if *tenantFlag == "" || (key != nil && *key == "") {
			return usageErr(adminUsage)
		}
		id, err := uuid.Parse(*tenantFlag)
		if err != nil {
			return fmt.Errorf("--tenant %q is not a tenant id (ohs admin tenant list shows them)", *tenantFlag)
		}
		k := ""
		if key != nil {
			k = *key
		}
		var expires *time.Time
		if expiresAt != nil {
			if expires, err = parseExpiry(*expiresAt, time.Now()); err != nil {
				return err
			}
		}
		var scopes []string
		if scopesFlag != nil {
			if scopes, err = parseScopes(*scopesFlag); err != nil {
				return err
			}
		}
		do = keyCommand(rest[1], id, k, tenant.KeyOptions{ExpiresAt: expires, Scopes: scopes}, out, record)
	}
	url, err := databaseURL()
	if err != nil {
		return err
	}
	ctx := context.Background()
	if pool, err = db.Open(ctx, url); err != nil {
		return err
	}
	defer pool.Close()
	return do(ctx, tenant.New(pool))
}

// personalSetup makes a one person install ready for the recipes: the
// personal tenant, a user for person, and a fresh API key. It prints them as
// an env file, so `ohs admin personal setup > ~/.ohs.env` is the whole step.
// It is safe to run again: the tenant and the user are reused, and only a new
// key is added (the key is never stored in clear, so an old one cannot be
// shown again).
func personalSetup(ctx context.Context, s *tenant.Store, person, publicURL string, out io.Writer,
	record func(context.Context, uuid.UUID, string, map[string]any) error) error {
	t, key, err := s.EnsureTenant(ctx, personalTenant)
	if err != nil {
		return err
	}
	// A one person install runs its own instance: the personal tenant
	// manages it from the console.
	if !t.Admin {
		if err := s.SetAdmin(ctx, t.ID, true); err != nil {
			return err
		}
	}
	action := audit.TenantCreate
	if key == "" {
		if key, err = s.CreateKey(ctx, t.ID); err != nil {
			return err
		}
		action = audit.KeyCreate
	}
	if err := record(ctx, t.ID, action, map[string]any{"key_prefix": shortKey(key)}); err != nil {
		return err
	}
	u, created, err := s.EnsureUser(ctx, t.ID, person)
	if errors.Is(err, tenant.ErrConflict) {
		return fmt.Errorf("the user %q is being deleted: wait for the deletion to finish, or pick another --person", person)
	}
	if err != nil {
		return err
	}
	state := "found"
	if created {
		state = "created"
	}
	// A user found without keys (made before the vault, or by a command that
	// had no key to give) gets them now.
	if err := ensureUserKeys(ctx, s, t.ID, u.ID); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, `# Open Health Sync, personal setup for %q (user %s, tenant %s %s).
# The key below is new and shown only this once. Keep this file private (chmod 600).
# Earlier keys keep working until revoked: ohs admin key list --tenant %s
OHS_URL=%s
OHS_KEY=%s
OHS_USER=%s
`, person, state, t.Name, t.ID, t.ID, publicURL, key, u.ID)
	return err
}

// parseExpiry reads --expires-at: an RFC 3339 time, or a day (YYYY-MM-DD,
// midnight UTC), after now. Empty means no expiry.
func parseExpiry(v string, now time.Time) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		if t, err = time.Parse(time.DateOnly, v); err != nil {
			return nil, fmt.Errorf("--expires-at %q is not an RFC 3339 time (2027-01-01T00:00:00Z) or a day (2027-01-01)", v)
		}
	}
	t = t.UTC()
	if !t.After(now) {
		return nil, fmt.Errorf("--expires-at %s must be a time in the future", t.Format(time.RFC3339))
	}
	return &t, nil
}

// parseScopes reads --scopes: key scopes separated by commas. Empty means
// every scope.
func parseScopes(v string) ([]string, error) {
	var scopes []string
	for _, sc := range strings.Split(v, ",") {
		if sc = strings.TrimSpace(sc); sc != "" {
			scopes = append(scopes, sc)
		}
	}
	if _, err := auth.NormalizeKeyScopes(scopes); err != nil {
		return nil, fmt.Errorf("--scopes %q names an unknown scope; the scopes are: %s", v, strings.Join(auth.KeyScopes, ", "))
	}
	return scopes, nil
}

// keyCommand runs key create, list or revoke for tenant id. opts are the
// expiry and the scopes of a created key: no expiry is a key that lives
// until it is revoked, no scopes one that does everything.
func keyCommand(action string, id uuid.UUID, key string, opts tenant.KeyOptions, out io.Writer,
	record func(context.Context, uuid.UUID, string, map[string]any) error) func(context.Context, *tenant.Store) error {
	return func(ctx context.Context, s *tenant.Store) error {
		switch action {
		case "create":
			k, info, err := s.CreateKeyWith(ctx, id, opts)
			switch {
			case errors.Is(err, tenant.ErrNotFound):
				return fmt.Errorf("no tenant with id %s", id)
			case errors.Is(err, tenant.ErrExpiryPast):
				return errors.New("--expires-at must be a time in the future")
			case err != nil:
				return err
			}
			detail, life := map[string]any{"key_prefix": shortKey(k), "scopes": info.Scopes}, ""
			if info.ExpiresAt != nil {
				at := info.ExpiresAt.UTC().Format(time.RFC3339)
				detail["expires_at"] = at
				life = ", expires " + at
			}
			if !slices.Contains(info.Scopes, auth.ScopeAll) {
				life += ", scopes " + strings.Join(info.Scopes, ",")
			}
			if err := record(ctx, id, audit.KeyCreate, detail); err != nil {
				return err
			}
			_, err = fmt.Fprintf(out, "API key for tenant %s%s, shown only this once, store it now:\n%s\n", id, life, k)
			return err
		case "list":
			keys, err := s.ListKeys(ctx, id)
			if errors.Is(err, tenant.ErrNotFound) {
				return fmt.Errorf("no tenant with id %s", id)
			}
			if err != nil {
				return err
			}
			return printKeys(out, keys)
		default: // revoke
			err := s.RevokeKeyByPrefix(ctx, id, key)
			switch {
			case errors.Is(err, tenant.ErrNotFound):
				return fmt.Errorf("no key %s for tenant %s (ohs admin key list --tenant %s shows them)", shortKey(key), id, id)
			case errors.Is(err, tenant.ErrAmbiguousPrefix):
				return fmt.Errorf("prefix %q matches several keys: pass the whole key", key)
			case err != nil:
				return err
			}
			if err := record(ctx, id, audit.KeyRevoke, map[string]any{"key_prefix": shortKey(key)}); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "key %s revoked\n", shortKey(key)); err != nil {
				return err
			}
			keys, err := s.ListKeys(ctx, id)
			if err != nil {
				return err
			}
			for _, k := range keys {
				if k.RevokedAt == nil {
					return nil
				}
			}
			_, err = fmt.Fprintf(out, "warning: tenant %s has no active API key left; ohs admin key create --tenant %s makes one\n", id, id)
			return err
		}
	}
}

// shortKey never echoes more of a secret than the prefix key list shows.
func shortKey(k string) string {
	if len(k) > 12 {
		return k[:12] + "..."
	}
	return k
}

func listTenants(ctx context.Context, s *tenant.Store, out io.Writer) error {
	ts, err := s.ListTenants(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tCREATED\tACTIVE KEYS\tSTATUS\tADMIN")
	for _, t := range ts {
		admin := "-"
		if t.Admin {
			admin = "yes"
		}
		status := "active"
		if t.DeletingAt != nil {
			status = "deleting"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", t.ID, t.Name, t.CreatedAt.UTC().Format(time.RFC3339), t.ActiveKeys,
			status, admin)
	}
	return w.Flush()
}

// deleteTenant runs `ohs admin tenant delete` and says what it did, or in
// a dry run what it would do.
func deleteTenant(ctx context.Context, s *tenant.Store, id uuid.UUID, o tenant.DeleteTenantOptions, out io.Writer) error {
	got, err := s.DeleteTenant(ctx, id, o)
	switch {
	case errors.Is(err, tenant.ErrNotFound):
		return fmt.Errorf("no tenant with id %s", id)
	case errors.Is(err, tenant.ErrConfirmName):
		return errors.New("--confirm is not the tenant's name (ohs admin tenant list shows it)")
	case errors.Is(err, tenant.ErrTenantHasUsers):
		return fmt.Errorf("tenant %s still has users: add --erase-users to erase them with it (--dry-run counts them)", id)
	case errors.Is(err, tenant.ErrProtectedTenant):
		return errors.New("this is the OHS_BOOTSTRAP_TENANT tenant, made again at every start: it is never deleted")
	case errors.Is(err, tenant.ErrLastTenant):
		return errors.New("this is the last tenant of the instance: it is never deleted")
	case errors.Is(err, tenant.ErrLastAdmin):
		return errors.New("this is the last instance admin tenant: make another one admin first (ohs admin tenant admin --tenant <id>)")
	case err != nil:
		return err
	}
	counts := fmt.Sprintf("%d user(s), %d connection(s), %d raw file(s)", got.Users, got.Connections, got.RawFiles)
	switch got.Status {
	case tenant.TenantPlanned:
		_, err = fmt.Fprintf(out, "tenant %s (id %s): deleting it would remove %s and revoke %d API key(s); nothing was changed\n",
			got.Tenant.Name, id, counts, got.KeysRevoked)
	case tenant.TenantDeleting:
		_, err = fmt.Fprintf(out, "tenant %s (id %s) is being deleted: its keys are revoked and its %s are erased by the "+
			"deletion worker of the running server; it leaves ohs admin tenant list once its last user is gone\n",
			got.Tenant.Name, id, counts)
	default:
		_, err = fmt.Fprintf(out, "tenant %s (id %s) deleted, with %d API key(s)\n", got.Tenant.Name, id, got.KeysRevoked)
	}
	return err
}

func printKeys(out io.Writer, keys []tenant.APIKey) error {
	when := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.UTC().Format(time.RFC3339)
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PREFIX\tCREATED\tLAST USED\tREVOKED\tEXPIRES\tSCOPES")
	for _, k := range keys {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", k.Prefix, k.CreatedAt.UTC().Format(time.RFC3339),
			when(k.LastUsedAt), when(k.RevokedAt), when(k.ExpiresAt), strings.Join(k.Scopes, ","))
	}
	return w.Flush()
}

// runRestate implements `ohs admin restate --all`: it asks the etl role for a
// new background pass over the stored records of every user.
func runRestate(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("admin restate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	all := fs.Bool("all", false, "every user of the instance")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !*all {
		return usageErr(adminUsage)
	}
	url, err := databaseURL()
	if err != nil {
		return err
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()
	n, err := restate.RequestAll(ctx, pool)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "a new pass over the stored records of %d user(s) is asked for; the etl role makes it in the background\n", n)
	return err
}

// runRekey implements `ohs admin rekey`: every sealed secret not yet under
// OHS_ENCRYPTION_KEY is re-sealed under it (docs/key-rotation.md). It prints
// counts and the rows no configured key opens, never a secret, and fails when
// there is such a row, which it leaves as it is.
func runRekey(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("admin rekey", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	batch := fs.Int("batch", rekey.DefaultBatch, "rows read at once")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *batch < 1 {
		return usageErr(adminUsage)
	}
	cfg, err := config.Load(os.LookupEnv, os.Environ())
	if err != nil {
		return err
	}
	box, err := crypto.NewKeyring(cfg.EncryptionKey, cfg.PreviousEncryptionKeys...)
	if err != nil {
		return err
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	fmt.Fprintf(out, "rekey: sealing under OHS_ENCRYPTION_KEY, %d previous key(s) configured\n", box.PreviousKeys())
	counts, err := rekey.Run(ctx, pool, box, rekey.Options{
		Batch: *batch,
		OnFailure: func(f rekey.Failure) {
			fmt.Fprintf(out, "failed  %s %s: no configured key opens it, left as it is\n", f.Column, f.Row)
		},
	})
	var total rekey.Counts
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "COLUMN\tREWRITTEN\tALREADY CURRENT\tFAILED")
	for _, c := range counts {
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\n", c.Column, c.Rewritten, c.Current, c.Failed)
		total.Rewritten += c.Rewritten
		total.Current += c.Current
		total.Failed += c.Failed
	}
	fmt.Fprintf(w, "total\t%d\t%d\t%d\n", total.Rewritten, total.Current, total.Failed)
	if ferr := w.Flush(); ferr != nil && err == nil {
		err = ferr
	}
	if err != nil {
		return err
	}
	// A vault root key derived from OHS_ENCRYPTION_KEY rotates with it.
	if err := rekeyVaultRoot(ctx, cfg, pool, out); err != nil {
		return err
	}
	if total.Failed > 0 {
		return fmt.Errorf("%d sealed value(s) open with no configured key and were left as they are: "+
			"add the key that sealed them to OHS_PREVIOUS_ENCRYPTION_KEYS and run again, "+
			"or reconnect those providers, rotate those webhook secrets and save those provider keys again in the console", total.Failed)
	}
	return nil
}
