# Spec: digital twin

Status: built 2026-12-23, off by default (`OHS_TWIN=true`). Guide: [twin.md](../twin.md). Results:
[twin/report.md](../twin/report.md). Training: [ml/twin](../../ml/twin/README.md).

## Problem

The server holds a person's whole history and says nothing about what usually comes next. A useful
answer has three parts: a value, how sure it is, and proof that it is right more often than an
obvious guess. The last part is where most "digital twin" claims stop, so it decides everything
here: a forecast that does not pass its test on unknown people is not served.

## Scope

1. A daily model: 12 daily figures, 14 days from the first one not known yet, from up to a year of days.
   For steps and mean heart rate, a forecast of the day in progress from its hours so far.
2. A glucose model: the two hours after the last CGM reading, every five minutes, from six hours;
   and the same two hours with a planned meal.
3. Three read routes, two MCP tools, a setting. Nothing stored, no migration, no new Go dependency.
4. The training code, and a report with every result, failures included.

Not in scope:

- Fitness (VO2 max, race times) and lab results. No dataset with a licence that permits a model in
  an AGPL program holds enough people measured often enough.
- A daily "what if" (more steps, more sleep). The data is observational: the difference between two
  forecasts is an association, and an answer would be read as a cause.
- Any figure for people who take insulin. Nobody in the training data does.
- Training on the operator's users.

## Decisions

| Question | Chosen | Rejected, and why |
|---|---|---|
| Model | A small transformer that starts at a fitted linear regression and learns corrections to it | A state-space model per person (the first draft): simple, but it cannot learn across people. A network from scratch: worse than the linear regression with this many people |
| Output | 21 quantiles, trained on the pinball loss | A mean with a normal error: the figures are skewed, and the width is half of the answer |
| Units | The person's own: distance from their level in multiples of their spread, shrunk to the population when days are few | Raw values: the network spends itself on who the person is |
| Runtime | Go code in the binary, weights as 16 bit floats, checked against Python by golden windows | ONNX runtime or a Python sidecar: a C library or a second process for a few milliseconds of arithmetic |
| Storage | None: computed on request | A table of forecasts: health data that outlives its consent and its source, and a second place to erase |
| Personal accuracy | Replayed from the history on request | A ledger of past forecasts: the same objection. The replay sees the data as it is today, late corrections included, and the guide says so |
| A planned meal | A rise fitted on the errors the networks made around meals, on people they did not train on | Telling the network: it was trained to be told and learned nothing from it (a 90 g meal moved the forecast by 0.01 mg/dL). Too few people log food, and the network fits their glucose curves first |
| Glucose at this time of the day | Read from yesterday and from up to 13 days before it. With it, the error on live sensors falls by 1.0% | Six hours alone: a sensor worn for two weeks knows the person's mornings |
| Networks | Ten for each model: five folds of people, trained from two seeds, and averaged. The second seed takes 0.6% off the error of glucose | One set of five. Wider networks and longer training: no better on the development people |
| A day | The activity of a day and the night after it. In the morning, last night is known: the resting heart rate it holds says more about tomorrow's than everything before it | The activity and the night before it: a forecast made in the morning then had to do without last night, and its first night ahead was the one that had just ended |
| Last night not synced yet | The night figures are forecast from the evening before, with yesterday's activity told; the networks see such windows in training, and the gates ask the same of them | No forecast until the sync; or the morning's window with a hole in it, which loses a third on resting heart rate |
| The level of a person | A mix of levels that follow the last days at six speeds, weighed by how well each would have forecast this person | One speed for everybody: some people's resting heart rate drifts over weeks, others' jumps and stays |
| The day in progress | A small network per figure on a dozen facts (the morning's forecast, the hours so far, the usual hours), next to the daily model | Hours in the daily model: four of the ten datasets tell them. "So far, and then as usual" alone: it is the guess to beat |
| Glucose of this person | A regression on the person's own last 14 days, fitted on request with a prior learned from the training people, read by the networks as one more simple forecast | Fine-tuning a network per user: weights learned from a user would be stored, and would outlive their consent |
| Heart rate for glucose | Left out | It did not improve the forecast on the development people |
| A figure the model before served, and this one fails | Not served, even when this model is the better of the two | Serving it from the older model: each new model would be one more chance to pass, and two sets of windows and weights to keep. Moving the gate: it was set so that nobody could, once the results are known |
| Daily figure from two sources | The kind with the most days, for the whole history | Mixing them: two devices differ by more than a day's change |

## The test

- 35% of the people of every dataset, chosen by a hash of their id, are locked (45% in three small
  datasets that hold heart rate variability, breathing rate or skin temperature). All choices are
  made on five folds of the others. The locked people are opened once per model version.
- The locked people of an earlier model train the next one, and never test again. Model 2 locked new
  people among the others and among five datasets that model 1 did not have. Model 3 locked new people
  among those no model was tested on; no dataset was added, so all of them helped to choose the
  settings of model 2.
- Error is the CRPS (the mean absolute error, for a distribution), averaged per person first, so a
  person with many days does not count more. Certainty is a bootstrap over people.
- The guess to beat is the best of: the last value, the mean of seven days, the mean of the same
  weekday. For glucose: the last value and the person's own level.
- The width of the intervals is set on people each network did not train on, and apart for a figure
  seen on fewer than 14 days: on the development people, the intervals of a new user were too narrow.

Gates, all needed before a figure is served:

| Gate | Threshold |
|---|---|
| Better than the best simple guess | the 95% interval of the improvement is above zero, and the improvement itself is above zero in each dataset with 10 people or more |
| Honest intervals, everybody | the 90% interval holds 88% to 92% of the values |
| Honest intervals, each dataset with 10 people or more | 85% to 95% |
| Enough people | 15 locked people have the figure |
| A planned meal | told of the meal, the forecast is better with certainty, and its 90% interval holds 85% to 95% |
| Last night not on record | the first two gates hold for the forecast from the evening before, too |
| The day in progress | over all hours, better with certainty than the forecast of the morning and than "so far, and then as usual"; the 90% interval holds 85% to 95%; the same in each dataset with 10 people or more |

The aim is an improvement of 15%. It is an aim and not a gate; the report says where it is missed.

For glucose they are asked three times: of every reading, of a sensor that reads every 15 minutes, and
of the people with a live sensor. Two of the datasets come from a sensor that is calibrated after the
fact, whose smooth curve is easier to forecast than what a server receives, so the aim of 15% is
judged without them.

Model 1 asked for honest intervals in each dataset with 5 people. Draws of that many development people
showed that a sound forecast fails such a gate by chance in most figures, so it was moved to 10 before the
locked people of model 2 were opened.

The gates' verdict travels in the model file. A served figure cannot be switched on by a setting.

## Service

- `internal/twin`: the models, from arrays to quantiles, with no input or output of its own.
- `internal/api/read`: reads the merged view under the caller's consent policy and time zone, builds
  the arrays, applies the abstentions (`not_enough_data`, `stale`, `insulin`, `too_late`).
- `internal/api`, `internal/mcp`: scope `data:read`, or the user's own token with `read`. Every read
  is audited as `data.read`. Off means 404.

## Risks

| Risk | What limits it |
|---|---|
| A forecast taken for a measurement or for advice | Never stored and never in a data route; intervals in every answer; the wording of the guide |
| A person unlike the training people | `twin/accuracy` shows the errors on that person's own past, next to those of the last value |
| A sync that stops during the day | The hours count as known up to the last record only |
| Insulin nobody recorded | The guide tells operators; the server cannot know |
| Python and Go drift apart | Golden windows of invented people, and the server refuses a file whose constants differ |
| The licence of a dataset | Each one is listed in the report with its licence and its link; none is in the repository |
