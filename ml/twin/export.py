# SPDX-License-Identifier: AGPL-3.0-only
"""Writes the model files internal/twin embeds, and golden windows for its tests.

    python export.py VERSION daily.pt glucose.pt RESULTS_DIR ../../internal/twin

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
import windows as w
from channels import CHANNELS, NAMES, inverse
from stats import apply_widening
from train import to_device

DAILY = {"history": w.HISTORY, "horizon": w.HORIZON, "min_seen": w.MIN_SEEN, "few": w.FEW, "prior_days": w.PRIOR_DAYS, "clip": w.CLIP,
         "means": list(w.MEANS), "year": w.YEAR, "channels": [asdict(c) for c in CHANNELS]}
GLUCOSE = {"history": g.HISTORY, "horizon": g.HORIZON, "min_seen": g.MIN_SEEN, "prior": g.PRIOR, "clip": g.CLIP,
           "lags": list(g.LAGS), "means": list(g.MEANS), "meals": [list(m) for m in g.MEALS], "grams": list(g.GRAMS), "yesterday": 3, "habit": g.HABIT, "habit_prior": g.HABIT_PRIOR, "fill": g.FILL}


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
    rng, cases = np.random.default_rng(3), []
    typical = dict(resting_heart_rate=(58, 3), hrv_rmssd=(45, 12), heart_rate_mean=(72, 5), respiratory_rate=(15, 1),
                   skin_temperature_deviation=(0, 0.4), sleep_minutes=(430, 60), awake_minutes=(35, 15), deep_minutes=(70, 20),
                   rem_minutes=(95, 25), sleep_midpoint=(3.3, 0.8), step_count=(9000, 3500), active_minutes=(35, 25))
    nets, pops = [evaluate.network(r, "cpu") for r in runs], [to_device(r["pop"], "cpu") for r in runs]
    for days, missing, weekday in ((40, 0.0, 2), (70, 0.3, 4), (400, 0.1, 6), (23, 0.5, 0)):
        x = np.stack([rng.normal(*typical[n], days) for n in NAMES], 1)
        x[:, 6:9] = np.abs(x[:, 6:9])
        x[:, 10] = np.maximum(x[:, 10], 300)
        x[:, 11] = np.abs(x[:, 11])
        x[:, 1] = np.maximum(x[:, 1], 5)
        x[rng.random(x.shape) < missing] = np.nan
        x[0, 0] = 60  # the record starts on its first day with a value
        x = np.round(x, 4)
        D = w.Days([{"x": np.concatenate([x, np.full((w.HORIZON, w.C), np.nan)]).astype(np.float32), "weekday": weekday}], "cpu")
        q = 0
        for net, pop in zip(nets, pops):
            win = D.window(np.array([[0, days - 1]]), pop)
            nothing = torch.zeros_like(win.y)
            with torch.no_grad():
                q = q + (net(win, nothing, nothing) * win.scale[:, None, :, None] + win.loc[:, None, :, None]) / len(nets)
        q = apply_widening(q[0].numpy(), evaluate.widths(k, win.n.numpy())[0])
        cases.append({"days": clean(x), "weekday_first": weekday,
                      "seen": win.n[0].int().tolist(),
                      "quantiles": [[[round(float(v), 5) for v in inverse(n, q[h, c])] for h in (0, 6, 13)] for c, n in enumerate(NAMES)]})
    return {"ahead": [0, 6, 13], "cases": cases}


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
        S = g.Steps([{"x": np.concatenate([x, np.full((g.HORIZON, 4), np.nan)]).astype(np.float32), "slot": slot}], "cpu")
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
    version, daily_pt, glucose_pt, results, out = sys.argv[1], sys.argv[2], sys.argv[3], Path(sys.argv[4]), Path(sys.argv[5])
    runs = torch.load(daily_pt, weights_only=False)
    k = np.load(results / "daily_widening.npy")
    r = json.loads((results / "daily.json").read_text())
    metrics = [verdict(c.name, c.unit, r["gates"][c.name], r["rows"]) for c in CHANNELS]
    write(out / "daily.bin", version, runs, k, metrics, DAILY)
    (out / "testdata/daily_golden.json").write_text(json.dumps(golden_daily(runs, k)))
    runs = torch.load(glucose_pt, weights_only=False)
    k = np.load(results / "glucose_widening.npy")
    r = json.loads((results / "glucose.json").read_text())
    rows = [x for x in r["rows"] if x["origins"] == "every reading"]
    dish = json.loads((results / "glucose_meal.json").read_text())
    scenario = r["gates"]["meal_scenario"]
    write(out / "glucose.bin", version, runs, k, [verdict("blood_glucose", "mg/dL", r["gates"]["blood_glucose"], rows),
                                                  verdict("meal_scenario", "mg/dL", scenario, [{"skill_naive": scenario["skill"]}])], GLUCOSE, meal=dish)
    (out / "testdata/glucose_golden.json").write_text(json.dumps(golden_glucose(runs, k, dish)))


if __name__ == "__main__":
    main()
