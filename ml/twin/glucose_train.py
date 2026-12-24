# SPDX-License-Identifier: AGPL-3.0-only
"""Trains the glucose network. Test people are never read here."""

import argparse
import hashlib
import json
import math
import os
import time

import numpy as np
import torch

import glucose as g
import glucose_data
from model import LEVELS, Twin, level_weights, pinball
from train import by_person

FOLDS = 5
AT = {15: 2, 30: 5, 60: 11, 90: 17, 120: 23}  # minutes ahead: step


def fold_of(p):
    return int(hashlib.sha256(("fold/" + p["id"]).encode()).hexdigest()[:8], 16) % FOLDS


def batches(steps, origins, pop, size=4096):
    for i in range(0, len(origins), size):
        yield steps.window(origins[i : i + size], pop)


def crps(q, w, levels, weights):
    """In mg/dL."""
    s = 2 * (pinball(q, w.y, levels) * weights).sum(-1) * w.scale[:, None, None]
    return torch.where(w.ym, s, torch.nan)


@torch.no_grad()
def score(net, windows, origins, levels, weights):
    s = []
    for w in windows:
        nothing = torch.zeros_like(w.future_z)
        s.append(crps(net(w, nothing, nothing), w, levels, weights))
    return by_person(torch.cat(s), origins)[..., 0]


def train(dev, fold, seed, a, device, log=print):
    torch.manual_seed(seed + fold), np.random.seed(seed + fold)
    rng = np.random.default_rng(seed + fold)
    tr = [p for p in dev if fold_of(p) != fold]
    va = [p for p in dev if fold_of(p) == fold]
    pop = g.population(tr)
    if a.thin:  # half of the people wear a sensor that reads every 15 minutes
        tr = tr + [g.thin(p) for p in tr]
    D, V, slow = g.Steps(tr, device), g.Steps(va, device), g.Steps([g.thin(p) for p in va], device)
    levels, weights = torch.tensor(LEVELS, device=device), level_weights().to(device)
    fitted = g.fit_baselines(batches(D, D.origins(stride=7), pop), device)
    sets = {"all": V.origins(stride=7), "meal": V.origins(meals_only=True), "slow": slow.origins(stride=7)}
    vw = {k: list(batches(slow if k == "slow" else V, o, pop)) for k, o in sets.items()}
    base = {k: by_person(torch.cat([crps(g.quantiles(w, fitted)[..., 2, :], w, levels, weights) for w in vw[k]]), sets[k])[..., 0]
            for k in sets}

    o = D.origins()
    n = np.bincount(o[:, 0], minlength=len(tr)).astype(float)
    prob = (1 / np.sqrt(np.maximum(n, 1)))[o[:, 0]]
    # The people with meals teach more, and are fewer.
    rich = np.array([p["dataset"] in ("but", "bigideas") for p in tr])[o[:, 0]]
    prob = np.where(rich, prob / prob[rich].sum() * a.rich, prob / prob[~rich].sum() * (1 - a.rich))
    cum = np.cumsum(prob / prob.sum())
    net = Twin(g.SHAPE, (fitted[0], fitted[1][:, :, 2]), a.d, a.layers, a.heads, a.dropout).to(device)
    ema = {k: v.detach().clone() for k, v in net.state_dict().items()}
    opt = torch.optim.AdamW(net.parameters(), lr=a.lr, weight_decay=a.decay)
    if a.verbose:
        log(f"fold {fold}: {len(tr)} train, {len(va)} held out, {sum(p.numel() for p in net.parameters())} weights, {len(o)} origins")
    t0, best, out = time.time(), -1e9, None
    for step in range(1, a.steps + 1):
        for grp in opt.param_groups:
            grp["lr"] = a.lr * min(1, step / 300) * 0.5 * (1 + math.cos(math.pi * step / a.steps))
        w = D.window(o[np.minimum(np.searchsorted(cum, rng.random(a.batch)), len(o) - 1)], pop)
        if a.noise:
            w.z[..., 0] += a.noise * torch.randn_like(w.z[..., 0]) * w.m[..., 0]
        gone = torch.rand(a.batch, 1, 1, device=device) < a.drop_meals  # a server may hold no meals
        for t in (w.z, w.m, w.future_z, w.future_m):
            t[..., 1:] = t[..., 1:].masked_fill(gone, 0)
        w.features = g.features(w.z, w.m, w.simple)
        nothing = torch.zeros_like(w.future_z)  # the networks know of no meal to come: meal.py adds it
        net.train()
        q = net(w, nothing, nothing)
        m = w.ym.float()
        loss = ((pinball(q, w.y.clamp(-g.CLIP, g.CLIP), levels) * weights).sum(-1) * m).sum() / m.sum()
        opt.zero_grad(set_to_none=True)
        loss.backward()
        torch.nn.utils.clip_grad_norm_(net.parameters(), 1.0)
        opt.step()
        with torch.no_grad():
            beta = min(0.999, step / (step + 10))
            for k, v in net.state_dict().items():
                ema[k].lerp_(v, 1 - beta)
        if step % a.every == 0 or step == a.steps:
            live = {k: v.clone() for k, v in net.state_dict().items()}
            net.load_state_dict(ema)
            net.eval()
            s = {"all": score(net, vw["all"], sets["all"], levels, weights),
                 "slow": score(net, vw["slow"], sets["slow"], levels, weights),
                 "meal": score(net, vw["meal"], sets["meal"], levels, weights)}
            sk = {k: 1 - np.nanmean(v, 0) / np.nanmean(base[k], 0) for k, v in s.items()}
            main = float(sk["all"].mean())
            if a.verbose:
                log(f"  {step:5d} {time.time()-t0:5.0f}s loss {loss.item():.4f} skill over linear " + " | ".join(
                    f"{k} {v.mean():+.4f} (" + " ".join(f"{v[i]:+.3f}" for i in AT.values()) + ")" for k, v in sk.items()))
            if main > best:
                best = main
                out = {"state": {k: v.cpu().clone() for k, v in ema.items()}, "skill": {k: v.tolist() for k, v in sk.items()}}
            net.load_state_dict(live)
    return {**out, "config": net.config, "pop": pop, "best": best, "baselines": [t.cpu() for t in fitted]}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("data")
    p.add_argument("--out")
    p.add_argument("--device")
    p.add_argument("--folds", default="0,1,2,3,4")
    for k, v in dict(d=64, layers=2, heads=4, batch=512, steps=6000, every=300, seed=1, seeds=2).items():
        p.add_argument(f"--{k}", type=int, default=v)
    for k, v in dict(lr=1e-3, decay=0.05, dropout=0.0, noise=0.0, drop_meals=0.2, rich=0.4).items():
        p.add_argument(f"--{k}", type=float, default=v)
    p.add_argument("--thin", type=int, default=1)
    p.add_argument("--verbose", action="store_true")
    a = p.parse_args()
    if "THREADS" in os.environ:
        torch.set_num_threads(int(os.environ["THREADS"]))
    device = a.device or ("mps" if torch.backends.mps.is_available() else "cuda" if torch.cuda.is_available() else "cpu")
    dev = [s for s in glucose_data.load(a.data) if s["split"] != "test"]
    t = time.time()
    known = g.prior(dev)
    g.acquaint(dev, known)
    # As in train.py: run i held out fold i % FOLDS.
    runs = [train(dev, int(f), a.seed + 100 * s, a, device) for s in range(a.seeds) for f in a.folds.split(",")]
    print(json.dumps({"options": {k: v for k, v in vars(a).items() if k not in ("data", "out")}, "seconds": round(time.time() - t),
                      **{k: round(float(np.mean([r["skill"][k] for r in runs])), 4) for k in runs[0]["skill"]},
                      **{f"{m}min": round(float(np.mean([r["skill"]["all"][i] for r in runs])), 4) for m, i in AT.items()}}))
    if a.out:
        torch.save([{**r, "personal": known} for r in runs], a.out)


if __name__ == "__main__":
    main()
