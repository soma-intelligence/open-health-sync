# SPDX-License-Identifier: AGPL-3.0-only
"""Turns the open datasets into one table of days per person.

    python data.py DATA_DIR OUT.npz

Every dataset keeps its own licence and is never committed. A person becomes a
matrix of consecutive days by channel (NaN where a day has no value) and the
weekday of the first day, or -1 when the dataset hides its dates.

The night before the morning of day d belongs to day d, as in the daily reads
of the API.
"""

import hashlib
import sys
from pathlib import Path

import numpy as np
import pandas as pd

from channels import CHANNELS, INDEX, NAMES

MIN_WEAR = 60  # percent of the day the device was worn, where a dataset says so


def _night(bed_h, out_h):
    """Midpoint of a night in hours from midnight of the wake day (-2 is 22:00)."""
    bed = np.where(bed_h > out_h, bed_h - 24, bed_h)
    return (bed + out_h) / 2


def _hours(s):
    t = pd.to_timedelta(s.astype(str), errors="coerce")
    return t.dt.total_seconds() / 3600


def _nights(df):
    """Adds up the sleep episodes of a day; the longest one gives the midpoint."""
    df = df.sort_values("sleep_minutes")
    g = df.groupby(["person", "date"])
    out = g[["sleep_minutes", "awake_minutes"]].sum(min_count=1)
    out["sleep_midpoint"] = g["sleep_midpoint"].last()
    return out.reset_index()


def nethealth(root):
    d = root / "nethealth"
    a = pd.read_csv(d / "FitbitActivity(1-30-20).csv", low_memory=False)
    # A repeated day comes once complete and once without its activity minutes.
    a = a.sort_values("sedentaryminutes", na_position="last").drop_duplicates(["egoid", "datadate"])
    a = a[a.complypercent >= MIN_WEAR]
    act = pd.DataFrame({
        "person": a.egoid, "date": pd.to_datetime(a.datadate),
        "heart_rate_mean": a.meanrate, "step_count": a.steps,
        "active_minutes": a.fairlyactiveminutes + a.veryactiveminutes,
    })
    s = pd.read_csv(d / "FitbitSleep(1-30-20).csv").drop_duplicates()
    bed, out = _hours(s.timetobed), _hours(s.timeoutofbed)
    # The file dates a night by its morning, like the frame: read as the bedtime's
    # date instead, 43% of the nights that cross midnight overlap the next one.
    night = _nights(pd.DataFrame({
        "person": s.egoid, "date": pd.to_datetime(s.dataDate), "sleep_minutes": s.minsasleep,
        "awake_minutes": s.minsawake, "sleep_midpoint": _night(bed, out),
    }))
    return act.merge(night, on=["person", "date"], how="outer"), True


def lifesnaps(root):
    d = root / "lifesnaps/csv_rais_anonymized"
    hours = pd.read_csv(d / "hourly_fitbit_sema_df_unprocessed.csv", usecols=["id", "date", "hour", "bpm"])
    hours = hours[hours.bpm.notna()].groupby(["id", "date"]).hour.nunique().rename("worn").reset_index()
    d = pd.read_csv(d / "daily_fitbit_sema_df_unprocessed.csv", low_memory=False).merge(hours, on=["id", "date"], how="left")
    worn = d.worn >= 0.24 * MIN_WEAR
    d["bpm"], d["steps"] = d.bpm.where(worn), d.steps.where(worn)
    return pd.DataFrame({
        "person": d.id, "date": pd.to_datetime(d.date),
        "resting_heart_rate": d.resting_hr, "hrv_rmssd": d.rmssd, "heart_rate_mean": d.bpm,
        "respiratory_rate": d.full_sleep_breathing_rate,
        "skin_temperature_deviation": d.daily_temperature_variation,
        "sleep_minutes": d.minutesAsleep, "awake_minutes": d.minutesAwake,
        "step_count": d.steps,
        "active_minutes": (d.moderately_active_minutes + d.very_active_minutes).where(d.steps.notna()),
    }), True


def pulse(root):
    d = root / "pulse/PULSE dataset/Processed_wearable_data"

    def read(name):
        t = pd.read_csv(d / name, encoding="utf-8-sig")
        t["date"] = pd.Timestamp("2000-01-01") + pd.to_timedelta(t.date.str[3:].astype(int), unit="D")
        return t.rename(columns={"subject_id": "person"}).drop_duplicates(["person", "date"])

    out = read("wear_adherence_daily.csv")
    worn = out[out.wear_adherence * 100 >= MIN_WEAR][["person", "date"]]
    day = worn.merge(read("activity_daily.csv")[["person", "date", "steps"]], how="left")
    day = day.merge(read("heartrate_resting_daily.csv"), how="left")
    day = day.merge(read("heartrate_summary_daily.csv")[["person", "date", "daily_mean"]], how="left")
    s = read("sleep_summary_daily.csv")
    staged = s.stages_deep + s.stages_rem > 0
    s["deep_minutes"], s["rem_minutes"] = s.stages_deep.where(staged), s.stages_rem.where(staged)
    s["awake_minutes"] = s.total_time_in_bed - s.total_minutes_asleep
    s = s.rename(columns={"total_minutes_asleep": "sleep_minutes"})
    day = day.merge(s[["person", "date", "sleep_minutes", "awake_minutes", "deep_minutes", "rem_minutes"]], how="outer")
    return day.rename(columns={"steps": "step_count", "resting_hr": "resting_heart_rate",
                               "daily_mean": "heart_rate_mean"}), False


def fatigue(root):
    d = pd.read_csv(root / "fatigue/day_activity_features.csv", low_memory=False)
    d = d[d.active_fitbit__sum >= 14.4 * MIN_WEAR]
    mid = d["sleep__main_start_minute"] / 60 + d["sleep__main_in_bed_minutes"] / 120
    return pd.DataFrame({
        "person": d.user_id, "date": pd.to_datetime(d.date),
        "resting_heart_rate": d.heart_rate__resting_heart_rate, "heart_rate_mean": d.heart_rate__mean,
        "sleep_minutes": d.sleep__total_asleep_minutes,
        "awake_minutes": d.sleep__total_in_bed_minutes - d.sleep__total_asleep_minutes,
        "sleep_midpoint": np.where(mid > 18, mid - 24, mid),
        # A day without an active minute is blank in the file, not zero.
        "step_count": d.steps__sum, "active_minutes": d.steps__mvpa__sum.fillna(0).where(d.steps__sum.notna()),
    }), True


def barkams(root):
    d = pd.read_csv(root / "barkams/BarKA_MS_Fitbit_data_anonymized.csv", low_memory=False)
    t = pd.to_datetime(d.fakeTime, format="ISO8601")
    d["date"], d["person"] = t.dt.normalize(), d.fakeId
    # A night is cut at 18:00, so its evening counts for the next morning.
    d["night"] = (t + pd.Timedelta(hours=6)).dt.normalize()
    g = d.groupby(["person", "date"])
    day = g.agg(heart_rate_mean=("HeartRate", "mean"), step_count=("Steps", "sum"), worn=("HeartRate", "count"))
    day = day[day.worn >= 14.4 * MIN_WEAR].drop(columns="worn").reset_index()
    s = d[d.SleepStage.notna()].assign(asleep=lambda x: x.SleepStage == 1, awake=lambda x: x.SleepStage != 1)
    s = s.groupby(["person", "night"])[["asleep", "awake"]].sum().reset_index()
    s.columns = ["person", "date", "sleep_minutes", "awake_minutes"]
    return day.merge(s, on=["person", "date"], how="outer"), True


def mturk(root):
    d = root / "mturk"
    act, hr, sl = [], [], []
    for part in sorted(d.glob("Fitabase*")):
        act.append(pd.read_csv(part / "dailyActivity_merged.csv"))
        h = pd.read_csv(part / "heartrate_seconds_merged.csv")
        h["date"] = pd.to_datetime(h.Time.str.split().str[0], format="%m/%d/%Y")
        h["minute"] = h.Time.str.replace(r":\d\d ", " ", n=1, regex=True)
        m = h.groupby(["Id", "date", "minute"]).Value.mean().reset_index()
        hr.append(m.groupby(["Id", "date"]).Value.agg(["mean", "size"]).reset_index())
        s = pd.read_csv(part / "minuteSleep_merged.csv")
        s["t"] = pd.to_datetime(s.date, format="%m/%d/%Y %I:%M:%S %p")
        sl.append(s)
    a = pd.concat(act)
    a["date"] = pd.to_datetime(a.ActivityDate, format="%m/%d/%Y")
    a = a.sort_values("TotalSteps").drop_duplicates(["Id", "date"], keep="last")
    a = a[a.TotalSteps > 0]
    h = pd.concat(hr).sort_values("size").drop_duplicates(["Id", "date"], keep="last")
    h = h[h["size"] >= 14.4 * MIN_WEAR]
    s = pd.concat(sl).drop_duplicates(["Id", "t"])
    s = s.assign(asleep=s.value == 1, awake=s.value != 1)
    ep = s.groupby(["Id", "logId"]).agg(bed=("t", "min"), out=("t", "max"),
                                        sleep_minutes=("asleep", "sum"), awake_minutes=("awake", "sum")).reset_index()
    h_of = lambda t: t.dt.hour + t.dt.minute / 60
    ep["person"], ep["date"] = ep.Id, ep.out.dt.normalize()
    ep["sleep_midpoint"] = _night(h_of(ep.bed), h_of(ep.out))
    day = pd.DataFrame({"person": a.Id, "date": a.date, "step_count": a.TotalSteps,
                        "active_minutes": a.FairlyActiveMinutes + a.VeryActiveMinutes})
    h = h.rename(columns={"Id": "person", "mean": "heart_rate_mean"})[["person", "date", "heart_rate_mean"]]
    return day.merge(h, how="outer").merge(_nights(ep), on=["person", "date"], how="outer"), True


def nof1(root):
    d = pd.read_csv(root / "nof1/daily_indicators.csv")
    return pd.DataFrame({"person": "b", "date": pd.to_datetime(d.date),
                         "resting_heart_rate": d.resting_hr_bpm, "hrv_rmssd": d.rmssd_median_ms}), True


def affect(root):
    """Oura rings. The resting heart rate is the lowest of the night, as Oura reports it."""
    out = []
    for d in sorted((root / "affect").glob("par_*/oura")):
        if not (d / "sleep.csv").exists():
            continue
        s = pd.read_csv(d / "sleep.csv").sort_values("total").drop_duplicates("date", keep="last")
        a = pd.read_csv(d / "activity.csv").drop_duplicates("date", keep="last")
        a = a[a.non_wear <= 1440 - 14.4 * MIN_WEAR]
        night = pd.DataFrame({
            "date": s.date, "resting_heart_rate": s.hr_lowest, "hrv_rmssd": s.rmssd, "respiratory_rate": s.breath_average,
            "skin_temperature_deviation": s.temperature_delta, "sleep_minutes": s.total / 60, "awake_minutes": s.awake / 60,
            "deep_minutes": s.deep / 60, "rem_minutes": s.rem / 60,
            "sleep_midpoint": (s.bedtime_start_midnight_delta + s.bedtime_end_midnight_delta) / 7200})
        day = pd.DataFrame({"date": a.date, "step_count": a.steps, "active_minutes": a.medium + a.high})
        out.append(night.merge(day, on="date", how="outer").assign(person=d.parent.name))
    out = pd.concat(out)
    out["date"] = pd.to_datetime(out.date)
    return out, True


def ssaqs(root):
    """Fitbit. Steps come in UTC, the rest in the local time of central Mexico."""
    out = []
    for d in sorted((root / "ssaqs/x_SSAQSdataset").iterdir()):
        if not (d / "steps.csv").exists():
            continue
        local = lambda f, shift=0: pd.to_datetime(f.timestamp.str.rstrip("Z"), format="ISO8601") + pd.Timedelta(hours=shift)
        s, h, z = [pd.read_csv(d / f"{n}.csv") for n in ("steps", "hrv", "sleep")]
        t = local(s, -6)
        g = s.assign(hour=t.dt.hour).groupby(t.dt.normalize())
        day = g.agg(step_count=("steps", "sum"), hours=("hour", "nunique"))
        day = day[day.hours >= 9].drop(columns="hours")
        t = local(h)
        # A night is cut at 18:00, so its evening counts for the next morning.
        n = h.assign(t=t).groupby((t + pd.Timedelta(hours=6)).dt.normalize()).agg(
            hrv_rmssd=("rmssd", "mean"), first=("t", "min"), last=("t", "max"), size=("t", "size"))
        n = n[n["size"] >= 24]
        n["sleep_midpoint"] = ((n["first"] - n.index) + (n["last"] - n.index)).dt.total_seconds() / 7200
        z = pd.Series(z.deep_sleep_in_minutes.to_numpy(float), local(z).dt.normalize(), name="deep_minutes")
        z = z.groupby(level=0).max()
        out.append(pd.concat([day, n[["hrv_rmssd", "sleep_midpoint"]], z], axis=1, sort=True).rename_axis("date").reset_index().assign(person=d.name))
    return pd.concat(out), True


def dime(root):
    d = pd.concat([pd.read_csv(f) for f in sorted((root / "dime/x_DIME_sleep_raw_data").glob("*.csv"))])
    d = d.dropna(subset=["Client Name"]).drop_duplicates("logId")
    d = d[pd.to_datetime(d.endTime, format="ISO8601", errors="coerce").notna()]  # a few lines miss a column
    bed, up = [pd.to_datetime(t, format="ISO8601") for t in (d.startTime, d.endTime)]
    hour = lambda t: t.dt.hour + t.dt.minute / 60
    s = pd.DataFrame({"person": d["Client Name"].astype(int), "date": pd.to_datetime(d.dateOfSleep, dayfirst=True),
                      "sleep_minutes": d.minutesAsleep.astype(float), "awake_minutes": d.minutesAwake.astype(float),
                      "sleep_midpoint": _night(hour(bed), hour(up)), "deep_minutes": d.deep, "rem_minutes": d.rem})
    stages = s.groupby(["person", "date"])[["deep_minutes", "rem_minutes"]].sum(min_count=1).reset_index()
    return _nights(s).merge(stages, on=["person", "date"]), True


DATASETS = {f.__name__: f for f in (nethealth, lifesnaps, pulse, fatigue, barkams, mturk, nof1, affect, ssaqs, dime)}
RARE = ("lifesnaps", "affect", "ssaqs")  # heart rate variability, breathing rate, skin temperature
MODEL_1 = ("nethealth", "lifesnaps", "pulse", "fatigue", "barkams", "mturk", "nof1")
MODEL_2 = MODEL_1 + ("affect", "ssaqs", "dime")


def _share(salt, dataset, person):
    return int(hashlib.sha256(f"{salt}/{dataset}/{person}".encode()).hexdigest()[:8], 16) % 100


def opened(dataset, person):
    """The locked people of models 1 and 2: their results are known, so they can never be a test again."""
    if dataset == "nof1" or dataset in MODEL_1 and _share("ohs-twin-1", dataset, person) < 30:
        return True
    return dataset in MODEL_2 and _share("ohs-twin-2", dataset, person) < (45 if dataset in RARE else 35)


def split_of(dataset, person):
    """test, val (10%, for rehearsals) or train, fixed by a hash of the person.

    The locked people of model 3 are 35% of those who were never a test before, and
    45% in the datasets that hold what few people have: enough of them to judge it."""
    if not opened(dataset, person) and _share("ohs-twin-3", dataset, person) < (45 if dataset in RARE else 35):
        return "test"
    return "val" if _share("ohs-twin-3/val", dataset, person) < 15 else "train"


def build(root):
    people = []
    for name, load in DATASETS.items():
        df, dated = load(root)
        df["date"] = df.date.dt.normalize()
        assert not df.duplicated(["person", "date"]).any(), name
        for person, g in df.groupby("person"):
            first = g.date.min()
            row = (g.date - first).dt.days.to_numpy()
            x = np.full((row.max() + 1, len(CHANNELS)), np.nan, np.float32)
            for i, c in enumerate(CHANNELS):
                if c.name in g:
                    v = g[c.name].to_numpy(float)
                    x[row, i] = np.where((v >= c.low) & (v <= c.high), v, np.nan)
            seen = np.flatnonzero(np.isfinite(x).any(1))
            if len(seen) < 15:
                continue
            x, first = x[seen[0] : seen[-1] + 1], first + pd.Timedelta(days=int(seen[0]))
            people.append({"id": f"{name}/{person}", "dataset": name, "split": split_of(name, person),
                           "weekday": first.weekday() if dated else -1, "first": first.toordinal(), "x": x})
    return people


def load(path):
    with np.load(path, allow_pickle=False) as z:
        f = {k: z[k] for k in z.files}  # each access to z unpacks the whole array
    out, at = [], 0
    for i, n in enumerate(f["length"]):
        out.append({"id": str(f["id"][i]), "dataset": str(f["dataset"][i]), "split": str(f["split"][i]),
                    "weekday": int(f["weekday"][i]), "first": int(f["first"][i]), "x": f["x"][at : at + n]})
        at += n
    return out


if __name__ == "__main__":
    people = build(Path(sys.argv[1]))
    np.savez_compressed(sys.argv[2], x=np.concatenate([p["x"] for p in people]),
                        length=np.array([len(p["x"]) for p in people]), weekday=np.array([p["weekday"] for p in people]),
                        first=np.array([p["first"] for p in people]),
                        **{k: np.array([p[k] for p in people]) for k in ("id", "dataset", "split")})
    t = pd.DataFrame([{"dataset": p["dataset"], "split": p["split"], "people": 1, "days": int(np.isfinite(p["x"]).any(1).sum()),
                       **{n: int(np.isfinite(p["x"][:, INDEX[n]]).sum()) for n in NAMES}} for p in people])
    print(t.groupby(["dataset", "split"]).sum().T.to_string())
    print(t.drop(columns=["dataset"]).groupby("split").sum().T.to_string())
