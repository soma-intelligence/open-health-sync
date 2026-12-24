# Digital twin

The digital twin forecasts a person's own figures from their own history: sleep, steps, active minutes
and mean heart rate for the next 14 days, today's steps as the day goes, and glucose for the next two
hours. Each forecast is a median with the intervals that hold the value in
50% and in 90% of cases.

Small neural models make the forecasts. Each averages ten networks trained offline on open datasets. They are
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
| `GET /v1/users/{id}/twin/daily` | 14 days of the daily figures, from the first one not known yet |
| `GET /v1/users/{id}/twin/glucose` | Glucose every five minutes for the two hours after the last CGM reading |
| `GET /v1/users/{id}/twin/accuracy` | How far past forecasts were from what this person's devices then recorded |

```sh
curl -s $OHS/v1/users/$USER_ID/twin/daily -H "Authorization: Bearer $KEY"
```

```json
{
  "model": "3",
  "tz": "Europe/Paris",
  "last_day": "2026-03-01",
  "metrics": [
    {
      "metric": "sleep_minutes",
      "unit": "min",
      "days_seen": 54,
      "so_far": null,
      "days": [
        {"date": "2026-03-03", "median": 431, "low_50": 398, "high_50": 463, "low_90": 312, "high_90": 541}
      ]
    },
    {
      "metric": "step_count",
      "unit": "count",
      "days_seen": 56,
      "so_far": {"value": 6120, "as_of": "2026-03-02T16:05:00Z"},
      "days": [
        {"date": "2026-03-02", "median": 8840, "low_50": 7990, "high_50": 9870, "low_90": 6950, "high_90": 12310}
      ]
    }
  ],
  "left_out": [
    {"metric": "resting_heart_rate", "reason": "not_accurate_enough"},
    {"metric": "rem_minutes", "reason": "not_enough_data"}
  ]
}
```

The first day is the first one not known yet. A figure of the night (sleep, its stages and its midpoint)
begins tomorrow once last night is on record; until then it begins today, and forecasts the night that
just ended. A figure of the day (steps, active minutes, mean
heart rate) begins today. The example was asked for on 2 March in the afternoon.

`so_far` is what today already holds, when the forecast of today starts from it: the steps up to the last
record. Ask again as the day goes, and the interval of today narrows. It needs
records by the hour on at least 5 of the last 28 days, and is null without them: a device that only sends
a total for the day gets the forecast of the morning all day.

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

**Model 3 does not serve it.** On the 11 people who tested it, telling the meal lowered the error by 3.8%,
which is not certain (-1.3% to +8.6%). `meal` is null, `left_out` holds `meal_scenario` with the reason
`not_accurate_enough`, and `steps` is the usual forecast. The route keeps its parameters for a model that passes.

In a model that serves it, the difference between the two is how the glucose of the people in the training data moved after a
meal of that size, whatever was in it: about 14 mg/dL at its highest, 40 minutes after 50 g. It grows
with the square root of the grams, to about 24 mg/dL after 150 g. It is not this person's own response,
which can be twice as large or hardly there; the interval widens for that reason. Do not use it to
choose a dose, or to tell somebody that a meal is safe.

## What it reads

The daily model reads up to a year of days that ended yesterday, and the night that just ended, from
the merged view, so each figure comes from the best ranked source ([source priorities](api.md)). It reads all
12 figures of [the report](twin/report.md), also those it does not serve. Where a figure can be read in
two ways (a resting heart rate in the daily summary, or as samples), the one with the most days is taken
for the whole history, never a mix of the two. A night belongs to the day it ends on. A day's mean
heart rate is the mean of its hours, and needs 14 of them.

The forecast of a day in progress also reads the hours of today and of the 28 days before. A day counts
when its hours of steps add up to its total within 10%. The last record says how much of today is
known: when nothing was synced since noon, it is a forecast made at noon.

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
included. In every dataset, people were set aside before the work began (205 for the daily figures, 99 for
glucose) and opened once, at the end. A figure is served only when, on those people, it beats the best simple guess (the last
value, the mean of the last 7 days, the same weekday) with statistical certainty and in every dataset
with ten people or more, and its 90% interval holds 88% to 92% of the values, 85% to 95% in each of
those datasets. At least 15 people have to test it.

For model 3:

| Forecast | Better than the best simple guess by | Served |
|---|---|---|
| Glucose, two hours, on sensors read live | 23% | yes |
| Sleep midpoint | 11% | yes |
| Daily mean heart rate | 10% | yes |
| Active minutes | 9% | yes |
| Steps, total sleep | 8% | yes |
| Awake time | 7% | yes |
| REM sleep | 6% | yes |
| Resting heart rate | 10% | no: its 90% interval held 92.2% of the values, a little too wide |
| Deep sleep | 8% | no: its 90% interval held 87.7%, a little too narrow |
| HRV | 7% | no: its 90% interval held 86.2% |
| Breathing rate, skin temperature | | no: only 10 and 11 people to test them |
| A planned meal | 4% | no: not certain |

Today's steps, asked again at noon, are off by 2,317 on average, at 18:00 by 1,196 and at 21:00 by 455,
against 2,867 for the forecast of the morning (27 people). The same for the mean heart rate of today is not
served: 13 people tested it.

Model 2, of version 0.5.0, served resting heart rate, deep sleep, breathing rate, skin temperature and the
planned meal, and not steps or sleep midpoint. Model 3 is no worse at them. On the people who tested it, it was
compared with networks trained as in model 2: its error on resting heart rate is 22% lower for tomorrow and
6% lower over 13 days, and no figure lost accuracy. But every model has to pass on people of its own, the
gates were set before those people were opened, and a gate missed by a little is missed. Fewer people
tested model 3 than model 2, so chance decides more.

The aim was 15%, and only glucose reaches it. Daily figures vary for reasons no history holds, so a
daily forecast is a small step up from a good guess: its interval, which says how far a normal day can
be from it, is often the more useful half.

An average over strangers is not a promise for one person. `twin/accuracy` replays the forecasts
this person would have had, on the morning of each of the last 60 days (every two hours of the last 7 days for glucose),
from only what was recorded before each. That is some 140 forecasts, so the answer takes a few seconds:

```json
{"metric": "sleep_minutes", "unit": "min", "ahead": "P1D", "forecasts": 58, "mean_error": 41.2, "last_value_error": 55.8, "within_90": 0.91}
```

A forecast is worth showing where `mean_error` is smaller than `last_value_error`, the error of
repeating the last known value.

## How it works

Both models are the same small transformer, over days for one and over five minute steps for the
other. A token of the history holds that step's values and which of them exist, so gaps need no
filling. The values are in the person's own units: distance from their level, in multiples of their
usual spread. A day of the daily model is an activity and the night after it, so a forecast made in the
morning knows the night that just ended.

Each model also reads a few simple forecasts, and learns how far to trust them. Two of them are fitted
on this person alone, when the forecast is asked for. The daily model gets a level that follows the
last days, as fast or as slowly as would have been right for this person so far. The glucose model gets
a regression of the person's glucose on their own last two weeks, which starts from what is usual
in the training data and moves away from it as readings come in. It also reads what this person's glucose did around the
same time on the days before.

The network does not start from nothing. Its starting point is a linear regression on the same
history with the spread of its errors, already a good forecast. The network learns three
corrections for each step ahead: a shift, and how much wider or narrower each half of the
distribution should be. Ten networks, each trained without a fifth of the people, are averaged, and
the people each one did not see calibrate the width of the intervals.

A day in progress has a small network of its own, for steps and for the mean heart rate. It starts at
"so far, and then as usual" and learns the correction from the forecast of the morning, the last hours,
the time, and what the person's days usually hold by now and after it.

The meal of the glucose forecast is the exception. Too few people logged their food for the network
to learn from it, so the rise after a meal is fitted on the errors the networks made around meals,
on people they were not trained on: a curve over the two hours after it, which grows with the square
root of the carbohydrates.

There is no mechanism of the body in it: it knows what usually follows what. So the daily forecast
has no "what if": in this data, days with more steps differ from other days in many ways, and the
difference in the forecast is not what more steps would cause.

`ml/twin` holds the training code, and how to run it again ([README](../ml/twin/README.md)).
