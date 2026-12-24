# SPDX-License-Identifier: AGPL-3.0-only
"""Turns the open glucose datasets into one five minute grid per person.

    python glucose_data.py DATA_DIR OUT.npz

Nobody in them takes insulin. Glucose is in mg/dL. A meal's grams land on the
step it was eaten in; on a day without any logged meal the meal channels are
unknown (NaN), on the others an empty step is a known zero. The slot is the first
step's place in the day, or -1 when a dataset does not say what time it was.
"""

import hashlib
import sys
from pathlib import Path

import numpy as np
import pandas as pd

STEP = pd.Timedelta(minutes=5)
CHANNELS = ["glucose", "carbs", "protein", "fat", "heart_rate"]
MGDL = 18.016
G = {c: i for i, c in enumerate(CHANNELS)}


def grid(start, end):
    return np.full((int((end - start) / STEP) + 1, len(CHANNELS)), np.nan, np.float32)


def put(x, start, times, values, channel):
    i = np.round((times - start) / STEP).astype(int).to_numpy()
    ok = (i >= 0) & (i < len(x)) & np.isfinite(values)
    x[i[ok], G[channel]] = values[ok]


def put_meals(x, start, meals):
    """meals: t, carbs, protein, fat."""
    day = pd.date_range(start, periods=len(x), freq=STEP).normalize()
    logged = day.isin(meals.t.dt.normalize().unique())
    x[np.ix_(logged, [1, 2, 3])] = 0
    i = np.floor((meals.t - start) / STEP).astype(int).to_numpy()
    for c in ("carbs", "protein", "fat"):
        v = meals[c].fillna(0).to_numpy(float)
        ok = (i >= 0) & (i < len(x))
        np.add.at(x[:, G[c]], i[ok], v[ok])


def but(root):
    num = lambda s: pd.to_numeric(s.astype(str).str.replace(",", "."), errors="coerce")
    for d in sorted((root / "but").glob("[0-9]*")):
        f = d / f"{d.name}_CGM.csv"
        if not f.exists():
            continue
        g = pd.read_csv(f, sep=";", encoding="utf-8-sig")
        g.columns = ["t", "v"]
        g["t"] = pd.to_datetime(g.t, errors="coerce")
        g = g.dropna()
        start = g.t.min().floor("5min")
        x = grid(start, g.t.max())
        put(x, start, g.t, num(g.v).to_numpy() * MGDL, "glucose")
        m = d / f"{d.name}_meals.csv"
        if m.exists():
            m = pd.read_csv(m, sep=";", encoding="utf-8-sig")
            put_meals(x, start, pd.DataFrame({"t": pd.to_datetime(m.Time), "carbs": num(m.Carbs),
                                              "protein": num(m.Protein), "fat": num(m.Fats)}))
        for h in sorted(d.glob("*_HR.csv")):
            b = pd.read_csv(h, sep=";", usecols=["HR", "QRS"])
            b = b[(b.HR > 30) & (b.HR < 230)]
            day = pd.Timestamp(h.name.split("_")[1])
            v = b.groupby((b.QRS / 1000 // 300).astype(int)).HR.agg(["median", "size"])
            v = v[v["size"] >= 100]
            put(x, start, pd.Series(day + v.index * STEP), v["median"].to_numpy(), "heart_rate")
        yield d.name[:3], start, x


def bigideas(root):
    for d in sorted((root / "bigideas").glob("0*")):
        n = d.name
        g = pd.read_csv(d / f"Dexcom_{n}.csv")
        g = g[g["Event Type"] == "EGV"]
        t = pd.to_datetime(g.iloc[:, 1])
        start = t.min().floor("5min")
        x = grid(start, t.max())
        put(x, start, t, pd.to_numeric(g["Glucose Value (mg/dL)"], errors="coerce").to_numpy(), "glucose")
        first = (d / f"Food_Log_{n}.csv").open().readline()
        f = pd.read_csv(d / f"Food_Log_{n}.csv", header=0 if "total_carb" in first else None)
        if "total_carb" not in first:  # one log has no header line and no end times nor fats
            f.columns = ["date", "time", "time_begin", "logged_food", "amount", "unit", "searched_food", "calorie",
                         "total_carb", "sugar", "protein"]
        num = lambda c: pd.to_numeric(f[c], errors="coerce") if c in f else np.nan
        m = pd.DataFrame({"t": pd.to_datetime(f.time_begin, errors="coerce"), "carbs": num("total_carb"),
                          "protein": num("protein"), "fat": num("total_fat")}).dropna(subset=["t"])
        put_meals(x, start, m)
        h = pd.read_csv(d / f"HR_{n}.csv")
        ht = pd.to_datetime(h.iloc[:, 0], format="mixed").dt.floor("5min")
        v = pd.to_numeric(h.iloc[:, 1], errors="coerce").groupby(ht).agg(["median", "size"])
        v = v[v["size"] >= 100]
        put(x, start, pd.Series(v.index), v["median"].to_numpy(), "heart_rate")
        yield n, start, x


def hall(root):
    h = pd.read_csv(root / "hall/x/s010", sep="\t")
    h["v"] = pd.to_numeric(h.GlucoseValue.replace("Low", 40), errors="coerce")
    h["t"] = pd.to_datetime(h.DisplayTime)
    for person, g in h.dropna(subset=["v", "t"]).groupby("subjectId"):
        # A sensor worn months later starts another stretch.
        for _, s in g.sort_values("t").groupby((g.sort_values("t").t.diff() > pd.Timedelta(days=2)).cumsum()):
            start = s.t.min().floor("5min")
            x = grid(start, s.t.max())
            put(x, start, s.t, s.v.to_numpy(float), "glucose")
            yield person, start, x


def colas(root):
    for f in sorted((root / "colas/x/S1").glob("case*.csv")):
        d = pd.read_csv(f)
        start = pd.Timestamp("2000-01-01") + pd.to_timedelta(d.hora.iloc[0])
        x = np.full((len(d), len(CHANNELS)), np.nan, np.float32)
        x[:, 0] = d.glucemia
        yield f.stem.split()[-1], start.floor("5min"), x


def klick(root):
    """Freestyle Libre, a reading every 15 minutes, the time since the first one only."""
    for f in sorted((root / "klick").glob("x_*/*.csv")):
        d = pd.read_csv(f)
        t = pd.to_timedelta(d["Elapsed Time"] - d["Elapsed Time"].iloc[0], unit="s")
        x = grid(pd.Timedelta(0), t.max())
        put(x, pd.Timedelta(0), t, d["Glucose (mmol/L)"].to_numpy(float) * MGDL, "glucose")
        yield f.stem, None, x


def stratify(root):
    """Medtronic iPro, three days every five minutes, without a clock."""
    d = pd.read_csv(root / "stratify/CGM_data.csv")
    for i, v in zip(d.ID, d.drop(columns="ID").to_numpy(np.float32)):
        x = np.full((len(v), len(CHANNELS)), np.nan, np.float32)
        x[:, 0] = v
        yield i, None, x


def dime(root):
    for f in sorted((root / "dime/x_CGM").glob("*.xlsx")):
        d = pd.read_excel(f, header=None, skiprows=2, usecols=[2, 3, 4], names=["t", "kind", "v"])
        d = d[d.kind.astype(str) == "0"]
        d = pd.DataFrame({"t": pd.to_datetime(d.t), "v": pd.to_numeric(d.v, errors="coerce") * MGDL}).dropna().sort_values("t")
        for _, s in d.groupby((d.t.diff() > pd.Timedelta(days=2)).cumsum()):
            start = s.t.min().floor("5min")
            x = grid(start, s.t.max())
            put(x, start, s.t, s.v.to_numpy(float), "glucose")
            yield f.name.split()[0], start, x


DATASETS = {f.__name__: f for f in (but, bigideas, hall, colas, klick, stratify, dime)}
# The Medtronic iPro is calibrated after the fact, which smooths its curve and makes
# it easier to forecast than a sensor read live.
SMOOTHED = ("colas", "stratify")
MODEL_1 = ("but", "bigideas", "hall", "colas")
MODEL_2 = MODEL_1 + ("klick", "stratify", "dime")


def _share(salt, dataset, person):
    return int(hashlib.sha256(f"{salt}/{dataset}/{person}".encode()).hexdigest()[:8], 16) % 100


def opened(dataset, person):
    """The locked people of models 1 and 2 (see data.py)."""
    return (dataset in MODEL_1 and _share("ohs-twin-glucose-1", dataset, person) < 30
            or dataset in MODEL_2 and _share("ohs-twin-glucose-2", dataset, person) < 35)


def split_of(dataset, person):
    """The locked people of model 3 are 35% of those who were never a test before."""
    return "test" if not opened(dataset, person) and _share("ohs-twin-glucose-3", dataset, person) < 35 else "train"


def build(root):
    out = []
    for name, stretches in DATASETS.items():
        for person, start, x in stretches(root):
            v = x[:, 0]
            x[(v < 35) | (v > 450), 0] = np.nan
            if np.isfinite(x[:, 0]).sum() < 200:
                continue
            out.append({"id": f"{name}/{person}", "dataset": name, "split": split_of(name, person),
                        "slot": -1 if start is None else int((start - start.normalize()) / STEP), "x": x})
    return out


def load(path):
    with np.load(path, allow_pickle=False) as z:
        f = {k: z[k] for k in z.files}
    ends = np.cumsum(f["length"])
    return [{"id": str(f["id"][i]), "dataset": str(f["dataset"][i]), "split": str(f["split"][i]),
             "slot": int(f["slot"][i]), "x": f["x"][e - n : e]} for i, (e, n) in enumerate(zip(ends, f["length"]))]


if __name__ == "__main__":
    s = build(Path(sys.argv[1]))
    np.savez_compressed(sys.argv[2], x=np.concatenate([p["x"] for p in s]), length=np.array([len(p["x"]) for p in s]),
                        slot=np.array([p["slot"] for p in s]), **{k: np.array([p[k] for p in s]) for k in ("id", "dataset", "split")})
    t = pd.DataFrame([{"dataset": p["dataset"], "split": p["split"], "id": p["id"], "steps": len(p["x"]),
                       **{c: int(np.isfinite(p["x"][:, i]).sum()) for c, i in G.items()},
                       "meals": int((p["x"][:, 1] > 0).sum())} for p in s])
    print(t.groupby(["dataset", "split"]).agg({"id": "nunique", **{c: "sum" for c in t.columns[3:]}}).to_string())
