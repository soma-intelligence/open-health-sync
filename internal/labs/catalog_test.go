// SPDX-License-Identifier: AGPL-3.0-only

package labs

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

var keyShape = regexp.MustCompile(`^[a-z0-9_]+$`)

// luhnOK checks the mod 10 check digit of a LOINC code ("2093-3").
func luhnOK(code string) bool {
	num, check, ok := strings.Cut(code, "-")
	if !ok || len(check) != 1 {
		return false
	}
	sum := 0
	digits := num + check
	for i := 0; i < len(digits); i++ {
		d := int(digits[len(digits)-1-i] - '0')
		if d < 0 || d > 9 {
			return false
		}
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func TestCatalog(t *testing.T) {
	keys, names, codes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, a := range catalog {
		if !keyShape.MatchString(a.Key) {
			t.Errorf("key %q is malformed", a.Key)
		}
		if keys[a.Key] {
			t.Errorf("key %s is listed twice", a.Key)
		}
		keys[a.Key] = true
		if a.Name == "" || names[a.Name] {
			t.Errorf("%s: name %q is empty or listed twice", a.Key, a.Name)
		}
		names[a.Name] = true
		if len(a.LOINC) == 0 {
			t.Errorf("%s has no LOINC code", a.Key)
		}
		for _, c := range a.LOINC {
			if codes[c] {
				t.Errorf("LOINC %s is listed twice", c)
			}
			codes[c] = true
			if !loincCode.MatchString(c) || !luhnOK(c) {
				t.Errorf("%s: LOINC %s is malformed or has a wrong check digit", a.Key, c)
			}
		}
		c, ok := a.From[a.Unit]
		if !ok || c.Factor != 1 || c.Divide || c.Offset != 0 {
			t.Errorf("%s: canonical unit %s does not convert as the identity", a.Key, a.Unit)
		}
	}
	if len(keys) != 90 || len(codes) != 130 {
		t.Errorf("catalog has %d analytes and %d codes, want 90 and 130", len(keys), len(codes))
	}
}

// specRows is section 6 of the spec, and the seven analytes of the first
// table, typed by hand: key|unit|LOINC codes.
const specRows = `
glucose|mg/dL|2345-7 2339-0 1558-6 14749-6 15074-8
cholesterol_total|mg/dL|2093-3 14647-2 35200-5
cholesterol_hdl|mg/dL|2085-9
cholesterol_ldl|mg/dL|13457-7 18262-6 2089-1
hba1c|%|4548-4 17856-6 59261-8
creatinine|mg/dL|2160-0 38483-4 14682-9
vitamin_d_25oh|ng/mL|1989-3 62292-8 14635-7
apob|mg/dL|1884-6
apoa1|mg/dL|1869-7
lpa_mass|mg/dL|10835-7
lpa_molar|nmol/L|43583-4
triglycerides|mg/dL|2571-8 14927-8
non_hdl_cholesterol|mg/dL|43396-1
vldl_cholesterol|mg/dL|13458-5
insulin|u[IU]/mL|20448-7 27873-9
c_peptide|ng/mL|1986-9
hs_crp|mg/L|30522-7
crp|mg/L|1988-5
esr|mm/h|4537-7
homocysteine|umol/L|13965-9 2428-1
urate|mg/dL|3084-1 14933-6
il6|pg/mL|26881-3
fibrinogen|mg/dL|3255-7
wbc|10*3/uL|6690-2
platelets|10*3/uL|777-3
rbc|10*6/uL|789-8
hemoglobin|g/dL|718-7
mchc|g/dL|786-4
hematocrit|%|4544-3
mcv|fL|787-2
mpv|fL|32623-1
mch|pg|785-6
rdw|%|788-0
neutrophils|10*3/uL|751-8
lymphocytes|10*3/uL|731-0
monocytes|10*3/uL|742-7
eosinophils|10*3/uL|711-2
basophils|10*3/uL|704-7
alt|U/L|1742-6
ast|U/L|1920-8
alp|U/L|6768-6
ggt|U/L|2324-2
bilirubin_total|mg/dL|1975-2 14631-6
bilirubin_direct|mg/dL|1968-7 14629-0
albumin|g/dL|1751-7
total_protein|g/dL|2885-2
egfr|mL/min/{1.73_m2}|98979-8
cystatin_c|mg/L|33863-2
urea_nitrogen|mg/dL|3094-0 22664-7
urine_acr|mg/g|9318-7 14959-1 32294-1
sodium|mmol/L|2951-2
potassium|mmol/L|2823-3
chloride|mmol/L|2075-0
bicarbonate|mmol/L|2028-9
calcium|mg/dL|17861-6 2000-8
magnesium|mg/dL|19123-9 2601-3
phosphate|mg/dL|2777-1 14879-1
magnesium_rbc|mg/dL|26746-8
tsh|m[IU]/L|3016-3 11580-8
free_t4|ng/dL|3024-7 14920-3
free_t3|pg/mL|3051-0 14928-6
tpo_antibodies|[IU]/mL|8099-4
tg_antibodies|[IU]/mL|8098-6
ferritin|ng/mL|2276-4 20567-4
iron|ug/dL|2498-4 14798-3
tibc|ug/dL|2500-7 14800-7
transferrin|mg/dL|3034-6
transferrin_saturation|%|2502-3
vitamin_b12|pg/mL|2132-9 14685-2
folate|ng/mL|2284-8 14732-2
zinc|ug/dL|5763-8
testosterone_total|ng/dL|2986-8 14913-8
testosterone_free|pg/mL|2991-8
shbg|nmol/L|13967-5
estradiol|pg/mL|2243-4 14715-7
progesterone|ng/mL|2839-9 14890-8
cortisol|ug/dL|2143-6 14675-3
dhea_s|ug/dL|2191-5 14688-6
lh|m[IU]/mL|10501-5
fsh|m[IU]/mL|15067-2
prolactin|ng/mL|2842-3
igf1|ng/mL|2484-4
amh|ng/mL|38476-8
pth|pg/mL|2731-8
psa|ng/mL|2857-1
nt_probnp|pg/mL|33762-6
hs_troponin_t|ng/L|67151-1
hs_troponin_i|ng/L|89579-7
ck|U/L|2157-6
ldh|U/L|2532-0 14804-9
`

func TestCatalogMatchesTheSpec(t *testing.T) {
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(specRows), "\n") {
		n++
		p := strings.Split(line, "|")
		key, unit, codes := p[0], p[1], strings.Fields(p[2])
		a, ok := ByKey(key)
		if !ok {
			t.Errorf("%s is not in the catalog", key)
			continue
		}
		if a.Unit != unit {
			t.Errorf("%s: unit %q, want %q", key, a.Unit, unit)
		}
		if strings.Join(a.LOINC, " ") != strings.Join(codes, " ") {
			t.Errorf("%s: codes %v, want %v", key, a.LOINC, codes)
		}
		for _, c := range codes {
			if b, ok := ByLOINC(c); !ok || b.Key != key {
				t.Errorf("code %s does not give %s", c, key)
			}
		}
	}
	if n != 90 {
		t.Errorf("%d lines pinned, want 90", n)
	}
}

func TestDisplayNames(t *testing.T) {
	for key, want := range map[string]string{
		"glucose": "Glucose", "cholesterol_total": "Total cholesterol", "cholesterol_hdl": "HDL cholesterol",
		"cholesterol_ldl": "LDL cholesterol", "hba1c": "HbA1c", "creatinine": "Creatinine",
		"vitamin_d_25oh": "Vitamin D (25-hydroxy)", "apob": "Apolipoprotein B", "urate": "Uric acid",
		"lpa_molar": "Lipoprotein(a) molar", "urine_acr": "Urine albumin to creatinine ratio",
		"magnesium_rbc": "Red cell magnesium", "tibc": "Total iron binding capacity", "dhea_s": "DHEA-S",
		"hs_troponin_i": "High-sensitivity troponin I", "ldh": "LDH", "ck": "Creatine kinase", "psa": "PSA",
	} {
		if a, ok := ByKey(key); !ok || a.Name != want {
			t.Errorf("%s: name %q, want %q", key, a.Name, want)
		}
	}
}

func TestLookupReturnsACopy(t *testing.T) {
	a, ok := ByKey("apob")
	if !ok {
		t.Fatal("apob missing")
	}
	a.LOINC[0] = "0000-0"
	a.From["x"] = identity
	delete(a.From, "g/L")
	b, _ := ByLOINC("1884-6")
	if b.Key != "apob" || len(b.From) != 2 || b.LOINC[0] != "1884-6" {
		t.Fatalf("a caller changed the catalog: %+v", b)
	}
	if _, ok := ByKey("nope"); ok {
		t.Fatal("unknown key found")
	}
	if _, ok := ByLOINC("0000-0"); ok {
		t.Fatal("unknown code found")
	}
	tg, _ := ByKey("triglycerides")
	got := strings.Join(tg.Codes(), " ")
	if got != "lab:loinc:2571-8 lab:loinc:14927-8" {
		t.Fatalf("codes = %s", got)
	}
}

// TestMolarRoundTrip: a value converted with a molar factor comes back when
// the factor is undone.
func TestMolarRoundTrip(t *testing.T) {
	pairs := []struct{ loinc, unit string }{
		{"2345-7", "mmol/L"}, {"2093-3", "mmol/L"}, {"2085-9", "mmol/L"}, {"13457-7", "mmol/L"},
		{"14682-9", "umol/L"}, {"14635-7", "nmol/L"}, {"43396-1", "mmol/L"}, {"13458-5", "mmol/L"},
		{"13965-9", "mg/L"}, {"3084-1", "umol/L"}, {"1975-2", "umol/L"}, {"3094-0", "mmol/L"},
		{"9318-7", "mg/mmol"}, {"17861-6", "mmol/L"}, {"19123-9", "mmol/L"}, {"2777-1", "mmol/L"},
		{"3024-7", "pmol/L"}, {"3051-0", "pmol/L"}, {"2498-4", "umol/L"}, {"2500-7", "umol/L"},
		{"2132-9", "pmol/L"}, {"2284-8", "nmol/L"}, {"2986-8", "nmol/L"}, {"2243-4", "pmol/L"},
		{"2839-9", "nmol/L"}, {"2143-6", "nmol/L"}, {"2191-5", "umol/L"},
	}
	const v = 3.7
	for _, p := range pairs {
		a, ok := ByLOINC(p.loinc)
		if !ok {
			t.Errorf("%s missing", p.loinc)
			continue
		}
		c := a.From[p.unit]
		got, _, ok := Normalize(p.loinc, v, p.unit)
		if !ok || c.Factor == 0 {
			t.Errorf("%s in %s is not converted", p.loinc, p.unit)
			continue
		}
		back := got / c.Factor
		if c.Divide {
			back = got * c.Factor
		}
		if !near(back, v) {
			t.Errorf("%s in %s: %v comes back as %v", p.loinc, p.unit, v, back)
		}
	}
}

func TestDocsListEveryAnalyte(t *testing.T) {
	b, err := os.ReadFile("../../docs/labs.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, a := range catalog {
		if !strings.Contains(doc, "`"+a.Key+"`") {
			t.Errorf("docs/labs.md does not hold %s", a.Key)
		}
	}
}
