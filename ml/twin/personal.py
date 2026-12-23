# SPDX-License-Identifier: AGPL-3.0-only
"""A regression of each person's own, for glucose.

Every sensor filters its readings in its own way, and every body moves glucose
at its own pace. Both show in the days a person already recorded. So each
person gets a small autoregression of their own: it starts at the weights of
everybody, and moves away from them as far as the person's own readings
justify. How far that is, per weight, is learned too: the weights of people are
taken as draws around everybody's, and the spread of those draws is fitted (EM).

The network reads this forecast as one of its simple forecasts. The prior is
one for all networks, learned on the development people: with folds apart, a
server would have to fit every person five times, and its few hundred numbers
hold nothing of a single person.
"""

import numpy as np

LAGS = (1, 2, 3, 4, 6, 9, 12)  # steps back, as differences to the reading now
MEANS = (36, 72)
F = len(LAGS) + len(MEANS) + 2  # and the person's level, and a constant
UNIT = 10.0  # mg/dL
OVERLAP = 0.5  # windows a step apart share most of what follows, more so further ahead
WAIT = 72  # rows before a person's own error says anything
LEVEL_DAYS = 144.0  # steps the population's level weighs in the person's own
EVERY = 24  # steps between two fits along a record


def rows(v, reading, level, H, L, enough):
    """v: the filled readings of a record; reading: which steps hold a real one.
    Returns the steps to forecast from, the regressors, and what followed (in
    UNIT, as differences to now, NaN where unknown)."""
    n = len(v)
    ok = np.isfinite(v)
    last = np.maximum.accumulate(np.where(ok, np.arange(n), -1))
    c, m = np.r_[0, np.cumsum(np.nan_to_num(v))], np.r_[0, np.cumsum(ok)]
    t = np.arange(L, n)
    t = t[reading[t] & (m[t + 1] - m[t + 1 - L] >= enough)]
    now = v[t]
    level = (c[t + 1] + LEVEL_DAYS * level) / (m[t + 1] + LEVEL_DAYS)
    x = []
    for k in LAGS:
        j = last[t - k]
        x.append(np.where(j > t - L, v[np.maximum(j, 0)], level) - now)
    x += [(c[t + 1] - c[t + 1 - k]) / (m[t + 1] - m[t + 1 - k]).clip(1) - now for k in MEANS]
    x += [level - now, np.full(len(t), UNIT)]
    ahead = np.concatenate([v, np.full(H, np.nan)])[t[:, None] + np.arange(1, H + 1)]
    return t, np.stack(x, 1) / UNIT, (ahead - now[:, None]) / UNIT


def learn(records, H, L, enough, rounds=40):
    """records: (filled readings, which are real) per person."""
    v = np.array([np.nanmean(a) for a, _ in records if np.isfinite(a).sum() >= 200])
    prior = {"level": float(v.mean())}
    A, B, yy, n = [], [], [], []
    for a, reading in records:
        _, x, y = rows(a, reading, prior["level"], H, L, enough)
        whole = np.isfinite(y).all(1)
        if whole.sum() >= 30:
            x, y = x[whole], y[whole]
            A.append(x.T @ x), B.append(x.T @ y), yy.append((y**2).sum(0)), n.append(len(x))
    A, B, yy, n = np.stack(A), np.stack(B), np.stack(yy), np.array(n)
    w = np.linalg.solve(A.sum(0) + 1e-3 * np.eye(F), B.sum(0))
    left = B - A @ w
    error = (yy.sum(0) - 2 * (w * B.sum(0)).sum(0) + (w * (A.sum(0) @ w)).sum(0)) / n.sum()
    stiff = np.zeros((H, F, F))
    for h in range(H):
        noise = error[h] * max(1, OVERLAP * (h + 1))
        spread = np.eye(F) * 1e-2
        for _ in range(rounds):
            V = np.linalg.inv(A / noise + np.linalg.inv(spread))
            mu = np.einsum("nfg,ng->nf", V, left[:, :, h] / noise)
            spread = (mu.T @ mu + V.sum(0)) / len(mu) + 1e-9 * np.eye(F)
        stiff[h] = np.linalg.inv(spread) * noise
    # float32 is what the model file holds.
    return {**prior, "weights": w.astype(np.float32), "error": error.astype(np.float32), "stiffness": stiff.astype(np.float32)}


class Fit:
    """The normal equations of one person."""

    def __init__(self, prior, H):
        self.p, self.H, self.n = prior, H, 0
        self.a, self.b, self.sq = np.zeros((F, F)), np.zeros((F, H)), np.zeros(H)

    def add(self, x, y):
        e = y - x @ self.p["weights"].astype(float)
        self.a += x.T @ x
        self.b += x.T @ e
        self.sq += (e**2).sum(0)
        self.n += len(x)

    def solve(self):
        """The person's weights, and the log of their error over everybody's."""
        d = np.linalg.solve(self.a[None] + self.p["stiffness"], self.b.T[..., None])[..., 0].T
        sq = self.sq - 2 * (d * self.b).sum(0) + (d * (self.a @ d)).sum(0)
        error = self.p["error"].astype(float)
        return self.p["weights"] + d, 0.5 * np.log((np.maximum(sq, 0) + WAIT * error) / (self.n + WAIT) / error)


def track(v, reading, prior, H, L, enough, gap, now=False):
    """The person's own forecast (mg/dL) at every step that can be forecast from,
    each made from what was over before it, and the log error: n x H x 2, NaN
    elsewhere. Along a record the fit is renewed every EVERY steps; with now, only
    the last step is forecast, from a fit made there, as a server does."""
    out = np.full((len(v), H, 2), np.nan, np.float32)
    t, x, y = rows(v, reading, prior["level"], H, L, enough)
    whole, fit, at = np.isfinite(y).all(1), Fit(prior, H), 0
    # A line between two readings needs both: gap keeps the later one in the past.
    blocks = [(len(v) - 1, len(v), 0)] if now else [(s, s + EVERY, gap) for s in range(0, len(v), EVERY)]
    for begin, end, wait in blocks:
        a, b = np.searchsorted(t, (begin, end))
        if a == b:
            continue
        to = max(at, np.searchsorted(t, begin - H - wait, side="right"))
        some = np.arange(at, to)[whole[at:to]]
        if len(some):
            fit.add(x[some], y[some])
        at = to
        w, e = fit.solve()
        out[t[a:b], :, 0] = x[a:b] @ w * UNIT + v[t[a:b], None]
        out[t[a:b], :, 1] = e
    return out
