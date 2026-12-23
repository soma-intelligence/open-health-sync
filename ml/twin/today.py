# SPDX-License-Identifier: AGPL-3.0-only
"""The day that has begun: its steps and its mean heart rate, from the hours so far.

    python today.py train days.npz hours.npz daily.pt today.pt
    python today.py evaluate days.npz hours.npz daily.pt today.pt OUT_DIR

The daily model forecasts a day before it begins. Once hours of it are known,
a small network takes over: it reads that forecast, what the day holds so far,
and what the person's days usually hold by this time and after it. It starts
at "so far, and then as usual" and learns the correction. The arithmetic is
written again in internal/twin/today.go, checked by golden days.
"""

import json
import math
import sys
from pathlib import Path

import numpy as np
import torch
from torch import nn
from torch.nn import functional as F

import data
import evaluate
import hours
from channels import INDEX
from model import LEVELS, MID, Q, level_weights, pinball
from stats import GROUP, HI90, LO90, apply_widening, people_mean, skill_ci, widening
from train import FOLDS, fold_of
from windows import MIN_SEEN, Days, to_device

FIGURES = ("step_count", "heart_rate_mean")
BACK = 28  # days that say what is usual
FEW = 5  # of them needed
WORN = 14  # hours with a heart rate a day needs, as in the API
ROOT = 20.0  # smallest root of a forecast of steps, so that nothing is divided by zero
BEATS = 4.0  # the same for the width of a forecast of the heart rate, bpm
WAVES = 3
CLOCK = 2 * WAVES + 1
STEP_FACTS, BEAT_FACTS = 11 + CLOCK, 7 + CLOCK
HOURS = [(1, 9), (9, 15), (15, 20), (20, 24)]  # calibrated apart
SEEDS, WIDTH, STEPS, BATCH = 2, 48, 3000, 1024
SHOWN = (6, 9, 12, 15, 18, 21)
COVERAGE = (0.85, 0.95)  # few people hold hours: 2 points more than this is chance with 16 of them
MIN_PEOPLE = 15


def clock(t):
    a = 2 * np.pi * t / 24
    return [f(k * a) for k in range(1, WAVES + 1) for f in (np.sin, np.cos)] + [t / 24]


def until(day, t):
    """The sum of a day's hours up to t, a part of an hour counted as it passes."""
    h = np.arange(24)
    return (day * np.clip(t - h, 0, 1)).sum(-1)


def step_facts(day, past, same, t, q):
    """day: 24 sums, of which those up to t are known; past: days x 24; same: which
    of them share the weekday; q: the morning's quantiles in roots of steps.
    Returns the facts, where the network starts, its unit, and the steps so far."""
    day, past = np.nan_to_num(day), np.nan_to_num(past)
    root = lambda v: math.sqrt(max(v, 0.0))
    unit = max(q[MID], ROOT)
    so_far, usual = until(day, t), until(past, t)
    rest = past.sum(1) - usual
    lately = [f(d) for d in (1, 3) for f in (lambda d: so_far - until(day, max(t - d, 0)), lambda d: (usual - until(past, max(t - d, 0))).mean())]
    after = root(rest.mean())
    x = [after, root(rest[same].mean()) if same.any() else after, root(so_far), root(usual.mean()), *map(root, lately)]
    return ([v / unit for v in x] + [(q[HI90] - q[LO90]) / unit, math.log(unit / 80), len(past) / BACK] + clock(t),
            after / unit, unit, so_far)


def beat_facts(day, past, t, q):
    """As step_facts, for the hours' mean heart rate (NaN where unknown); q in bpm.
    None when too little of the day was recorded."""
    h = np.arange(24)
    passed = np.clip(t - h, 0, 1)
    known = passed * np.isfinite(day)
    n = known.sum()
    if n < max(1, t / 2):
        return None
    count = np.isfinite(past).sum(0)
    usual = np.nansum(past, 0) / np.maximum(count, 1)
    usual = np.where(count > 0, usual, (usual * (count > 0)).sum() / max((count > 0).sum(), 1))
    day = np.nan_to_num(day)
    so_far, by_now = (known * day).sum() / n, (known * usual).sum() / n
    rest = ((1 - passed) * usual).sum() / (24 - t)
    whole = (n * so_far + (24 - t) * rest) / (n + 24 - t)
    late = known - np.clip(t - 3 - h, 0, 1) * (known > 0)
    lately = (late * (day - usual)).sum() / late.sum() if late.sum() > 0 else 0.0
    unit, mid = max(q[HI90] - q[LO90], BEATS), q[MID]
    start = (whole - mid) / unit
    return ([(so_far - by_now) / unit, start, lately / unit, (usual.mean() - mid) / unit, unit / 10, n / 24, len(past) / BACK] + clock(t),
            start, unit, mid)


def steps_of(y, unit, so_far):
    return so_far + (np.maximum(y, 0) * unit) ** 2


def beats_of(y, unit, mid):
    return mid + y * unit


def mornings(people, nets, pops, device):
    """The daily model's forecast of every day before it begins, in the channels' own
    spaces: per person, days x figures x levels, NaN without one."""
    D, c = Days(people, device), [INDEX[f] for f in FIGURES]
    o = D.origins(first=0)
    q, _, _, seen = evaluate.predict(nets, pops, D, o, device)
    q = np.where((seen >= MIN_SEEN)[:, None, :, None], q, np.nan)[:, 0, c]
    out = []
    for i, p in enumerate(people):
        v = np.full((len(p["x"]) + 1, len(FIGURES), Q), np.nan)
        k = o[:, 0] == i
        v[o[k, 1]] = q[k]  # row r ends on the morning of day r
        out.append(v[:-1])
    return out


def examples(person, hour, morning, at=range(1, 24)):
    """Every day of a person at every full hour: per figure, the facts, the start,
    the unit, the shift, the truth, the hour, and two simple guesses."""
    out = {f: [] for f in FIGURES}
    steps, beats = hour
    total = person["x"][:, INDEX["step_count"]].astype(float)
    counted = np.isfinite(total) & np.isfinite(steps).any(1)
    worn = np.isfinite(beats).sum(1) >= WORN
    mean = np.where(worn, np.nansum(beats, 1) / np.maximum(np.isfinite(beats).sum(1), 1), np.nan)
    daily = person["x"][:, INDEX["heart_rate_mean"]].astype(float)
    for d in range(1, len(total)):
        past = np.array([j for j in range(max(0, d - BACK), d) if counted[j]], int)
        q = morning[d, 0]
        if counted[d] and len(past) >= FEW and np.isfinite(q).all():
            for t in at:
                x, start, unit, so_far = step_facts(steps[d], steps[past], (d - past) % 7 == 0, float(t), q)
                y = math.sqrt(max(total[d] - so_far, 0)) / unit
                out["step_count"].append((x, start, unit, so_far, y, t, d, total[d], *np.maximum(q, 0) ** 2))
        past = np.array([j for j in range(max(0, d - BACK), d) if worn[j] and np.isfinite(daily[j])], int)
        q = morning[d, 1]
        if worn[d] and len(past) >= FEW and np.isfinite(q).all():
            q = q + (mean[past] - daily[past]).mean()  # a dataset's daily mean is not always that of its hours
            for t in at:
                got = beat_facts(beats[d], beats[past], float(t), q)
                if got:
                    x, start, unit, mid = got
                    out["heart_rate_mean"].append((x, start, unit, mid, (mean[d] - mid) / unit, t, d, mean[d], *q))
    return out


def table(people, hour, morning):
    """All examples, by figure, as arrays."""
    rows = {f: [] for f in FIGURES}
    for i, p in enumerate(people):
        for f, r in examples(p, hour[p["id"]], morning[i]).items():
            rows[f] += [(i, *e) for e in r]
    out = {}
    for f, r in rows.items():
        a = np.array([[e[0], *e[2:]] for e in r])
        out[f] = {"who": a[:, 0].astype(int), "x": np.array([e[1] for e in r], np.float32), "start": a[:, 1], "unit": a[:, 2],
                  "shift": a[:, 3], "y": a[:, 4], "t": a[:, 5].astype(int), "day": a[:, 6].astype(int), "truth": a[:, 7], "morning": a[:, 8:]}
    return out


class Rest(nn.Module):
    def __init__(self, facts, width=WIDTH, dropout=0.1):
        super().__init__()
        self.p = dropout
        self.one, self.two, self.head = nn.Linear(facts, width), nn.Linear(width, width), nn.Linear(width, Q)

    def forward(self, x, start):
        x = F.dropout(F.silu(self.one(x)), self.p, self.training)
        x = F.dropout(F.silu(self.two(x)), self.p, self.training)
        o = self.head(x)
        mid = o[:, MID : MID + 1] + start[:, None]
        gap = F.softplus(o - 2)
        up, down = gap[:, MID + 1 :].cumsum(1), gap[:, :MID].flip(1).cumsum(1).flip(1)
        return torch.cat([mid - down, mid, mid + up], 1)


def fit(d, rows, seed):
    torch.manual_seed(seed)
    rng = np.random.default_rng(seed)
    x, start, y = [torch.tensor(np.asarray(d[k][rows], np.float32)) for k in ("x", "start", "y")]
    mean, std = x.mean(0), x.std(0) + 1e-3
    x = (x - mean) / std
    p = 1 / np.bincount(d["who"][rows])[d["who"][rows]]
    cum = np.cumsum(p / p.sum())
    net = Rest(x.shape[1])
    opt = torch.optim.AdamW(net.parameters(), lr=2e-3, weight_decay=0.05)
    levels, weights = torch.tensor(LEVELS), level_weights()
    for step in range(STEPS):
        for g in opt.param_groups:
            g["lr"] = 1e-3 * (1 + math.cos(math.pi * step / STEPS))
        b = np.minimum(np.searchsorted(cum, rng.random(BATCH)), len(rows) - 1)
        loss = (pinball(net(x[b], start[b]), y[b], levels) * weights).sum(1).mean()
        opt.zero_grad(set_to_none=True)
        loss.backward()
        opt.step()
    s = {k: v.detach().clone() for k, v in net.state_dict().items()}
    s["one.bias"] = s["one.bias"] - s["one.weight"] @ (mean / std)  # the facts come as they are
    s["one.weight"] = s["one.weight"] / std
    return s


@torch.no_grad()
def forecast(states, x, start):
    """Mean of the networks, with the 16 bit weights that are shipped."""
    total = 0
    for s in states:
        net = Rest(x.shape[1]).eval()
        net.load_state_dict({k: v.half().float() for k, v in s.items()})
        total = total + net(torch.tensor(np.asarray(x, np.float32)), torch.tensor(np.asarray(start, np.float32)))
    return (total / len(states)).numpy().astype(float)


def served(figure, y, d, k):
    """Widens by the hour, and turns the network's units into the figure's."""
    bucket = np.array([next(i for i, (a, b) in enumerate(HOURS) if a <= t < b) for t in range(1, 24)])
    y = apply_widening(y, np.asarray(k)[bucket[d["t"] - 1]])
    return (steps_of if figure == "step_count" else beats_of)(y, d["unit"][:, None], d["shift"][:, None])


def with_hours(path, hour, split):
    return [p for p in data.load(path) if p["id"] in hour and p["split"] in split]


def train(days_path, hours_path, daily_path, out):
    device = "mps" if torch.backends.mps.is_available() else "cpu"
    hour, runs = hours.load(hours_path), torch.load(daily_path, weights_only=False)
    dev = with_hours(days_path, hour, ("train", "val"))
    fold = np.array([fold_of(p) for p in dev])
    morning = [None] * len(dev)
    for f in range(FOLDS):  # a forecast by the networks that never saw the person, as for a new one
        at = np.flatnonzero(fold == f)
        nets, pops = [evaluate.network(r, device) for r in runs[f::FOLDS]], [to_device(r["pop"], device) for r in runs[f::FOLDS]]
        for i, m in zip(at, mornings([dev[i] for i in at], nets, pops, device)):
            morning[i] = m
    result = {}
    for figure, d in table(dev, hour, morning).items():
        f = fold[d["who"]]
        states = [fit(d, np.flatnonzero(f != k), 10 * s + k) for s in range(SEEDS) for k in range(FOLDS)]
        y = np.zeros((len(f), Q))
        for k in range(FOLDS):
            y[f == k] = forecast(states[k::FOLDS], d["x"][f == k], d["start"][f == k])
        k = [widening(y[r], d["y"][r], d["who"][r]) for r in ((d["t"] >= a) & (d["t"] < b) for a, b in HOURS)]
        result[figure] = {"states": states, "widening": k, "simple": simple_errors(figure, d)}
        report(figure, d, served(figure, y, d, k), result[figure]["simple"])
    torch.save(result, out)


def simple_errors(figure, d):
    """The errors of "so far, and then as usual" at each hour, in the network's units:
    they make a distribution of that guess."""
    out = np.zeros((24, Q))
    for t in range(1, 24):
        k = d["t"] == t
        e, w = d["y"][k] - d["start"][k], 1 / np.bincount(d["who"][k])[d["who"][k]]
        order = np.argsort(e)
        c = np.cumsum(w[order]) / w.sum()
        out[t] = e[order][np.minimum(np.searchsorted(c, LEVELS), len(e) - 1)]
    return out


def crps(q, y):
    e, lv = y[:, None] - q, np.array(LEVELS)
    return 2 * (np.maximum(lv * e, (lv - 1) * e) * level_weights().numpy()).sum(1)


def report(figure, d, q, simple, kind=None):
    """Scores by hour against both simple guesses; the verdict is over all hours."""
    usual = (steps_of if figure == "step_count" else beats_of)(d["start"][:, None] + simple[d["t"]], d["unit"][:, None], d["shift"][:, None])
    guesses = {"the forecast of the morning": d["morning"], "so far, and then as usual": usual}
    rows = []
    for t in (*SHOWN, None):
        k = d["t"] == t if t else d["t"] > 0
        ids = np.unique(d["who"][k])
        P = lambda v: people_mean(v, d["who"][k], ids)
        truth, mine = d["truth"][k], q[k]
        s, inside = P(crps(mine, truth)), P(((truth >= mine[:, LO90]) & (truth <= mine[:, HI90])).astype(float))
        theirs = {n: P(crps(g[k], truth)) for n, g in guesses.items()}
        row = {"metric": figure, "hour": t, "people": len(ids), "mae": float(P(np.abs(truth - mine[:, MID])).mean()), "coverage90": float(inside.mean()),
               "guesses": {n: {"mae": float(P(np.abs(truth - g[k][:, MID])).mean()), "skill": skill_ci(s, theirs[n])} for n, g in guesses.items()}}
        if kind is not None:
            of = {g: kind[ids] == g for g in np.unique(kind[ids])}  # coverage, people, and the gain over the better guess
            row["groups"] = {g: [float(inside[r].mean()), int(r.sum()), float(1 - s[r].mean() / min(v[r].mean() for v in theirs.values()))]
                             for g, r in of.items()}
        rows.append(row)
        print(f"{figure} {t or 'all':>3} n={row['people']:3d} MAE {row['mae']:7.2f} cov {row['coverage90']:.3f} | "
              + " | ".join(f"{n}: MAE {g['mae']:7.2f} gain {100*g['skill'][0]:+.1f}% [{100*g['skill'][1]:+.1f}, {100*g['skill'][2]:+.1f}]" for n, g in row["guesses"].items()))
    return rows


def judge(rows):
    r, why = rows[-1], []
    if r["people"] < MIN_PEOPLE:
        return {"people": r["people"], "served": False, "why": f"only {r['people']} test people"}
    why += [f"does not beat {n}" for n, g in r["guesses"].items() if g["skill"][1] <= 0]
    if not COVERAGE[0] <= r["coverage90"] <= COVERAGE[1]:
        why.append(f"coverage {r['coverage90']:.3f} outside {COVERAGE}")
    bad = [g for g, (c, n, _) in r["groups"].items() if n >= GROUP and not COVERAGE[0] <= c <= COVERAGE[1]]
    if bad:
        why.append("coverage outside the group gate in " + ", ".join(bad))
    bad = [g for g, (_, n, gain) in r["groups"].items() if n >= GROUP and gain <= 0]
    if bad:
        why.append("no better than a simple guess in " + ", ".join(bad))
    return {"people": r["people"], "served": not why, "why": "; ".join(why)}


def locked(days_path, hours_path, daily_path, today_path, out, split="test"):
    device = "mps" if torch.backends.mps.is_available() else "cpu"
    hour, runs, today = hours.load(hours_path), torch.load(daily_path, weights_only=False), torch.load(today_path, weights_only=False)
    people = with_hours(days_path, hour, (split,))
    nets, pops = [evaluate.network(r, device) for r in runs], [to_device(r["pop"], device) for r in runs]
    kind = np.array([p["dataset"] for p in people])
    result = {"rows": [], "gates": {}}
    for figure, d in table(people, hour, mornings(people, nets, pops, device)).items():
        m = today[figure]
        rows = report(figure, d, served(figure, forecast(m["states"], d["x"], d["start"]), d, m["widening"]), m["simple"], kind)
        result["rows"] += rows
        result["gates"][figure] = judge(rows)
        print(figure, result["gates"][figure])
    Path(out).mkdir(parents=True, exist_ok=True)
    (Path(out) / "today.json").write_text(json.dumps(result, indent=1))


if __name__ == "__main__":
    if sys.argv[1] == "train":
        train(*sys.argv[2:6])
    else:
        locked(*sys.argv[2:7], split="val" if "rehearse" in sys.argv else "test")
