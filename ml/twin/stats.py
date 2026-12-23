# SPDX-License-Identifier: AGPL-3.0-only
"""Calibration, bootstrap by person and gates, shared by both models."""

import warnings

import numpy as np

from model import LEVELS, MID

LO50, HI50 = LEVELS.index(0.25), LEVELS.index(0.75)
LO90, HI90 = LEVELS.index(0.05), LEVELS.index(0.95)
COVERAGE_ALL, COVERAGE_GROUP = (0.88, 0.92), (0.85, 0.95)
GROUP = 10  # test people a dataset needs for a gate of its own: with 5, a sound model fails by chance in most figures


def weight_by_person(who):
    """Every person weighs the same, however long their record."""
    n = np.bincount(who)
    return 1 / n[who]


def widening(q, y, who, target=0.90):
    """How much wider the lower and the upper half have to be for the 90%
    interval to leave out 5% on each side: split conformal, people weighted."""
    w = weight_by_person(who)
    out = []
    for lo in (True, False):
        half = np.abs(q[:, LO90 if lo else HI90] - q[:, MID])
        r = (q[:, MID] - y if lo else y - q[:, MID]) / np.maximum(half, 1e-6)
        order = np.argsort(r)
        c = np.cumsum(w[order]) / w.sum()
        i = min(np.searchsorted(c, (1 + target) / 2), len(r) - 1)
        out.append(float(np.clip(r[order][i], 0.5, 2.0)))
    return out


def apply_widening(q, k):
    """q: ..., levels; k: ..., 2 (lower half, upper half)."""
    mid = q[..., MID : MID + 1]
    around = q - mid
    return mid + np.where(around < 0, around * k[..., :1], around * k[..., 1:])


def people_mean(v, who, people):
    """v: rows, ... with NaN where unknown. One mean per person."""
    with warnings.catch_warnings():
        warnings.simplefilter("ignore", RuntimeWarning)
        return np.stack([np.nanmean(v[who == p], 0) for p in people])


def bootstrap(fn, n, rounds=2000, seed=7):
    """95% interval of fn(indices) when the people are drawn again."""
    rng = np.random.default_rng(seed)
    v = np.array([fn(rng.integers(0, n, n)) for _ in range(rounds)])
    return float(np.nanquantile(v, 0.025)), float(np.nanquantile(v, 0.975))


def skill_ci(model, base):
    """1 - model/base over people (both one mean score per person), with its interval."""
    ok = np.isfinite(model) & np.isfinite(base)
    m, b = model[ok], base[ok]
    if len(m) < 5:
        return None
    return (float(1 - m.mean() / b.mean()), *bootstrap(lambda i: 1 - m[i].mean() / b[i].mean(), len(m)), int(len(m)))
