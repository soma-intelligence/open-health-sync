# SPDX-License-Identifier: AGPL-3.0-only
"""Calibrates the daily model on the development people, then opens the locked
test people once and writes what it finds.

    python evaluate.py days.npz runs.pt OUT_DIR
"""

import json
import sys
from pathlib import Path

import numpy as np
import torch

import baselines
import data
from channels import CHANNELS, NAMES, PLAN, inverse
from model import LEVELS, Twin, level_weights
from stats import (COVERAGE_ALL, COVERAGE_GROUP, GROUP, HI90, LO90, MID, apply_widening, people_mean, skill_ci, widening)
from train import FOLDS, batches, fold_of, speeds
from windows import C, FEW, HORIZON, SHAPE, Days, first_day, population, to_device

BUCKETS = [(0, 1), (1, 3), (3, 7), (7, 14)]  # days ahead 1, 2-3, 4-7, 8-14
GOAL = 0.15
MIN_PEOPLE = 15  # people a metric needs in the test set to be judged


def network(run, device):
    # The shipped weights are 16 bit floats, so these are the ones measured.
    s, c = {k: v.half().float() for k, v in run["state"].items()}, run["config"]
    net = Twin(SHAPE, (s["linear"], s["spread"]), c["d"], c["layers"], c["heads"])
    net.load_state_dict(s)
    return net.to(device).eval()


@torch.no_grad()
def predict(nets, pops, days, origins, device, plan=None, evening=False):
    """Mean of the networks' quantiles, in the channel's own space (log, sqrt or
    plain), with the targets, the masks and the days each channel was seen. plan
    names the channels told in advance; in the evening, the activity of the first
    day ahead is known and the night after it is not."""
    q_sum = None
    for net, pop in zip(nets, pops):
        out, ys, ms, ns = [], [], [], []
        for w in batches(days, origins, pop):
            given = torch.zeros_like(w.y)
            if plan is not None:
                given[..., plan] = w.future_seen[..., plan].float()
            if evening:
                given = first_day(w) * w.future_seen.float()
            q = net(w, w.y * given, given)
            out.append((q * w.scale[:, None, :, None] + w.loc[:, None, :, None]).cpu())
            ys.append(w.raw.cpu()), ms.append(w.ym.cpu()), ns.append(w.n.cpu())
        q = torch.cat(out)
        q_sum = q if q_sum is None else q_sum + q
    return (q_sum / len(nets)).numpy(), torch.cat(ys).numpy(), torch.cat(ms).numpy(), torch.cat(ns).numpy()


def widths(k, seen):
    """The widening of each window: k is (few days or not, H, C, 2), seen (rows, C)."""
    return np.where((seen < FEW)[:, None, :, None], k[0], k[1])


def native_crps(q, y, m):
    """CRPS in the channel's unit: quantiles survive a monotone transform."""
    wt, lv = level_weights().numpy(), np.array(LEVELS)
    out = np.full(y.shape, np.nan, np.float32)
    err = np.full(y.shape, np.nan, np.float32)
    for i, n in enumerate(NAMES):
        qi, yi = inverse(n, q[:, :, i]), inverse(n, y[:, :, i])
        e = yi[..., None] - qi
        out[:, :, i] = np.where(m[:, :, i], 2 * (np.maximum(lv * e, (lv - 1) * e) * wt).sum(-1), np.nan)
        err[:, :, i] = np.where(m[:, :, i], np.abs(yi - qi[..., MID]), np.nan)
    return out, err


def main():
    days_path, runs_path, out = sys.argv[1], sys.argv[2], Path(sys.argv[3])
    out.mkdir(parents=True, exist_ok=True)
    device = "mps" if torch.backends.mps.is_available() else "cpu"
    people = data.load(days_path)
    runs = torch.load(runs_path, weights_only=False)
    dev = [p for p in people if p["split"] != "test"]
    # A rehearsal runs the same code on people the networks saw: it checks the
    # program, not the model, and leaves the locked people alone.
    test = [p for p in people if p["split"] == ("val" if "rehearse" in sys.argv else "test")]
    nets = [network(r, device) for r in runs]
    pops = [to_device(r["pop"], device) for r in runs]

    # Calibration: every development person is forecast by the networks that did not train on them.
    qs, ys, ms, ns, who, at = [], [], [], [], [], 0
    for f in range(FOLDS):
        held = [p for p in dev if fold_of(p) == f]
        D = Days(held, device)
        o = D.origins(stride=5)
        q, y, m, n = predict(nets[f::FOLDS], pops[f::FOLDS], D, o, device)
        qs.append(q), ys.append(y), ms.append(m), ns.append(n), who.append(o[:, 0] + at)
        at += len(held)
    q, y, m, seen, who = [np.concatenate(v) for v in (qs, ys, ms, ns, who)]
    k = np.ones((2, HORIZON, C, 2), np.float32)
    for c in range(C):
        for a, b in BUCKETS:
            # Everybody first; then those with few days apart, and those with many.
            for rows, into in ((seen[:, c] >= 0, (0, 1)), (seen[:, c] < FEW, (0,)), (seen[:, c] >= FEW, (1,))):
                r, h = np.nonzero(m[:, a:b, c] & rows[:, None])
                if len(np.unique(who[r])) >= 10:
                    for i in into:
                        k[i, a:b, c] = widening(q[r, h + a, c], y[r, h + a, c], who[r])
    np.save(out / "daily_widening.npy", k)

    # The locked people.
    T = Days(test, device)
    o = T.origins(stride=3)
    ids = np.unique(o[:, 0])
    q, y, m, seen = predict(nets, pops, T, o, device)
    q = apply_widening(q, widths(k, seen))
    told = apply_widening(predict(nets, pops, T, o, device, plan=PLAN)[0], widths(k, seen))
    evening = apply_widening(predict(nets, pops, T, o, device, evening=True)[0], widths(k, seen))
    D, pop = Days(dev, device), population(dev)
    pop = to_device({**pop, "speeds": speeds(D, pop, device)}, device)
    fitted = baselines.fit(batches(D, D.origins(stride=5), pop), device)
    b = np.concatenate([(baselines.quantiles(w, fitted) * w.scale[:, None, :, None, None] + w.loc[:, None, :, None, None]).cpu().numpy()
                        for w in batches(T, o, pop)])
    score, err = native_crps(q, y, m)
    s_told, _ = native_crps(told, y, m)
    s_evening, e_evening = native_crps(evening, y, m)
    held = np.where(m, (y >= evening[..., LO90]) & (y <= evening[..., HI90]), np.nan)
    base = [native_crps(b[..., j, :], y, m) for j in range(len(baselines.NAMES))]
    inside = np.where(m, (y >= q[..., LO90]) & (y <= q[..., HI90]), np.nan)

    P = lambda v: people_mean(v, o[:, 0], ids)
    pm, pe, pt, pc = P(score), P(err), P(s_told), P(inside)
    ps, pse, psc = P(s_evening), P(e_evening), P(held)
    pb, pbe = [P(s) for s, _ in base], [P(e) for _, e in base]
    dataset = np.array([test[i]["dataset"] for i in ids])
    naive = [baselines.NAMES.index(n) for n in ("last value", "7 day mean", "same weekday")]
    lin = baselines.NAMES.index("linear")
    rows, gates = [], {}
    for c, ch in enumerate(CHANNELS):
        n = int(np.isfinite(pm[:, :, c]).any(1).sum())
        if n < MIN_PEOPLE:
            gates[ch.name] = {"people": n, "served": False, "why": f"only {n} test people"}
            continue
        for a, e in [*BUCKETS, (0, HORIZON)]:
            v = lambda x: np.nanmean(x[:, a:e, c], 1) if e - a > 1 else x[:, a, c]
            with np.errstate(all="ignore"):
                best = min(naive, key=lambda j: np.nanmean(v(pb[j])))
                cov = v(pc)
                row = {"metric": ch.name, "unit": ch.unit, "days": f"{a+1}-{e}" if e - a > 1 else str(a + 1), "people": n,
                       "crps": float(np.nanmean(v(pm))), "mae": float(np.nanmean(v(pe))),
                       "best_naive": baselines.NAMES[best], "naive_mae": float(np.nanmean(v(pbe[best]))),
                       "skill_naive": skill_ci(v(pm), v(pb[best])), "skill_linear": skill_ci(v(pm), v(pb[lin])),
                       "coverage90": float(np.nanmean(cov)),
                       "groups": {d: [float(np.nanmean(cov[dataset == d])), int(np.isfinite(cov[dataset == d]).sum()),
                                      float(1 - np.nanmean(v(pm)[dataset == d]) / np.nanmean(v(pb[best])[dataset == d]))]
                                  for d in np.unique(dataset) if np.isfinite(cov[dataset == d]).sum() >= 5},
                       "evening": {"mae": float(np.nanmean(v(pse))), "skill_naive": skill_ci(v(ps), v(pb[best])),
                                   "coverage90": float(np.nanmean(v(psc)))} if ch.night else None,
                       "skill_told": None if ch.plan else skill_ci(v(pt), v(pm))}
            rows.append(row)
        r = rows[-1]
        why = []
        if r["skill_naive"][1] <= 0:
            why.append("does not beat the best simple guess")
        if not COVERAGE_ALL[0] <= r["coverage90"] <= COVERAGE_ALL[1]:
            why.append(f"coverage {r['coverage90']:.3f} outside {COVERAGE_ALL}")
        # A night that is not on record yet is forecast from the evening before, and served too.
        if ch.night and r["evening"]["skill_naive"][1] <= 0:
            why.append("does not beat the best simple guess from the evening before")
        if ch.night and not COVERAGE_ALL[0] <= r["evening"]["coverage90"] <= COVERAGE_ALL[1]:
            why.append(f"coverage {r['evening']['coverage90']:.3f} outside {COVERAGE_ALL} from the evening before")
        bad = [d for d, (g, p, _) in r["groups"].items() if p >= GROUP and not COVERAGE_GROUP[0] <= g <= COVERAGE_GROUP[1]]
        if bad:
            why.append("coverage outside the group gate in " + ", ".join(bad))
        bad = [d for d, (_, p, gain) in r["groups"].items() if p >= GROUP and gain <= 0]
        if bad:
            why.append("no better than the best simple guess in " + ", ".join(bad))
        gates[ch.name] = {"people": n, "served": not why, "why": "; ".join(why), "beats_linear": r["skill_linear"][1] > 0,
                          "goal_met": r["skill_naive"][0] >= GOAL}
    result = {"test_people": len(ids), "test_origins": len(o), "rows": rows, "gates": gates,
              "people": {s: {d: sum(p["dataset"] == d and p["split"] in s.split("+") for p in people) for d in data.DATASETS}
                         for s in ("train+val", "test")}}
    (out / "daily.json").write_text(json.dumps(result, indent=1))
    ci = lambda s: "n/a" if s is None else f"{100*s[0]:+.1f}% [{100*s[1]:+.1f}, {100*s[2]:+.1f}]"
    for r in rows:
        print(f"{r['metric'][:26]:26s} {r['days']:>5s} n={r['people']:3d} MAE {r['mae']:8.2f} (naive {r['naive_mae']:8.2f}) "
              f"naive {ci(r['skill_naive'])} linear {ci(r['skill_linear'])} cov {r['coverage90']:.3f} "
              + (f"evening {ci(r['evening']['skill_naive'])} cov {r['evening']['coverage90']:.3f} " if r["evening"] else "") + f"told {ci(r['skill_told'])}")
    for g, v in gates.items():
        print(g, v)


if __name__ == "__main__":
    main()
