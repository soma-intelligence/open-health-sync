# Lab results

A lab result is one test of one specimen: a glucose, an LDL cholesterol, an HbA1c, a urine
culture. It has a test code, a value, a reference range, a flag, a status and the times the
specimen was taken and the result was issued. Results come grouped in reports (a lipid panel,
a blood count, an order), and a lab may send a result again: preliminary first, then final,
then amended or corrected.

Open Health Sync takes lab results from your backend or the person's app, as FHIR R4 or as a
simple JSON form, and stores them next to the synced data. The
[SMART on FHIR connector](connectors/smart-fhir.md) pulls those of an EHR as the same records,
provider `smart_fhir`. They are read, exported, served as FHIR, consented to, retained and erased
like any other record. The server interprets nothing: it keeps the flag the lab gave and computes
no score.

## A result

| Member | Notes |
|---|---|
| `id` | Your id of the result, required. A result sent again with the same `id` replaces the stored one |
| `loinc` | The LOINC code (`2093-3`), when the source has one |
| `code`, `system`, `display` | The source's own code, its code system and the test's name. `loinc` or `code` is required |
| `value`, `unit`, `comparator` | A numeric value, its UCUM unit (`mg/dL`, `mmol/L`, `10*3/uL`) and a bound (`<`, `<=`, `>=`, `>`) |
| `value_string` | A result given as text (`positive`, `see note`) |
| `value_code`, `value_system` | A coded result (a SNOMED CT organism) |
| `reference_low`, `reference_high`, `reference_text` | The reference range, in the result's unit |
| `interpretation` | `H`, `L`, `N`, `A` (high, low, normal, abnormal) or their critical forms `HH`, `LL`, `AA`. `critical` is taken as `AA` |
| `status` | `preliminary`, `final`, `amended`, `corrected` or `cancelled`. Defaults to the report's, then `final` |
| `specimen` | The specimen, as text (`Serum`) |
| `collected_at`, `collected_end` | When the specimen was taken (and the end of a collection period, a 24 hour urine). Required here or on the report |
| `issued_at` | When the lab issued the result |
| `performer` | The lab that ran the test. Defaults to the report's |
| `absent` | Why there is no value (a FHIR data absent reason code, `not-performed`) |

At most one of `value`, `value_string` and `value_code`. None is accepted only for a cancelled
result or one with `absent`. Times are RFC 3339 between 1900 and 2200.

A report holds `id`, `loinc` or `code` (the panel), `status`, `collected_at`, `issued_at`,
`performer`, `orderer` (who ordered the tests) and its `results`. Its status, collection time,
issued time and performer are the defaults of its results.

Values are health data: they are never logged and never quoted in an error message.

## Uploading

`POST /v1/users/{id}/labs` (scope `data:write`) takes either form and answers 202:

```sh
curl -s -X POST $OHS/v1/users/$USER_ID/labs -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' -d '{"reports":[{
    "id":"order-8812","loinc":"24331-1","display":"Lipid panel",
    "collected_at":"2026-03-04T08:30:00+01:00","performer":"City Lab",
    "results":[
      {"id":"order-8812-chol","loinc":"2093-3","value":5.2,"unit":"mmol/L","reference_high":5.0,"interpretation":"H"},
      {"id":"order-8812-hdl","loinc":"2085-9","value":1.4,"unit":"mmol/L","reference_low":1.0}]}]}'
```

```json
{
  "reports": [
    {"id": "order-8812", "results": [
      {"id": "order-8812-chol", "code": "lab:loinc:2093-3", "status": "final"},
      {"id": "order-8812-hdl", "code": "lab:loinc:2085-9", "status": "final"}]}
  ],
  "duplicate": false
}
```

Who can call it:

- A tenant API key uploads for any user of the tenant: your backend relays what a lab portal or
  an EHR sent it.
- A user token with the `upload` scope uploads for its own user only: the person's app posts
  directly. Another user is a 404.

The body is checked as a whole: one invalid result is a 400 naming it
(`reports[0].results[1].status must be one of preliminary, final, amended, corrected, cancelled`)
and nothing is stored. Limits: 100 reports, 500 results per report, 2000 results in all, ids of
at most 200 bytes, a body of at most 1 MiB (413 past it). The body is then stored as one raw
part of the `labs` provider, sealed when the vault is on, and processed within moments like a
device upload. While the user's lab results are being erased the answer is 409 and nothing is
kept.

### FHIR R4

A body with a `resourceType` is read as FHIR R4 (`application/json` or `application/fhir+json`):

- a `Bundle` (any type) of DiagnosticReports and Observations;
- a `DiagnosticReport`, with its Observations in `contained`;
- an `Observation`, sent alone.

A DiagnosticReport must have a laboratory category: a v2-0074 lab section (`LAB`, `CH`, `HM`,
`MB`, `SP` and the other laboratory sections) or the observation category `laboratory`. An
Observation must be of category `laboratory`. Anything else is a 400 that says so
(`category must be laboratory: only laboratory results are accepted here`): imaging, vital
signs and notes have their own routes or none.

How the elements map:

| FHIR | Stored as |
|---|---|
| `DiagnosticReport.id` (else its first identifier as `system|value`) | report `id` |
| `DiagnosticReport.code` | the panel's `loinc` and `code` |
| `DiagnosticReport.status` | `registered` and `partial` as `preliminary`, `appended` as `amended`, the others as is |
| `DiagnosticReport.effective[x]`, `.issued`, `.performer` | the report's defaults |
| `DiagnosticReport.basedOn` (a ServiceRequest) `.requester` | `orderer` |
| `DiagnosticReport.result` | its results, resolved by `fullUrl`, `Type/id`, the tail of an absolute URL or `#id` in `contained` |
| `Observation.id` (else its first identifier) | result `id` |
| `Observation.code` | `loinc` (the `http://loinc.org` coding), `code` and `system` (the first other coding), `display` |
| `valueQuantity` | `value`, `comparator` and `unit` (the UCUM `code`, else the unit text) |
| `valueString`, `valueBoolean` | `value_string` |
| `valueCodeableConcept` | `value_code` and `value_system` (its first coding), else its text as `value_string` |
| `valueInteger` | `value` |
| `referenceRange[0]` | `reference_low`, `reference_high`, `reference_text` |
| `interpretation[0]` | `interpretation` when a v3 ObservationInterpretation flag above, else its text |
| `specimen` | its display, else the type of the Specimen it references |
| `effective[x]` | `collected_at` (and `collected_end` for a period) |
| `issued`, `performer`, `dataAbsentReason` | `issued_at`, `performer`, `absent` |
| `hasMember` on an Observation without a value | the member Observations, each as a result |

Without any effective time on the result or its report, the issued time stands in for the
collection time and `issued_as_collected` is true.

Refused with a 400: an Observation with `component` (send each component as its own
Observation), a `value[x]` other than the five above, a status other than the five result
statuses (`entered-in-error` included), a report result that is not in the upload, and the
same Observation referenced twice. Only the first reference range and the first interpretation
are kept.

### Retries, amendments and corrections

The same body sent again is the same part: 202 with `duplicate: true`, nothing written twice.
An `Idempotency-Key` also works, as on every write.

A result is stored once per `id`. A result sent again with the same `id` (an amended copy, a
correction, a cancellation) replaces the stored one whole when its upload is newer: the latest
upload wins, by the time the server received it. An older upload processed again later (a
replayed job) never brings an earlier value back. When the collection time of the new copy
moved, the result moves with it. A cancelled copy clears the earlier value. The stored row id
changes when a result is replaced.

A result that a later version of its report no longer lists stays stored. To remove every lab
result your app uploaded for a user, erase the provider: `DELETE /v1/users/{id}/data/labs`.

## Unit normalization

Open Health Sync knows 90 analytes by LOINC code: each has a key (`apob`), a display name
(`Apolipoprotein B`), its LOINC codes, and one canonical unit. Each result keeps its value and
unit as sent. For a result of a catalog analyte the server also stores the value in the
canonical unit, `normalized_value` and `normalized_unit`, so results from labs that report in
different units compare. It converts only where the conversion is exact (a fixed molar mass, a
fixed factor between unit names or a defined equation) and never guesses: a unit it does not
know exactly, a LOINC code outside the catalog or a result without a LOINC code is left without
a normalized value. Units match exactly, case included (`mmol/L`, not `mmol/l`).

| Key | Name | LOINC codes | Unit | Converted from |
|---|---|---|---|---|
| `glucose` | Glucose | 2345-7, 2339-0, 1558-6, 14749-6, 15074-8 | mg/dL | mmol/L × 18.0156 (molar mass of glucose 180.156 g/mol) |
| `cholesterol_total` | Total cholesterol | 2093-3, 14647-2, 35200-5 | mg/dL | mmol/L × 38.665 (molar mass of cholesterol 386.65 g/mol) |
| `cholesterol_hdl` | HDL cholesterol | 2085-9 | mg/dL | mmol/L × 38.665 (molar mass of cholesterol 386.65 g/mol) |
| `cholesterol_ldl` | LDL cholesterol | 13457-7, 18262-6, 2089-1 | mg/dL | mmol/L × 38.665 (molar mass of cholesterol 386.65 g/mol) |
| `hba1c` | HbA1c | 4548-4, 17856-6, 59261-8 | % | mmol/mol ÷ 10.929 + 2.15 (IFCC to NGSP master equation) |
| `creatinine` | Creatinine | 2160-0, 38483-4, 14682-9 | mg/dL | umol/L ÷ 88.40 (113.12 g/mol) |
| `vitamin_d_25oh` | Vitamin D (25-hydroxy) | 1989-3, 62292-8, 14635-7 | ng/mL | nmol/L ÷ 2.496 (400.64 g/mol) |
| `apob` | Apolipoprotein B | 1884-6 | mg/dL | g/L × 100 (1 g/L = 100 mg/dL) |
| `apoa1` | Apolipoprotein A1 | 1869-7 | mg/dL | g/L × 100 (1 g/L = 100 mg/dL) |
| `lpa_mass` | Lipoprotein(a) mass | 10835-7 | mg/dL | mg/L × 0.1 (1 mg/L = 0.1 mg/dL) |
| `lpa_molar` | Lipoprotein(a) molar | 43583-4 | nmol/L | none |
| `triglycerides` | Triglycerides | 2571-8, 14927-8 | mg/dL | g/L × 100 (1 g/L = 100 mg/dL) |
| `non_hdl_cholesterol` | Non-HDL cholesterol | 43396-1 | mg/dL | mmol/L × 38.665 (molar mass of cholesterol 386.65 g/mol) |
| `vldl_cholesterol` | VLDL cholesterol | 13458-5 | mg/dL | mmol/L × 38.665 (molar mass of cholesterol 386.65 g/mol) |
| `insulin` | Insulin | 20448-7, 27873-9 | u[IU]/mL | m[IU]/L, same value |
| `c_peptide` | C-peptide | 1986-9 | ng/mL | ug/L, same value |
| `hs_crp` | High-sensitivity CRP | 30522-7 | mg/L | mg/dL × 10 (1 mg/dL = 10 mg/L) |
| `crp` | C-reactive protein | 1988-5 | mg/L | mg/dL × 10 (1 mg/dL = 10 mg/L) |
| `esr` | Erythrocyte sedimentation rate | 4537-7 | mm/h | none |
| `homocysteine` | Homocysteine | 13965-9, 2428-1 | umol/L | mg/L × 1000/135.19 (molar mass of homocysteine 135.19 g/mol) |
| `urate` | Uric acid | 3084-1, 14933-6 | mg/dL | umol/L × 0.016811 (molar mass of uric acid 168.11 g/mol) |
| `il6` | Interleukin-6 | 26881-3 | pg/mL | ng/L, same value |
| `fibrinogen` | Fibrinogen | 3255-7 | mg/dL | g/L × 100 (1 g/L = 100 mg/dL) |
| `wbc` | White blood cells | 6690-2 | 10*3/uL | 10*9/L, same value |
| `platelets` | Platelets | 777-3 | 10*3/uL | 10*9/L, same value |
| `rbc` | Red blood cells | 789-8 | 10*6/uL | 10*12/L, same value |
| `hemoglobin` | Hemoglobin | 718-7 | g/dL | g/L × 0.1 (1 g/L = 0.1 g/dL) |
| `mchc` | MCHC | 786-4 | g/dL | g/L × 0.1 (1 g/L = 0.1 g/dL) |
| `hematocrit` | Hematocrit | 4544-3 | % | L/L × 100 (1 L/L = 100 %) |
| `mcv` | MCV | 787-2 | fL | none |
| `mpv` | MPV | 32623-1 | fL | none |
| `mch` | MCH | 785-6 | pg | none |
| `rdw` | RDW | 788-0 | % | none |
| `neutrophils` | Neutrophils | 751-8 | 10*3/uL | 10*9/L, same value |
| `lymphocytes` | Lymphocytes | 731-0 | 10*3/uL | 10*9/L, same value |
| `monocytes` | Monocytes | 742-7 | 10*3/uL | 10*9/L, same value |
| `eosinophils` | Eosinophils | 711-2 | 10*3/uL | 10*9/L, same value |
| `basophils` | Basophils | 704-7 | 10*3/uL | 10*9/L, same value |
| `alt` | ALT | 1742-6 | U/L | ukat/L × 60 (1 ukat/L = 60 U/L) |
| `ast` | AST | 1920-8 | U/L | ukat/L × 60 (1 ukat/L = 60 U/L) |
| `alp` | Alkaline phosphatase | 6768-6 | U/L | ukat/L × 60 (1 ukat/L = 60 U/L) |
| `ggt` | GGT | 2324-2 | U/L | ukat/L × 60 (1 ukat/L = 60 U/L) |
| `bilirubin_total` | Total bilirubin | 1975-2, 14631-6 | mg/dL | umol/L × 0.05847 (molar mass of bilirubin 584.7 g/mol) |
| `bilirubin_direct` | Direct bilirubin | 1968-7, 14629-0 | mg/dL | none |
| `albumin` | Albumin | 1751-7 | g/dL | g/L × 0.1 (1 g/L = 0.1 g/dL) |
| `total_protein` | Total protein | 2885-2 | g/dL | g/L × 0.1 (1 g/L = 0.1 g/dL) |
| `egfr` | eGFR | 98979-8 | mL/min/{1.73_m2} | none |
| `cystatin_c` | Cystatin C | 33863-2 | mg/L | none |
| `urea_nitrogen` | Urea nitrogen | 3094-0, 22664-7 | mg/dL | mmol/L × 2.8014 (urea holds two nitrogens: 2 x 14.007 g/mol) |
| `urine_acr` | Urine albumin to creatinine ratio | 9318-7, 14959-1, 32294-1 | mg/g | mg/mmol × 1000/113.12 (molar mass of creatinine 113.12 g/mol) |
| `sodium` | Sodium | 2951-2 | mmol/L | meq/L, same value |
| `potassium` | Potassium | 2823-3 | mmol/L | meq/L, same value |
| `chloride` | Chloride | 2075-0 | mmol/L | meq/L, same value |
| `bicarbonate` | Bicarbonate | 2028-9 | mmol/L | meq/L, same value |
| `calcium` | Calcium | 17861-6, 2000-8 | mg/dL | mmol/L × 4.0078 (molar mass of calcium 40.078 g/mol) |
| `magnesium` | Magnesium | 19123-9, 2601-3 | mg/dL | mmol/L × 2.4305 (molar mass of magnesium 24.305 g/mol) |
| `phosphate` | Phosphate | 2777-1, 14879-1 | mg/dL | mmol/L × 3.0974 (molar mass of phosphorus 30.974 g/mol, result as phosphorus) |
| `magnesium_rbc` | Red cell magnesium | 26746-8 | mg/dL | none |
| `tsh` | TSH | 3016-3, 11580-8 | m[IU]/L | u[IU]/mL, same value |
| `free_t4` | Free T4 | 3024-7, 14920-3 | ng/dL | pmol/L × 0.077687 (molar mass of thyroxine 776.87 g/mol) |
| `free_t3` | Free T3 | 3051-0, 14928-6 | pg/mL | pmol/L × 0.65097 (molar mass of triiodothyronine 650.97 g/mol) |
| `tpo_antibodies` | Thyroid peroxidase antibodies | 8099-4 | [IU]/mL | k[IU]/L, same value |
| `tg_antibodies` | Thyroglobulin antibodies | 8098-6 | [IU]/mL | k[IU]/L, same value |
| `ferritin` | Ferritin | 2276-4, 20567-4 | ng/mL | ug/L, same value |
| `iron` | Iron | 2498-4, 14798-3 | ug/dL | umol/L × 5.5845 (molar mass of iron 55.845 g/mol) |
| `tibc` | Total iron binding capacity | 2500-7, 14800-7 | ug/dL | umol/L × 5.5845 (molar mass of iron 55.845 g/mol) |
| `transferrin` | Transferrin | 3034-6 | mg/dL | g/L × 100 (1 g/L = 100 mg/dL) |
| `transferrin_saturation` | Transferrin saturation | 2502-3 | % | none |
| `vitamin_b12` | Vitamin B12 | 2132-9, 14685-2 | pg/mL | pmol/L × 1.3554 (molar mass of cobalamin 1355.4 g/mol) |
| `folate` | Folate | 2284-8, 14732-2 | ng/mL | nmol/L × 0.4414 (molar mass of folic acid 441.4 g/mol) |
| `zinc` | Zinc | 5763-8 | ug/dL | none |
| `testosterone_total` | Total testosterone | 2986-8, 14913-8 | ng/dL | nmol/L × 28.84 (molar mass of testosterone 288.4 g/mol) |
| `testosterone_free` | Free testosterone | 2991-8 | pg/mL | none |
| `shbg` | SHBG | 13967-5 | nmol/L | none |
| `estradiol` | Estradiol | 2243-4, 14715-7 | pg/mL | pmol/L × 0.2724 (molar mass of estradiol 272.4 g/mol) |
| `progesterone` | Progesterone | 2839-9, 14890-8 | ng/mL | nmol/L × 0.3145 (molar mass of progesterone 314.5 g/mol) |
| `cortisol` | Cortisol | 2143-6, 14675-3 | ug/dL | nmol/L × 0.03625 (molar mass of cortisol 362.5 g/mol) |
| `dhea_s` | DHEA-S | 2191-5, 14688-6 | ug/dL | umol/L × 36.85 (molar mass of DHEA sulfate 368.5 g/mol) |
| `lh` | LH | 10501-5 | m[IU]/mL | [IU]/L, same value |
| `fsh` | FSH | 15067-2 | m[IU]/mL | [IU]/L, same value |
| `prolactin` | Prolactin | 2842-3 | ng/mL | ug/L, same value |
| `igf1` | IGF-1 | 2484-4 | ng/mL | ug/L, same value |
| `amh` | AMH | 38476-8 | ng/mL | ug/L, same value |
| `pth` | Parathyroid hormone | 2731-8 | pg/mL | ng/L, same value |
| `psa` | PSA | 2857-1 | ng/mL | ug/L, same value |
| `nt_probnp` | NT-proBNP | 33762-6 | pg/mL | ng/L, same value |
| `hs_troponin_t` | High-sensitivity troponin T | 67151-1 | ng/L | pg/mL, same value |
| `hs_troponin_i` | High-sensitivity troponin I | 89579-7 | ng/L | pg/mL, same value |
| `ck` | Creatine kinase | 2157-6 | U/L | ukat/L × 60 (1 ukat/L = 60 U/L) |
| `ldh` | LDH | 2532-0, 14804-9 | U/L | ukat/L × 60 (1 ukat/L = 60 U/L) |

A result stored before the catalog grew has no stored normalized value: it is computed when
the result is read, from the value and unit as sent, so old and new results compare. A stored
value is returned as stored.

A value already in the canonical unit is copied. A pair that is not in the table is not
converted: triglycerides in mmol/L stay as sent, because their molar mass depends on the fatty
acids, and so do insulin in pmol/L and lipoprotein(a) mass in nmol/L. The catalog holds no
reference range and never says what is normal: the range and the flag are the lab's own, and
they are never converted.

## Reading them back

- `GET /v1/users/{id}/labs` (`data:read`): one result per `id`, by collection time, in keyset
  pages. Filters: `code` (a LOINC code, or the source's own code), `analyte` (the key of a catalog
  analyte, such as `apob`: the results of any of its LOINC codes, so `analyte=cholesterol_total`
  finds 2093-3 and 14647-2; an unknown key is a 400; with `code`, both apply), `report` (a
  report id) and the collection time, `start` and `end`. Each result carries its
  report id, both codes, `analyte` and `analyte_name` (null for a code outside the catalog and
  for a source's own code), the value as sent, the normalized value, the range, the flag,
  `critical` (true for `HH`, `LL`, `AA`), the status, the times, the lab, the orderer and the
  provenance (`provider` and `source` are `labs`, or the connector's). A report pulled from an EHR
  has the id `smart_fhir:<report id>`, so it never meets one your app uploaded.
- `GET /v1/users/{id}/labs/reports/{report_id}`: one report with its results. Its panel code,
  status, issued time and orderer come from its most recently uploaded result.
- FHIR ([fhir.md](fhir.md)): each result is an Observation `lab-<id>` of category
  `laboratory`, with its LOINC and source codes, `valueQuantity` (with its comparator),
  `valueString` or `valueCodeableConcept`, `referenceRange`, `interpretation`, `specimen`,
  `issued` and the lab as `performer`; a result without a value has a `dataAbsentReason`.
  `Observation?category=laboratory` and `Observation?code=http://loinc.org|2093-3` find them.
  Each report is a DiagnosticReport `labreport-<hash>` (the first 40 hex digits of the SHA-256
  of its id, so no source id is in the URL) with category `LAB`, its source id as
  `identifier` and a reference to each result: `GET .../fhir/DiagnosticReport` lists them,
  `GET .../fhir/DiagnosticReport/{id}` reads one, and `$everything` includes the reports of
  each page's results. The report of a result pulled from an EHR is a
  [health record](fhir.md#health-records) instead: the DiagnosticReport the health system wrote,
  conclusion included, id `ehr-<id>`. The normalized value has no FHIR element and is left out.
- Exports: the `labs` dataset (`GET /v1/users/{id}/exports/labs`, CSV or Parquet) and a
  `labs` file in the user archive ([exports.md](exports.md)).
- MCP: the tool `get_lab_results`, with the same filters ([mcp.md](mcp.md)).

Lab results are not served as Open mHealth data points and cannot be put in a share link yet.

## Consent, retention and erasure

Lab results have their own consent category, `labs`: a user who revokes it for a source (`labs`,
`smart_fhir`) has its lab results withheld from every read and purged like any other category
([consent.md](consent.md)). Retention prunes them by collection time, erasing the user or the
`labs` provider removes them, and they are counted in coverage under `lab_result`.

## Storage

Each result is one row of `ohs_data.observations`, with the code `lab:loinc:<code>` (or
`lab:local:<code>`) and the provider and source `labs` (or the connector's). Migration `0055` adds three clear
columns: `external_id` (the result id), `report_id` and `captured_at` (when the upload holding
this copy was received, which orders two copies of one result). With the vault on, the value,
the normalized value and the details (range, flag, status, specimen, times, lab, orderer, the
report's fields) are sealed; the test code, the unit, the collection time and the ids stay
clear, like the code and the unit of any observation.
