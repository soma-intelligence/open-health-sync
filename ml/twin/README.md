# Training the digital twin

The code that turns open datasets into the three model files the `ohs` binary embeds
(`internal/twin/daily.bin`, `today.bin` and `glucose.bin`). What the twin is: [docs/twin.md](../../docs/twin.md).
What it achieved: [docs/twin/report.md](../../docs/twin/report.md).

Nothing here runs on a server, and no dataset is in this repository. It needs Python 3.12 with
`torch`, `numpy`, `pandas` and `openpyxl`, and about 3 GB for the data. The whole training takes about half
an hour on a laptop with a GPU that PyTorch supports.

## Files

| File | What |
|---|---|
| `channels.py`, `data.py`, `windows.py` | The 12 daily figures, the datasets as days per person, the windows the daily model reads |
| `hours.py`, `today.py` | The hours of the days, and the small network that takes over from the daily model once a day has begun |
| `glucose_data.py`, `glucose.py` | The same as the first line for glucose, on five minute steps |
| `personal.py` | A regression of glucose fitted on the person's own last two weeks, which the glucose network reads as one more simple forecast |
| `model.py` | The network, shared by both models |
| `meal.py` | What a planned meal does to the glucose forecast, fitted on the networks' errors |
| `baselines.py` | The simple guesses and the linear regression the network starts from |
| `train.py`, `glucose_train.py` | Training, ten networks per model: five folds of people, two seeds. The defaults are the settings of the shipped models. The daily one ends by choosing, per figure, how much of the network's correction to keep, from none (the linear regression) to all |
| `evaluate.py`, `glucose_evaluate.py`, `stats.py` | Calibration, the one evaluation on the locked people, the gates |
| `export.py` | Writes the model files and the golden windows of the Go tests |
| `report.py` | Writes `docs/twin/report.md` |

## Run it

Download each dataset of the report's table into its folder under `DATA`, named as in the table's
first column of `report.py` (`nethealth`, `lifesnaps`, ...). `data.py` and `glucose_data.py` say which
files they read.

```sh
python data.py DATA days.npz
python hours.py DATA days.npz hours.npz
python glucose_data.py DATA glucose.npz
python train.py days.npz --out daily.pt
python today.py train days.npz hours.npz daily.pt today.pt
python glucose_train.py glucose.npz --out glucose.pt
python evaluate.py days.npz daily.pt RESULTS rehearse          # on people the networks saw: checks the code
python today.py evaluate days.npz hours.npz daily.pt today.pt RESULTS rehearse
python glucose_evaluate.py glucose.npz glucose.pt RESULTS rehearse
```

## The locked people

35% of the people of each dataset, chosen by a hash of their id, are the test (45% in the datasets
that hold what few people have, such as heart rate variability). Training never reads them. Every
choice (features, size, settings) is made on the five folds of the other people. The evaluations
without `rehearse` open the locked people. Do that once per model version, when nothing is left to
choose, then publish what comes out:

```sh
python evaluate.py days.npz daily.pt RESULTS
python today.py evaluate days.npz hours.npz daily.pt today.pt RESULTS
python glucose_evaluate.py glucose.npz glucose.pt RESULTS
python export.py VERSION daily.pt today.pt glucose.pt RESULTS ../../internal/twin
python report.py VERSION RESULTS ../../docs/twin/report.md
go test ../../internal/twin
```

A new version that was tuned after looking at the locked people needs new locked people. Those whose
results are known join the training and never test again, a new salt in `split_of` chooses the next
ones among the others, and a new dataset adds people nobody has worked with. `opened` in `data.py` names
the locked people of the models before this one.

## Python and Go say the same

The windows, the network and the calibration are written here and again in `internal/twin`.
`export.py` writes forecasts of invented people, and the Go tests compute them again. A constant that
differs makes the server refuse the model file. After a change on one side, change the other and
export again.
