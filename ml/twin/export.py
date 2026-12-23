# SPDX-License-Identifier: AGPL-3.0-only
"""Writes the model files internal/twin embeds, and golden windows for its tests.

    python export.py VERSION daily.pt today.pt glucose.pt RESULTS_DIR ../../internal/twin

The golden windows are invented people: no row of a dataset leaves ml/twin.
"""

import json
import struct
import sys
from dataclasses import asdict
from pathlib import Path

import numpy as np
import torch

import evaluate
import glucose as g
import glucose_evaluate
import meal
import personal
import today
import windows as w
from channels import CHANNELS, INDEX, NAMES, NIGHT, inverse
from stats import apply_widening
from train import to_device

DAILY = {"history": w.HISTORY, "horizon": w.HORIZON, "min_seen": w.MIN_SEEN, "few": w.FEW, "prior_days": w.PRIOR_DAYS, "clip": w.CLIP,
         "means": list(w.MEANS), "year": w.YEAR, "speeds": list(w.SPEEDS), "speed_prior": w.SPEED_PRIOR,
         "channels": [asdict(c) for c in CHANNELS]}
GLUCOSE = {"history": g.HISTORY, "horizon": g.HORIZON, "min_seen": g.MIN_SEEN, "prior": g.PRIOR, "clip": g.CLIP,
           "lags": list(g.LAGS), "means": list(g.MEANS), "meals": [list(m) for m in g.MEALS], "grams": list(g.GRAMS), "yesterday": 3, "habit": g.HABIT, "habit_prior": g.HABIT_PRIOR, "fill": g.FILL,
           "own_lags": list(personal.LAGS), "own_unit": personal.UNIT, "own_level": personal.LEVEL_DAYS, "own_wait": personal.WAIT}
TODAY = {"back": today.BACK, "few": today.FEW, "root": today.ROOT, "beats": today.BEATS, "waves": today.WAVES, "hours": [list(h) for h in today.HOURS]}


def write(path, version, runs, widening, metrics, constants, **more):
    nets, body = [], b""
    for r in runs:
        tensors = []
        for name, t in r["state"].items():
            tensors.append({"name": name, "shape": list(t.shape)})
            body += t.half().numpy().astype("<f2").tobytes()
        pop = {k: np.asarray(v).astype(float).tolist() for k, v in r["pop"].items()}
        nets.append({"config": r["config"], "population": pop, "tensors": tensors})
    head = json.dumps({"version": version, "networks": nets, "widening": np.asarray(widening, float).ravel().tolist(),
                       "metrics": metrics, "constants": constants, **more}, separators=(",", ":")).encode()
    path.write_bytes(b"OHSTWIN1" + struct.pack("<I", len(head)) + head + body)
    print(path, len(head) + len(body) + 12, "bytes")


def verdict(name, unit, gate, rows):
    skill = next((r["skill_naive"][0] for r in reversed(rows) if r.get("metric", name) == name), 0.0)
    out = {"name": name, "unit": unit, "served": gate["served"], "skill": round(skill, 4)}
    return out if gate["served"] else {**out, "why": gate["why"]}


def clean(a):
    return [[None if not np.isfinite(v) else round(float(v), 6) for v in row] for row in a]


def golden_daily(runs, k):
    """The last day of each case is today: its activity is there to be ignored, and
    its night is known, unknown, or known in part."""
    rng, cases = np.random.default_rng(3), []
    typical = dict(resting_heart_rate=(58, 3), hrv_rmssd=(45, 12), heart_rate_mean=(72, 5), respiratory_rate=(15, 1),
                   skin_temperature_deviation=(0, 0.4), sleep_minutes=(430, 60), awake_minutes=(35, 15), deep_minutes=(70, 20),
                   rem_minutes=(95, 25), sleep_midpoint=(3.3, 0.8), step_count=(9000, 3500), active_minutes=(35, 25))
    nets, pops = [evaluate.network(r, "cpu") for r in runs], [to_device(r["pop"], "cpu") for r in runs]
    for days, missing, weekday, gone in ((41, 0.0, 2, []), (70, 0.3, 4, NIGHT), (400, 0.1, 6, NIGHT[:2]), (23, 0.5, 0, [])):
        x = np.stack([rng.normal(*typical[n], days) for n in NAMES], 1)
        x[:, 6:9] = np.abs(x[:, 6:9])
        x[:, 10] = np.maximum(x[:, 10], 300)
        x[:, 11] = np.abs(x[:, 11])
        x[:, 1] = np.maximum(x[:, 1], 5)
        x[rng.random(x.shape) < missing] = np.nan
        x[0, 0] = 60  # the record starts on its first day with a value
        x[-1, gone] = np.nan
        x = np.round(x, 4)
        D = w.Days([{"x": np.concatenate([x, np.full((w.HORIZON, w.C), np.nan)]).astype(np.float32), "weekday": weekday}], "cpu")
        runs_of = {}
        for row in (days - 1, days - 2):  # from this morning, and from the evening before with the day's activity told
            q = 0
            for net, pop in zip(nets, pops):
                win = D.window(np.array([[0, row]]), pop)
                given = w.first_day(win) * win.future_seen.float() * (row == days - 2)
                with torch.no_grad():
                    q = q + (net(win, win.y * given, given) * win.scale[:, None, :, None] + win.loc[:, None, :, None]) / len(nets)
            runs_of[row] = apply_widening(q[0].numpy(), evaluate.widths(k, win.n.numpy())[0]), win.n[0].int().tolist()
        known = np.isfinite(x[-1])
        use = [runs_of[days - 2 if c in NIGHT and not known[c] else days - 1] for c in range(w.C)]
        cases.append({"days": clean(x), "weekday_first": weekday,
                      "from": [int(c in NIGHT and known[c]) for c in range(w.C)], "seen": [u[1][c] for c, u in enumerate(use)],
                      "quantiles": [[[round(float(v), 5) for v in inverse(n, use[c][0][h, c])] for h in (0, 6, 13)] for c, n in enumerate(NAMES)]})
    return {"ahead": [0, 6, 13], "cases": cases}


def golden_today(models):
    """Invented days, at a full hour and in the middle of one."""
    rng, out = np.random.default_rng(4), []
    walk = np.r_[np.zeros(7), 300, 900, 500, 400, 700, 900, 500, 400, 400, 600, 1200, 900, 500, 300, 200, 100, 20]
    beat = np.r_[np.full(7, 54), 66, 78, 74, 72, 75, 78, 74, 72, 72, 75, 82, 78, 72, 68, 65, 62, 58]
    levels = np.linspace(-1.9, 1.9, len(today.LEVELS))
    for t, days, lost in ((12.0, 28, 0.0), (17.4, 9, 0.2), (3.75, 5, 0.1), (22.05, 14, 0.3)):
        steps, beats = np.round(walk * rng.gamma(2, 0.5, (days + 1, 24)), 1), np.round(beat + rng.normal(0, 4, (days + 1, 24)), 2)
        steps[rng.random(steps.shape) < lost / 2], beats[rng.random(beats.shape) < lost] = np.nan, np.nan
        same = (np.arange(days, 0, -1) % 7) == 0
        q = {"step_count": 85 + 14 * levels, "heart_rate_mean": 70 + 3 * levels}
        x, start, unit, so_far = today.step_facts(steps[-1], steps[:-1], same, t, q["step_count"])
        facts = {"step_count": (x, start, unit, so_far), "heart_rate_mean": today.beat_facts(beats[-1], beats[:-1], t, q["heart_rate_mean"])}
        hour = int(t)
        steps[-1, hour] *= t - hour  # the hour in progress holds only the steps taken in it
        steps[-1, hour + 1 :], beats[-1, hour + 1 :] = 9999, 199  # not read
        for figure, v in (("step_count", steps), ("heart_rate_mean", beats)):
            x, start, unit, shift = facts[figure]
            m = models[figure]
            y = today.forecast(m["states"], np.array([x], np.float32), np.array([start], np.float32))
            d = {"t": np.array([hour]), "unit": np.array([unit]), "shift": np.array([shift])}
            out.append({"metric": figure, "at": t, "first": [round(float(a), 5) for a in q[figure]], "day": clean(v[-1:])[0], "past": clean(v[:-1]),
                        "same_weekday": same.tolist(), "quantiles": [round(float(a), 4) for a in today.served(figure, y, d, m["widening"])[0]]})
    return {"cases": out}


def golden_glucose(runs, k, dish):
    rng, cases = np.random.default_rng(5), []
    nets, pops = [glucose_evaluate.network(r, "cpu") for r in runs], [r["pop"] for r in runs]
    for steps, missing, slot, food, planned in ((100, 0.0, 40, False, False), (900, 0.2, 100, True, False), (700, 0.05, 250, True, True), (300, 3, 0, True, False), (4032, 0.3, 17, True, False)):
        t = np.arange(steps)
        x = np.full((steps, 4), np.nan)
        x[:, 0] = 100 + 12 * np.sin(t / 30) + rng.normal(0, 3, steps)
        gone = (steps - 1 - t) % 3 > 0 if missing == 3 else rng.random(steps) < missing  # 3: a reading every 15 minutes
        x[gone, 0] = np.nan
        x[-1, 0] = 104
        if food:
            x[:, 1:4] = 0
            for at in range(20, steps, 70):
                x[at, 1:4] = rng.uniform(5, 70, 3)
            x[-9, 1:4] = 60, 20, 15
        x = np.round(x, 4)
        p = {"x": x.astype(np.float32), "slot": slot}
        mine = np.concatenate([g.own(p, runs[0]["personal"], now=True), np.full((g.HORIZON, g.HORIZON, 2), np.nan)])
        S = g.Steps([{**p, "x": np.concatenate([x, np.full((g.HORIZON, 4), np.nan)]).astype(np.float32), "own": mine}], "cpu")
        q = 0
        for net, pop in zip(nets, pops):
            win = S.window(np.array([[0, steps - 1]]), pop)
            nothing = torch.zeros_like(win.future_z)
            with torch.no_grad():
                q = q + (net(win, nothing, nothing)[0, :, 0].numpy() * win.scale.item() + win.loc.item()) / len(nets)
        q = apply_widening(q, k)
        if planned:
            carbs = np.zeros((1, g.HORIZON))
            carbs[0, 3] = 75
            q = meal.tell(q[None], carbs, dish)[0]
        cases.append({"steps": clean(x), "slot_first": slot, "meal": {"ahead": 3, "carbs": 75} if planned else None,
                      "quantiles": [[round(float(v), 4) for v in q[h]] for h in (0, 5, 11, 23)]})
    return {"ahead": [0, 5, 11, 23], "cases": cases}


def main():
    version, daily_pt, today_pt, glucose_pt, results, out = *sys.argv[1:5], Path(sys.argv[5]), Path(sys.argv[6])
    runs = torch.load(daily_pt, weights_only=False)
    k = np.load(results / "daily_widening.npy")
    r = json.loads((results / "daily.json").read_text())
    metrics = [verdict(c.name, c.unit, r["gates"][c.name], r["rows"]) for c in CHANNELS]
    write(out / "daily.bin", version, runs, k, metrics, DAILY)
    (out / "testdata/daily_golden.json").write_text(json.dumps(golden_daily(runs, k)))
    models = torch.load(today_pt, weights_only=False)
    r = json.loads((results / "today.json").read_text())
    rows = {x["metric"]: [{"skill_naive": [min(v["skill"][0] for v in x["guesses"].values())]}] for x in r["rows"]}
    write(out / "today.bin", version, [{"state": s, "config": {}, "pop": {}} for f in today.FIGURES for s in models[f]["states"]],
          [models[f]["widening"] for f in today.FIGURES], [verdict(f, CHANNELS[INDEX[f]].unit, r["gates"][f], rows[f]) for f in today.FIGURES], TODAY)
    (out / "testdata/today_golden.json").write_text(json.dumps(golden_today(models)))
    runs = torch.load(glucose_pt, weights_only=False)
    k = np.load(results / "glucose_widening.npy")
    r = json.loads((results / "glucose.json").read_text())
    rows = [x for x in r["rows"] if x["origins"] == "every reading"]
    dish = json.loads((results / "glucose_meal.json").read_text())
    scenario = r["gates"]["meal_scenario"]
    write(out / "glucose.bin", version, runs, k, [verdict("blood_glucose", "mg/dL", r["gates"]["blood_glucose"], rows),
                                                  verdict("meal_scenario", "mg/dL", scenario, [{"skill_naive": scenario["skill"]}])], GLUCOSE, meal=dish,
          personal={k: np.asarray(v).astype(float).tolist() for k, v in runs[0]["personal"].items()})
    (out / "testdata/glucose_golden.json").write_text(json.dumps(golden_glucose(runs, k, dish)))


if __name__ == "__main__":
    main()
