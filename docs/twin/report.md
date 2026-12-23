# Accuracy of the digital twin, model 3

How the models of the [digital twin](../twin.md) did on people they never saw. In every dataset, people chosen by a hash of their id were set aside before the work began (17.4% of them for the daily figures, 17.6% for glucose), and opened once, after every choice was made. This page is written by `ml/twin/report.py` from that evaluation, failures included.

The people who tested an earlier model are in training now: their results were known, so they could not test again. No dataset was added since model 2: all 205 locked people of the daily figures and all 99 of glucose helped to choose the settings of the models before this one. The networks of this model never trained on them, and nothing new in it was chosen on them.

## Gates

A figure is served only when, on the locked people and over the whole horizon:

- its forecast beats the best simple guess, with the whole 95% interval above zero, and is better than it in every dataset with 10 test people or more;
- its 90% interval holds 88% to 92% of the values, and 85% to 95% in every dataset with 10 test people or more;
- for a figure of the night, both hold as well when last night is not on record yet.

Groups with fewer people are printed below and not judged: a sound forecast fails there by chance.

The goal set before the work was a gain of 15% over the best simple guess. 1 of 11 figures reach it: `blood_glucose`.

## Daily figures

971 people to train and calibrate, 205 locked people to test, 26,541 forecasts.

Error is the mean absolute error of the median. The gain is the drop in CRPS, a score of the whole distribution, with the 95% interval of a bootstrap over people: against the best simple guess (last value, mean of the last 7 days or same weekday, whichever is best) and against a linear regression on the same history, which is itself a good model.

Every forecast is made in the morning. Day 1 is the first day not known then: today for the figures of the day (steps, activity, mean heart rate), and tomorrow for those of the night, last night being on record.

| Figure | Served | People | Error, 1 day | Simple guess, 1 day | Error, 8 to 14 days | Simple guess | Gain over the simple guess | Gain over the linear model | In the 90% interval |
|---|---|---|---|---|---|---|---|---|---|
| `resting_heart_rate` (bpm) | **no** | 72 | 1.21 | 1.22 | 2.32 | 2.53 | +9.8% (+6.9 to +12.7) | +0.1% (-1.3 to +1.4) | 92.2% |
| `hrv_rmssd` (ms) | **no** | 21 | 12.4 | 13.1 | 12.4 | 13.1 | +6.5% (+5.2 to +7.6) | +0.7% (-0.3 to +1.9) | 86.2% |
| `heart_rate_mean` (bpm) | yes | 178 | 3.24 | 3.66 | 3.80 | 4.19 | +10.1% (+9.0 to +11.1) | +2.1% (+1.5 to +2.8) | 91.3% |
| `respiratory_rate` | no | 10 | | | | | | | |
| `skin_temperature_deviation` | no | 11 | | | | | | | |
| `sleep_minutes` (min) | yes | 190 | 71.0 | 77.0 | 70.5 | 77.7 | +8.4% (+7.4 to +9.5) | +0.9% (+0.4 to +1.5) | 90.1% |
| `awake_minutes` (min) | yes | 191 | 14.0 | 14.8 | 14.4 | 15.7 | +7.2% (+5.5 to +8.8) | +0.4% (+0.2 to +0.6) | 89.4% |
| `deep_minutes` (min) | **no** | 43 | 21.6 | 22.8 | 22.2 | 24.1 | +7.6% (+5.6 to +10.1) | +0.9% (+0.3 to +1.6) | 87.7% |
| `rem_minutes` (min) | yes | 32 | 25.6 | 27.4 | 26.4 | 27.9 | +6.0% (+3.5 to +7.9) | +0.3% (-1.1 to +1.5) | 91.5% |
| `sleep_midpoint` (h) | yes | 170 | 0.91 | 0.99 | 1.00 | 1.09 | +10.9% (+9.3 to +12.6) | +3.1% (+2.3 to +4.1) | 90.2% |
| `step_count` (count) | yes | 201 | 2,959 | 3,190 | 3,336 | 3,644 | +8.5% (+7.2 to +9.6) | +1.9% (+1.4 to +2.4) | 90.0% |
| `active_minutes` (min) | yes | 162 | 26.8 | 28.5 | 29.2 | 31.8 | +9.1% (+7.9 to +10.2) | +2.0% (+1.4 to +2.7) | 90.7% |

### Not served

- `resting_heart_rate`: coverage 0.922 outside (0.88, 0.92); coverage 0.923 outside (0.88, 0.92) from the evening before.
- `hrv_rmssd`: coverage 0.862 outside (0.88, 0.92); coverage 0.863 outside (0.88, 0.92) from the evening before.
- `respiratory_rate`: only 10 test people.
- `skin_temperature_deviation`: only 11 test people.
- `deep_minutes`: coverage 0.877 outside (0.88, 0.92); coverage 0.877 outside (0.88, 0.92) from the evening before.

### By distance

| Figure | Days ahead | Error | Best simple guess | Its error | Gain over it | Gain over the linear model | In the 90% interval |
|---|---|---|---|---|---|---|---|
| `resting_heart_rate` | 1 | 1.21 | last value | 1.22 | +3.1% (-0.4 to +6.5) | -1.9% (-3.5 to -0.4) | 85.9% |
| `resting_heart_rate` | 2 to 3 | 1.63 | last value | 1.69 | +6.8% (+4.1 to +9.5) | -0.2% (-1.4 to +0.8) | 90.4% |
| `resting_heart_rate` | 4 to 7 | 2.07 | 7 day mean | 2.21 | +7.4% (+4.0 to +10.6) | -0.1% (-1.3 to +1.0) | 91.9% |
| `resting_heart_rate` | 8 to 14 | 2.32 | 7 day mean | 2.53 | +7.9% (+4.3 to +11.3) | +0.4% (-1.5 to +2.0) | 93.8% |
| `resting_heart_rate` | 1 to 14 | 2.07 | 7 day mean | 2.29 | +9.8% (+6.9 to +12.7) | +0.1% (-1.3 to +1.4) | 92.2% |
| `hrv_rmssd` | 1 | 12.4 | 7 day mean | 13.1 | +6.8% (+3.3 to +10.2) | +0.7% (-0.2 to +1.8) | 84.9% |
| `hrv_rmssd` | 2 to 3 | 11.1 | 7 day mean | 12.4 | +11.4% (+7.5 to +15.0) | +0.1% (-0.8 to +0.9) | 87.2% |
| `hrv_rmssd` | 4 to 7 | 12.6 | same weekday | 13.2 | +5.3% (+2.7 to +7.4) | +0.7% (-0.5 to +1.8) | 84.4% |
| `hrv_rmssd` | 8 to 14 | 12.4 | same weekday | 13.1 | +5.1% (+3.6 to +6.7) | +0.9% (-0.2 to +2.3) | 87.2% |
| `hrv_rmssd` | 1 to 14 | 12.3 | same weekday | 13.1 | +6.5% (+5.2 to +7.6) | +0.7% (-0.3 to +1.9) | 86.2% |
| `heart_rate_mean` | 1 | 3.24 | 7 day mean | 3.66 | +11.2% (+9.5 to +12.8) | +3.1% (+2.2 to +4.1) | 90.8% |
| `heart_rate_mean` | 2 to 3 | 3.48 | 7 day mean | 3.80 | +8.6% (+7.4 to +9.8) | +2.6% (+1.9 to +3.3) | 91.1% |
| `heart_rate_mean` | 4 to 7 | 3.68 | same weekday | 4.06 | +9.2% (+8.0 to +10.4) | +2.0% (+1.3 to +2.8) | 91.0% |
| `heart_rate_mean` | 8 to 14 | 3.80 | same weekday | 4.19 | +9.4% (+8.1 to +10.7) | +2.0% (+1.2 to +2.7) | 91.6% |
| `heart_rate_mean` | 1 to 14 | 3.68 | 7 day mean | 4.08 | +10.1% (+9.0 to +11.1) | +2.1% (+1.5 to +2.8) | 91.3% |
| `sleep_minutes` | 1 | 71.0 | 7 day mean | 77.0 | +7.5% (+6.3 to +8.8) | +0.8% (+0.1 to +1.5) | 88.9% |
| `sleep_minutes` | 2 to 3 | 69.8 | 7 day mean | 75.3 | +7.1% (+5.9 to +8.2) | +1.0% (+0.3 to +1.5) | 90.2% |
| `sleep_minutes` | 4 to 7 | 71.1 | 7 day mean | 77.9 | +8.5% (+7.2 to +9.7) | +0.8% (+0.2 to +1.3) | 90.3% |
| `sleep_minutes` | 8 to 14 | 70.5 | 7 day mean | 77.7 | +9.1% (+7.9 to +10.3) | +1.1% (+0.5 to +1.8) | 90.3% |
| `sleep_minutes` | 1 to 14 | 70.6 | 7 day mean | 77.3 | +8.4% (+7.4 to +9.5) | +0.9% (+0.4 to +1.5) | 90.1% |
| `awake_minutes` | 1 | 14.0 | 7 day mean | 14.8 | +5.2% (+3.6 to +6.7) | +0.2% (-0.1 to +0.6) | 89.0% |
| `awake_minutes` | 2 to 3 | 14.0 | 7 day mean | 14.9 | +6.0% (+4.8 to +7.1) | +0.6% (+0.3 to +0.9) | 89.6% |
| `awake_minutes` | 4 to 7 | 14.3 | 7 day mean | 15.3 | +6.6% (+5.1 to +8.1) | +0.3% (+0.1 to +0.5) | 89.7% |
| `awake_minutes` | 8 to 14 | 14.4 | 7 day mean | 15.7 | +8.0% (+5.9 to +10.4) | +0.4% (+0.1 to +0.7) | 89.1% |
| `awake_minutes` | 1 to 14 | 14.2 | 7 day mean | 15.4 | +7.2% (+5.5 to +8.8) | +0.4% (+0.2 to +0.6) | 89.4% |
| `deep_minutes` | 1 | 21.6 | 7 day mean | 22.8 | +5.4% (+1.1 to +9.1) | +0.5% (-1.2 to +2.0) | 87.7% |
| `deep_minutes` | 2 to 3 | 22.0 | 7 day mean | 24.2 | +8.8% (+6.1 to +11.6) | +1.5% (+0.4 to +2.9) | 89.6% |
| `deep_minutes` | 4 to 7 | 21.5 | 7 day mean | 23.2 | +7.3% (+4.6 to +10.0) | +0.7% (-0.0 to +1.5) | 88.6% |
| `deep_minutes` | 8 to 14 | 22.2 | 7 day mean | 24.1 | +7.7% (+4.8 to +11.3) | +1.1% (+0.2 to +2.2) | 86.5% |
| `deep_minutes` | 1 to 14 | 21.9 | 7 day mean | 23.7 | +7.6% (+5.6 to +10.1) | +0.9% (+0.3 to +1.6) | 87.7% |
| `rem_minutes` | 1 | 25.6 | 7 day mean | 27.4 | +6.1% (+2.3 to +9.5) | +1.0% (-1.5 to +3.6) | 90.5% |
| `rem_minutes` | 2 to 3 | 26.0 | 7 day mean | 27.2 | +6.7% (+4.3 to +8.8) | +0.7% (-0.8 to +2.2) | 90.8% |
| `rem_minutes` | 4 to 7 | 26.2 | 7 day mean | 27.5 | +5.2% (+2.5 to +8.0) | +0.2% (-1.3 to +1.6) | 91.7% |
| `rem_minutes` | 8 to 14 | 26.4 | 7 day mean | 27.9 | +6.3% (+3.0 to +9.1) | +0.0% (-2.0 to +1.8) | 91.6% |
| `rem_minutes` | 1 to 14 | 26.1 | 7 day mean | 27.5 | +6.0% (+3.5 to +7.9) | +0.3% (-1.1 to +1.5) | 91.5% |
| `sleep_midpoint` | 1 | 0.91 | 7 day mean | 0.99 | +8.4% (+5.9 to +10.6) | +2.1% (+1.1 to +3.0) | 91.1% |
| `sleep_midpoint` | 2 to 3 | 0.96 | 7 day mean | 1.07 | +10.6% (+8.6 to +12.4) | +4.2% (+3.1 to +5.8) | 89.3% |
| `sleep_midpoint` | 4 to 7 | 0.98 | same weekday | 1.07 | +10.1% (+8.6 to +11.8) | +3.0% (+2.2 to +3.8) | 90.0% |
| `sleep_midpoint` | 8 to 14 | 1.00 | same weekday | 1.09 | +10.5% (+8.7 to +12.4) | +3.2% (+2.3 to +4.3) | 90.3% |
| `sleep_midpoint` | 1 to 14 | 0.98 | same weekday | 1.08 | +10.9% (+9.3 to +12.6) | +3.1% (+2.3 to +4.1) | 90.2% |
| `step_count` | 1 | 2,959 | 7 day mean | 3,190 | +7.8% (+6.4 to +9.1) | +2.4% (+1.8 to +2.9) | 90.4% |
| `step_count` | 2 to 3 | 3,119 | 7 day mean | 3,342 | +7.1% (+6.0 to +8.3) | +1.8% (+1.3 to +2.3) | 90.0% |
| `step_count` | 4 to 7 | 3,202 | same weekday | 3,478 | +8.8% (+7.7 to +9.8) | +1.8% (+1.3 to +2.4) | 90.1% |
| `step_count` | 8 to 14 | 3,336 | 7 day mean | 3,644 | +8.8% (+7.2 to +10.1) | +2.0% (+1.4 to +2.5) | 89.9% |
| `step_count` | 1 to 14 | 3,240 | 7 day mean | 3,525 | +8.5% (+7.2 to +9.6) | +1.9% (+1.4 to +2.4) | 90.0% |
| `active_minutes` | 1 | 26.8 | 7 day mean | 28.5 | +6.8% (+5.6 to +7.8) | +1.6% (+0.8 to +2.3) | 90.5% |
| `active_minutes` | 2 to 3 | 27.6 | 7 day mean | 29.3 | +7.1% (+5.6 to +8.5) | +2.0% (+1.3 to +2.6) | 91.0% |
| `active_minutes` | 4 to 7 | 28.6 | same weekday | 31.3 | +9.2% (+8.1 to +10.4) | +1.9% (+1.3 to +2.5) | 90.6% |
| `active_minutes` | 8 to 14 | 29.2 | 7 day mean | 31.8 | +9.9% (+8.5 to +11.1) | +2.2% (+1.4 to +2.9) | 90.8% |
| `active_minutes` | 1 to 14 | 28.6 | 7 day mean | 31.0 | +9.1% (+7.9 to +10.2) | +2.0% (+1.4 to +2.7) | 90.7% |

### Interval by group of people

The share of values inside the 90% interval in each dataset with 5 test people or more, 1 to 14 days ahead.

| Figure | Share (people) |
|---|---|
| `resting_heart_rate` | Labbaf et al. 2024 86.2% (7), Novartis and Evidation fatigue study 93.6% (37), LifeSnaps 94.4% (6), PULSE 91.1% (22) |
| `hrv_rmssd` | Labbaf et al. 2024 87.6% (7), Garcia Ceja et al. 2026 85.2% (11) |
| `heart_rate_mean` | BarKA-MS 90.1% (6), Novartis and Evidation fatigue study 93.8% (37), LifeSnaps 86.3% (6), NetHealth 90.9% (106), PULSE 90.9% (22) |
| `sleep_minutes` | Labbaf et al. 2024 91.8% (7), BarKA-MS 86.9% (6), Novartis and Evidation fatigue study 89.8% (39), LifeSnaps 87.8% (5), NetHealth 90.4% (105), PULSE 91.3% (21) |
| `awake_minutes` | Labbaf et al. 2024 88.9% (7), BarKA-MS 83.8% (6), Novartis and Evidation fatigue study 88.6% (39), LifeSnaps 93.1% (5), NetHealth 89.5% (106), PULSE 90.8% (21) |
| `deep_minutes` | Labbaf et al. 2024 83.8% (7), PULSE 86.8% (21), Garcia Ceja et al. 2026 91.1% (11) |
| `rem_minutes` | Labbaf et al. 2024 91.1% (7), PULSE 90.8% (21) |
| `sleep_midpoint` | Labbaf et al. 2024 90.0% (7), Novartis and Evidation fatigue study 91.2% (39), NetHealth 90.0% (106), Garcia Ceja et al. 2026 86.3% (11) |
| `step_count` | Labbaf et al. 2024 89.6% (7), BarKA-MS 95.5% (6), Novartis and Evidation fatigue study 90.5% (39), LifeSnaps 84.0% (6), NetHealth 90.6% (106), PULSE 89.6% (22), Garcia Ceja et al. 2026 86.7% (11) |
| `active_minutes` | Labbaf et al. 2024 88.8% (7), Novartis and Evidation fatigue study 94.3% (39), LifeSnaps 84.3% (6), NetHealth 89.7% (106) |

### A night that is not on record yet

Until last night is synced, the figures of the night are forecast from the evening before, with yesterday's activity known. Day 1 is then the night that just ended. The gates ask the same of these forecasts, over 1 to 14 days.

| Figure | Error, 1 day | Gain over the simple guess, 1 day | In the 90% interval |
|---|---|---|---|
| `resting_heart_rate` | 1.20 | +4.0% (+0.5 to +7.5) | 86.1% |
| `hrv_rmssd` | 12.4 | +6.8% (+3.2 to +10.3) | 85.5% |
| `sleep_minutes` | 71.2 | +7.3% (+6.0 to +8.5) | 89.0% |
| `awake_minutes` | 14.0 | +5.2% (+3.5 to +6.6) | 88.6% |
| `deep_minutes` | 21.6 | +5.6% (+1.3 to +9.5) | 87.8% |
| `rem_minutes` | 25.6 | +6.3% (+2.5 to +9.6) | 90.4% |
| `sleep_midpoint` | 0.91 | +8.5% (+6.0 to +10.6) | 90.7% |

### Telling the model what is planned

How much better the forecast of the other figures gets when the steps, sleep and activity of the coming days are told in advance. This is what goes together in the data, not what a change would cause.

| Figure | Gain, 1 to 14 days |
|---|---|
| `resting_heart_rate` | +0.4% (+0.1 to +0.8) |
| `hrv_rmssd` | +0.2% (-0.4 to +0.8) |
| `heart_rate_mean` | +12.1% (+10.6 to +13.7) |
| `awake_minutes` | +5.2% (+4.2 to +6.2) |
| `deep_minutes` | +4.7% (+3.4 to +6.1) |
| `rem_minutes` | +10.5% (+7.4 to +13.9) |

## The day in progress

Steps and mean heart rate of today, from the hours so far. The forecast of the morning is the daily model's; the other guess adds what the person's days usually hold after this hour to what today holds already. Four datasets tell the hours, so few people test it, and the gate on the 90% interval is wider: 85% to 95%. The forecast has to beat both guesses over all hours.

- `step_count`: served.
- `heart_rate_mean`: **not served** (only 13 test people).

| Figure | At | People | Error | Error of the morning's forecast | Error of so far, then as usual | Gain over the first | Gain over the second | In the 90% interval |
|---|---|---|---|---|---|---|---|---|
| `step_count` | 6:00 | 27 | 2,814 | 2,867 | 3,002 | +2.6% (+0.5 to +4.7) | +7.5% (+3.7 to +11.9) | 87.1% |
| `step_count` | 9:00 | 27 | 2,638 | 2,867 | 2,790 | +9.0% (+5.5 to +12.3) | +6.8% (+3.3 to +10.7) | 88.3% |
| `step_count` | 12:00 | 27 | 2,317 | 2,867 | 2,498 | +20.5% (+15.4 to +24.6) | +8.5% (+5.2 to +11.8) | 88.1% |
| `step_count` | 15:00 | 27 | 1,831 | 2,867 | 1,969 | +36.7% (+28.7 to +42.3) | +8.2% (+4.3 to +13.1) | 88.7% |
| `step_count` | 18:00 | 27 | 1,196 | 2,867 | 1,293 | +58.7% (+50.2 to +65.1) | +9.9% (+6.2 to +14.9) | 91.3% |
| `step_count` | 21:00 | 27 | 455.1 | 2,867 | 530.8 | +83.7% (+80.5 to +87.1) | +14.3% (+11.0 to +17.1) | 93.1% |
| `step_count` | all hours | 27 | 1,960 | 2,867 | 2,100 | +32.1% (+29.1 to +34.4) | +7.9% (+4.6 to +11.8) | 89.3% |
| `heart_rate_mean` | 6:00 | 13 | 2.56 | 3.24 | 2.65 | +21.9% (+10.6 to +34.6) | +6.1% (-2.2 to +12.9) | 91.6% |
| `heart_rate_mean` | 9:00 | 12 | 2.39 | 2.94 | 2.60 | +20.3% (+13.9 to +26.8) | +7.5% (+1.7 to +13.5) | 90.1% |
| `heart_rate_mean` | 12:00 | 13 | 1.98 | 3.19 | 2.26 | +38.8% (+30.4 to +47.1) | +11.9% (+7.1 to +17.1) | 91.2% |
| `heart_rate_mean` | 15:00 | 13 | 1.77 | 2.93 | 1.88 | +41.1% (+30.8 to +49.2) | +5.8% (-2.3 to +12.6) | 88.4% |
| `heart_rate_mean` | 18:00 | 13 | 1.21 | 2.99 | 1.36 | +58.8% (+48.4 to +67.4) | +9.0% (+1.7 to +17.1) | 91.9% |
| `heart_rate_mean` | 21:00 | 13 | 0.60 | 2.99 | 0.71 | +79.9% (+75.6 to +83.6) | +16.5% (+13.1 to +20.5) | 94.2% |
| `heart_rate_mean` | all hours | 13 | 1.83 | 2.98 | 2.03 | +39.6% (+35.9 to +44.6) | +9.3% (+4.6 to +14.1) | 91.7% |

## Glucose

463 people to train and calibrate, 99 locked people to test. Nobody takes insulin.

Served: yes.

RMSE in mg/dL, the mean over people first. MARD is the mean error as a share of the reading.

Colas et al. 2019 and Sugimoto 2025 used a sensor that is calibrated after the fact, which smooths its curve and makes it easier to forecast. A server reads live sensors, so the rows without those people are the ones to expect.

| Forecasts made | Ahead | People | RMSE | Last value | Linear model | MARD | Gain over the simple guess | Gain over the linear model | In the 90% interval |
|---|---|---|---|---|---|---|---|---|---|
| every reading | 15 min | 99 | 6.0 | 8.4 | 6.2 | 3.8% | +33.9% (+31.2 to +37.0) | +6.7% (+5.6 to +7.8) | 93.7% |
| every reading | 30 min | 99 | 10.9 | 13.8 | 11.2 | 7.3% | +23.9% (+22.5 to +25.4) | +5.6% (+4.8 to +6.4) | 91.6% |
| every reading | 60 min | 99 | 15.3 | 18.9 | 15.9 | 10.3% | +21.3% (+19.8 to +22.6) | +5.8% (+4.6 to +6.9) | 89.9% |
| every reading | 90 min | 99 | 16.6 | 21.5 | 17.3 | 11.3% | +18.0% (+15.8 to +20.4) | +6.0% (+4.8 to +7.3) | 90.1% |
| every reading | 120 min | 99 | 17.3 | 23.3 | 17.9 | 12.0% | +14.5% (+12.5 to +16.7) | +5.9% (+4.6 to +7.2) | 89.6% |
| every reading | 0 to 120 min | 99 | 14.4 | 18.5 | 15.0 | 9.3% | +24.6% (+23.1 to +25.9) | +5.6% (+4.5 to +6.7) | 91.2% |
| live sensors | 15 min | 51 | 7.6 | 9.6 | 7.7 | 5.2% | +25.0% (+22.4 to +27.9) | +3.6% (+2.8 to +4.4) | 90.1% |
| live sensors | 30 min | 51 | 12.5 | 15.0 | 12.6 | 8.9% | +19.5% (+18.3 to +20.7) | +3.6% (+2.9 to +4.3) | 89.5% |
| live sensors | 60 min | 51 | 15.4 | 19.0 | 15.7 | 11.0% | +21.3% (+19.0 to +23.7) | +3.6% (+2.6 to +4.6) | 89.5% |
| live sensors | 90 min | 51 | 16.2 | 20.8 | 16.6 | 11.7% | +17.6% (+15.4 to +19.7) | +4.0% (+2.8 to +5.2) | 90.0% |
| live sensors | 120 min | 51 | 16.7 | 22.3 | 17.1 | 12.1% | +15.0% (+12.9 to +17.1) | +4.1% (+2.9 to +5.3) | 89.5% |
| live sensors | 0 to 120 min | 51 | 14.8 | 18.7 | 15.1 | 10.3% | +23.2% (+21.6 to +24.8) | +3.5% (+2.4 to +4.6) | 90.1% |
| 15 minute sensor | 15 min | 99 | 6.4 | 8.4 | 6.6 | 4.1% | +29.0% (+26.6 to +31.7) | +5.9% (+5.0 to +6.8) | 92.9% |
| 15 minute sensor | 30 min | 99 | 11.4 | 13.8 | 11.7 | 7.6% | +20.4% (+19.1 to +21.6) | +5.4% (+4.6 to +6.2) | 91.1% |
| 15 minute sensor | 60 min | 99 | 15.5 | 18.9 | 16.0 | 10.4% | +20.7% (+19.3 to +22.0) | +5.7% (+4.5 to +6.8) | 90.0% |
| 15 minute sensor | 90 min | 99 | 16.8 | 21.6 | 17.4 | 11.4% | +17.8% (+15.7 to +20.1) | +5.9% (+4.6 to +7.2) | 90.1% |
| 15 minute sensor | 120 min | 99 | 17.4 | 23.4 | 18.0 | 12.1% | +14.4% (+12.3 to +16.6) | +5.8% (+4.5 to +7.1) | 89.6% |
| 15 minute sensor | 0 to 120 min | 99 | 14.7 | 18.6 | 15.2 | 9.5% | +23.5% (+22.0 to +24.8) | +5.5% (+4.4 to +6.6) | 90.9% |
| after a meal | 15 min | 11 | 16.4 | 18.5 | 16.6 | 10.5% | +13.7% (+7.0 to +19.0) | +7.0% (+4.2 to +9.4) | 85.2% |
| after a meal | 30 min | 11 | 22.4 | 27.9 | 23.3 | 14.3% | +22.8% (+17.0 to +28.3) | +8.5% (+5.5 to +11.5) | 85.7% |
| after a meal | 60 min | 11 | 22.3 | 29.0 | 23.4 | 14.5% | +16.5% (+12.1 to +21.2) | +6.2% (+2.8 to +9.1) | 89.6% |
| after a meal | 90 min | 11 | 20.8 | 26.3 | 21.5 | 13.0% | +15.6% (+11.0 to +20.7) | +2.9% (-0.9 to +6.9) | 91.1% |
| after a meal | 120 min | 11 | 19.6 | 25.6 | 20.6 | 12.7% | +11.1% (+3.7 to +18.2) | +1.9% (-2.9 to +6.3) | 92.2% |
| after a meal | 0 to 120 min | 11 | 20.6 | 26.1 | 21.4 | 12.8% | +20.9% (+17.4 to +24.5) | +5.1% (+2.4 to +7.7) | 89.7% |
| before a meal | 15 min | 11 | 12.8 | 14.3 | 13.1 | 8.0% | +14.3% (+11.4 to +17.9) | +6.1% (+4.2 to +7.5) | 88.2% |
| before a meal | 30 min | 11 | 20.5 | 23.3 | 21.3 | 12.3% | +17.3% (+13.5 to +21.0) | +7.3% (+5.0 to +9.3) | 85.3% |
| before a meal | 60 min | 11 | 25.8 | 29.8 | 27.3 | 15.1% | +11.9% (+7.5 to +17.5) | +6.8% (+3.0 to +10.3) | 82.0% |
| before a meal | 90 min | 11 | 22.2 | 26.7 | 23.7 | 13.3% | +14.1% (+9.9 to +19.1) | +6.7% (+3.7 to +9.6) | 87.8% |
| before a meal | 120 min | 11 | 20.6 | 25.2 | 22.0 | 12.3% | +13.5% (+9.7 to +17.5) | +5.2% (+1.4 to +8.4) | 89.9% |
| before a meal | 0 to 120 min | 11 | 21.6 | 25.2 | 22.8 | 12.5% | +17.7% (+14.4 to +20.8) | +6.6% (+3.7 to +9.2) | 87.1% |

### Interval by group of people

| Forecasts made | Share (people) |
|---|---|
| every reading | BUT CGM 91.5% (9), Colas et al. 2019 92.3% (31), DIME pilot study 90.6% (8), Hall et al. 2018 88.0% (7), Ng et al. 2022 90.0% (25), Sugimoto 2025 92.7% (17) |
| live sensors | BUT CGM 91.5% (9), DIME pilot study 90.6% (8), Hall et al. 2018 88.0% (7), Ng et al. 2022 90.0% (25) |
| 15 minute sensor | BUT CGM 90.2% (9), Colas et al. 2019 92.0% (31), DIME pilot study 89.3% (8), Hall et al. 2018 87.6% (7), Ng et al. 2022 89.9% (25), Sugimoto 2025 93.3% (17) |
| after a meal | BUT CGM 90.8% (9) |
| before a meal | BUT CGM 88.2% (9) |

### A planned meal

Served: **no** (telling the meal does not make the forecast better). Forecasts made in the half hour before a meal of 15 g of carbohydrates or more, without and with the meal (11 people).

| Ahead | RMSE without | RMSE with | Gain | In the 90% interval, without | With |
|---|---|---|---|---|---|
| 15 min | 12.8 | 12.6 | +0.4% (-1.2 to +1.5) | 88.2% | 88.0% |
| 30 min | 20.5 | 19.2 | +3.9% (-1.2 to +8.0) | 85.3% | 87.7% |
| 60 min | 25.8 | 23.3 | +7.0% (-2.1 to +15.4) | 82.0% | 88.4% |
| 90 min | 22.2 | 21.0 | +0.8% (-5.0 to +6.0) | 87.8% | 89.0% |
| 120 min | 20.6 | 20.0 | +0.1% (-5.2 to +4.5) | 89.9% | 90.6% |
| 0 to 120 min | 21.6 | 20.0 | +3.8% (-1.3 to +8.6) | 87.1% | 89.7% |

The model adds a rise of 14 mg/dL at its highest, 40 minutes after a meal of 50 g, and it grows with the square root of the carbohydrates.

## Data

The people of these open datasets made the models possible. Their data stays out of this repository, and out of the model files, which hold only weights and population means.

| Dataset | For | What | Licence | People to train | People to test |
|---|---|---|---|---|---|
| [NetHealth](https://doi.org/10.5281/zenodo.21904040) | days | University of Notre Dame students, Fitbit, 2015 to 2019 | CC BY 4.0 | 497 | 106 |
| [LifeSnaps](https://doi.org/10.5281/zenodo.6832242) | days | Fitbit Sense, four months of 2021 | CC BY 4.0 | 61 | 6 |
| [PULSE](https://doi.org/10.5281/zenodo.20780805) | days | Fitbit | CC BY 4.0 | 143 | 22 |
| [Novartis and Evidation fatigue study](https://doi.org/10.5281/zenodo.8018238) | days | Fitbit | CC BY 4.0 | 155 | 39 |
| [BarKA-MS](https://doi.org/10.5281/zenodo.17485784) | days | people with multiple sclerosis, Fitbit | CC BY 4.0 | 38 | 6 |
| [Crowd-sourced Fitbit datasets](https://doi.org/10.5281/zenodo.53894) | days | Fitbit, 2016 | CC BY 4.0 | 29 | 4 |
| [One person, 6.7 years](https://doi.org/10.5281/zenodo.24760005) | days | training only | CC BY 4.0 | 1 | 0 |
| [Labbaf et al. 2024](https://doi.org/10.5281/zenodo.10458511) | days | college students, Oura ring, 2020 | CC0 1.0 | 14 | 7 |
| [Garcia Ceja et al. 2026](https://doi.org/10.5281/zenodo.18706837) | days | university students, Fitbit | CC BY 4.0 | 21 | 11 |
| [DIME pilot study](https://doi.org/10.5281/zenodo.8268744) | days | Fitbit, sleep | CC BY 4.0 | 12 | 4 |
| [BUT CGM](https://physionet.org/content/but-cgm/) | glucose | Brno University of Technology, CGM and meals | CC BY 4.0 | 49 | 9 |
| [BIG IDEAs glycemic variability](https://physionet.org/content/big-ideas-glycemic-wearable/) | glucose | Dexcom G6 and food log | ODC-By 1.0 | 14 | 2 |
| [Hall et al. 2018](https://doi.org/10.1371/journal.pbio.2005143) | glucose | Dexcom G4, PLoS Biology, supplementary data | CC BY 4.0 | 50 | 7 |
| [Ng et al. 2022](https://doi.org/10.1371/journal.pdig.0000072) | glucose | Freestyle Libre, PLOS Digital Health, supplementary data | CC BY 4.0 | 115 | 25 |
| [DIME pilot study](https://doi.org/10.5281/zenodo.8268744) | glucose | Freestyle Libre | CC BY 4.0 | 11 | 8 |
| [Colas et al. 2019](https://doi.org/10.1371/journal.pone.0225817) | glucose | Medtronic iPro, PLoS ONE, supplementary data | CC BY 4.0 | 177 | 31 |
| [Sugimoto 2025](https://doi.org/10.5281/zenodo.17678505) | glucose | Medtronic iPro | CC BY 4.0 | 47 | 17 |

## Limits

- Most people here are healthy adults with a Fitbit, many of them students. Another device, age or health condition can do worse. `GET /v1/users/{id}/twin/accuracy` measures it for one person.
- Heart rate variability, breathing rate, skin temperature and the hours of a day come from few people.
- The glucose model saw nobody who takes insulin, and few people who logged their food.
- The figures are for wellness. Nothing here was tested for diagnosis or treatment.
