// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"errors"
	"fmt"
	"io"
)

// usageError is a command line the binary does not accept. main exits 2 for
// it, 1 for any other failure.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usageErr(msg string) error { return usageError{msg: msg} }

func exitCode(err error) int {
	var ue usageError
	if errors.As(err, &ue) {
		return 2
	}
	return 1
}

const topUsage = `Open Health Sync, a self-hosted health data aggregator.

Usage: ohs <command> [flags]

Commands:
  up        apply database migrations, then serve (the container entrypoint)
  serve     run the roles listed in OHS_ROLES (api, collect, etl)
  migrate   apply or inspect the database schema: up, version, latest, force, down --all
  doctor    check the configuration, database, raw store and connectors
  admin     create tenants, create, list and revoke their API keys, personal setup,
            re-seal stored secrets after an encryption key rotation
  vault     seal the health data stored before the vault, show what is left, rotate keys
  mcp       serve MCP on stdin and stdout for a local agent (Claude Desktop, Claude Code)
  import    load an existing history from a file export: apple-health, mi-fitness, files
  seed      fill an instance with synthetic demo data: seed --demo
  version   print the version and commit
  help      print this help, or the help of one command: ohs help <command>

Configuration comes from OHS_* environment variables, documented in
.env.example and docs/self-hosting.md.

Exit status: 0 on success, 1 on failure (a failed doctor check included),
2 on a command line error.
`

// commandHelp is the text `ohs <command> -h` and `ohs help <command>` print.
var commandHelp = map[string]string{
	"version": "usage: ohs version\n\nPrints the version and the commit the binary was built from.\n",
	"up": `usage: ohs up

Applies the pending database migrations (ohs migrate up), then runs ohs serve.
This is the container entrypoint. Needs OHS_DATABASE_URL and OHS_ENCRYPTION_KEY.
`,
	"serve": `usage: ohs serve [--allow-newer-schema]

Runs the roles listed in OHS_ROLES (default api,collect,etl) until SIGINT or
SIGTERM. Needs OHS_DATABASE_URL and OHS_ENCRYPTION_KEY, and a database already
migrated (ohs migrate up, or use ohs up). Logs are JSON on stderr at
OHS_LOG_LEVEL (default info).

serve refuses to start, whatever the roles, when the schema version of the
database is not the one this binary migrates to (ohs migrate version against
ohs migrate latest): behind, run ohs migrate up; ahead, run the newer release;
dirty, see ohs migrate force.

  --allow-newer-schema   start on a database a newer release migrated, for a
                         rollback of the binary alone; only safe while the
                         newer migrations added things and removed nothing
`,
	"migrate": `usage: ohs migrate <up|version|latest|force <version> --yes|down --all>

  up          apply every pending migration (safe to run on each start)
  version     print the schema version of the database, "(dirty)" after it
              when a migration stopped half way
  latest      print the schema version this binary migrates to (no database)
  force <version> --yes
              record <version> as the schema version and clear the dirty
              mark, running no migration: the way out of a killed migration,
              once the schema is known to be at <version>. Refused when the
              schema is not dirty. With "N (dirty)", <version> is N, the
              migration before N or the one after N (0 means no migration
              applied): after a failed up, the one before N (nothing of N
              is applied) or N (finished by hand); after a failed down --all,
              N (the revert was finished by hand) or the one after N (it
              was undone). Recovery steps: docs/self-hosting.md
  down --all  revert every migration: drops all Open Health Sync data

Needs OHS_DATABASE_URL only (latest needs nothing).
`,
	"doctor": `usage: ohs doctor [--quick]

Checks the configuration, the database, its schema version, the raw store,
OHS_PUBLIC_URL and the keys of each connector, one "ok", "warn", "skip" or "fail" line per check, and
prints the OAuth callback URL to register for each enabled OAuth connector. It
counts the stored secrets still sealed with a previous or unknown key, checks
that the vault key provider (local, hashicorp, azurekv, awskms) opens the
tenant keys, and warns while health data is still stored clear (ohs vault
seal) or a tenant key is under a previous root key. Exits 1
when a check fails (a warning does not). With OHS_ENCRYPTION_KEY empty it prints a fresh key to
paste into .env.

  --quick   check the database, its schema and the raw store only (container
            healthcheck: it passes once the migrations are done)
`,
	"admin": `usage: ohs admin <command>

  tenant create --name <name> [--admin]
                                 create a tenant and print its first API key;
                                 the first tenant of an instance, or one made
                                 with --admin, is an instance admin
  tenant list                    list the tenants, with their ids, which ones
                                 are instance admins and which are being
                                 deleted
  tenant admin --tenant <id> [--off]
                                 make a tenant an instance admin (its keys may
                                 turn providers on from the console), or with
                                 --off stop it being one
  tenant delete --tenant <id> [--confirm <name>] [--erase-users] [--dry-run]
                                 delete a tenant, its keys, webhooks and
                                 settings; --confirm is its name typed again;
                                 a tenant with users needs --erase-users, and
                                 its users are then erased by the running
                                 server's deletion worker before it goes;
                                 --dry-run counts what would go; refused for
                                 OHS_BOOTSTRAP_TENANT, the last tenant and
                                 the last instance admin
  key create --tenant <id> [--expires-at <time>] [--scopes <a,b>]
                                 add an API key to a tenant (rotation); with
                                 --expires-at it stops working at that time,
                                 an RFC 3339 time (2027-01-01T00:00:00Z) or a
                                 day (2027-01-01, midnight UTC); with --scopes
                                 it does only what those scopes allow
                                 (users:read,data:read; docs/api.md lists
                                 them), without it everything
  key list --tenant <id>         list a tenant's keys by prefix, with last use,
                                 expiry and scopes
  key revoke --tenant <id> --key <key or prefix>
                                 revoke one key, named by the prefix key list
                                 shows or by the whole key (a whole user
                                 token is revoked the same way)
  personal setup [--person <name>] [--url <url>]
                                 ready a one person install: the "personal"
                                 tenant, a user (default "me") and a new API
                                 key, printed as OHS_URL, OHS_KEY and OHS_USER
                                 lines for the recipes; run it again for a new
                                 key, or with another --person for a second
                                 person of the household

  rekey [--batch <rows>]         re-seal every stored OAuth token, webhook
                                 secret and provider key saved in the console
                                 under OHS_ENCRYPTION_KEY, after a key
                                 rotation (docs/key-rotation.md); prints counts
                                 and leaves a value no key opens as it is
  restate --all                  ask the etl role to apply the current rules
                                 to the stored records of every user again, at
                                 the end of a rolling upgrade
                                 (docs/self-hosting.md)
  repair-nights [--apply] [--tenant <id>] [--user <id>] [--limit <nights>]
                [--figures]      separate the Apple Health nights that 0.6.0 and
                                 earlier stored twice, one source on the other,
                                 from the raw files (docs/self-hosting.md);
                                 without --apply it shows what it would change
                                 and writes nothing; a night whose raw files
                                 are gone stays as it is and is listed;
                                 --figures prints the time asleep before and
                                 after, which is health data

A new key (ohs_sk_...) is printed once: store it, it cannot be shown again.
To rotate: key create, deploy the new key, key revoke the old one.
Needs OHS_DATABASE_URL; rekey also needs OHS_ENCRYPTION_KEY and
OHS_PREVIOUS_ENCRYPTION_KEYS, and repair-nights the settings of the server
(raw store and keys): run it where the server runs.
`,
	"vault": `usage: ohs vault <command>

The health data vault seals every health value under a key of its user
(docs/security-model.md). These commands convert what an instance stored
before it had the vault, and rotate its keys.

  status [--check]         count the rows and raw objects still stored clear,
                           by table; reads only, needs OHS_DATABASE_URL alone.
                           With --check it exits 1 when something is left
  seal [--batch <rows>] [--user <id>] [--dry-run]
                           seal the rows and raw objects stored clear, user by
                           user, and build their hourly statistics. Run it
                           once after upgrading from a release without the
                           vault, with the server running or stopped. It works
                           in batches (default 1000 rows per transaction) and
                           may be stopped at any time: run it again to go on.
                           --user limits it to one user (repeatable);
                           --dry-run changes nothing and prints what is left
  rotate root              rewrap every tenant key under the root key
                           configured now. For a local key, set
                           OHS_VAULT_ROOT_KEY to the new key first and keep
                           the old one in OHS_VAULT_ROOT_KEY_PREVIOUS (a root
                           key derived from OHS_ENCRYPTION_KEY needs no
                           listing); for a KMS, rotate the key there first.
                           Then restart every ohs process. Takes seconds: no
                           data is rewritten
  rotate tenant <tenant id>
                           give one tenant a new key and rewrap its user keys
  rotate user <tenant id> <user id>
                           give one user a new key version: what is written
                           from now on is sealed under it. For a suspected
                           leak of that user's keys, not for routine rotation
  reseal [--batch <rows>] [--user <id>]
                           after rotate user: rewrite the rows and raw objects
                           still sealed under an older key version, then
                           retire it. Optional, resumable like seal

Needs the configuration of the server: OHS_DATABASE_URL, OHS_ENCRYPTION_KEY,
OHS_RAW_STORE and the OHS_VAULT_* settings (status needs the database only).
Prints counts only, never a key or a health value. Details: docs/key-rotation.md.
`,
	"mcp": `usage: ohs mcp

Serves the read-only MCP tools of an Open Health Sync instance on stdin and
stdout, for a local agent such as Claude Desktop or Claude Code. It forwards
every call to the instance's /mcp endpoint and needs no database.

  OHS_MCP_URL   base URL of the instance (default OHS_PUBLIC_URL, then
                http://localhost:8080); https unless the host is local
  OHS_MCP_KEY   a tenant API key (ohs_sk_) or a user token with scope read
                (ohs_ut_)

Setup for each client: docs/mcp.md.
`,
	"import": `usage: ohs import apple-health <export.zip|export.xml> [flags]
       ohs import mi-fitness <folder|copy.zip> [flags]
       ohs import files <file|folder|zip> [flags]

Loads the history of an Apple Health export ("Export All Health Data" in the
Health app on the iPhone) into an instance, through the same upload API an
iOS app uses: records, workouts with their routes, ECGs. It reads the zip as
it is, in constant memory, and needs no database.

  --url URL         base URL of the instance (default OHS_URL); https unless
                    the host is local
  --token TOKEN     a user token (ohs_ut_) with the upload scope (default
                    OHS_TOKEN, which keeps it out of the shell history)
  --since DAY       keep samples from this local day on (YYYY-MM-DD)
  --tz ZONE         IANA zone (Europe/Paris) for samples the export gives no
                    HKTimeZone for; without it their days are UTC days
  --batch ID        batch id; the default is derived from the export, so
                    running the same import again uploads nothing twice
  --dry-run         convert and count, upload nothing
  --concurrency N   parts uploaded at once (default 4)
  --allow-http      accept a plain http URL off localhost

mi-fitness loads the copy of Mi Fitness data that Xiaomi sends from its
account privacy center (account.xiaomi.com, Privacy, Manage your data):
readings, sleep and workouts of Xiaomi bands and watches. Pass the folder of
CSV files, or a zip of it. --tz does not apply: readings carry their own UTC
offset, and --since days are UTC days.

files loads activity files (.fit, .gpx, .tcx, and their .gz versions): one
file, a folder, or a zip, zips inside it included, such as a Garmin account
export ("Export Your Data"), a Strava archive, or files downloaded from
COROS, Wahoo, Suunto, Polar or Zwift. Each file is uploaded once: running it
again, or importing another export holding the same file, sends nothing
twice. --since keeps activities starting on or after that UTC day. --tz and
--batch do not apply.

Prints counts only, never a health value, a file name or the token. Details:
docs/connectors/apple-health.md, docs/connectors/xiaomi.md and
docs/connectors/activity-files.md.
`,
	"seed": `usage: ohs seed --demo [flags]

Fills an instance with synthetic, plausible data for one user, so every read
route (samples, sleep, workouts, daily, FHIR, Open mHealth, exports, MCP) has
something to return without a wearable account. About 90 days from six
sources (oura, whoop, withings, fitbit, polar, apple_health) that overlap like
real devices, or from the few sources of a persona. The data is made up:
every record carries metadata {"synthetic": true}. It goes through the ETL
writer, so running the command again adds nothing (content hash dedup).

  --demo              required: confirms that synthetic data is wanted
  --persona NAME      kind of person (default mix):
                        mix     one person, six overlapping sources
                        runner  a trained runner (polar, whoop, apple_health)
                        sleep   a short, irregular sleeper (oura, apple_health)
                        weight  someone watching their weight (withings,
                                fitbit)
  --tenant ID         tenant to write into; without it, the tenant named
                      "demo" is used, created on the first run with an API
                      key printed once
  --days N            days of data, ending yesterday (default 90, max 365)
  --external-ref REF  external_ref of the user, created or reused
                      (default demo-user for mix, demo-<persona> otherwise)
  --seed N            random seed: the same seed gives the same data
                      (default the persona's own: 1 for mix)

Prints the tenant id, the user id, the API key when one was created, and
curl calls to try (OHS_URL, default http://localhost:8080). Needs
OHS_DATABASE_URL. Details: docs/demo.md.
`,
}

// wantsHelp reports whether args ask for help (-h, -help, --help).
func wantsHelp(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "-help" || a == "--help" {
			return true
		}
	}
	return false
}

// help prints the top level help, or the help of the command args names.
func help(args []string, out io.Writer) error {
	if len(args) == 0 {
		_, err := io.WriteString(out, topUsage)
		return err
	}
	text, ok := commandHelp[args[0]]
	if !ok {
		return usageErr(fmt.Sprintf("unknown command %q: run `ohs help` for the list", args[0]))
	}
	_, err := io.WriteString(out, text)
	return err
}
