// SPDX-License-Identifier: AGPL-3.0-only

package labs

import "strings"

// The catalog: 90 analytes, each with a key, a display name, its LOINC codes,
// a canonical unit and the units it converts from. A row reads
//
//	an(key, name, canonical unit, LOINC codes, conversions...)
//
// with the codes separated by spaces. The canonical unit converts as the
// identity and is added to each row. times multiplies, same only renames the
// unit (the quantity is the same), conv is the general form. A pair of units
// that is not listed is not converted: no row lists triglycerides in mmol/L,
// insulin in pmol/L or lipoprotein(a) mass in nmol/L, because the factor
// depends on the molecule or the assay. The catalog holds no reference range.
//
// docs/labs.md carries this table; TestCatalogMatchesTheSpec pins every key,
// unit and code, TestNormalizeTable every conversion.

type fromUnit struct {
	unit string
	Conversion
}

// an builds a catalog row.
func an(key, name, unit, loinc string, from ...fromUnit) Analyte {
	m := map[string]Conversion{unit: identity}
	for _, f := range from {
		m[f.unit] = f.Conversion
	}
	return Analyte{Key: key, Name: name, LOINC: strings.Fields(loinc), Unit: unit, From: m}
}

// times converts from unit by multiplying with factor.
func times(unit string, factor float64, basis string) fromUnit {
	return fromUnit{unit, Conversion{Factor: factor, Basis: basis}}
}

// same converts from a unit that only has another name (1 ug/L = 1 ng/mL).
func same(unit string) fromUnit {
	return fromUnit{unit, Conversion{Factor: 1, Basis: "same amount, other unit"}}
}

// conv converts from unit with a conversion given in full.
func conv(unit string, c Conversion) fromUnit { return fromUnit{unit, c} }

var catalog = []Analyte{
	// The five analytes that were normalized before the catalog: their
	// factors are unchanged.
	an("glucose", "Glucose", "mg/dL", "2345-7 2339-0 1558-6 14749-6 15074-8", times("mmol/L", 18.0156, "molar mass of glucose 180.156 g/mol")),
	an("cholesterol_total", "Total cholesterol", "mg/dL", "2093-3 14647-2 35200-5", times("mmol/L", 38.665, "molar mass of cholesterol 386.65 g/mol")),
	an("cholesterol_hdl", "HDL cholesterol", "mg/dL", "2085-9", times("mmol/L", 38.665, "molar mass of cholesterol 386.65 g/mol")),
	an("cholesterol_ldl", "LDL cholesterol", "mg/dL", "13457-7 18262-6 2089-1", times("mmol/L", 38.665, "molar mass of cholesterol 386.65 g/mol")),
	an("hba1c", "HbA1c", "%", "4548-4 17856-6 59261-8", conv("mmol/mol", Conversion{Factor: 10.929, Divide: true, Offset: 2.15, Basis: "IFCC to NGSP master equation: NGSP = IFCC/10.929 + 2.15"})),
	an("creatinine", "Creatinine", "mg/dL", "2160-0 38483-4 14682-9", conv("umol/L", Conversion{Factor: 88.40, Divide: true, Basis: "molar mass of creatinine 113.12 g/mol"})),
	an("vitamin_d_25oh", "Vitamin D (25-hydroxy)", "ng/mL", "1989-3 62292-8 14635-7", conv("nmol/L", Conversion{Factor: 2.496, Divide: true, Basis: "molar mass of 25-hydroxyvitamin D3 400.64 g/mol"})),
	// Lipids.
	an("apob", "Apolipoprotein B", "mg/dL", "1884-6", times("g/L", 100, "1 g/L = 100 mg/dL")),
	an("apoa1", "Apolipoprotein A1", "mg/dL", "1869-7", times("g/L", 100, "1 g/L = 100 mg/dL")),
	an("lpa_mass", "Lipoprotein(a) mass", "mg/dL", "10835-7", times("mg/L", 0.1, "1 mg/L = 0.1 mg/dL")),
	an("lpa_molar", "Lipoprotein(a) molar", "nmol/L", "43583-4"),
	an("triglycerides", "Triglycerides", "mg/dL", "2571-8 14927-8", times("g/L", 100, "1 g/L = 100 mg/dL")),
	an("non_hdl_cholesterol", "Non-HDL cholesterol", "mg/dL", "43396-1", times("mmol/L", 38.665, "molar mass of cholesterol 386.65 g/mol")),
	an("vldl_cholesterol", "VLDL cholesterol", "mg/dL", "13458-5", times("mmol/L", 38.665, "molar mass of cholesterol 386.65 g/mol")),
	// Glucose control.
	an("insulin", "Insulin", "u[IU]/mL", "20448-7 27873-9", same("m[IU]/L")),
	an("c_peptide", "C-peptide", "ng/mL", "1986-9", same("ug/L")),
	// Inflammation.
	an("hs_crp", "High-sensitivity CRP", "mg/L", "30522-7", times("mg/dL", 10, "1 mg/dL = 10 mg/L")),
	an("crp", "C-reactive protein", "mg/L", "1988-5", times("mg/dL", 10, "1 mg/dL = 10 mg/L")),
	an("esr", "Erythrocyte sedimentation rate", "mm/h", "4537-7"),
	an("homocysteine", "Homocysteine", "umol/L", "13965-9 2428-1", times("mg/L", 1000/135.19, "molar mass of homocysteine 135.19 g/mol")),
	an("urate", "Uric acid", "mg/dL", "3084-1 14933-6", times("umol/L", 0.016811, "molar mass of uric acid 168.11 g/mol")),
	an("il6", "Interleukin-6", "pg/mL", "26881-3", same("ng/L")),
	an("fibrinogen", "Fibrinogen", "mg/dL", "3255-7", times("g/L", 100, "1 g/L = 100 mg/dL")),
	// Blood count.
	an("wbc", "White blood cells", "10*3/uL", "6690-2", same("10*9/L")),
	an("platelets", "Platelets", "10*3/uL", "777-3", same("10*9/L")),
	an("rbc", "Red blood cells", "10*6/uL", "789-8", same("10*12/L")),
	an("hemoglobin", "Hemoglobin", "g/dL", "718-7", times("g/L", 0.1, "1 g/L = 0.1 g/dL")),
	an("mchc", "MCHC", "g/dL", "786-4", times("g/L", 0.1, "1 g/L = 0.1 g/dL")),
	an("hematocrit", "Hematocrit", "%", "4544-3", times("L/L", 100, "1 L/L = 100 %")),
	an("mcv", "MCV", "fL", "787-2"),
	an("mpv", "MPV", "fL", "32623-1"),
	an("mch", "MCH", "pg", "785-6"),
	an("rdw", "RDW", "%", "788-0"),
	an("neutrophils", "Neutrophils", "10*3/uL", "751-8", same("10*9/L")),
	an("lymphocytes", "Lymphocytes", "10*3/uL", "731-0", same("10*9/L")),
	an("monocytes", "Monocytes", "10*3/uL", "742-7", same("10*9/L")),
	an("eosinophils", "Eosinophils", "10*3/uL", "711-2", same("10*9/L")),
	an("basophils", "Basophils", "10*3/uL", "704-7", same("10*9/L")),
	// Liver.
	an("alt", "ALT", "U/L", "1742-6", times("ukat/L", 60, "1 ukat/L = 60 U/L")),
	an("ast", "AST", "U/L", "1920-8", times("ukat/L", 60, "1 ukat/L = 60 U/L")),
	an("alp", "Alkaline phosphatase", "U/L", "6768-6", times("ukat/L", 60, "1 ukat/L = 60 U/L")),
	an("ggt", "GGT", "U/L", "2324-2", times("ukat/L", 60, "1 ukat/L = 60 U/L")),
	an("bilirubin_total", "Total bilirubin", "mg/dL", "1975-2 14631-6", times("umol/L", 0.05847, "molar mass of bilirubin 584.7 g/mol")),
	an("bilirubin_direct", "Direct bilirubin", "mg/dL", "1968-7 14629-0"),
	an("albumin", "Albumin", "g/dL", "1751-7", times("g/L", 0.1, "1 g/L = 0.1 g/dL")),
	an("total_protein", "Total protein", "g/dL", "2885-2", times("g/L", 0.1, "1 g/L = 0.1 g/dL")),
	// Kidney.
	an("egfr", "eGFR", "mL/min/{1.73_m2}", "98979-8"),
	an("cystatin_c", "Cystatin C", "mg/L", "33863-2"),
	an("urea_nitrogen", "Urea nitrogen", "mg/dL", "3094-0 22664-7", times("mmol/L", 2.8014, "urea holds two nitrogens: 2 x 14.007 g/mol")),
	an("urine_acr", "Urine albumin to creatinine ratio", "mg/g", "9318-7 14959-1 32294-1", times("mg/mmol", 1000/113.12, "molar mass of creatinine 113.12 g/mol")),
	// Electrolytes.
	an("sodium", "Sodium", "mmol/L", "2951-2", same("meq/L")),
	an("potassium", "Potassium", "mmol/L", "2823-3", same("meq/L")),
	an("chloride", "Chloride", "mmol/L", "2075-0", same("meq/L")),
	an("bicarbonate", "Bicarbonate", "mmol/L", "2028-9", same("meq/L")),
	an("calcium", "Calcium", "mg/dL", "17861-6 2000-8", times("mmol/L", 4.0078, "molar mass of calcium 40.078 g/mol")),
	an("magnesium", "Magnesium", "mg/dL", "19123-9 2601-3", times("mmol/L", 2.4305, "molar mass of magnesium 24.305 g/mol")),
	an("phosphate", "Phosphate", "mg/dL", "2777-1 14879-1", times("mmol/L", 3.0974, "molar mass of phosphorus 30.974 g/mol, result as phosphorus")),
	an("magnesium_rbc", "Red cell magnesium", "mg/dL", "26746-8"),
	// Thyroid.
	an("tsh", "TSH", "m[IU]/L", "3016-3 11580-8", same("u[IU]/mL")),
	an("free_t4", "Free T4", "ng/dL", "3024-7 14920-3", times("pmol/L", 0.077687, "molar mass of thyroxine 776.87 g/mol")),
	an("free_t3", "Free T3", "pg/mL", "3051-0 14928-6", times("pmol/L", 0.65097, "molar mass of triiodothyronine 650.97 g/mol")),
	an("tpo_antibodies", "Thyroid peroxidase antibodies", "[IU]/mL", "8099-4", same("k[IU]/L")),
	an("tg_antibodies", "Thyroglobulin antibodies", "[IU]/mL", "8098-6", same("k[IU]/L")),
	// Iron.
	an("ferritin", "Ferritin", "ng/mL", "2276-4 20567-4", same("ug/L")),
	an("iron", "Iron", "ug/dL", "2498-4 14798-3", times("umol/L", 5.5845, "molar mass of iron 55.845 g/mol")),
	an("tibc", "Total iron binding capacity", "ug/dL", "2500-7 14800-7", times("umol/L", 5.5845, "molar mass of iron 55.845 g/mol")),
	an("transferrin", "Transferrin", "mg/dL", "3034-6", times("g/L", 100, "1 g/L = 100 mg/dL")),
	an("transferrin_saturation", "Transferrin saturation", "%", "2502-3"),
	// Vitamins, minerals.
	an("vitamin_b12", "Vitamin B12", "pg/mL", "2132-9 14685-2", times("pmol/L", 1.3554, "molar mass of cobalamin 1355.4 g/mol")),
	an("folate", "Folate", "ng/mL", "2284-8 14732-2", times("nmol/L", 0.4414, "molar mass of folic acid 441.4 g/mol")),
	an("zinc", "Zinc", "ug/dL", "5763-8"),
	// Hormones.
	an("testosterone_total", "Total testosterone", "ng/dL", "2986-8 14913-8", times("nmol/L", 28.84, "molar mass of testosterone 288.4 g/mol")),
	an("testosterone_free", "Free testosterone", "pg/mL", "2991-8"),
	an("shbg", "SHBG", "nmol/L", "13967-5"),
	an("estradiol", "Estradiol", "pg/mL", "2243-4 14715-7", times("pmol/L", 0.2724, "molar mass of estradiol 272.4 g/mol")),
	an("progesterone", "Progesterone", "ng/mL", "2839-9 14890-8", times("nmol/L", 0.3145, "molar mass of progesterone 314.5 g/mol")),
	an("cortisol", "Cortisol", "ug/dL", "2143-6 14675-3", times("nmol/L", 0.03625, "molar mass of cortisol 362.5 g/mol")),
	an("dhea_s", "DHEA-S", "ug/dL", "2191-5 14688-6", times("umol/L", 36.85, "molar mass of DHEA sulfate 368.5 g/mol")),
	an("lh", "LH", "m[IU]/mL", "10501-5", same("[IU]/L")),
	an("fsh", "FSH", "m[IU]/mL", "15067-2", same("[IU]/L")),
	an("prolactin", "Prolactin", "ng/mL", "2842-3", same("ug/L")),
	an("igf1", "IGF-1", "ng/mL", "2484-4", same("ug/L")),
	an("amh", "AMH", "ng/mL", "38476-8", same("ug/L")),
	an("pth", "Parathyroid hormone", "pg/mL", "2731-8", same("ng/L")),
	an("psa", "PSA", "ng/mL", "2857-1", same("ug/L")),
	// Heart, muscle.
	an("nt_probnp", "NT-proBNP", "pg/mL", "33762-6", same("ng/L")),
	an("hs_troponin_t", "High-sensitivity troponin T", "ng/L", "67151-1", same("pg/mL")),
	an("hs_troponin_i", "High-sensitivity troponin I", "ng/L", "89579-7", same("pg/mL")),
	an("ck", "Creatine kinase", "U/L", "2157-6", times("ukat/L", 60, "1 ukat/L = 60 U/L")),
	an("ldh", "LDH", "U/L", "2532-0 14804-9", times("ukat/L", 60, "1 ukat/L = 60 U/L")),
}

var (
	byKey   = map[string]*Analyte{}
	byLOINC = map[string]*Analyte{}
)

func init() {
	for i := range catalog {
		a := &catalog[i]
		byKey[a.Key] = a
		for _, c := range a.LOINC {
			byLOINC[c] = a
		}
	}
}

// ByLOINC returns the analyte that holds the LOINC code. The slices and maps
// of the result are a copy: callers must not modify them.
func ByLOINC(code string) (Analyte, bool) { return lookup(byLOINC, code) }

// ByKey returns the analyte with the key. The slices and maps of the result
// are a copy: callers must not modify them.
func ByKey(key string) (Analyte, bool) { return lookup(byKey, key) }

func lookup(m map[string]*Analyte, k string) (Analyte, bool) {
	a := m[k]
	if a == nil {
		return Analyte{}, false
	}
	c := *a
	c.LOINC = append([]string(nil), a.LOINC...)
	c.From = make(map[string]Conversion, len(a.From))
	for u, v := range a.From {
		c.From[u] = v
	}
	return c, true
}

// Codes returns the stored code of each LOINC code of the analyte
// (lab:loinc:<code>).
func (a Analyte) Codes() []string {
	out := make([]string, len(a.LOINC))
	for i, c := range a.LOINC {
		out[i] = LOINCPrefix + c
	}
	return out
}
