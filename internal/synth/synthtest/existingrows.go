// SPDX-License-Identifier: AGPL-3.0-only

package synthtest

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/synth"
)

var updateExistingRows = flag.Bool("update-existing-rows", false,
	"rewrite testdata/existing_rows.json from the current mapper (never do it in a change that maps a type already listed)")

// RowDigest is what the golden file of existing rows holds for one type: how
// many rows the fixed timelines map to, and a hash over their sorted lines.
type RowDigest struct {
	Rows   int    `json:"rows"`
	SHA256 string `json:"sha256"`
}

// existingRowsNow is the fixed clock of the existing rows timelines.
var existingRowsNow = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

// ExistingRows maps every line of fixed 30 day timelines (seed 1, the
// default persona and one per extra persona) through c, and returns
// per type name the sorted row lines of quantity samples
// (start|end|value|unit, in the storage unit) and category samples
// (start|end|value_int|value_label), pooled over the personas. Other record
// kinds are out of scope. An extra persona is listed when it makes a type the default
// persona does not (the glucose sensor of the diabetic one, the cycle records
// of the cycle one).
func ExistingRows(t *testing.T, c connector.Connector, render Render, extra ...synth.Persona) map[string][]string {
	t.Helper()
	personas := append([]synth.Persona{""}, extra...)
	rows := map[string][]string{}
	stamp := func(ts time.Time) string { return ts.UTC().Format(time.RFC3339Nano) }
	for _, p := range personas {
		tl := synth.Build(synth.Options{Seed: 1, Days: 30, Persona: p, Now: existingRowsNow})
		for i, l := range render(tl) {
			var fields map[string]any
			if err := json.Unmarshal(l.JSON, &fields); err != nil {
				t.Fatalf("persona %q line %d of %s is not a JSON object: %v", p, i, l.DataType, err)
			}
			res, err := c.Map(connector.RawRecord{
				TenantID: TenantID, UserID: UserID, Provider: c.Slug(), DataType: l.DataType, Fields: fields,
			})
			if err != nil {
				t.Fatalf("persona %q line %d of %s: map failed: %v", p, i, l.DataType, err)
			}
			for _, q := range res.QuantitySamples {
				v, u, err := model.ToStorageUnit(q.QuantityType, q.Value, q.Unit)
				if err != nil {
					t.Fatalf("persona %q line %d of %s: no storage unit for type %s", p, i, l.DataType, q.QuantityType)
				}
				rows[q.QuantityType] = append(rows[q.QuantityType], strings.Join([]string{
					stamp(q.StartDate), stamp(q.EndDate), strconv.FormatFloat(v, 'g', -1, 64), u}, "|"))
			}
			for _, cs := range res.CategorySamples {
				rows[cs.CategoryType] = append(rows[cs.CategoryType], strings.Join([]string{
					stamp(cs.StartDate), stamp(cs.EndDate), strconv.Itoa(cs.ValueInt), cs.ValueLabel}, "|"))
			}
		}
	}
	for k := range rows {
		sort.Strings(rows[k])
	}
	return rows
}

func digest(lines []string) RowDigest {
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte{'\n'})
	}
	return RowDigest{Rows: len(lines), SHA256: hex.EncodeToString(h.Sum(nil))}
}

// CheckExistingRows compares rows (from ExistingRows) with the golden file at
// path: every type of the file must match in count and hash. A type absent
// from the file is ignored, so a new type needs no row. With the flag
// -update-existing-rows it rewrites the file instead.
func CheckExistingRows(t *testing.T, path string, rows map[string][]string) {
	t.Helper()
	got := make(map[string]RowDigest, len(rows))
	for name, lines := range rows {
		got[name] = digest(lines)
	}
	if *updateExistingRows {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d types to %s", len(got), path)
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var want map[string]RowDigest
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	if len(want) == 0 {
		t.Fatalf("%s lists no type", path)
	}
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		g, ok := got[name]
		switch {
		case !ok:
			t.Errorf("type %s: the file has %d rows, the mapper gives none", name, want[name].Rows)
		case g.Rows != want[name].Rows:
			t.Errorf("type %s: %d rows, the file has %d", name, g.Rows, want[name].Rows)
		case g.SHA256 != want[name].SHA256:
			t.Errorf("type %s: %d rows, same count, hash %s, the file has %s", name, g.Rows, g.SHA256, want[name].SHA256)
		}
	}
}

// ReadTypeList returns the names of a testdata type list: one per line, blank
// lines and lines starting with # skipped.
func ReadTypeList(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return out
}
