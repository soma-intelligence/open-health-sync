# Health records (EHR)

Status: built with the `smart_fhir` connector ([user guide](../connectors/smart-fhir.md)).

## What it is for

A person connects the patient portal of their health system, and the app reads their chart next to
the data of their devices, from the same FHIR endpoints. Three things follow:

1. A lab result from a health system is a lab result: same API, same consent category, same FHIR
   resource as one an app uploads ([labs.md](../labs.md)).
2. The chart (conditions, allergies, medications, immunizations, procedures, reports) is stored
   sealed and served as FHIR R4. It is not turned into a second model: the source is FHIR, the
   reader wants FHIR.
3. A correction in the chart is a correction here. An amended value replaces the stored one, a
   resource marked `entered-in-error` is removed.

## Where each resource goes

| Resource | Stored as |
|---|---|
| `Observation`, vital sign with a known LOINC code and a unit that converts | `quantity_samples` |
| `Observation` of category `laboratory` | a lab result (`observations`, `lab:loinc:` or `lab:local:`) |
| Any other `Observation` with a value | `observations`, `ehr:loinc:<code>` or `ehr:<system>\|<code>` |
| `DiagnosticReport` | `clinical_records`, category `labs` when it reports laboratory results, else `clinical`. Its laboratory results are lab results that name it |
| `Condition`, `AllergyIntolerance`, `MedicationRequest`, `Immunization`, `Procedure` | `clinical_records`, category `clinical` |
| `Patient` | the raw store only: name, address and birth date are not served |

A laboratory result is one record whether it was read with its report or alone: same id, same
content hash. A copy read alone does not forget the report the stored one names.

A raw line is mapped on its own, and a report names its results by reference. So the line of a
laboratory report is a Bundle of type `collection`: the report, then each result, every resource as
the server returned it.

## The table

`ohs_data.clinical_records` (migration `0065`) holds one row per resource of a user and provider.

| Column | Clear | Why |
|---|---|---|
| `tenant_id`, `user_id`, `provider`, `id` | yes | every query filters or joins on them |
| `resource_type` | yes | the FHIR type a search asks for |
| `external_id` | yes | `<type>/<id>` at the source, the key an update and a deletion find the row by |
| `category` | yes | the consent category (`clinical` or `labs`), what a revocation deletes by |
| `captured_at`, `ingested_at`, `updated_at` | yes | order two copies of one resource |
| `resource` | sealed | the resource: codes, names, dates, notes |
| `content_mac` | yes | keyed MAC of the resource: an unchanged copy only moves `captured_at` |

The clear columns say that a user has, for example, three `Condition` rows from `smart_fhir`. Which
conditions, since when and who recorded them is inside the sealed column, the clinical dates
included. This is the split every other table has ([vault.md](vault.md)): type names and ids clear,
values sealed. The canonical code of an observation is clear in the same way: `ehr:loinc:72166-2`
says that a smoking status exists, the answer is sealed.

The table is an ordinary one, not a hypertable: a chart holds hundreds of rows, not millions, and
its rows are rewritten.

## Rules

- **Latest wins**, by the capture time of the raw object, as for lab results. A replayed old object
  never brings an old copy back.
- **Consent** has a category `clinical`: the chart and the observations coded `ehr:`. A source with a
  recorded consent that does not list it stores neither. Lab results and their reports stay under
  `labs`, vital signs under their own category.
- **Deletion**: erasing the user, erasing the provider and revoking the category remove the rows. A
  resource `entered-in-error` (its `status`, or the `verificationStatus` of a condition or an
  allergy) removes its row and leaves the tombstone every provider deletion leaves. It comes back
  only when the health system changed it after that (`meta.lastUpdated`).
- **Retention** (`OHS_RETENTION_DAYS`) goes by `captured_at`: a chart is a state read again at each
  pull, so a resource the health system still lists stays and one it stopped listing goes. An
  unchanged chart is stored again only once its raw object has expired, so a row gets a week past
  the cutoff for that pull to renew it.
- A resource that disappears from the portal without being marked is kept. The API of a health
  system also lists less when a scope is withdrawn or a search fails, and the server cannot tell
  the two apart, so it does not guess that an allergy is gone.

## Serving

`GET /v1/users/{id}/fhir/<type>` and `/<type>/{resource_id}` for the five chart types,
`DiagnosticReport` with the uploaded lab reports first, and `$everything` after its last
Observation. Pages follow the row id: it never changes, so a client that pages through a chart
misses none, and it needs no clinical date, which is sealed. A filter on what is sealed (a time, a
category code) is applied to the opened rows.

The resource is served as stored, except:

- `id` is `ehr-<row id>`; the source's own id is added to `identifier`.
- `meta` keeps `profile`, `security` and `tag`, and gets this server's `source` and `lastUpdated`.
- `subject` and `patient` point to the user's `Patient`, without the name or the number the source
  writes there. A contained copy of the patient is dropped.
- A reference to a resource this server holds is rewritten to it. Any other becomes a logical
  reference: the display text and the source's reference as an identifier, with no link that leads
  nowhere. A relative `presentedForm.url` is dropped for the same reason.
- `text` is left out: it is HTML written by another system, and showing it unescaped would run it.
  The raw record keeps it.

`start` and `end` select events (reports, immunizations, procedures) by their own time. A
condition, an allergy and a medication are states, and their search takes neither.
