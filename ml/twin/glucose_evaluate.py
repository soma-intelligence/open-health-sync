# SPDX-License-Identifier: AGPL-3.0-only
"""Calibrates the glucose model on the development people, then opens the
locked test people once.

    python glucose_evaluate.py glucose.npz runs.pt OUT_DIR
"""

import itertools
import json
import sys
from pathlib import Path

import numpy as np
import torch

import glucose as g
import glucose_data
import meal
from glucose_train import AT, FOLDS, batches, fold_of
from model import LEVELS, Twin, level_weights
from stats import (COVERAGE_ALL, COVERAGE_GROUP, GROUP, HI90, LO90, MID, apply_widening, people_mean, skill_ci, widening)

BUCKETS = [(0, 1), (1, 2), (2, 3), (3, 6), (6, 12), (12, 24)]
GOAL = 0.15


def network(run, device):
    # The shipped weights are 16 bit floats, so these are the ones measured.
    s, c = {k: v.half().float() for k, v in run["state"].items()}, run["config"]
    net = Twin(g.SHAPE, (s["linear"], s["spread"]), c["d"], c["layers"], c["heads"])
    net.load_state_dict(s)
    return net.to(device).eval()


@torch.no_grad()
def predict(nets, pops, steps, origins, device):
    """The networks' mean quantiles, what followed, which of it is known, and the
    carbohydrates eaten in the meantime (NaN where nobody logged food). The networks are not told of those."""
    total = None
    for net, pop in zip(nets, pops):
        out, ys, ms, food = [], [], [], []
        for w in batches(steps, origins, pop):
            nothing = torch.zeros_like(w.future_z)
            out.append((net(w, nothing, nothing)[:, :, 0] * w.scale[:, None, None] + w.loc[:, None, None]).cpu())
            ys.append((w.y[:, :, 0] * w.scale[:, None] + w.loc[:, None]).cpu()), ms.append(w.ym[:, :, 0].cpu())
            food.append(torch.where(w.future_m[..., 1] > 0, w.future_z[..., 1] * g.GRAMS[0], torch.nan).cpu())
        q = torch.cat(out)
        total = q if total is None else total + q
    return (total / len(nets)).numpy(), torch.cat(ys).numpy(), torch.cat(ms).numpy(), torch.cat(food).numpy()


def crps(q, y, m):
    wt, lv = level_weights().numpy(), np.array(LEVELS)
    e = y[..., None] - q
    return np.where(m, 2 * (np.maximum(lv * e, (lv - 1) * e) * wt).sum(-1), np.nan)


def main():
    path, runs_path, out = sys.argv[1], sys.argv[2], Path(sys.argv[3])
    out.mkdir(parents=True, exist_ok=True)
    device = "mps" if torch.backends.mps.is_available() else "cpu"
    people = glucose_data.load(path)
    runs = torch.load(runs_path, weights_only=False)
    dev, test = [p for p in people if p["split"] != "test"], [p for p in people if p["split"] == "test"]
    if "rehearse" in sys.argv:  # see evaluate.py
        test = [p for p in dev if fold_of(p) == 0]
    nets, pops = [network(r, device) for r in runs], [r["pop"] for r in runs]
    g.acquaint(dev, runs[0]["personal"]), g.acquaint(test, runs[0]["personal"])

    qs, ys, ms, foods, who = [], [], [], [], []
    for f in range(FOLDS):
        held = [p for p in dev if fold_of(p) == f]
        names = np.array([p["id"] for p in held])
        for S in (g.Steps(held, device), g.Steps([g.thin(p) for p in held], device)):
            o = S.origins(stride=5)
            q, y, m, food = predict(nets[f::FOLDS], pops[f::FOLDS], S, o, device)
            qs.append(q), ys.append(y), ms.append(m), foods.append(food), who.append(names[o[:, 0]])
    q, y, m, food = [np.concatenate(v) for v in (qs, ys, ms, foods)]
    who = np.concatenate(who)
    # A server reads live sensors: their people set the width. With the smooth curves of
    # the others among them, the first steps of a live sensor get intervals too narrow.
    smooth = {p["id"] for p in dev if p["dataset"] in glucose_data.SMOOTHED}
    live = np.array([i not in smooth for i in who])
    who = np.unique(who, return_inverse=True)[1]
    k = np.ones((g.HORIZON, 2), np.float32)
    for a, b in BUCKETS:
        r, h = np.nonzero(m[:, a:b] & live[:, None])
        k[a:b] = widening(q[r, h + a], y[r, h + a], who[r])
    np.save(out / "glucose_widening.npy", k)
    dish = meal.fit(apply_widening(q, k), y, m, food, who)
    (out / "glucose_meal.json").write_text(json.dumps(dish))

    S = g.Steps(test, device)
    pop = g.population(dev)
    D = g.Steps(dev, device)
    fitted = g.fit_baselines(batches(D, D.origins(stride=7), pop), device)
    names = np.array([p["id"] for p in test])
    kind = {p["id"]: p["dataset"] for p in test}
    result = {"test_people": len(set(names)), "rows": [], "people": {
        s: {d: len({p["id"] for p in people if p["dataset"] == d and (p["split"] == "test") == (s == "test")}) for d in glucose_data.DATASETS}
        for s in ("train", "test")}}
    slow = g.Steps([g.thin(p) for p in test], device)
    before = S.origins()
    x = [p["x"] for p in test]
    # Origins 5 to 30 minutes before a meal of 15 g of carbs or more: what is telling the network about it worth?
    ahead = np.array([np.nan_to_num(x[i][t + 1 : t + 7, 1]).max(initial=0) >= 15 for i, t in before])
    every, live, before_meal = "every reading", "live sensors", "before a meal"
    for what, S, o in ((every, S, S.origins(stride=3)), ("15 minute sensor", slow, slow.origins(stride=3)),
                       ("after a meal", S, S.origins(meals_only=True)), (before_meal, S, before[ahead])):
        q, y, m, food = predict(nets, pops, S, o, device)
        q = apply_widening(q, k)
        told = meal.tell(q, food, dish)
        b = np.concatenate([(g.quantiles(w, fitted)[:, :, 0] * w.scale[:, None, None, None] + w.loc[:, None, None, None]).cpu().numpy()
                            for w in batches(S, o, pop)])
        who, ids = names[o[:, 0]], np.unique(names[o[:, 0]])
        P = lambda v: people_mean(v, who, ids)
        err = lambda q: np.where(m, q[..., MID] - y, np.nan)
        s, st = P(crps(q, y, m)), P(crps(told, y, m))
        sb = [P(crps(b[:, :, j], y, m)) for j in range(len(g.NAMES))]
        sq, sq_last, sq_lin, sq_told = [P(err(v) ** 2) for v in (q, b[:, :, 0], b[:, :, 2], told)]
        mard = P(np.where(m, np.abs(q[..., MID] - y) / np.where(m, y, 1), np.nan))
        inside, inside_told = [P(np.where(m, (y >= v[..., LO90]) & (y <= v[..., HI90]), np.nan)) for v in (q, told)]
        of = np.array([kind[i] for i in ids])
        some = [(what, of != "")] + ([(live, ~np.isin(of, glucose_data.SMOOTHED))] if what == every else [])
        for (what, rows), (label, sl) in itertools.product(some, [*((f"{mn} min", slice(i, i + 1)) for mn, i in AT.items()), ("0-120 min", slice(0, 24))]):
            v, data = lambda a: np.nanmean(a[rows][:, sl], 1), of[rows]
            naive = min((0, 1), key=lambda j: np.nanmean(v(sb[j])))
            cov = v(inside)
            result["rows"].append({
                "origins": what, "ahead": label, "people": int(rows.sum()),
                "crps": float(np.nanmean(v(s))), "rmse": float(np.sqrt(np.nanmean(v(sq)))),
                "rmse_last": float(np.sqrt(np.nanmean(v(sq_last)))), "rmse_linear": float(np.sqrt(np.nanmean(v(sq_lin)))),
                "rmse_told": float(np.sqrt(np.nanmean(v(sq_told)))), "mard": float(np.nanmean(v(mard))),
                "best_naive": g.NAMES[naive], "skill_naive": skill_ci(v(s), v(sb[naive])), "skill_linear": skill_ci(v(s), v(sb[2])),
                "skill_told": skill_ci(v(st), v(s)), "coverage90": float(np.nanmean(cov)), "coverage90_told": float(np.nanmean(v(inside_told))),
                "groups": {d: [float(np.nanmean(cov[data == d])), int((data == d).sum()),
                                float(1 - np.nanmean(v(s)[data == d]) / np.nanmean(v(sb[naive])[data == d]))]
                           for d in np.unique(data) if (data == d).sum() >= 5}})
    whole = lambda what: next(r for r in result["rows"] if r["origins"] == what and r["ahead"] == "0-120 min")
    why = []
    for what in (every, live, "15 minute sensor"):
        r = whole(what)
        if r["skill_naive"][1] <= 0:
            why.append(f"{what}: does not beat the best simple guess")
        if not COVERAGE_ALL[0] <= r["coverage90"] <= COVERAGE_ALL[1]:
            why.append(f"{what}: coverage {r['coverage90']:.3f} outside {COVERAGE_ALL}")
        bad = [d for d, (c, p, _) in r["groups"].items() if p >= GROUP and not COVERAGE_GROUP[0] <= c <= COVERAGE_GROUP[1]]
        if bad:
            why.append(f"{what}: coverage outside the group gate in " + ", ".join(bad))
        bad = [d for d, (_, p, gain) in r["groups"].items() if p >= GROUP and gain <= 0]
        if bad:
            why.append(f"{what}: no better than the best simple guess in " + ", ".join(bad))
    r = whole(live)  # the sensors a server reads
    result["gates"] = {"blood_glucose": {"people": r["people"], "served": not why, "why": "; ".join(why),
                                         "beats_linear": r["skill_linear"][1] > 0, "goal_met": r["skill_naive"][0] >= GOAL}}
    # A planned meal is served when telling it makes the forecast better, with an honest interval.
    r, why = whole(before_meal), []
    if r["skill_told"][1] <= 0:
        why.append("telling the meal does not make the forecast better")
    if not COVERAGE_GROUP[0] <= r["coverage90_told"] <= COVERAGE_GROUP[1]:
        why.append(f"coverage {r['coverage90_told']:.3f} outside {COVERAGE_GROUP}")
    result["gates"]["meal_scenario"] = {"people": r["people"], "served": not why, "why": "; ".join(why), "skill": r["skill_told"],
                                        "coverage90": r["coverage90_told"]}
    result["meal"] = dish
    (out / "glucose.json").write_text(json.dumps(result, indent=1))
    ci = lambda s: "n/a" if s is None else f"{100*s[0]:+.1f}% [{100*s[1]:+.1f}, {100*s[2]:+.1f}]"
    for r in result["rows"]:
        print(f"{r['origins']:13s} {r['ahead']:>9s} n={r['people']:3d} RMSE {r['rmse']:5.1f} last {r['rmse_last']:5.1f} lin {r['rmse_linear']:5.1f} "
              f"told {r['rmse_told']:5.1f} MARD {100*r['mard']:4.1f}% naive {ci(r['skill_naive'])} lin {ci(r['skill_linear'])} "
              f"told {ci(r['skill_told'])} cov {r['coverage90']:.3f} told {r['coverage90_told']:.3f}")
    print(result["gates"], *(f"{r['origins']}: {r['groups']}" for r in result["rows"] if r["ahead"] == "0-120 min"), result["meal"], sep="\n")


if __name__ == "__main__":
    main()
