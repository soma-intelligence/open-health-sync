# Accuracy of the digital twin, model 2

How the models of the [digital twin](../twin.md) did on people they never saw. In every dataset, people chosen by a hash of their id were set aside before the work began (26.3% of them for the daily figures, 26.7% for glucose), and opened once, after every choice was made. This page is written by `ml/twin/report.py` from that evaluation, failures included.

The people who tested model 1, which was never released, are in training now: their results were known, so they could not test again. 288 of the 309 locked people of the daily figures and 75 of the 150 of glucose helped to choose the settings of model 1. The networks of this model never trained on them.

## Gates

A figure is served only when, on the locked people and over the whole horizon:

- its forecast beats the best simple guess, with the whole 95% interval above zero, and is better than it in every dataset with 10 test people or more;
- its 90% interval holds 88% to 92% of the values, and 85% to 95% in every dataset with 10 test people or more.

Model 1 asked this of every dataset with 5 people. Before the locked people of this model were opened, a trial on the development people showed that a sound forecast then fails by chance in most figures, so the smallest groups are printed below and not judged.

The goal set before the work was a gain of 15% over the best simple guess. 1 of 13 figures reach it: `blood_glucose`.

## Daily figures

867 people to train and calibrate, 309 locked people to test, 41,587 forecasts.

Error is the mean absolute error of the median. The gain is the drop in CRPS, a score of the whole distribution, with the 95% interval of a bootstrap over people: against the best simple guess (last value, mean of the last 7 days or same weekday, whichever is best) and against a linear regression on the same history, which is itself a good model.

| Figure | Served | People | Error, 1 day | Simple guess, 1 day | Error, 8 to 14 days | Simple guess | Gain over the simple guess | Gain over the linear model | In the 90% interval |
|---|---|---|---|---|---|---|---|---|---|
| `resting_heart_rate` (bpm) | yes | 110 | 1.17 | 1.15 | 2.86 | 3.07 | +6.7% (+3.4 to +9.9) | +3.1% (+0.8 to +5.3) | 89.9% |
| `hrv_rmssd` (ms) | **no** | 32 | 8.94 | 9.46 | 10.6 | 11.1 | +3.8% (-8.1 to +12.0) | -2.0% (-6.7 to +1.5) | 90.8% |
| `heart_rate_mean` (bpm) | yes | 278 | 3.42 | 3.77 | 4.12 | 4.51 | +9.9% (+8.5 to +11.2) | +2.4% (+1.6 to +3.1) | 89.9% |
| `respiratory_rate` (breaths/min) | yes | 21 | 0.59 | 0.62 | 0.64 | 0.71 | +9.3% (+6.1 to +11.8) | -0.4% (-1.9 to +1.0) | 90.2% |
| `skin_temperature_deviation` (degC) | yes | 28 | 0.40 | 0.43 | 0.46 | 0.51 | +7.4% (+4.5 to +10.2) | +1.0% (-1.7 to +3.1) | 91.6% |
| `sleep_minutes` (min) | yes | 289 | 72.4 | 78.2 | 72.9 | 79.8 | +8.0% (+7.0 to +8.9) | +1.4% (+1.0 to +1.8) | 90.3% |
| `awake_minutes` (min) | yes | 292 | 14.3 | 15.3 | 14.9 | 16.1 | +7.7% (+6.5 to +8.8) | +0.5% (+0.3 to +0.8) | 90.6% |
| `deep_minutes` (min) | yes | 55 | 22.4 | 23.9 | 22.5 | 24.5 | +7.9% (+6.3 to +9.5) | +1.4% (+0.6 to +2.3) | 89.9% |
| `rem_minutes` (min) | yes | 44 | 24.8 | 26.4 | 25.8 | 27.1 | +5.7% (+4.0 to +7.4) | +0.9% (+0.5 to +1.3) | 90.7% |
| `sleep_midpoint` (h) | **no** | 226 | 0.99 | 1.10 | 1.06 | 1.16 | +9.1% (+7.1 to +10.8) | +3.0% (+2.3 to +3.7) | 89.4% |
| `step_count` (count) | **no** | 304 | 3,013 | 3,207 | 3,220 | 3,511 | +8.8% (+7.8 to +9.8) | +1.7% (+1.2 to +2.1) | 90.0% |
| `active_minutes` (min) | yes | 242 | 28.5 | 30.4 | 30.3 | 32.7 | +9.0% (+7.5 to +10.5) | +1.6% (+1.1 to +2.2) | 89.9% |

### Not served

- `hrv_rmssd`: does not beat the best simple guess.
- `sleep_midpoint`: coverage outside the group gate in Garcia Ceja et al. 2026; no better than the best simple guess in Garcia Ceja et al. 2026.
- `step_count`: no better than the best simple guess in BarKA-MS.

### By distance

| Figure | Days ahead | Error | Best simple guess | Its error | Gain over it | Gain over the linear model | In the 90% interval |
|---|---|---|---|---|---|---|---|
| `resting_heart_rate` | 1 | 1.17 | last value | 1.15 | +1.4% (-1.0 to +3.4) | +5.9% (+3.1 to +8.8) | 90.1% |
| `resting_heart_rate` | 2 to 3 | 1.71 | last value | 1.74 | +3.6% (+1.3 to +5.8) | +5.4% (+3.4 to +7.1) | 90.2% |
| `resting_heart_rate` | 4 to 7 | 2.36 | last value | 2.46 | +5.6% (+2.3 to +8.7) | +3.4% (+1.0 to +5.7) | 90.0% |
| `resting_heart_rate` | 8 to 14 | 2.86 | 7 day mean | 3.07 | +7.9% (+4.0 to +11.0) | +2.1% (-0.4 to +4.6) | 90.1% |
| `resting_heart_rate` | 1 to 14 | 2.44 | last value | 2.58 | +6.7% (+3.4 to +9.9) | +3.1% (+0.8 to +5.3) | 89.9% |
| `hrv_rmssd` | 1 | 8.94 | 7 day mean | 9.46 | +5.2% (+0.9 to +9.3) | +1.7% (-1.1 to +4.5) | 89.3% |
| `hrv_rmssd` | 2 to 3 | 9.29 | same weekday | 10.1 | +6.8% (-0.6 to +12.2) | +0.4% (-1.2 to +1.8) | 90.2% |
| `hrv_rmssd` | 4 to 7 | 9.71 | same weekday | 10.1 | +5.6% (+1.4 to +10.1) | +0.9% (-0.7 to +2.4) | 90.3% |
| `hrv_rmssd` | 8 to 14 | 10.6 | 7 day mean | 11.1 | +3.8% (-8.3 to +12.6) | -2.3% (-6.8 to +1.2) | 90.6% |
| `hrv_rmssd` | 1 to 14 | 10.2 | 7 day mean | 10.7 | +3.8% (-8.1 to +12.0) | -2.0% (-6.7 to +1.5) | 90.8% |
| `heart_rate_mean` | 1 | 3.42 | 7 day mean | 3.77 | +9.4% (+7.5 to +11.4) | +2.3% (+1.3 to +3.3) | 89.3% |
| `heart_rate_mean` | 2 to 3 | 3.69 | 7 day mean | 4.10 | +9.9% (+8.5 to +11.7) | +3.4% (+2.6 to +4.3) | 89.9% |
| `heart_rate_mean` | 4 to 7 | 3.88 | same weekday | 4.26 | +9.2% (+8.1 to +10.2) | +2.3% (+1.5 to +3.0) | 90.0% |
| `heart_rate_mean` | 8 to 14 | 4.12 | same weekday | 4.51 | +9.3% (+8.1 to +10.3) | +2.3% (+1.4 to +3.2) | 89.8% |
| `heart_rate_mean` | 1 to 14 | 3.93 | 7 day mean | 4.37 | +9.9% (+8.5 to +11.2) | +2.4% (+1.6 to +3.1) | 89.9% |
| `respiratory_rate` | 1 | 0.59 | 7 day mean | 0.62 | +1.1% (-4.8 to +5.7) | -0.9% (-3.3 to +1.2) | 87.3% |
| `respiratory_rate` | 2 to 3 | 0.63 | 7 day mean | 0.68 | +7.6% (+3.6 to +10.8) | +1.1% (-0.2 to +2.3) | 89.5% |
| `respiratory_rate` | 4 to 7 | 0.64 | 7 day mean | 0.71 | +6.6% (+3.6 to +8.9) | -2.3% (-4.4 to -0.4) | 90.2% |
| `respiratory_rate` | 8 to 14 | 0.64 | same weekday | 0.71 | +9.1% (+5.3 to +13.4) | +0.3% (-1.1 to +1.7) | 90.0% |
| `respiratory_rate` | 1 to 14 | 0.61 | 7 day mean | 0.69 | +9.3% (+6.1 to +11.8) | -0.4% (-1.9 to +1.0) | 90.2% |
| `skin_temperature_deviation` | 1 | 0.40 | 7 day mean | 0.43 | +8.0% (+3.2 to +12.6) | -0.7% (-2.9 to +1.1) | 91.2% |
| `skin_temperature_deviation` | 2 to 3 | 0.47 | same weekday | 0.50 | +4.8% (-3.0 to +12.1) | +1.4% (+0.1 to +2.9) | 88.5% |
| `skin_temperature_deviation` | 4 to 7 | 0.46 | same weekday | 0.49 | +6.2% (+3.6 to +8.6) | +1.7% (+0.0 to +3.4) | 90.5% |
| `skin_temperature_deviation` | 8 to 14 | 0.46 | same weekday | 0.51 | +8.7% (+4.9 to +12.1) | +2.0% (-0.1 to +4.3) | 92.7% |
| `skin_temperature_deviation` | 1 to 14 | 0.45 | same weekday | 0.49 | +7.4% (+4.5 to +10.2) | +1.0% (-1.7 to +3.1) | 91.6% |
| `sleep_minutes` | 1 | 72.4 | 7 day mean | 78.2 | +7.6% (+6.4 to +8.9) | +1.6% (+1.1 to +2.1) | 89.4% |
| `sleep_minutes` | 2 to 3 | 71.7 | 7 day mean | 77.3 | +7.2% (+6.2 to +8.2) | +1.2% (+0.9 to +1.6) | 91.0% |
| `sleep_minutes` | 4 to 7 | 73.0 | 7 day mean | 79.4 | +8.0% (+6.8 to +9.2) | +1.3% (+1.0 to +1.7) | 90.3% |
| `sleep_minutes` | 8 to 14 | 72.9 | 7 day mean | 79.8 | +8.2% (+7.1 to +9.3) | +1.4% (+1.0 to +1.9) | 90.3% |
| `sleep_minutes` | 1 to 14 | 72.8 | 7 day mean | 79.3 | +8.0% (+7.0 to +8.9) | +1.4% (+1.0 to +1.8) | 90.3% |
| `awake_minutes` | 1 | 14.3 | 7 day mean | 15.3 | +6.6% (+5.3 to +7.9) | +0.4% (+0.0 to +0.7) | 89.8% |
| `awake_minutes` | 2 to 3 | 14.8 | 7 day mean | 15.9 | +7.1% (+5.8 to +8.2) | +0.5% (+0.3 to +0.8) | 90.7% |
| `awake_minutes` | 4 to 7 | 14.7 | 7 day mean | 15.8 | +7.4% (+6.4 to +8.5) | +0.5% (+0.2 to +0.7) | 90.5% |
| `awake_minutes` | 8 to 14 | 14.9 | 7 day mean | 16.1 | +8.2% (+6.7 to +9.9) | +0.6% (+0.4 to +0.9) | 90.5% |
| `awake_minutes` | 1 to 14 | 14.7 | 7 day mean | 15.9 | +7.7% (+6.5 to +8.8) | +0.5% (+0.3 to +0.8) | 90.6% |
| `deep_minutes` | 1 | 22.4 | 7 day mean | 23.9 | +6.3% (+2.5 to +9.5) | +0.5% (-0.5 to +1.4) | 91.1% |
| `deep_minutes` | 2 to 3 | 22.2 | 7 day mean | 23.8 | +7.6% (+5.6 to +9.6) | +0.8% (+0.1 to +1.5) | 88.4% |
| `deep_minutes` | 4 to 7 | 22.4 | 7 day mean | 24.2 | +7.5% (+5.9 to +9.3) | +0.8% (+0.2 to +1.6) | 89.5% |
| `deep_minutes` | 8 to 14 | 22.5 | 7 day mean | 24.5 | +8.5% (+6.4 to +10.7) | +1.7% (+0.7 to +2.8) | 90.0% |
| `deep_minutes` | 1 to 14 | 22.5 | 7 day mean | 24.3 | +7.9% (+6.3 to +9.5) | +1.4% (+0.6 to +2.3) | 89.9% |
| `rem_minutes` | 1 | 24.8 | 7 day mean | 26.4 | +6.2% (+3.2 to +8.9) | +1.2% (+0.6 to +1.7) | 91.9% |
| `rem_minutes` | 2 to 3 | 25.5 | 7 day mean | 26.9 | +5.4% (+3.8 to +6.9) | +0.7% (+0.2 to +1.2) | 89.6% |
| `rem_minutes` | 4 to 7 | 25.3 | 7 day mean | 26.9 | +6.2% (+4.1 to +8.1) | +0.8% (+0.4 to +1.2) | 91.0% |
| `rem_minutes` | 8 to 14 | 25.8 | 7 day mean | 27.1 | +5.5% (+3.3 to +7.7) | +0.9% (+0.4 to +1.5) | 90.7% |
| `rem_minutes` | 1 to 14 | 25.6 | 7 day mean | 27.0 | +5.7% (+4.0 to +7.4) | +0.9% (+0.5 to +1.3) | 90.7% |
| `sleep_midpoint` | 1 | 0.99 | 7 day mean | 1.10 | +9.4% (+7.8 to +10.9) | +3.0% (+2.2 to +3.8) | 89.3% |
| `sleep_midpoint` | 2 to 3 | 0.96 | 7 day mean | 1.09 | +11.7% (+10.0 to +13.3) | +3.8% (+3.2 to +4.5) | 90.0% |
| `sleep_midpoint` | 4 to 7 | 1.00 | same weekday | 1.10 | +9.2% (+8.2 to +10.2) | +3.0% (+2.5 to +3.6) | 89.8% |
| `sleep_midpoint` | 8 to 14 | 1.06 | same weekday | 1.16 | +9.5% (+7.9 to +11.2) | +3.1% (+2.3 to +3.9) | 89.2% |
| `sleep_midpoint` | 1 to 14 | 1.04 | same weekday | 1.14 | +9.1% (+7.1 to +10.8) | +3.0% (+2.3 to +3.7) | 89.4% |
| `step_count` | 1 | 3,013 | 7 day mean | 3,207 | +6.4% (+5.4 to +7.3) | +1.5% (+1.0 to +2.0) | 88.6% |
| `step_count` | 2 to 3 | 3,052 | 7 day mean | 3,300 | +8.1% (+6.9 to +9.2) | +1.7% (+1.2 to +2.2) | 90.6% |
| `step_count` | 4 to 7 | 3,115 | same weekday | 3,393 | +8.6% (+7.4 to +9.6) | +1.7% (+1.2 to +2.1) | 89.6% |
| `step_count` | 8 to 14 | 3,220 | same weekday | 3,511 | +8.7% (+7.3 to +9.9) | +1.8% (+1.2 to +2.4) | 90.2% |
| `step_count` | 1 to 14 | 3,152 | 7 day mean | 3,437 | +8.8% (+7.8 to +9.8) | +1.7% (+1.2 to +2.1) | 90.0% |
| `active_minutes` | 1 | 28.5 | 7 day mean | 30.4 | +7.1% (+5.9 to +8.5) | +1.3% (+0.7 to +1.8) | 89.1% |
| `active_minutes` | 2 to 3 | 29.1 | 7 day mean | 31.4 | +9.1% (+7.7 to +10.7) | +2.1% (+1.5 to +2.8) | 89.2% |
| `active_minutes` | 4 to 7 | 29.5 | same weekday | 31.8 | +7.7% (+6.5 to +8.8) | +1.6% (+1.2 to +2.1) | 89.7% |
| `active_minutes` | 8 to 14 | 30.3 | same weekday | 32.7 | +8.2% (+6.5 to +9.4) | +1.7% (+1.1 to +2.4) | 90.1% |
| `active_minutes` | 1 to 14 | 29.8 | same weekday | 32.5 | +9.0% (+7.5 to +10.5) | +1.6% (+1.1 to +2.2) | 89.9% |

### Interval by group of people

The share of values inside the 90% interval in each dataset with 5 test people or more, 1 to 14 days ahead.

| Figure | Share (people) |
|---|---|
| `resting_heart_rate` | Labbaf et al. 2024 90.0% (5), Novartis and Evidation fatigue study 92.7% (44), LifeSnaps 90.5% (25), PULSE 85.9% (36) |
| `hrv_rmssd` | Labbaf et al. 2024 93.5% (5), LifeSnaps 89.6% (16), Garcia Ceja et al. 2026 91.4% (11) |
| `heart_rate_mean` | BarKA-MS 93.4% (15), Novartis and Evidation fatigue study 89.7% (44), LifeSnaps 89.0% (25), NetHealth 90.3% (154), PULSE 86.3% (36) |
| `respiratory_rate` | Labbaf et al. 2024 90.6% (5), LifeSnaps 90.1% (16) |
| `skin_temperature_deviation` | Labbaf et al. 2024 95.3% (5), LifeSnaps 90.9% (23) |
| `sleep_minutes` | Labbaf et al. 2024 92.7% (5), BarKA-MS 90.4% (15), DIME pilot study 93.4% (5), Novartis and Evidation fatigue study 90.7% (48), LifeSnaps 90.0% (23), NetHealth 90.1% (153), PULSE 90.2% (36) |
| `awake_minutes` | Labbaf et al. 2024 91.1% (5), BarKA-MS 91.6% (15), DIME pilot study 94.0% (5), Novartis and Evidation fatigue study 90.3% (48), LifeSnaps 91.5% (24), Crowd-sourced Fitbit datasets 93.7% (6), NetHealth 90.4% (153), PULSE 89.5% (36) |
| `deep_minutes` | Labbaf et al. 2024 90.3% (5), DIME pilot study 88.1% (5), PULSE 89.3% (34), Garcia Ceja et al. 2026 92.4% (11) |
| `rem_minutes` | Labbaf et al. 2024 91.7% (5), DIME pilot study 92.2% (5), PULSE 90.4% (34) |
| `sleep_midpoint` | Labbaf et al. 2024 89.4% (5), DIME pilot study 94.5% (5), Novartis and Evidation fatigue study 89.7% (48), NetHealth 89.5% (153), Garcia Ceja et al. 2026 84.1% (11) |
| `step_count` | Labbaf et al. 2024 90.7% (5), BarKA-MS 89.5% (15), Novartis and Evidation fatigue study 88.1% (48), LifeSnaps 91.4% (25), Crowd-sourced Fitbit datasets 88.5% (10), NetHealth 89.8% (154), PULSE 91.9% (36), Garcia Ceja et al. 2026 91.8% (11) |
| `active_minutes` | Labbaf et al. 2024 91.5% (5), Novartis and Evidation fatigue study 92.8% (48), LifeSnaps 89.9% (25), Crowd-sourced Fitbit datasets 92.0% (10), NetHealth 88.8% (154) |

### Telling the model what is planned

How much better the forecast of the other figures gets when the steps, sleep and activity of the coming days are told in advance. This is what goes together in the data, not what a change would cause.

| Figure | Gain, 1 to 14 days |
|---|---|
| `resting_heart_rate` | +0.1% (-0.3 to +0.5) |
| `hrv_rmssd` | +0.7% (+0.0 to +1.5) |
| `heart_rate_mean` | +12.7% (+11.0 to +14.3) |
| `respiratory_rate` | +0.4% (-0.3 to +1.1) |
| `skin_temperature_deviation` | +1.4% (+0.5 to +2.3) |
| `awake_minutes` | +6.0% (+5.2 to +6.9) |
| `deep_minutes` | +2.9% (+1.4 to +4.3) |
| `rem_minutes` | +6.8% (+5.4 to +8.4) |

## Glucose

412 people to train and calibrate, 150 locked people to test. Nobody takes insulin.

Served: yes.

RMSE in mg/dL, the mean over people first. MARD is the mean error as a share of the reading.

Colas et al. 2019 and Sugimoto 2025 used a sensor that is calibrated after the fact, which smooths its curve and makes it easier to forecast. A server reads live sensors, so the rows without those people are the ones to expect.

| Forecasts made | Ahead | People | RMSE | Last value | Linear model | MARD | Gain over the simple guess | Gain over the linear model | In the 90% interval |
|---|---|---|---|---|---|---|---|---|---|
| every reading | 30 min | 150 | 12.1 | 14.3 | 13.0 | 7.8% | +18.8% (+17.8 to +19.8) | +10.2% (+9.1 to +11.3) | 89.6% |
| every reading | 60 min | 150 | 16.0 | 19.4 | 16.8 | 10.3% | +20.8% (+19.3 to +22.3) | +7.0% (+6.0 to +8.0) | 90.0% |
| every reading | 90 min | 150 | 17.2 | 21.9 | 17.9 | 11.2% | +19.4% (+17.5 to +21.4) | +6.4% (+5.4 to +7.4) | 90.8% |
| every reading | 120 min | 150 | 17.9 | 23.8 | 18.6 | 11.8% | +16.0% (+14.1 to +17.7) | +6.1% (+5.1 to +7.0) | 90.7% |
| every reading | 0 to 120 min | 150 | 15.1 | 18.9 | 15.8 | 9.5% | +23.2% (+21.7 to +24.6) | +7.5% (+6.6 to +8.4) | 90.3% |
| live sensors | 30 min | 91 | 13.1 | 15.4 | 13.7 | 9.0% | +17.9% (+16.7 to +19.2) | +7.2% (+6.3 to +8.2) | 88.3% |
| live sensors | 60 min | 91 | 16.2 | 19.7 | 16.7 | 11.0% | +21.3% (+19.3 to +23.1) | +5.8% (+5.0 to +6.5) | 89.9% |
| live sensors | 90 min | 91 | 17.0 | 21.5 | 17.5 | 11.7% | +20.5% (+18.1 to +23.2) | +5.7% (+5.0 to +6.5) | 90.7% |
| live sensors | 120 min | 91 | 17.5 | 23.1 | 18.1 | 12.3% | +17.5% (+15.2 to +19.8) | +5.4% (+4.6 to +6.2) | 90.5% |
| live sensors | 0 to 120 min | 91 | 15.4 | 19.1 | 15.9 | 10.4% | +22.7% (+20.8 to +24.4) | +5.9% (+5.3 to +6.6) | 89.3% |
| 15 minute sensor | 30 min | 150 | 12.1 | 14.2 | 13.1 | 7.9% | +18.0% (+16.9 to +19.0) | +9.9% (+8.8 to +11.0) | 88.9% |
| 15 minute sensor | 60 min | 150 | 16.1 | 19.4 | 16.8 | 10.4% | +20.4% (+18.9 to +21.8) | +6.9% (+6.0 to +7.9) | 89.7% |
| 15 minute sensor | 90 min | 150 | 17.3 | 21.9 | 18.0 | 11.3% | +19.4% (+17.3 to +21.5) | +6.5% (+5.5 to +7.5) | 90.4% |
| 15 minute sensor | 120 min | 150 | 18.0 | 23.8 | 18.7 | 11.9% | +15.8% (+13.8 to +17.8) | +6.2% (+5.2 to +7.2) | 90.3% |
| 15 minute sensor | 0 to 120 min | 150 | 15.2 | 18.9 | 16.0 | 9.6% | +22.6% (+21.0 to +24.0) | +7.2% (+6.4 to +8.2) | 89.7% |
| after a meal | 30 min | 19 | 23.0 | 29.7 | 24.5 | 14.2% | +21.1% (+14.4 to +26.6) | +12.0% (+8.7 to +15.1) | 84.3% |
| after a meal | 60 min | 19 | 23.2 | 30.5 | 24.7 | 14.2% | +15.5% (+8.8 to +22.1) | +8.0% (+5.6 to +10.6) | 87.0% |
| after a meal | 90 min | 19 | 20.0 | 25.6 | 20.7 | 12.8% | +13.2% (+8.1 to +18.2) | +3.7% (+0.8 to +6.9) | 92.4% |
| after a meal | 120 min | 19 | 18.2 | 24.5 | 18.9 | 12.2% | +13.9% (+8.4 to +19.7) | +2.6% (+1.3 to +3.8) | 93.2% |
| after a meal | 0 to 120 min | 19 | 20.5 | 26.6 | 21.6 | 12.8% | +18.7% (+14.1 to +23.0) | +6.9% (+5.4 to +8.6) | 88.2% |
| before a meal | 30 min | 19 | 19.4 | 22.7 | 20.2 | 11.5% | +16.8% (+13.3 to +20.5) | +7.8% (+6.2 to +9.6) | 85.1% |
| before a meal | 60 min | 19 | 27.7 | 32.7 | 29.1 | 15.9% | +7.0% (+1.2 to +12.0) | +7.1% (+4.7 to +9.3) | 79.4% |
| before a meal | 90 min | 19 | 23.2 | 28.2 | 24.3 | 13.7% | +9.7% (+4.5 to +14.6) | +5.2% (+2.4 to +7.6) | 86.3% |
| before a meal | 120 min | 19 | 19.7 | 25.2 | 20.6 | 12.2% | +12.3% (+7.4 to +16.6) | +4.2% (+1.7 to +6.6) | 90.3% |
| before a meal | 0 to 120 min | 19 | 22.0 | 26.3 | 23.0 | 12.6% | +14.0% (+10.7 to +16.9) | +6.1% (+4.0 to +7.9) | 84.7% |

### Interval by group of people

| Forecasts made | Share (people) |
|---|---|
| every reading | BUT CGM 89.2% (17), Colas et al. 2019 91.8% (41), Hall et al. 2018 88.9% (15), Ng et al. 2022 89.6% (53), Sugimoto 2025 91.6% (18) |
| live sensors | BUT CGM 89.2% (17), Hall et al. 2018 88.9% (15), Ng et al. 2022 89.6% (53) |
| 15 minute sensor | BUT CGM 88.2% (17), Colas et al. 2019 91.4% (41), Hall et al. 2018 88.2% (15), Ng et al. 2022 89.4% (53), Sugimoto 2025 91.1% (18) |
| after a meal | BUT CGM 88.8% (17) |
| before a meal | BUT CGM 85.0% (17) |

### A planned meal

Served: yes. Forecasts made in the half hour before a meal of 15 g of carbohydrates or more, without and with the meal (19 people).

| Ahead | RMSE without | RMSE with | Gain | In the 90% interval, without | With |
|---|---|---|---|---|---|
| 30 min | 19.4 | 18.2 | +4.0% (-0.6 to +7.8) | 85.1% | 89.5% |
| 60 min | 27.7 | 23.0 | +16.3% (+8.8 to +21.8) | 79.4% | 92.9% |
| 90 min | 23.2 | 21.3 | +4.9% (-0.4 to +9.1) | 86.3% | 90.8% |
| 120 min | 19.7 | 19.4 | -1.8% (-6.2 to +1.6) | 90.3% | 91.5% |
| 0 to 120 min | 22.0 | 19.7 | +7.8% (+3.4 to +11.3) | 84.7% | 90.2% |

The model adds a rise of 13 mg/dL at its highest, 40 minutes after a meal of 50 g, and it grows with the square root of the carbohydrates.

## Data

The people of these open datasets made the models possible. Their data stays out of this repository, and out of the model files, which hold only weights and population means.

| Dataset | For | What | Licence | People to train | People to test |
|---|---|---|---|---|---|
| [NetHealth](https://doi.org/10.5281/zenodo.21904040) | days | University of Notre Dame students, Fitbit, 2015 to 2019 | CC BY 4.0 | 449 | 154 |
| [LifeSnaps](https://doi.org/10.5281/zenodo.6832242) | days | Fitbit Sense, four months of 2021 | CC BY 4.0 | 42 | 25 |
| [PULSE](https://doi.org/10.5281/zenodo.20780805) | days | Fitbit | CC BY 4.0 | 129 | 36 |
| [Novartis and Evidation fatigue study](https://doi.org/10.5281/zenodo.8018238) | days | Fitbit | CC BY 4.0 | 146 | 48 |
| [BarKA-MS](https://doi.org/10.5281/zenodo.17485784) | days | people with multiple sclerosis, Fitbit | CC BY 4.0 | 29 | 15 |
| [Crowd-sourced Fitbit datasets](https://doi.org/10.5281/zenodo.53894) | days | Fitbit, 2016 | CC BY 4.0 | 23 | 10 |
| [One person, 6.7 years](https://doi.org/10.5281/zenodo.24760005) | days | training only | CC BY 4.0 | 1 | 0 |
| [Labbaf et al. 2024](https://doi.org/10.5281/zenodo.10458511) | days | college students, Oura ring, 2020 | CC0 1.0 | 16 | 5 |
| [Garcia Ceja et al. 2026](https://doi.org/10.5281/zenodo.18706837) | days | university students, Fitbit | CC BY 4.0 | 21 | 11 |
| [DIME pilot study](https://doi.org/10.5281/zenodo.8268744) | days | Fitbit, sleep | CC BY 4.0 | 11 | 5 |
| [BUT CGM](https://physionet.org/content/but-cgm/) | glucose | Brno University of Technology, CGM and meals | CC BY 4.0 | 41 | 17 |
| [BIG IDEAs glycemic variability](https://physionet.org/content/big-ideas-glycemic-wearable/) | glucose | Dexcom G6 and food log | ODC-By 1.0 | 14 | 2 |
| [Hall et al. 2018](https://doi.org/10.1371/journal.pbio.2005143) | glucose | Dexcom G4, PLoS Biology, supplementary data | CC BY 4.0 | 42 | 15 |
| [Ng et al. 2022](https://doi.org/10.1371/journal.pdig.0000072) | glucose | Freestyle Libre, PLOS Digital Health, supplementary data | CC BY 4.0 | 87 | 53 |
| [DIME pilot study](https://doi.org/10.5281/zenodo.8268744) | glucose | Freestyle Libre | CC BY 4.0 | 15 | 4 |
| [Colas et al. 2019](https://doi.org/10.1371/journal.pone.0225817) | glucose | Medtronic iPro, PLoS ONE, supplementary data | CC BY 4.0 | 167 | 41 |
| [Sugimoto 2025](https://doi.org/10.5281/zenodo.17678505) | glucose | Medtronic iPro | CC BY 4.0 | 46 | 18 |

## Limits

- Most people here are healthy adults with a Fitbit, many of them students. Another device, age or health condition can do worse. `GET /v1/users/{id}/twin/accuracy` measures it for one person.
- Heart rate variability, breathing rate and skin temperature come from few people.
- The glucose model saw nobody who takes insulin, and few people who logged their food.
- The figures are for wellness. Nothing here was tested for diagnosis or treatment.
