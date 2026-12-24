# SPDX-License-Identifier: AGPL-3.0-only
"""Trains the network. Test people are never read here."""

import argparse
import hashlib
import json
import math
import os
import time
import warnings

import numpy as np
import torch

import baselines
import data
from channels import INDEX, NAMES
from model import LEVELS, Twin, level_weights, pinball
from windows import C, HISTORY, SHAPE, SPEEDS, Days, follow, plans, population, to_device

FOLDS = 5
PARTS = (0.0, 0.25, 0.5, 0.75, 1.0)
MAIN = ["resting_heart_rate", "hrv_rmssd", "heart_rate_mean", "sleep_minutes", "step_count"]


def fold_of(p):
    return int(hashlib.sha256(("fold/" + p["id"]).encode()).hexdigest()[:8], 16) % FOLDS


def batches(days, origins, pop, size=2048, **kw):
    for i in range(0, len(origins), size):
        yield days.window(origins[i : i + size], pop, **kw)


@torch.no_grad()
def crps(q, w, levels, weights):
    """B, H, C: the CRPS in units of the person's own spread, NaN where unknown."""
    s = 2 * (pinball(q, w.y, levels) * weights).sum(-1)
    return torch.where(w.ym, s, torch.nan)


def by_person(score, origins):
    """People x H x C means of the scores."""
    s = score.cpu().numpy()
    with warnings.catch_warnings():
        warnings.simplefilter("ignore", RuntimeWarning)  # a person without the channel
        return np.stack([np.nanmean(s[origins[:, 0] == i], 0) for i in np.unique(origins[:, 0])])


def skill(model_scores, base_scores):
    """1 - model / baseline of the people's mean score, per H and C."""
    with np.errstate(all="ignore"):
        return 1 - np.nanmean(model_scores, 0) / np.nanmean(base_scores, 0)


def speeds(D, pop, device):
    """The mean squared error a day ahead of a level that follows at each speed."""
    pop = to_device({**pop, "speeds": np.ones((C, len(SPEEDS)), np.float32)}, device)
    total = n = 0
    for w in batches(D, D.origins(stride=9, first=40), pop):
        _, sq, days = follow(w.z, w.m)
        enough = (days >= 20).float()
        total, n = total + (sq / days.clamp(min=1) * enough).sum(0), n + enough.sum(0)
    return (total / n.clamp(min=1)).cpu().numpy()


def train(dev, fold, seed, a, device, log=print):
    torch.manual_seed(seed + fold), np.random.seed(seed + fold)
    rng = np.random.default_rng(seed + fold)
    tr = [p for p in dev if fold_of(p) != fold]
    va = [p for p in dev if fold_of(p) == fold]
    pop_np = population(tr)
    D, V = Days(tr, device), Days(va, device)
    pop_np["speeds"] = speeds(D, pop_np, device)
    pop = to_device(pop_np, device)
    levels, weights = torch.tensor(LEVELS, device=device), level_weights().to(device)
    fitted = baselines.fit(batches(D, D.origins(stride=5), pop), device)
    vo = V.origins(stride=5)
    vw = list(batches(V, vo, pop))
    base = by_person(torch.cat([crps(baselines.quantiles(w, fitted)[..., 5, :], w, levels, weights) for w in vw]), vo)

    # Every person counts by the square root of their days, and half of the
    # batch comes from the small datasets, which hold the heart's channels.
    o = D.origins()
    big = np.array([p["dataset"] == "nethealth" for p in tr])
    n = np.bincount(o[:, 0], minlength=len(tr)).astype(float)
    pw = np.where(n > 0, 1 / np.sqrt(np.maximum(n, 1)), 0)
    prob = pw[o[:, 0]]
    b = big[o[:, 0]]
    prob = np.where(b, prob / prob[b].sum() * (1 - a.small), prob / prob[~b].sum() * a.small)
    cum = np.cumsum(prob / prob.sum())

    net = Twin(SHAPE, (fitted[0], fitted[1][:, :, -1]), a.d, a.layers, a.heads, a.dropout).to(device)
    ema = {k: v.detach().clone() for k, v in net.state_dict().items()}
    opt = torch.optim.AdamW(net.parameters(), lr=a.lr, weight_decay=a.decay)
    # Channels few people have are learned by heart first, so they weigh less.
    many = np.array([sum(np.isfinite(p["x"][:, i]).any() for p in tr) for i in range(C)])
    cw = torch.tensor([(1.0 if x in MAIN else 0.3) * (1.0 if many[i] > 400 else a.rare) for i, x in enumerate(NAMES)],
                      device=device, dtype=torch.float32)
    if a.verbose:
        log(f"fold {fold}: {len(tr)} train, {len(va)} held out, {sum(p.numel() for p in net.parameters())} weights")
    t0, best, best_state = time.time(), -1e9, None
    for step in range(1, a.steps + 1):
        lr = a.lr * min(1, step / 300) * 0.5 * (1 + math.cos(math.pi * step / a.steps))
        for g in opt.param_groups:
            g["lr"] = lr
        pick = o[np.minimum(np.searchsorted(cum, rng.random(a.batch)), len(o) - 1)]
        keep = torch.tensor(np.where(rng.random(a.batch) < 0.3, rng.integers(10, HISTORY + 1, a.batch), HISTORY), device=device)
        hide = torch.tensor(rng.random(a.batch) < a.hide, device=device)
        w = D.window(pick, pop, keep=keep, hide=hide)
        if a.noise:
            w.z = w.z + a.noise * torch.randn_like(w.z) * w.m
        if a.drop_channel:  # a server rarely holds every channel
            gone = torch.rand(a.batch, 1, C, device=device) < a.drop_channel
            w.z, w.m = w.z.masked_fill(gone, 0), w.m.masked_fill(gone, 0)
        plan, given = plans(w, a.plan, a.eve)
        net.train()
        q = net(w, plan, given)
        m = (w.ym & (given == 0)).float()
        loss_c = ((pinball(q, w.y, levels) * weights).sum(-1) * m).sum((0, 1)) / m.sum((0, 1)).clamp(min=1)
        loss = (loss_c * cw).sum()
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
            with torch.no_grad():
                s = by_person(torch.cat([crps(net(w, torch.zeros_like(w.y), torch.zeros_like(w.y)), w, levels, weights) for w in vw]), vo)
            sk = skill(s, base)
            main = float(np.nanmean([np.nanmean(sk[:, INDEX[c]]) for c in MAIN]))
            if a.verbose:
                log(f"  {step:5d} {time.time()-t0:5.0f}s loss {loss.item():.4f} skill over linear {main:+.4f} | "
                    + " ".join(f"{c[:9]} {np.nanmean(sk[:, INDEX[c]]):+.3f}" for c in MAIN))
            if main > best:
                best, best_state, best_skill = main, {k: v.cpu().clone() for k, v in ema.items()}, sk
            net.load_state_dict(live)
    return {"state": best_state, "config": net.config, "pop": pop_np, "skill": best_skill, "best": best,
            "baselines": [t.cpu() for t in fitted]}


@torch.no_grad()
def temper(runs, dev, device):
    """How much of the network's correction to keep, per channel.

    A channel few people have teaches the network little, and a correction
    learned from little can be worse than none. Each network forecasts the
    people it did not train on with a part of its correction, and the part with
    the smallest error is written into the weights: 0 is the linear baseline."""
    levels, weights = torch.tensor(LEVELS, device=device), level_weights().to(device)
    error = []
    for f, r in enumerate(runs):
        c, s = r["config"], r["state"]
        V, pop = Days([p for p in dev if fold_of(p) == f], device), to_device(r["pop"], device)
        o = V.origins(stride=5)
        windows = list(batches(V, o, pop))
        net = Twin(SHAPE, (s["linear"], s["spread"]), c["d"], c["layers"], c["heads"]).to(device).eval()
        of_part = []
        for part in PARTS:
            net.load_state_dict(tempered(s, [part] * C))
            score = torch.cat([crps(net(w, torch.zeros_like(w.y), torch.zeros_like(w.y)), w, levels, weights) for w in windows])
            with warnings.catch_warnings():
                warnings.simplefilter("ignore", RuntimeWarning)
                of_part.append(np.nanmean(by_person(score, o), 1))
        error.append(np.stack(of_part, 1))  # people, part, channel
    keep = [PARTS[i] for i in np.nanmean(np.concatenate(error), 0).argmin(0)]
    for r in runs:
        r["state"] = tempered(r["state"], keep)
    return dict(zip(NAMES, keep))


def tempered(state, keep):
    k = torch.tensor(keep, dtype=torch.float32).repeat_interleave(3)  # the head holds three corrections per channel
    return {**state, "head.weight": state["head.weight"] * k[:, None], "head.bias": state["head.bias"] * k}


def options(argv=None):
    p = argparse.ArgumentParser()
    p.add_argument("days")
    p.add_argument("--out")
    p.add_argument("--device")
    p.add_argument("--folds", default="0,1,2,3,4")
    for k, v in dict(d=64, layers=2, heads=4, batch=512, steps=1500, every=150, seed=1, seeds=2).items():
        p.add_argument(f"--{k}", type=int, default=v)
    for k, v in dict(lr=1e-3, decay=0.1, dropout=0.2, noise=0.1, plan=0.3, eve=0.1, hide=0.1, drop_channel=0.1, small=0.25, rare=0.1).items():
        p.add_argument(f"--{k}", type=float, default=v)
    p.add_argument("--verbose", action="store_true")
    return p.parse_args(argv)


def main():
    a = options()
    if "THREADS" in os.environ:
        torch.set_num_threads(int(os.environ["THREADS"]))
    device = a.device or ("mps" if torch.backends.mps.is_available() else "cuda" if torch.cuda.is_available() else "cpu")
    dev = [p for p in data.load(a.days) if p["split"] != "test"]
    t = time.time()
    # The folds of the first seed, then those of the next: run i held out fold i % FOLDS.
    runs = [train(dev, int(f), a.seed + 100 * s, a, device) for s in range(a.seeds) for f in a.folds.split(",")]
    sk = np.stack([r["skill"] for r in runs])
    print(json.dumps({"options": {k: v for k, v in vars(a).items() if k not in ("days", "out")}, "seconds": round(time.time() - t),
                      "mean": round(float(np.mean([r["best"] for r in runs])), 4),
                      **{c: round(float(np.nanmean(sk[:, :, INDEX[c]])), 4) for c in NAMES}}))
    if a.out:
        if len(runs) == a.seeds * FOLDS:
            for s in range(a.seeds):
                print("part of the correction kept:", temper(runs[s * FOLDS : (s + 1) * FOLDS], dev, device))
        torch.save(runs, a.out)


if __name__ == "__main__":
    main()
