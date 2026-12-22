# SMART on FHIR connector (health records)

Slug `smart_fhir`. A patient connects the patient portal of their health system (Epic MyChart,
Oracle Health and any other EHR certified in the US) and Open Health Sync pulls their record from
the FHIR R4 API that the 21st Century Cures Act requires those systems to open to patients. The
flow is a [SMART App Launch](https://hl7.org/fhir/smart-app-launch/) standalone patient launch
with PKCE, and the resources follow [US Core](https://hl7.org/fhir/us/core/).

Status: preview. It is tested against a fake server and, end to end, against the public
[SMART Health IT sandbox](https://launch.smarthealthit.org) (synthetic patients). The Epic
sandbox is the next check.

## What it pulls

| Resource | How | Stored as |
|---|---|---|
| `Observation`, a vital sign with a LOINC code Open Health Sync knows and a unit that converts | the window of each pull, by effective date | a quantity sample (`heart_rate`, `body_mass`...); one per component of a blood pressure panel |
| `Observation` of category `laboratory` | the same, and the results a report names | a [lab result](../labs.md), as an uploaded one: `GET /v1/users/{id}/labs`, consent category `labs` |
| any other `Observation` with a value (smoking status, questionnaire answers) | the window of each pull | an observation coded `ehr:loinc:<code>` or `ehr:<system>\|<code>` |
| `DiagnosticReport` | every report at each recent pull, with the results of those issued or changed in its window | the report as FHIR; its laboratory results as lab results that name it |
| `Condition`, `AllergyIntolerance`, `MedicationRequest`, `Immunization`, `Procedure` | whole, at each recent pull | the resource as FHIR |
| `Patient` | whole, at each recent pull | raw only: the name, address and birth date are not served |

What is stored as FHIR is sealed whole under the user's key and served on the
[FHIR endpoints](../fhir.md#health-records):

```sh
curl "$OHS/v1/users/$USER_ID/fhir/Condition" -H "Authorization: Bearer $KEY"
curl "$OHS/v1/users/$USER_ID/fhir/DiagnosticReport?category=LAB" -H "Authorization: Bearer $KEY"
curl "$OHS/v1/users/$USER_ID/fhir/Patient/$USER_ID/\$everything" -H "Authorization: Bearer $KEY"
```

- **Corrections follow.** An amended resource or value replaces the stored one, and one marked
  `entered-in-error` is removed. An older copy never comes back when a raw object is processed again.
- **Late results arrive.** The daily pull reads the last 14 days again. A report is also taken when
  it was issued or changed in the window, so a culture back three weeks after its sample is there
  with its results.
- **Categories.** Observations are searched for every category at once. A server that requires one
  (Epic) is asked for `vital-signs`, `laboratory`, `social-history` and `survey`.
- **An unchanged chart costs one search.** The chart is read whole at each pull whose window ends
  within 48 hours, and an unchanged one is recognised and not stored again.
- **What is refused is skipped.** A search the grant does not cover (403) or the server does not
  offer (400, 404) is a warning, and the rest of the pull goes on.

## 1. Register an app

For Epic: create an account on [fhir.epic.com](https://fhir.epic.com), then **Build Apps**:

1. Audience **Patients**. SMART on FHIR version R4, SMART scope version 1.
2. Incoming APIs: `Patient.Read (R4)`, `Observation.Search (Vital Signs) (R4)`,
   `Observation.Read (Labs) (R4)`, `Observation.Search (Labs) (R4)`,
   `Observation.Search (Social History) (R4)`, `Condition.Search (Problems) (R4)`,
   `AllergyIntolerance.Search (R4)`, `MedicationRequest.Search (R4)`,
   `Immunization.Search (R4)`, `Procedure.Search (R4)`, `DiagnosticReport.Search (R4)`.
3. Redirect URI: `<OHS_PUBLIC_URL>/oauth/smart_fhir/callback` (`ohs doctor` prints it). Epic
   accepts `http://localhost` for the sandbox.
4. Copy the **non-production client ID**. A new client ID can take a while to reach the sandbox.

A public client (no secret) gets no refresh token from Epic: the connection then lasts as long as
the access token (about an hour) and the user connects again. A confidential client gets one.

## 2. Configure the instance

```sh
OHS_PUBLIC_URL=http://localhost:8080
OHS_SMART_FHIR_CLIENT_ID=...
OHS_SMART_FHIR_FHIR_BASE_URL=https://fhir.epic.com/interconnect-fhir-oauth/api/FHIR/R4
# Optional
OHS_SMART_FHIR_CLIENT_SECRET=...   # a confidential client
OHS_SMART_FHIR_PKCE_SECRET=...     # keys the PKCE verifier of a public client; set it when
                                   # several processes serve the API
OHS_SMART_FHIR_SCOPES="launch/patient openid fhirUser patient/*.read"
OHS_SMART_FHIR_AUTHORIZE_URL=...   # with TOKEN_URL, replaces the discovery
OHS_SMART_FHIR_TOKEN_URL=...
```

The OAuth endpoints are read from `<FHIR_BASE_URL>/.well-known/smart-configuration`. An instance
talks to one FHIR server; a tenant can set its own keys, and so its own server.

## 3. Test it

```sh
go test ./connectors/smartfhir/
# The whole launch against the public SMART sandbox (network, no account):
go test -tags live -run TestLive_SMARTLauncher -v ./connectors/smartfhir/
```

Epic sandbox test patients and their MyChart logins are listed on
[fhir.epic.com/Documentation?docId=testpatients](https://fhir.epic.com/Documentation?docId=testpatients).

## Limits

- One health system per instance (or per tenant). Picking a health system per user, from the
  endpoint lists Epic and the other vendors publish, is not built yet.
- Backfill reaches one year, the scheduler's bound; a manual sync 30 days.
- A resource that disappears from the portal without a mark is kept. A search that fails or a scope
  that is withdrawn looks the same, so the server does not guess that an allergy is gone.
- One pull reads at most 200 results one by one: those a report names that are outside its window.
- A medication the source names only by reference (`medicationReference` without a display) is served
  as that reference, not resolved.
- A lab report's conclusion is in its FHIR DiagnosticReport, not in `GET /v1/users/{id}/labs`.
- The MCP server, the CSV and Parquet exports and the share links do not hold the chart. The user's
  [archive](../exports.md#complete-user-archive-data-portability) does.
- Observations dated before 1990 are refused by the validator. The chart has no such bound.
- A record is health data under HIPAA (for a covered entity), the FTC Health Breach
  Notification Rule and GDPR article 9; in France its host needs HDS certification.
