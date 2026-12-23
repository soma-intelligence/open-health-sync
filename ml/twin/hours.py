# SPDX-License-Identifier: AGPL-3.0-only
"""The hours of the days, for the forecast of a day that has begun.

    python hours.py DATA_DIR days.npz OUT.npz

Four datasets tell the steps of each hour, three of them the heart rate too. A
person becomes two matrices of days by 24 hours, on the same days as in the
table of days: steps, and mean heart rate (NaN where unknown).
"""

import sys
from pathlib import Path

import numpy as np
import pandas as pd

import data


def lifesnaps(root):
    h = pd.read_csv(root / "lifesnaps/csv_rais_anonymized/hourly_fitbit_sema_df_unprocessed.csv",
                    usecols=["id", "date", "hour", "bpm", "steps"])
    # An hour comes on several lines when the person answered a survey in it.
    h = h.groupby(["id", "date", "hour"])[["steps", "bpm"]].max().reset_index()
    return pd.DataFrame({"person": h.id, "date": pd.to_datetime(h.date), "hour": h.hour.astype(int), "steps": h.steps, "bpm": h.bpm})


def barkams(root):
    d = pd.read_csv(root / "barkams/BarKA_MS_Fitbit_data_anonymized.csv", usecols=["fakeId", "fakeTime", "Steps", "HeartRate"])
    t = pd.to_datetime(d.fakeTime, format="ISO8601")
    g = d.groupby([d.fakeId.rename("person"), t.dt.normalize().rename("date"), t.dt.hour.rename("hour")])
    return g.agg(steps=("Steps", "sum"), bpm=("HeartRate", "mean")).reset_index()


def mturk(root):
    steps, beats = [], []
    for part in sorted((root / "mturk").glob("Fitabase*")):
        s = pd.read_csv(part / "hourlySteps_merged.csv")
        s["t"] = pd.to_datetime(s.ActivityHour, format="%m/%d/%Y %I:%M:%S %p")
        steps.append(s)
        h = pd.read_csv(part / "heartrate_seconds_merged.csv")
        # Second by second only while the heart is busy: minutes first, or they would weigh more.
        h["minute"] = h.Time.str.replace(r":\d\d ", " ", n=1, regex=True)
        h = h.groupby(["Id", "minute"]).Value.mean().reset_index()
        h["t"] = pd.to_datetime(h.minute, format="%m/%d/%Y %I:%M %p").dt.floor("h")
        beats.append(h.groupby(["Id", "t"]).Value.mean().reset_index())
    s = pd.concat(steps).sort_values("StepTotal").drop_duplicates(["Id", "t"], keep="last")
    h = pd.concat(beats).drop_duplicates(["Id", "t"], keep="last")
    d = s.merge(h, on=["Id", "t"], how="outer")
    return pd.DataFrame({"person": d.Id, "date": d.t.dt.normalize(), "hour": d.t.dt.hour, "steps": d.StepTotal, "bpm": d.Value})


def ssaqs(root):
    out = []
    for d in sorted((root / "ssaqs/x_SSAQSdataset").iterdir()):
        if (d / "steps.csv").exists():
            s = pd.read_csv(d / "steps.csv")
            t = pd.to_datetime(s.timestamp.str.rstrip("Z"), format="ISO8601") - pd.Timedelta(hours=6)  # see data.py
            h = s.groupby([t.dt.normalize().rename("date"), t.dt.hour.rename("hour")]).steps.sum().reset_index()
            out.append(h.assign(person=d.name, bpm=np.nan))
    return pd.concat(out)


DATASETS = {f.__name__: f for f in (lifesnaps, barkams, mturk, ssaqs)}


def build(root, people):
    of = {p["id"]: p for p in people}
    out = {}
    for name, load in DATASETS.items():
        d = load(root)
        for person, g in d.groupby("person"):
            p = of.get(f"{name}/{person}")
            if p is None:
                continue
            day = g.date.map(lambda t: t.toordinal()).to_numpy() - p["first"]
            ok = (day >= 0) & (day < len(p["x"]))
            v = np.full((2, len(p["x"]), 24), np.nan, np.float32)
            for i, c in enumerate(("steps", "bpm")):
                v[i, day[ok], g.hour.to_numpy()[ok]] = g[c].to_numpy(float)[ok]
            out[p["id"]] = v
    return out


def load(path):
    with np.load(path, allow_pickle=False) as z:
        f = {k: z[k] for k in z.files}
    out, at = {}, 0
    for name, n in zip(f["id"], f["length"]):
        out[str(name)] = f["v"][:, at : at + n]
        at += n
    return out


if __name__ == "__main__":
    root, people = Path(sys.argv[1]), data.load(sys.argv[2])
    got = build(root, people)
    np.savez_compressed(sys.argv[3], v=np.concatenate(list(got.values()), 1), id=np.array(list(got)),
                        length=np.array([v.shape[1] for v in got.values()]))
    split = {p["id"]: p["split"] for p in people}
    for name in DATASETS:
        mine = [k for k in got if k.startswith(name + "/")]
        print(name, len(mine), "people,", sum(split[k] == "test" for k in mine), "locked,",
              sum(int((np.isfinite(got[k][0]).sum(1) > 0).sum()) for k in mine), "days with steps,",
              sum(int((np.isfinite(got[k][1]).sum(1) > 0).sum()) for k in mine), "with a heart rate")
