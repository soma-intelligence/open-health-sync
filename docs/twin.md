# Digital twin

The digital twin forecasts a person's own figures from their own history: resting heart rate, sleep,
active minutes and more for the next 14 days, and glucose for the next two hours. Each forecast is a
median with the intervals that hold the value in 50% and in 90% of cases.

Two small neural models make the forecasts. Each averages ten networks trained offline on open datasets. They are
part of the `ohs` binary, and they run on your server: no health data leaves it, nothing is
downloaded, and no graphics card is needed (a forecast takes less than a tenth of a second).

It is off by default. Turn it on with `OHS_TWIN=true` on the process that runs the `api` role.

It is a wellness feature. A forecast is an estimate, not a measurement: it is no diagnosis, no
advice, and never a reason to change a treatment.

## Routes

All three take a tenant key (`data:read`) or the user's own token with scope `read`, and an optional
`tz` (an IANA name; default the user's time zone, else UTC). With the twin off they answer 404.

| Route | Answer |
|---|---|
| `GET /v1/users/{id}/twin/daily` | The daily figures for today and the 13 days after it |
| `GET /v1/users/{id}/twin/glucose` | Glucose every five minutes for the two hours after the last CGM reading |
| `GET /v1/users/{id}/twin/accuracy` | How far past forecasts were from what this person's devices then recorded |

```sh
curl -s $OHS/v1/users/$USER_ID/twin/daily -H "Authorization: Bearer $KEY"
```

```json
{
  "model": "2",
  "tz": "Europe/Paris",
  "last_day": "2026-03-01",
  "metrics": [
    {
      "metric": "resting_heart_rate",
      "unit": "bpm",
      "days_seen": 54,
      "days": [
        {"date": "2026-03-02", "median": 58.1, "low_50": 57.2, "high_50": 59.1, "low_90": 55.6, "high_90": 61.3}
      ]
    }
  ],
  "left_out": [{"metric": "deep_minutes", "reason": "not_enough_data"}]
}
```

`left_out` names every figure without a forecast and the reason:

| Reason | Meaning |
|---|---|
| `not_enough_data` | Fewer than 7 of the last 56 days hold the figure. For glucose, fewer than half of the last six hours were read (a sensor that reads every 15 minutes is enough) |
| `not_accurate_enough` | The model missed a gate on the people it was tested on, so nobody gets this forecast |
| `stale` | The last glucose reading is two hours old or more |
| `insulin` | The person has insulin records, or a prescription for insulin |
| `too_late` | The planned meal comes after the end of the forecast |

The MCP server has the same answers in two tools, `get_twin_forecast` and `get_twin_accuracy`
([mcp.md](mcp.md)).

## A meal to come

`GET /v1/users/{id}/twin/glucose?meal_carbs=60&meal_in=15` answers with the forecast twice: `steps` as
always, and `meal.steps` with 60 g of carbohydrates eaten 15 minutes from now (`meal_carbs` 1 to 150,
`meal_in` 0 to 120 minutes, default now). Without `meal_carbs`, `meal` is null.

The difference between the two is how the glucose of the people in the training data moved after a
meal of that size, whatever was in it: about 13 mg/dL at its highest, 40 minutes after 50 g. It grows
with the square root of the grams, to about 23 mg/dL after 150 g. It is not this person's own response,
which can be twice as large or hardly there; the interval widens for that reason. Do not use it to
choose a dose, or to tell somebody that a meal is safe.

## What it reads

The daily model reads up to a year of days that ended yesterday, from the merged view, so each
figure comes from the best ranked source ([source priorities](api.md)). Where a figure can be read
in two ways (a resting heart rate in the daily summary, or as samples), the one with the most days
is taken for the whole history, never a mix of the two. A night belongs to the day it ends on. A day's mean
heart rate is the mean of its hours, and needs 14 of them.

The glucose model reads up to 14 days of `blood_glucose` and the meals logged in that time. On a day
with a food log, no entry means no food; on a day without one, nothing is assumed.

## Privacy

- A forecast is computed when it is asked for and is never stored. It is not a sample, it is in no
  export, webhook or FHIR answer, and it never becomes an input.
- It reads what the server holds at that moment. Data that is deleted, or purged because consent
  was revoked, is gone from the next forecast.
- The models hold weights and population means only. They learn nothing from your users.
- No value is logged. Reading a forecast is a `data.read` event in the [audit log](audit-log.md).

## Who should not get a glucose forecast

Nobody in the training data takes insulin, so a person with an `insulin_delivery` record, or a
prescription for insulin in the [health records](connectors/smart-fhir.md) of an EHR, gets no glucose
forecast. The server cannot know of insulin nobody recorded: do not show this forecast to
people who take insulin, and never use it to choose a dose or to warn of a low.

## How accurate it is

[The report](twin/report.md) has every figure, by distance and by group of people, failures
included. In every dataset, people were set aside before the work began (309 for the daily figures, 150 for
glucose) and opened once, at the end. A figure is served only when, on those people, it beats the best simple guess (the last
value, the mean of the last 7 days, the same weekday) with statistical certainty and in every dataset
with ten people or more, and its 90% interval holds 88% to 92% of the values, 85% to 95% in each of
those datasets.

For model 2:

| Forecast | Better than the best simple guess by | Served |
|---|---|---|
| Glucose, two hours, on sensors read live | 23% | yes |
| Daily mean heart rate | 10% | yes |
| Active minutes, breathing rate | 9% | yes |
| Total sleep, deep sleep and awake time | 8% | yes |
| Resting heart rate, skin temperature | 7% | yes |
| REM sleep | 6% | yes |
| Steps, sleep midpoint | 9% | no: no better than a simple guess in one group of people |
| HRV | 4% | no: not certain |

The aim was 15%, and only glucose reaches it. Daily figures vary for reasons no history holds, so a
daily forecast is a small step up from a good guess: its interval, which says how far a normal day can
be from it, is often the more useful half. For resting heart rate tomorrow, the last value is as good.
Breathing rate and skin temperature were tested on 21 and 28 people only.

An average over strangers is not a promise for one person. `twin/accuracy` replays the forecasts
this person would have had, on each of the last 60 days (every two hours of the last 7 days for glucose),
from only what was recorded before each. That is some 140 forecasts, so the answer takes a few seconds:

```json
{"metric": "resting_heart_rate", "unit": "bpm", "ahead": "P1D", "forecasts": 58, "mean_error": 1.21, "last_value_error": 1.48, "within_90": 0.91}
```

A forecast is worth showing where `mean_error` is smaller than `last_value_error`, the error of
repeating the last known value.

## How it works

Both models are the same small transformer, over days for one and over five minute steps for the
other. A token of the history holds that step's values and which of them exist, so gaps need no
filling. The values are in the person's own units: distance from their level, in multiples of their
usual spread. The glucose model also reads what this person's glucose did around the same time on the
days before, up to two weeks back.

The network does not start from nothing. Its starting point is a linear regression on the same
history with the spread of its errors, already a good forecast. The network learns three
corrections for each step ahead: a shift, and how much wider or narrower each half of the
distribution should be. Ten networks, each trained without a fifth of the people, are averaged, and
the people each one did not see calibrate the width of the intervals.

The meal of the glucose forecast is the exception. Too few people logged their food for the network
to learn from it, so the rise after a meal is fitted on the errors the networks made around meals,
on people they were not trained on: a curve over the two hours after it, which grows with the square
root of the carbohydrates.

There is no mechanism of the body in it: it knows what usually follows what. So the daily forecast
has no "what if": in this data, days with more steps differ from other days in many ways, and the
difference in the forecast is not what more steps would cause.

`ml/twin` holds the training code, and how to run it again ([README](../ml/twin/README.md)).
