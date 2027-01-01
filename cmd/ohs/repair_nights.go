// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/etl"
	"github.com/soma-intelligence/open-health-sync/internal/rawstore"
)

// runRepairNights implements `ohs admin repair-nights` (etl.NightRepairer): a
// preview, unless --apply is given.
func runRepairNights(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("admin repair-nights", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "write the repair")
	figures := fs.Bool("figures", false, "print the time asleep before and after")
	limit := fs.Int("limit", 0, "stop after that many repaired nights")
	var tenantID, user uuid.UUID
	fs.Func("tenant", "one tenant", parseID(&tenantID))
	fs.Func("user", "one user", parseID(&user))
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *limit < 0 {
		return usageErr(adminUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	env, err := openVault(ctx, nil)
	if err != nil {
		return err
	}
	defer env.pool.Close()
	raw, err := rawstore.Open(env.cfg.RawStore)
	if err != nil {
		return err
	}
	if err := rawstore.Ping(ctx, raw); err != nil {
		return fmt.Errorf("raw store: %w", err)
	}
	done := "repaired"
	if !*apply {
		done = "would repair"
	}
	n := &etl.NightRepairer{Pool: env.pool, Raw: raw, Vault: env.vault, Apply: *apply, Limit: *limit, Tenant: tenantID, User: user,
		OnNight: func(r etl.NightReport) {
			what := done
			switch r.Outcome {
			case etl.NightRawMissing:
				what = fmt.Sprintf("left: %d of its stages in no raw file", r.Missing)
			case etl.NightNotSeparable:
				what = "left: its raw files do not tell the sources apart"
			case etl.NightChanged:
				what = "left: changed meanwhile, run again"
			}
			line := fmt.Sprintf("tenant %s user %s night %s to %s, %d stages: %s", r.Tenant, r.User,
				r.Start.UTC().Format(time.RFC3339), r.End.UTC().Format(time.RFC3339), r.Stages, what)
			if *figures && len(r.Before) > 0 {
				line += fmt.Sprintf(" (asleep %s, then %s)", hours(r.Before), hours(r.After))
			}
			fmt.Fprintln(out, line)
		}}
	sum, err := n.Run(ctx)
	fmt.Fprintf(out, "%d user(s) looked at; nights stored twice: %d %s, %d without their raw files, %d not separable, %d changed meanwhile\n",
		sum.Users, sum.Nights[etl.NightRepaired], done, sum.Nights[etl.NightRawMissing],
		sum.Nights[etl.NightNotSeparable], sum.Nights[etl.NightChanged])
	if sum.FilesMissing+sum.FilesUnreadable > 0 {
		fmt.Fprintf(out, "raw files of these users: %d gone from the store, %d do not open\n", sum.FilesMissing, sum.FilesUnreadable)
	}
	switch {
	case errors.Is(err, context.Canceled):
		return errors.New("stopped; the nights already repaired stay so, run the same command again for the rest")
	case err != nil:
		return err
	case !*apply && sum.Nights[etl.NightRepaired] > 0:
		fmt.Fprintln(out, "nothing was changed: back up, then run it again with --apply")
	}
	return nil
}

func parseID(to *uuid.UUID) func(string) error {
	return func(s string) (err error) {
		*to, err = uuid.Parse(s)
		if err == nil && *to == uuid.Nil {
			err = errors.New("not an id")
		}
		return err
	}
}

// hours is the time asleep of each session, "8h00 and 7h55".
func hours(ds []time.Duration) string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = fmt.Sprintf("%dh%02d", int(d.Hours()), int(d.Minutes())%60)
	}
	return strings.Join(out, " and ")
}
