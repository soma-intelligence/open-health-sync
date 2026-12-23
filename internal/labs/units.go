// SPDX-License-Identifier: AGPL-3.0-only

package labs

// A result is stored as sent: its value and its UCUM unit. For each analyte
// of the catalog a normalized value is stored next to it, in one canonical unit, so
// results from labs that report in different units compare. A conversion is
// listed only when it is exact and documented: a molar mass for a molar to
// mass conversion, the IFCC to NGSP master equation for HbA1c. The analyte is
// known by its LOINC code alone, never by a display name, and the unit must
// be the exact UCUM code (case-sensitive: "mmol/L", not "mmol/l"). Anything
// else gets no normalized value: nothing is guessed. Values are not rounded.
//
// catalog.go holds the table, docs/labs.md carries it and TestNormalizeTable
// pins every conversion.

// Analyte is one analyte with its canonical unit and the units it converts
// from.
type Analyte struct {
	// Key names the analyte in the API (apob). Name is its display name.
	Key, Name string
	// LOINC lists the codes of the analyte, in either unit.
	LOINC []string
	// Unit is the canonical unit.
	Unit string
	// From maps a UCUM unit to the conversion into Unit. The canonical unit
	// itself converts as the identity.
	From map[string]Conversion
}

// Conversion converts a value into the canonical unit.
type Conversion struct {
	// Factor multiplies the value; Offset is added after (HbA1c only).
	Factor float64
	Divide bool
	Offset float64
	// Basis documents the conversion.
	Basis string
}

func (c Conversion) apply(v float64) float64 {
	if c.Divide {
		return v/c.Factor + c.Offset
	}
	return v*c.Factor + c.Offset
}

var identity = Conversion{Factor: 1, Basis: "same unit"}

// Normalize returns a value in the canonical unit of its analyte, and that
// unit, when the analyte (by LOINC code) and the unit are in the table.
func Normalize(loinc string, value float64, unit string) (float64, string, bool) {
	a := byLOINC[loinc]
	if a == nil {
		return 0, "", false
	}
	c, ok := a.From[unit]
	if !ok {
		return 0, "", false
	}
	return c.apply(value), a.Unit, true
}
