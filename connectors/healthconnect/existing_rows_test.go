// SPDX-License-Identifier: AGPL-3.0-only

package healthconnect_test

import (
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

	"github.com/soma-intelligence/open-health-sync/connectors/healthconnect"
	"github.com/soma-intelligence/open-health-sync/internal/connector"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/synth"
	synthhealthconnect "github.com/soma-intelligence/open-health-sync/internal/synth/healthconnect"
)

var updateExistingRows = flag.Bool("update-existing-rows", false,
	"rewrite testdata/existing_rows.json from the current mapper (never do it in a change that maps a type already listed)")

const existingRowsFile = "testdata/existing_rows.json"

// existingRows is what one type of the file holds: how many rows the fixed
// timeline maps to, and a hash over their sorted lines.
type existingRows struct {
	Rows   int    `json:"rows"`
	SHA256 string `json:"sha256"`
}

// mapExistingRows maps every line of a fixed 30 day timeline through the
// connector and returns, per type name, the sorted row lines of quantity
// samples (start|end|value|unit, in the storage unit) and category samples
// (start|end|value_int|value_label). Other record kinds are out of scope.
func mapExistingRows(t *testing.T) map[string][]string {
	t.Helper()
	tl := synth.Build(synth.Options{
		Seed: 1, Days: 30,
		Now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
	})
	c := healthconnect.New()
	rows := map[string][]string{}
	stamp := func(ts time.Time) string { return ts.UTC().Format(time.RFC3339Nano) }
	for i, l := range synthhealthconnect.Lines(tl) {
		var fields map[string]any
		if err := json.Unmarshal(l.JSON, &fields); err != nil {
			t.Fatalf("line %d of %s is not a JSON object: %v", i, l.DataType, err)
		}
		res, err := c.Map(connector.RawRecord{
			TenantID: "t", UserID: "u", Provider: c.Slug(), DataType: l.DataType, Fields: fields,
		})
		if err != nil {
			t.Fatalf("line %d of %s: map failed: %v", i, l.DataType, err)
		}
		for _, q := range res.QuantitySamples {
			v, u, err := model.ToStorageUnit(q.QuantityType, q.Value, q.Unit)
			if err != nil {
				t.Fatalf("line %d of %s: no storage unit for type %s", i, l.DataType, q.QuantityType)
			}
			rows[q.QuantityType] = append(rows[q.QuantityType], strings.Join([]string{
				stamp(q.StartDate), stamp(q.EndDate), strconv.FormatFloat(v, 'g', -1, 64), u}, "|"))
		}
		for _, cs := range res.CategorySamples {
			rows[cs.CategoryType] = append(rows[cs.CategoryType], strings.Join([]string{
				stamp(cs.StartDate), stamp(cs.EndDate), strconv.Itoa(cs.ValueInt), cs.ValueLabel}, "|"))
		}
	}
	for k := range rows {
		sort.Strings(rows[k])
	}
	return rows
}

func digest(lines []string) existingRows {
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte{'\n'})
	}
	return existingRows{Rows: len(lines), SHA256: hex.EncodeToString(h.Sum(nil))}
}

// TestExistingRowsDoNotChange pins the rows of every type the mapper stores
// today: a later change that maps more types must leave these untouched. A
// type absent from the file is ignored, so new types need no row here.
func TestExistingRowsDoNotChange(t *testing.T) {
	got := map[string]existingRows{}
	for name, lines := range mapExistingRows(t) {
		got[name] = digest(lines)
	}
	if *updateExistingRows {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(existingRowsFile, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d types to %s", len(got), existingRowsFile)
		return
	}
	raw, err := os.ReadFile(existingRowsFile)
	if err != nil {
		t.Fatalf("read %s: %v", existingRowsFile, err)
	}
	var want map[string]existingRows
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("parse %s: %v", existingRowsFile, err)
	}
	if len(want) == 0 {
		t.Fatalf("%s lists no type", existingRowsFile)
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
