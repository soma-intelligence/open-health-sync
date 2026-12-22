# Connectors

A connector teaches Open Health Sync one source. Nineteen are available: [Apple Health](apple-health.md),
[Health Connect](health-connect.md), [Withings](withings.md), [Oura](oura.md), [WHOOP](whoop.md),
[Strava](strava.md), [Polar](polar.md), [Fitbit](fitbit.md), [Suunto](suunto.md),
[Ultrahuman](ultrahuman.md), [intervals.icu](intervals-icu.md), [Dexcom](dexcom.md),
[OMRON](omron.md), [Garmin](garmin.md), [Wahoo](wahoo.md), [Eight Sleep](eight-sleep.md), [Xiaomi](xiaomi.md), [activity files](activity-files.md) (FIT, GPX and TCX
files from Garmin, COROS, Wahoo, Zwift, Suunto, Polar, Strava and others) and
[Bluetooth devices](bluetooth.md) (standard heart rate, blood pressure, scale, glucose,
thermometer and pulse oximeter profiles). A [sandbox provider](sandbox.md), off by default, serves
synthetic data through a complete OAuth connect flow, for evaluation. [Lab results](../labs.md)
are uploaded by your backend or the person's app, as FHIR R4 or JSON (provider `labs`).
The table below also lists sources that are **planned** (not built yet: no code for them runs
today), reachable only through another store, or without a public API. To build one, start with
[writing a connector](../writing-a-connector.md).

## Supported and planned sources

Status:

- **Available**: ships in this release.
- **Planned**: on the roadmap, not built yet.
- **Via Health Connect**: no server-side path we intend to use; the data comes through
  Android's [Health Connect](health-connect.md) upload, from your Android app.
- **No public API**: the vendor publishes no official API we can build on.

Integration paths, as checked in October 2026 (vendors change their programs, so check the
linked tracking issue or the vendor's developer site before you start):

- **Cloud API, OAuth**: the server pulls from the vendor's cloud with the user's consent, and
  may receive webhooks. A self-hosted instance needs its own developer app with the vendor.
- **Partner program**: a cloud API, but only for companies the vendor approves.
- **On-device**: the data lives on the phone (HealthKit on iOS, Health Connect or a vendor SDK
  on Android). A mobile app has to read it and upload it.

| Provider | Status | Integration path | Data types | Notes | Tracking |
|---|---|---|---|---|---|
| Apple Health | Available | On-device (HealthKit). Your iOS app uploads gzip NDJSON parts to `POST /v1/ingest/apple-health` | Quantities, categories, sleep, workouts and routes, nutrition; ECG and heartbeat series stored | The [Swift SDK](../sdks/swift.md#healthkit-sync) reads HealthKit and uploads it, or your app implements the [upload contract](apple-health.md) itself. `ohs import apple-health` loads a Health app export, history included. Data that other apps and devices write to HealthKit arrives this way too | |
| Withings | Available | Cloud API, OAuth 2.0, scheduled pulls and push notifications | Body measurements, activity, sleep, workouts, ECG | Bring your own Withings developer app ([guide](withings.md)) | |
| Oura | Available | Cloud API v2, OAuth 2.0, scheduled pulls, optional webhooks (updates and deletions) | Sleep and stages, sleep score, readiness, daily activity, stress, heart rate, SpO2 and breathing disturbance index, cardiovascular age, VO2 max, workouts, meditation and breathing sessions | Bring your own Oura API application ([guide](oura.md)). Personal access tokens were retired at the end of 2025. Gen3 and later rings need an active Oura Membership for API access. An app needs Oura's approval past its first 10 users | [#5](https://github.com/soma-intelligence/open-health-sync/issues/5) |
| Whoop | Available | Cloud API v2, OAuth 2.0, scheduled pulls and webhooks (recovery, sleep, workout) | Cycles (strain), recovery (score, resting heart rate, HRV as RMSSD, SpO2, skin temperature), sleep with stage durations, workouts, body measurements | Bring your own app from the WHOOP Developer Dashboard ([guide](whoop.md)). The public API has no raw heart rate series, no hypnogram and no ECG | [#6](https://github.com/soma-intelligence/open-health-sync/issues/6) |
| Ultrahuman | Available | Partnership API, OAuth 2.0, scheduled daily pulls (no webhooks) | Sleep with stages, heart rate, HRV (RMSSD), skin temperature and deviation, steps, resting heart rate, VO2 max; glucose with the M1 CGM | Not self-serve: Partnership API keys come through Ultrahuman partner onboarding ([guide](ultrahuman.md)). The personal-token API is not supported yet. Recovery, movement and metabolic scores are stored as Ultrahuman's own figures | |
| Garmin | Available | Partner program (Garmin Connect Developer Program, Starter or Enterprise tier, Health API), OAuth 2.0 with PKCE, scheduled pulls and Garmin's ping or push notifications | Daily summaries, 15 minute epochs, sleep with stages, activities as workouts, body composition, HRV (RMSSD), SpO2, respiration, VO2 max, blood pressure, skin temperature, stress and Body Battery (Garmin's own scores) | Needs a Garmin business app (Starter or Enterprise, program reopened 2026-10-21); bring your own ([guide](garmin.md)). Written for Enterprise ping/pull: a Starter app is push only with no history, so the 30 day pull after connect does not apply. Enterprise is paid (fees reported, not published by Garmin). Sharing Garmin data on to third-party apps needs Garmin's written approval. The free Personal API (one person, own data) is not supported yet: a connector for it is planned. Activities from a Garmin account export can be imported as [activity files](activity-files.md) | [#9](https://github.com/soma-intelligence/open-health-sync/issues/9) |
| Fitbit | Available | Cloud API (Google Health API v4), Google OAuth 2.0 (restricted scopes), scheduled pulls and signed webhook notifications | Activity (steps, distance, floors, active energy), heart rate, resting heart rate, HRV (RMSSD), SpO2, respiratory rate, sleep with stages, workouts, weight, body fat, height, VO2 max, blood glucose, temperature | Bring your own Google Cloud project and OAuth client ([guide](fitbit.md)). Unverified apps: 100 users, 7 day refresh tokens while in Testing. The legacy Fitbit Web API (off 2026-11-02) is not used. Deletions are not propagated yet | [#9](https://github.com/soma-intelligence/open-health-sync/issues/9) |
| Polar | Available | Cloud API (AccessLink v3), OAuth 2.0, scheduled pulls and webhooks | Exercises, daily activity, sleep with hypnogram, Nightly Recharge, continuous heart rate, physical info | Self-serve: bring your own AccessLink client from `admin.polaraccesslink.com` ([guide](polar.md)); each user is registered after consent. The API only serves recent data (28 to 30 days for most types) | [#8](https://github.com/soma-intelligence/open-health-sync/issues/8) |
| Strava | Available | Cloud API v3, OAuth 2.0, scheduled pulls and webhook events | Activities as workouts (summary figures; no streams or routes yet) | Bring your own Strava API application ([guide](strava.md)). A new app serves 1 athlete, 10 after a self-upgrade, more after Strava's review. The 2026 API terms forbid AI training on API data and restrict intermediary platforms; third parties report a paid Strava subscription is now needed for API access | [#7](https://github.com/soma-intelligence/open-health-sync/issues/7) |
| intervals.icu | Available | Cloud API v1, OAuth 2.0, scheduled pulls and webhooks (activity, wellness) | Activities as workouts, keeping their upstream source (Garmin, Wahoo, Zwift, Coros, Suunto, Polar, uploads); daily wellness: weight, resting heart rate, HRV (RMSSD and SDNN), sleep score, steps, SpO2, respiration, body fat, VO2 max, blood pressure | Apply for an OAuth app at intervals.icu; the intervals.icu developer approves it ([guide](intervals-icu.md)). No refresh tokens: a revoked token means reconnecting. Activities synced from Strava are not available through the API | |
| Coros | No public API | Activity files, intervals.icu, Strava, or Apple Health and Health Connect when the COROS app writes there | Activities; daily health data only through Apple Health or Health Connect | Not built (checked 2026-11-12): the Partner API is for platforms COROS approves and its request and response formats are not public; the self-service COROS MCP server answers text made for AI assistants, not data records ([research notes](coros.md)). Activities from the COROS Training Hub export can be imported as [activity files](activity-files.md) | |
| Suunto | Available | Partner program (Suunto Cloud API), OAuth 2.0 with an API Zone subscription key, scheduled pulls and signed notifications | Workouts (summary figures); 24/7 sleep, recovery and daily activity stored raw only | Companies and organizations apply to Suunto's partner program and sign its API agreement; not for personal use. Bring your own API Zone app and subscription key ([guide](suunto.md)). No FIT samples, laps or routes yet | |
| Dexcom | Available | Cloud API v3, OAuth 2.0 (scope `offline_access`), scheduled pulls | Estimated glucose values (EGVs) as `blood_glucose`, coded as interstitial glucose in FHIR | Bring your own app from developer.dexcom.com ([guide](dexcom.md)). Free sandbox; production use needs Dexcom's approval. One region per instance (US, EU, Japan). Readings reach the API 1 hour late in the US, 3 hours elsewhere. Events, calibrations and alerts are not pulled yet | |
| OMRON | Available | Partner API (OMRON Wellness API), OAuth 2.0, scheduled pulls | Blood pressure (paired systolic and diastolic, pulse, possible AFib flag), weight and body composition | Apply at omronhealthcare.com/api; staging credentials first, production after OMRON's approval ([guide](omron.md)). Its upload notifications are not received yet (format not public) | |
| FreeStyle Libre | No public API | Through Health Connect (Android) or Apple Health (iPhone), when the Libre app writes there | Glucose | Abbott publishes no developer API; LibreView integrations are by agreement only and the LibreView terms forbid automated access (checked 2026-11-12). The Libre apps write to Health Connect and Apple Health, so we do not use the unofficial LibreLinkUp app API ([research notes](freestyle-libre.md)) | |
| Health Connect | Available | On-device (Android). Your Android app uploads gzip NDJSON parts to `POST /v1/ingest/health-connect` | Steps, heart rate, resting heart rate, HRV, SpO2, respiratory rate, temperature, blood pressure, blood glucose, weight, height, body fat, active energy, distance, sleep with stages, exercise sessions, deletions; and, new, VO2 max, lean, bone and water mass, basal body temperature, floors, wheelchair pushes, elevation, cadence, power and speed series, skin temperature, activity intensity, mindfulness sessions, menstruation periods, sexual activity, ovulation tests and cervical mucus | The [Kotlin SDK](../sdks/kotlin.md#health-connect-sync) reads Health Connect and uploads it (the React Native and Flutter SDKs through it), or your app implements the [upload contract](health-connect.md) itself. By default an app reads back only 30 days before its first permission grant; older data needs the history permission. Many Android apps write here, which is how Samsung Health, Fitbit, Zepp and CGM apps can reach it | |
| Samsung Health | Via Health Connect | On-device only: the Samsung Health Data SDK (partner approval needed to distribute), or Health Connect, which Samsung Health writes to | Activity, sleep, heart rate, skin temperature | The older Samsung Health SDK for Android was deprecated on 2025-07-31. Samsung Health data comes through Health Connect, which needs no Samsung partnership: records from the Samsung Health app (`com.sec.android.app.shealth`) get the source slug `samsung_health` | |
| Google Fit | Deprecated by Google, use Health Connect | None to build on | | Google closed sign-ups on 2024-05-01 and supports the Fit APIs only until the end of 2026. It points Android apps to Health Connect and cloud apps to the Google Health API | |
| Xiaomi | Available | Data copy from the Xiaomi account privacy center, imported with `ohs import mi-fitness` to `POST /v1/ingest/xiaomi`; ongoing data through Health Connect (Android) or Apple Health (iPhone) | Heart rate, resting heart rate, SpO2, steps, distance, active energy, weight, body fat, VO2 max, sleep with stages, workouts | Xiaomi publishes no health API. The Mi Fitness data copy holds the full history; Mi Fitness, Mi Health and Zepp Life records in Health Connect get the source slug `xiaomi` ([guide](xiaomi.md)). No private Xiaomi API is used | |
| Activity files (FIT, GPX, TCX) | Available | Files the user downloads (one activity, or an account export), imported with `ohs import files` to `POST /v1/ingest/activity-files`; no vendor API | Workouts with GPS routes, per-second heart rate, cycling and running power | Works for any device or app that saves FIT, GPX or TCX files: Garmin and Strava account exports, COROS bulk export, Wahoo, Zwift, Suunto and Polar files. The source slug comes from the file (`garmin`, `coros`, `wahoo`...). Needs no partner program or operator keys ([guide](activity-files.md)) | |
| Bluetooth devices | Available | Direct from the device: standard Bluetooth SIG health profiles, read by `ohs-bridge` (macOS, Linux, Raspberry Pi, Windows) or an app built with the Swift or Kotlin SDK, uploaded to `POST /v1/ingest/bluetooth`; no vendor API, no phone needed | Heart rate with RR intervals, blood pressure and pulse, weight, BMI, body composition, blood glucose, body temperature, SpO2 | Any device that implements the Heart Rate, Blood Pressure, Weight Scale, Body Composition, Glucose, Health Thermometer or Pulse Oximeter service: chest straps, cuffs, scales, meters. The server decodes the bytes the device sent; the source slug comes from the manufacturer (`polar`, `omron`...) ([guide](bluetooth.md)) | |
| Zepp / Amazfit | Via Health Connect | On-device: the Zepp app writes to Health Connect on Android and to Apple Health on iOS. Zepp Health also runs a partner Web API (OAuth 2.0, `api-open.huami.com`) for approved companies | Steps, heart rate, sleep, workouts, calories | Health Connect records from the Zepp app (`com.huami.watch.hmwatchmanager`) get the source slug `zepp`. The partner API is open to companies only, by application to Zepp Health; there is no connector for it yet. On iPhone, what the Zepp app writes to HealthKit is ordinary Apple Health data | |
| RingConn | Via Health Connect | On-device: the RingConn app writes to Health Connect on Android and to Apple Health on iOS | Steps, active and resting energy, sleep with stages, resting and average heart rate, SpO2, weight, height | RingConn publishes no developer API or data export. Health Connect records from the RingConn app (`com.gdjztech.ringconn`) get the source slug `ringconn`. HRV is not shared with Health Connect | |
| Health records (EHR): Epic, Oracle Health and other certified EHRs | Planned | SMART on FHIR patient access (OAuth 2.0), FHIR R4 | Lab results, vital signs, conditions, medications, allergies, immunizations | US first, where certified EHRs must offer patient access APIs. Each operator registers its own app with each EHR vendor, and each health system activates it. The health records found in Apple Health exports are planned too. Lab results can already be uploaded as FHIR R4 or JSON ([labs](../labs.md)) | |
| Eight Sleep | Available | The account sign-in and API the Eight Sleep app uses (no public API), scheduled pulls | Sleep sessions with stages, sleep score, heart rate, HRV, breathing rate; bed and room temperature in session metadata | Eight Sleep publishes no developer API: the connector follows the open source pyEight library, is unsupported by Eight Sleep and can break when the app changes. Users enter their Eight Sleep password on your instance's sign-in page; it is stored encrypted so the server can sign in again. On by default with the app's client id and secret as pyEight publishes them ([guide](eight-sleep.md)) | |
| Wahoo | Available | Cloud API v1, OAuth 2.0, scheduled pulls and workout summary webhooks | Workouts with distance, speed, ascent, energy, average heart rate; power, normalized power, TSS and cadence in metadata; weight and height | Self-serve: bring your own application from developers.wahooligan.com ([guide](wahoo.md)). Sandbox applications start at once with low rate limits; production needs Wahoo's review. The API agreement forbids storing location, so FIT files are not downloaded | |
| Peloton | No public API | Apple Health, Strava, or Health Connect, when the Peloton app writes there | Workouts | Peloton publishes no developer API, and its terms forbid giving a Peloton password to third-party apps and automated access ([research notes](peloton.md)) | |
| Zwift | No public API | [Activity files](activity-files.md) (Zwift saves a FIT file per activity), or Strava, Garmin and intervals.icu, which Zwift uploads to | Rides and runs with power, cadence and heart rate | No public read API: the Zwift Training API only takes workouts in from coaching platforms ([research notes](zwift.md)) | |
| MyFitnessPal | No public API | Apple Health or Health Connect, when MyFitnessPal writes nutrition there | Nutrition | MyFitnessPal is not accepting requests for API access ([research notes](myfitnesspal.md)) | |
| Cronometer | No public API | Apple Health or Health Connect, when Cronometer writes nutrition there | Nutrition | No public API; integrations are partnerships with named companies ([research notes](cronometer.md)) | |
| Sandbox | Available, off by default | Built into the instance: OAuth 2.0 consent page, token endpoint and data API, scheduled pulls | Synthetic sleep with stages, heart rate, steps, workouts, every record marked `synthetic` | For evaluation only: turn it on with `OHS_SANDBOX_ENABLED=true`, never where real users connect ([guide](sandbox.md)) | |

## How far back a connection reaches

When a user connects a cloud provider, the server pulls a fixed window of past data once (the
backfill), then keeps the connection current. The window is **30 days by default**. Some
connectors set their own: 90 days for Oura, WHOOP, Withings and Dexcom, 28 days for Polar and
Suunto ([the table](../background-sync.md#sync-policy-per-provider) lists every provider). A manual sync (`POST /v1/users/{id}/connections/{provider}/sync` with `from`)
reaches back 30 days at most, so neither path fetches a user's whole history from a provider's
cloud. A Garmin Starter app gets no history at all.

Older history comes from files the user downloads, loaded with `ohs import` or the matching
upload route:

| History of | Load it with |
|---|---|
| Apple Health, and every app or device that writes to it | `ohs import apple-health export.zip`: the Health app export, whole history ([guide](apple-health.md)) |
| Garmin, Strava, COROS, Wahoo, Zwift, Suunto, Polar workouts | `ohs import files`: FIT, GPX and TCX files or an account export ([guide](activity-files.md)) |
| Xiaomi (Mi Fitness) | `ohs import mi-fitness`: the data copy from the Xiaomi account ([guide](xiaomi.md)) |
| Health Connect | Your Android app uploads what it can read: 30 days before its first permission grant, or more with the history permission ([guide](health-connect.md)) |

There is no import for the account exports of Oura, WHOOP, Withings, Fitbit or Dexcom: for
those sources, what the server holds starts at the backfill window.

## What each connector delivers

`GET /v1/providers` lists, for each provider it serves, `data_types`: the record kinds the
connector writes (`sample`, `category`, `sleep`, `workout`, `route`, `nutrition`, `ecg`,
`heartbeat`, `daily`) and the canonical quantity names it can produce (see
[data-model.md](../data-model.md)). An app can tell from it which source gives sleep and heart
rate and which gives only workouts. A connector delivers a quantity only when the vendor sends
it for that user and device.

The lists are read from each mapper's source by
`go run ./internal/connector/cmd/gendatatypes`, which also writes this table, so neither is
kept by hand.

<!-- data-types:start (generated by go run ./internal/connector/cmd/gendatatypes) -->
| Provider | Record kinds | Quantities |
|---|---|---|
| `activity_files` | `route`, `sample`, `workout` | `cycling_cadence`, `cycling_power`, `heart_rate`, `running_power`, `step_cadence` |
| `apple_health` | `category`, `ecg`, `heartbeat`, `nutrition`, `route`, `sample`, `sleep`, `workout` | `active_energy_burned`, `apple_exercise_time`, `apple_move_time`, `apple_sleeping_breathing_disturbances`, `apple_sleeping_wrist_temperature`, `apple_stand_time`, `apple_walking_steadiness`, `atrial_fibrillation_burden`, `basal_body_temperature`, `basal_energy_burned`, `blood_alcohol_content`, `blood_glucose`, `blood_pressure_diastolic`, `blood_pressure_systolic`, `body_fat_percentage`, `body_mass`, `body_mass_index`, `body_temperature`, `cross_country_skiing_speed`, `cycling_cadence`, `cycling_functional_threshold_power`, `cycling_power`, `cycling_speed`, `distance_cross_country_skiing`, `distance_cycling`, `distance_downhill_snow_sports`, `distance_paddle_sports`, `distance_rowing`, `distance_skating_sports`, `distance_swimming`, `distance_walking_running`, `distance_wheelchair`, `electrodermal_activity`, `environmental_audio_exposure`, `environmental_sound_reduction`, `estimated_workout_effort_score`, `flights_climbed`, `forced_expiratory_volume_1`, `forced_vital_capacity`, `headphone_audio_exposure`, `heart_rate`, `heart_rate_recovery_one_minute`, `height`, `hrv_rmssd`, `hrv_sdnn`, `inhaler_usage`, `insulin_delivery`, `lean_body_mass`, `nike_fuel`, `number_of_alcoholic_beverages`, `number_of_times_fallen`, `oxygen_saturation`, `paddle_sports_speed`, `peak_expiratory_flow_rate`, `peripheral_perfusion_index`, `physical_effort`, `push_count`, `respiratory_rate`, `resting_heart_rate`, `rowing_speed`, `running_ground_contact_time`, `running_power`, `running_speed`, `running_stride_length`, `running_vertical_oscillation`, `six_minute_walk_test_distance`, `stair_ascent_speed`, `stair_descent_speed`, `step_count`, `swimming_stroke_count`, `time_in_daylight`, `underwater_depth`, `uv_exposure`, `vo2_max`, `waist_circumference`, `walking_asymmetry_percentage`, `walking_double_support_percentage`, `walking_heart_rate_average`, `walking_speed`, `walking_step_length`, `water_temperature`, `workout_effort_score` |
| `bluetooth` | `heartbeat`, `sample` | `blood_glucose`, `blood_pressure_diastolic`, `blood_pressure_systolic`, `body_fat_percentage`, `body_mass`, `body_mass_index`, `body_temperature`, `heart_rate`, `height`, `lean_body_mass`, `muscle_mass`, `oxygen_saturation`, `water_mass` |
| `dexcom` | `sample` | `blood_glucose` |
| `eight_sleep` | `sample`, `sleep` | `heart_rate`, `hrv_rmssd`, `respiratory_rate` |
| `fitbit` | `sample`, `sleep`, `workout` | `active_energy_burned`, `active_energy_burned_intraday`, `blood_glucose`, `body_fat_percentage`, `body_mass`, `body_temperature`, `body_temperature_deviation`, `distance_walking_running_intraday`, `flights_climbed`, `heart_rate`, `height`, `hrv_rmssd`, `hrv_sdnn`, `oxygen_saturation`, `respiratory_rate`, `resting_heart_rate`, `skin_temperature`, `step_count_intraday`, `vo2_max` |
| `garmin` | `daily`, `sample`, `sleep`, `workout` | `active_energy_burned`, `active_energy_burned_intraday`, `basal_energy_burned`, `blood_pressure_diastolic`, `blood_pressure_systolic`, `body_fat_percentage`, `body_mass`, `body_mass_index`, `body_temperature_deviation`, `bone_mass`, `distance_walking_running`, `distance_walking_running_intraday`, `flights_climbed`, `garmin_body_battery`, `garmin_stress_level`, `heart_rate`, `hrv_rmssd`, `muscle_mass`, `oxygen_saturation`, `respiratory_rate`, `resting_heart_rate`, `step_count`, `step_count_intraday`, `vo2_max` |
| `health_connect` | `category`, `nutrition`, `sample`, `sleep`, `workout` | `active_energy_burned`, `basal_body_temperature`, `basal_metabolic_rate`, `blood_glucose`, `blood_pressure_diastolic`, `blood_pressure_systolic`, `body_fat_percentage`, `body_mass`, `body_temperature`, `body_temperature_deviation`, `bone_mass`, `cycling_cadence`, `distance_walking_running`, `elevation_gain`, `exercise_power`, `exercise_speed`, `flights_climbed`, `heart_rate`, `height`, `hrv_rmssd`, `lean_body_mass`, `moderate_activity_time`, `muscle_mass`, `oxygen_saturation`, `push_count`, `respiratory_rate`, `resting_heart_rate`, `skin_temperature`, `step_cadence`, `step_count`, `total_energy_burned`, `vigorous_activity_time`, `vo2_max`, `water_mass` |
| `intervals_icu` | `sample`, `workout` | `blood_pressure_diastolic`, `blood_pressure_systolic`, `body_fat_percentage`, `body_mass`, `hrv_rmssd`, `hrv_sdnn`, `oxygen_saturation`, `respiratory_rate`, `resting_heart_rate`, `sleep_score`, `step_count`, `vo2_max` |
| `labs` | `observation` |  |
| `omron` | `category`, `sample` | `blood_pressure_diastolic`, `blood_pressure_systolic`, `body_fat_percentage`, `body_mass`, `body_mass_index`, `heart_rate`, `visceral_fat_rating` |
| `oura` | `category`, `sample`, `sleep`, `workout` | `active_energy_burned`, `body_temperature_deviation`, `breathing_disturbance_index`, `distance_walking_running`, `heart_rate`, `moderate_activity_time`, `oxygen_saturation`, `readiness_hrv_balance`, `readiness_score`, `recovery_high_time`, `respiratory_rate`, `resting_heart_rate`, `sleep_score`, `step_count`, `stress_high_time`, `vascular_age`, `vigorous_activity_time`, `vo2_max` |
| `polar` | `sample`, `sleep`, `workout` | `active_energy_burned`, `body_mass`, `distance_walking_running`, `heart_rate`, `height`, `hrv_rmssd`, `respiratory_rate`, `resting_heart_rate`, `step_count`, `vo2_max` |
| `sandbox` | `sample`, `sleep`, `workout` | `heart_rate`, `step_count` |
| `self_report` | `sample` | `reported_energy`, `reported_exertion`, `reported_feeling`, `reported_mood`, `reported_muscle_soreness`, `reported_pain`, `reported_sleep_quality`, `reported_stress` |
| `strava` | `workout` |  |
| `suunto` | `workout` |  |
| `ultrahuman` | `sample`, `sleep` | `blood_glucose`, `body_temperature_deviation`, `heart_rate`, `hrv_rmssd`, `resting_heart_rate`, `skin_temperature`, `step_count`, `step_count_intraday`, `ultrahuman_metabolic_score`, `ultrahuman_movement_index`, `ultrahuman_recovery_index`, `vo2_max` |
| `wahoo` | `sample`, `workout` | `body_mass`, `height` |
| `whoop` | `daily`, `sample`, `sleep`, `workout` | `body_mass`, `heart_rate`, `height`, `hrv_rmssd`, `oxygen_saturation`, `respiratory_rate`, `resting_heart_rate`, `skin_temperature`, `strain`, `workout_strain` |
| `withings` | `ecg`, `sample`, `sleep`, `workout` | `active_energy_burned`, `active_energy_burned_intraday`, `blood_pressure_diastolic`, `blood_pressure_systolic`, `body_fat_mass`, `body_fat_percentage`, `body_mass`, `body_temperature`, `bone_mass`, `distance_walking_running`, `distance_walking_running_intraday`, `heart_rate`, `height`, `lean_body_mass`, `moderate_activity_time`, `muscle_mass`, `oxygen_saturation`, `pulse_wave_velocity`, `skin_temperature`, `sleep_score`, `step_count`, `step_count_intraday`, `vascular_age`, `vigorous_activity_time`, `visceral_fat_rating`, `vo2_max`, `water_mass` |
| `xiaomi` | `sample`, `sleep`, `workout` | `active_energy_burned`, `body_fat_percentage`, `body_mass`, `distance_walking_running`, `heart_rate`, `oxygen_saturation`, `resting_heart_rate`, `step_count`, `vo2_max`, `xiaomi_stress_level` |
<!-- data-types:end -->

## Contributing a connector

The open connector issues are labeled
[`connector`](https://github.com/soma-intelligence/open-health-sync/issues?q=is%3Aissue%20is%3Aopen%20label%3Aconnector),
and the smaller ones
[`good first issue`](https://github.com/soma-intelligence/open-health-sync/issues?q=is%3Aissue%20is%3Aopen%20label%3A%22good%20first%20issue%22).
Read [writing a connector](../writing-a-connector.md) first, and use the
[connector request form](https://github.com/soma-intelligence/open-health-sync/issues/new/choose)
for a source that is not listed. Tests use recorded fixtures with invented values and a fake of
the provider API; no test calls a real provider.
