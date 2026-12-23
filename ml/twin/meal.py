# SPDX-License-Identifier: AGPL-3.0-only
"""What a meal told in advance does to the glucose forecast.

The networks learn next to nothing from a told meal: too few people log food,
and the networks fit their glucose curves long before the food. What they get
wrong around meals is regular, though. So the answer is learned from their
errors on people they did not train on: a rise that depends on the time since
the meal and grows with the square root of its carbohydrates. The interval
grows with the rise, as people and meals differ.

internal/twin/glucose.go runs the same arithmetic in Go.
"""

import numpy as np

from glucose import GRAMS, HORIZON
from stats import HI90, LO90, MID, apply_widening, weight_by_person

SMOOTH, RIDGE = 30.0, 1e-3
ACTING = 5.0  # mg/dL a rise needs to count when the interval is set


def design(carbs):
    """Rows x steps ahead x steps since the meal. carbs: rows x steps, NaN where nobody knows."""
    x = np.zeros((len(carbs), HORIZON, HORIZON))
    dose = np.sqrt(np.nan_to_num(carbs) / GRAMS[0])
    for since in range(HORIZON):
        x[:, since:, since] = dose[:, : HORIZON - since]
    return x


def fit(q, y, known, carbs, who):
    """q, y: forecasts without the meal and what followed. Returns the rise in
    mg/dL per step since a meal of 50 g, and how fast the lower and the upper half
    of the interval grow with it."""
    rows = np.isfinite(carbs).all(1)
    q, y, known, who = q[rows], y[rows], known[rows], np.unique(who[rows], return_inverse=True)[1]
    x, w = design(carbs[rows]), weight_by_person(who)
    a, b = np.zeros((HORIZON, HORIZON)), np.zeros(HORIZON)
    for h in range(HORIZON):
        m = known[:, h]
        xw = x[m, h] * w[m, None]
        a += xw.T @ x[m, h]
        b += xw.T @ (y[m, h] - q[m, h, MID])
    bend = np.diff(np.eye(HORIZON + 1), 2, axis=0)[:, 1:]  # smooth, from zero one step before the meal
    rise = np.linalg.solve(a + SMOOTH * bend.T @ bend + RIDGE * np.eye(HORIZON), b)
    d = x @ rise
    r, h = np.nonzero(known & (d >= ACTING))
    w = weight_by_person(np.unique(who[r], return_inverse=True)[1])
    grow = []
    for lower in (True, False):  # the smallest growth that leaves out 5% on its side
        for c in np.arange(0, 4.01, 0.1):
            z = widen(q[r, h] + d[r, h, None], d[r, h], (c, c))
            missed = y[r, h] < z[:, LO90] if lower else y[r, h] > z[:, HI90]
            if (missed * w).sum() <= 0.05 * w.sum():
                break
        grow.append(round(float(c), 1))
    return {"rise": rise.tolist(), "grow": grow}


def widen(q, d, grow):
    half = np.stack([q[..., MID] - q[..., LO90], q[..., HI90] - q[..., MID]], -1)
    return apply_widening(q, np.sqrt(1 + (np.asarray(grow) * d[..., None] / np.maximum(half, 1e-6)) ** 2))


def tell(q, carbs, model):
    """The forecasts q once the meals are told."""
    d = design(carbs) @ np.asarray(model["rise"])
    return widen(q + d[..., None], d, model["grow"])
