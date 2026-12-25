# Health Connect connector

Slug `health_connect`. [Health Connect](https://developer.android.com/health-and-fitness/guides/health-connect)
is Android's on-device health store: apps such as Samsung Health, Google Fit, Fitbit, Oura,
OMRON connect and CGM apps write to it, and an app with the user's permission reads it back.
It has no server API, so an Android app reads it on the phone and uploads the records to
`POST /v1/ingest/health-connect`. No keys are needed; the connector is always on.

Status: available. The [Kotlin SDK](../sdks/kotlin.md#health-connect-sync) (module
`open-health-sync-health-connect`) reads Health Connect on the phone and uploads in this format,
with incremental sync, an offline queue and a background job; the
[React Native](../sdks/react-native.md#health-store-sync) and
[Flutter](../sdks/flutter.md#health-store-sync) SDKs run it on Android. It has been unit tested on
the JVM against a fake Health Connect client, not yet run on a device. An app that reads Health
Connect itself implements the contract below.

## Upload contract

The route works exactly like the [Apple Health upload](apple-health.md): a user token with the
`upload` scope, the headers `X-OHS-Type`, `X-OHS-Day`, `X-OHS-Batch` and `X-OHS-Part`, and a
gzip NDJSON body of at most 64 MiB. Re-sending a part is safe. Use the record type of the lines
as `X-OHS-Type`, and keep `(batch, part)` unique across the types of one day.

```sh
gzip -c records.ndjson | curl -s -X POST $OHS/v1/ingest/health-connect \
  -H "Authorization: Bearer $USER_TOKEN" \
  -H 'X-OHS-Type: BloodGlucose' -H 'X-OHS-Day: 2026-03-02' \
  -H 'X-OHS-Batch: 7f3c' -H 'X-OHS-Part: 0' \
  --data-binary @-
```

## Line format

One Health Connect record per line, as a JSON object. Field names follow the androidx
`androidx.health.connect.client.records` classes, with the unit in the name.

- `recordType`: the record class name without `Record` (`BloodGlucoseRecord` is
  `BloodGlucose`). Required.
- `metadata`: `id` (required: the Health Connect record id), `dataOrigin` (the package name of
  the app that wrote it), `lastModifiedTime`, `clientRecordId`, `recordingMethod`
  (`unknown`, `active`, `automatic` or `manual`) and `device` (`type`, `manufacturer`,
  `model`). `device.type` is `watch`, `ring`, `fitness_band`, `chest_strap` (worn on the body, so
  ranked before the other devices of the same source in the merged view), `phone`, `scale`,
  `head_mounted`, `smart_display` or `unknown`. Another text is kept and says nothing of the device.
- Instant records: `time` (an RFC 3339 instant, as `Instant.toString()` writes it) and an
  optional `zoneOffset` (`+02:00`).
- Interval records: `startTime`, `endTime`, `startZoneOffset`, `endZoneOffset`.
- Enum values are lowercase strings: the constant name without its prefix
  (`SPECIMEN_SOURCE_INTERSTITIAL_FLUID` is `interstitial_fluid`, `STAGE_TYPE_DEEP` is `deep`,
  `EXERCISE_TYPE_BIKING` is `biking`).

| `recordType` | Value fields | Canonical records |
|---|---|---|
| `Steps` | `count` | `step_count` |
| `HeartRate` | `samples`: `[{time, beatsPerMinute}]` | one `heart_rate` sample per point |
| `RestingHeartRate` | `beatsPerMinute` | `resting_heart_rate` |
| `HeartRateVariabilityRmssd` | `heartRateVariabilityMillis` | `hrv_rmssd` |
| `OxygenSaturation` | `percentage` (0 to 100) | `oxygen_saturation` |
| `RespiratoryRate` | `rate` | `respiratory_rate` |
| `BodyTemperature` | `temperatureCelsius`, `measurementLocation` | `body_temperature` |
| `BloodPressure` | `systolicMillimetersOfMercury`, `diastolicMillimetersOfMercury`, `bodyPosition`, `measurementLocation` | `blood_pressure_systolic` and `blood_pressure_diastolic`, paired into one panel |
| `BloodGlucose` | `levelMillimolesPerLiter`, `specimenSource`, `mealType`, `relationToMeal` | `blood_glucose` (stored in mg/dL) |
| `Weight` | `weightKilograms` | `body_mass` |
| `Height` | `heightMeters` | `height` (stored in cm) |
| `BodyFat` | `percentage` | `body_fat_percentage` |
| `LeanBodyMass` | `massKilograms` | `lean_body_mass`; `muscle_mass` when the Withings app wrote it (see below) |
| `BoneMass` | `massKilograms` | `bone_mass` |
| `BodyWaterMass` | `massKilograms` | `water_mass` |
| `ActiveCaloriesBurned` | `energyKilocalories` | `active_energy_burned` |
| `TotalCaloriesBurned` | `energyKilocalories` | `total_energy_burned` |
| `BasalMetabolicRate` | `basalMetabolicRateKilocaloriesPerDay` | `basal_metabolic_rate` (kcal/d) |
| `Distance` | `distanceMeters` | `distance_walking_running` |
| `SleepSession` | `title`, `stages`: `[{startTime, endTime, stage}]` | a sleep session with its phases |
| `ExerciseSession` | `exerciseType`, `title` | a workout |
| `MenstruationFlow` | `flow` | a `menstrual_flow` category sample |
| `IntermenstrualBleeding` | none | an `intermenstrual_bleeding` category sample |
| `Nutrition` | `energyKilocalories`, `energyFromFatKilocalories`, every mass as `<field>Grams` (`proteinGrams`, `totalCarbohydrateGrams`, `sodiumGrams`, `vitaminDGrams`...), `name`, `mealType` | a nutrition log |
| `Hydration` | `volumeLiters` | a nutrition log with `nutrients.water` (mL) |
| `Vo2Max` | `vo2MillilitersPerMinuteKilogram`, `measurementMethod` | `vo2_max` |
| `BasalBodyTemperature` | `temperatureCelsius`, `measurementLocation` | `basal_body_temperature` |
| `FloorsClimbed` | `floors` | `flights_climbed` |
| `WheelchairPushes` | `count` | `push_count` |
| `ElevationGained` | `elevationMeters` | `elevation_gain` |
| `StepsCadence` | `samples`: `[{time, rate}]` | one `step_cadence` sample per point |
| `CyclingPedalingCadence` | `samples`: `[{time, revolutionsPerMinute}]` | one `cycling_cadence` sample per point |
| `Power` | `samples`: `[{time, powerWatts}]` | one `exercise_power` sample per point |
| `Speed` | `samples`: `[{time, speedMetersPerSecond}]` | one `exercise_speed` sample per point |
| `SkinTemperature` | `baselineCelsius`, `deltas`: `[{time, deltaCelsius}]`, `measurementLocation` | one `body_temperature_deviation` sample (the mean of the deltas) and, with a baseline, one `skin_temperature` sample per delta |
| `ActivityIntensity` | `activityIntensityType` (`moderate` or `vigorous`) | `moderate_activity_time` or `vigorous_activity_time`, in minutes |
| `MindfulnessSession` | `mindfulnessSessionType` | a `mindful_session` category sample, the session type as its label |
| `MenstruationPeriod` | none | a `menstrual_period` category sample over the span |
| `SexualActivity` | `protectionUsed` | a `sexual_activity` category sample |
| `OvulationTest` | `result` | an `ovulation_test_result` category sample |
| `CervicalMucus` | `appearance`, `sensation` | a `cervical_mucus_quality` category sample |
| `Deletion` | `recordId` | removes the stored records of that id |

Example lines:

```json
{"recordType":"BloodGlucose","metadata":{"id":"0b1e...","dataOrigin":"com.freestylelibre.app.de","recordingMethod":"automatic"},"time":"2026-03-02T07:30:00Z","zoneOffset":"+01:00","levelMillimolesPerLiter":5.6,"specimenSource":"interstitial_fluid","relationToMeal":"fasting"}
{"recordType":"BloodPressure","metadata":{"id":"9a2c...","dataOrigin":"jp.co.omron.healthcare.omron_connect","device":{"type":"unknown","manufacturer":"OMRON","model":"M7"}},"time":"2026-03-02T07:00:00Z","zoneOffset":"+01:00","systolicMillimetersOfMercury":121,"diastolicMillimetersOfMercury":79,"bodyPosition":"sitting_down"}
{"recordType":"Nutrition","metadata":{"id":"5d07...","dataOrigin":"com.myfitnesspal.android"},"startTime":"2026-03-02T11:30:00Z","endTime":"2026-03-02T11:50:00Z","startZoneOffset":"+01:00","mealType":"lunch","name":"Lentil soup","energyKilocalories":420,"proteinGrams":24,"sodiumGrams":0.8,"dietaryFiberGrams":13}
{"recordType":"Deletion","recordId":"0b1e..."}
```

A line of another record type is stored and skipped, so an app can send more than this list;
unknown fields are ignored. A line that is not a JSON object, or has no `recordType`, refuses
the whole part with 400. A supported record without `metadata.id` or with unreadable times
fails at processing.

## Mapping notes

- **Source**: `provider` is `health_connect`; `source_slug` names the app that wrote the record
  (`metadata.dataOrigin`). Known apps get their usual slug (`com.dexcom.*` is `dexcom`,
  `com.freestylelibre*` is `freestyle_libre`, `com.ouraring.*` is `oura`, Mi Fitness, Mi Health
  and Zepp Life are [`xiaomi`](xiaomi.md), Zepp (Amazfit) is `zepp`, RingConn is `ringconn`, ...); any other app
  gets its package name as a slug. Source priorities can rank them like any other source.
- **Edits**: Health Connect records can be edited in place. A sample is identified by its record
  id and start, not its value, so a re-sent record replaces the stored value, and a record whose
  start moved replaces its older copy. The points of a series (heart rate, cadence, power, speed
  and the points of a skin temperature) are identified by time and value, so a series sent again
  adds nothing. When a series (heart rate, cadence, power, speed) or a skin temperature record
  is edited, its old points stay next to the new ones until the record is deleted, while the
  nightly deviation is replaced. A `MenstruationPeriod` or `MindfulnessSession` an app extends under the same
  record id keeps its latest end: the stored row takes the new end. If its start moves, the older
  copy stays until the record is deleted. The other cycle records (flow, bleeding, sexual
  activity, ovulation test, cervical mucus) are one instant each: the first copy stays.
- **Deletions**: send the `DeletionChange` record ids from the changes API as `Deletion` lines.
  The stored records of that id are removed, and a copy sent later is skipped unless its
  `metadata.lastModifiedTime` is after the deletion reached the server. Health Connect gives a
  record its app writes again (same `clientRecordId`) its old id: some apps, the Fitbit app among
  them, rewrite a sleep session by deleting it and inserting it again, and that copy is stored.
  Send only the last change of an id in a changes run: a deletion and the copy written after it,
  sent together, both reach the server after the copy was modified, and the copy is skipped.
- **Glucose**: `specimenSource` goes to `metadata.specimen`. When it is `interstitial_fluid` (a
  CGM), the [FHIR output](../fhir.md) codes the Observation with LOINC `99504-3` instead of
  `2339-0`.
- **Blood pressure**: both halves share time, source and device, so the read API and FHIR pair
  them into one panel.
- **Applications**: a sleep and a workout name the application that wrote them (`dataOrigin`) in
  `source`, as a slug, and in `sourceBundleId` and `sourceName` of their metadata, so the merged view
  tells two applications apart. New records only: a stored one keeps its `source`.
- **Sleep**: stages `awake` and `awake_in_bed` are awake, `sleeping` is the phase `asleep` (in the total, in no stage), a session without stages is one `asleep` phase, `light`,
  `deep` and `rem` keep their name; `out_of_bed` and `unknown` give no phase. A night sent again without its
  stages takes the new times and keeps the stages stored, and their figures, when they all lie in these times
  (5 minutes of tolerance); else it is one `asleep` phase. The order in which the uploads are processed does not matter.
- **Nutrition**: masses go up in grams (`Mass.inGrams`) whatever the nutrient; the server
  converts each to [its nutrient's unit](../api.md#nutrition-logs) (`sodiumGrams` 0.8 is
  `sodium_mg` 800, `vitaminDGrams` goes to micrograms). The mass fields are those of
  `NutritionRecord`: `biotin`, `caffeine`, `calcium`, `chloride`, `cholesterol`, `chromium`,
  `copper`, `dietaryFiber`, `folate`, `folicAcid`, `iodine`, `iron`, `magnesium`, `manganese`,
  `molybdenum`, `monounsaturatedFat`, `niacin`, `pantothenicAcid`, `phosphorus`,
  `polyunsaturatedFat`, `potassium`, `protein`, `riboflavin`, `saturatedFat`, `selenium`,
  `sodium`, `sugar`, `thiamin`, `totalCarbohydrate`, `totalFat`, `transFat`, `unsaturatedFat`,
  `vitaminA`, `vitaminB12`, `vitaminB6`, `vitaminC`, `vitaminD`, `vitaminE`, `vitaminK`, `zinc`,
  each with `Grams`. `mealType` `breakfast`, `lunch`, `dinner` or `snack` is kept, `unknown` is
  none; `name` goes to `metadata.food_name`. A record with no figure is kept: the person logged
  a meal. Like the samples, a log is identified by its record id: a re-sent record replaces its
  figures, a moved start replaces the older copy, and a `Deletion` removes it.
- **Energy**: `total_energy_burned` is summed per local day and becomes the daily summary's
  `total_kcal` of the Health Connect summary; without it, `total_kcal` stays basal plus active energy.
  `basal_metabolic_rate` is a rate, not summed. Neither has a LOINC code.
- **Menstruation**: `flow` `light`, `medium` and `heavy` keep their name as the label, with the
  values Apple Health uses (2, 3, 4); `unknown` or no flow is `unspecified` (1). The samples feed
  the [menstrual cycles](../menstrual-cycles.md). They are identified by record id and time: a
  re-sent record is a no-op, and an edited flow keeps the stored value until a `Deletion` of the
  record. `MenstruationPeriod` is stored as `menstrual_period` over its span, with value 0; it has
  no flow per day, so it does not feed the cycles. Unlike the flow, a period an app extends keeps
  its latest end.
- **Cycle records**: `OvulationTest` `negative` is value 1, `positive` is 2
  (`luteinizing_hormone_surge`), `inconclusive` is 3 (`indeterminate`) and `high` is 4
  (`estrogen_surge`), the values Apple Health uses; the word sent is kept in `metadata.result`.
  `CervicalMucus` `appearance` `dry`, `sticky`, `creamy`, `watery` and `egg_white` are 1 to 5 and
  the label; `unusual` is value 0 with the label `unusual`, and `unknown` is value 0 with no label.
  `sensation` goes to `metadata.sensation` unless it is `unknown`. `SexualActivity` is value 0, and
  `protectionUsed` goes to `metadata.protection_used` unless it is `unknown`. Like the flow, these
  samples are identified by record id and time and the first write wins. All of them are in the
  reproductive consent category.
- **Skin temperature**: a `SkinTemperature` record gives one `body_temperature_deviation` sample,
  the mean of its `deltas` over the span of the record, in degrees Celsius. It is identified by the
  record id, so an edited record replaces it. With a `baselineCelsius`, each delta is also a
  `skin_temperature` sample (the baseline plus the delta), identified like a series point, and the
  baseline is kept in the deviation's `metadata.baseline_celsius`. A delta without a value is left
  out, and a record with no delta gives nothing. `measurementLocation` is kept in the metadata
  unless it is `unknown`.
- **Activity intensity**: `ActivityIntensity` gives the length of its span in minutes, not
  rounded, as `moderate_activity_time` or `vigorous_activity_time`. Another intensity, or a span of
  zero, gives nothing.
- **Mindfulness**: `MindfulnessSession` gives a `mindful_session` sample with value 0 and the
  session type (`meditation`, `breathing`, ...) as its label. The `title` and `notes` of the
  session are free text of the person and are not kept.
- **Time zone**: `zoneOffset` (or `startZoneOffset`) gives `metadata.utc_offset_minutes` and,
  for whole hours, `metadata.timezone`, which sets the local day of daily summaries. Health
  Connect records carry an offset, never a zone name, so that zone is a fixed offset
  (`Etc/GMT-1` for `+01:00`). A user whose zone is learnt from these uploads gets that fixed
  offset, which does not follow daylight saving time; set the user's IANA zone with
  `PATCH /v1/users/{id}` to avoid it ([users](../api.md#users)).
- **Body composition**: the Withings app writes its muscle mass as `LeanBodyMass`. On its scales
  `LeanBodyMass` plus `BoneMass` equals `Weight` minus the fat share of `BodyFat`, so bone is not
  in the figure: it is what the [Withings connector](withings.md) stores as `muscle_mass`, not the
  fat-free `lean_body_mass`. A `LeanBodyMass` whose `dataOrigin` starts with `com.withings.` is
  stored as `muscle_mass`, under the names the Withings API uses for the same weigh-in; the
  sample keeps `record_type: LeanBodyMass` in its metadata. Any other app's `LeanBodyMass` is
  `lean_body_mass`.
- **Manual entries**: `recordingMethod` `manual` (or `manual_entry`) sets `was_user_entered`.

## Reading permissions

An app reads only the record types the user granted. By default it reads back data from 30
days before its first permission grant; older data needs the history read permission
(`PERMISSION_READ_HEALTH_DATA_HISTORY`).
