# SPDX-License-Identifier: AGPL-3.0-only
"""Windows of the glucose model, and its linear baseline.

Six hours of five minute steps in, two hours out. The baseline is a ridge
regression per step ahead on the recent values, the level, the same time
yesterday, the grams eaten lately and the person's own regression
(personal.py): a strong autoregression, and the forecast the network has to
beat.
"""

import numpy as np
import torch

import personal
from model import LEVELS, Shape

CHANNELS = ("glucose", "carbs", "protein", "fat")

HISTORY, HORIZON = 72, 24
C = len(CHANNELS)
LAGS = (0, 1, 2, 3, 4, 6, 9, 12)  # steps back; the last known value where one is missing
MEANS = (36, 72)
MEALS = ((0, 6), (6, 12), (12, 24), (24, 48))  # steps back, from and to
# And the same time yesterday, on every day before, and now on those; the person's own forecast, and its log error.
FEATURES = len(LAGS) + len(MEANS) + len(MEALS) + 3 + 2
DAY = 288
PRIOR = 144.0  # steps the population's level and spread weigh in the personal ones
GRAMS = (50.0, 30.0, 20.0)  # one unit of carbs, protein and fat
CLIP = 8.0
MIN_SEEN = 36  # glucose values needed in the six hours
FILL = 4  # a gap of up to this many steps between two readings is a line
SHAPE = Shape(HISTORY, HORIZON, C, 1, FEATURES, 3, 25)  # the clock is the hour of the day, or 24 when unknown
HABIT = 13  # days before today that make a habit
HABIT_PRIOR = 1.0  # days without any habit it is drawn towards


def population(people):
    """Mean level, its spread between people and the spread within one."""
    v = [p["x"][np.isfinite(p["x"][:, 0]), 0] for p in people]
    v = [a for a in v if len(a) >= 200]
    level = np.array([a.mean() for a in v])
    return {"glucose": [float(level.mean()), float(level.std()), float(np.sqrt(np.mean([a.var() for a in v])))]}


def fill(v):
    """Draws a line through the short gaps. A forecast starts at a reading, so
    no line ever ends after it."""
    v = v.copy()
    i = np.flatnonzero(np.isfinite(v))
    for a, b in zip(i[:-1], i[1:]):
        if 1 < b - a <= FILL:
            v[a : b + 1] = np.linspace(v[a], v[b], b - a + 1)
    return v


def thin(p):
    """The same person with a sensor that reads every 15 minutes. What happened
    next is still known every five."""
    x = p["x"][:, : len(CHANNELS)].copy()
    x[np.arange(len(x)) % 3 > 0, 0] = np.nan
    return {**p, "x": x, "truth": p["x"][:, 0], "own": p.get("own_thin")}


def record(p):
    """A person's glucose with its short gaps filled, and which steps hold a real reading."""
    v = p["x"][:, 0].astype(float)
    return fill(v), np.isfinite(v)


def prior(people):
    """What everybody's own regression starts from; both kinds of sensors teach it."""
    return personal.learn([record(q) for p in people for q in (p, thin(p))], HORIZON, HISTORY, MIN_SEEN)


def own(p, known, now=False):
    return personal.track(*record(p), known, HORIZON, HISTORY, MIN_SEEN, FILL, now)


def acquaint(people, known):
    """Gives every person their own forecasts, with their sensor and with a slower one."""
    for p in people:
        p["own"], p["own_thin"] = own(p, known), own(thin(p), known)


class Steps:
    def __init__(self, people, device):
        self.device, self.people = device, people
        L, H = HISTORY, HORIZON
        xs, ys, own, slot, begin, now = [], [], [], [], [], []
        at = 0
        for p in people:
            n = len(p["x"])
            v = p["x"][:, :C].copy()
            now.append(np.isfinite(v[:, 0]))
            v[:, 0] = fill(v[:, 0])
            xs.append(np.concatenate([np.full((L, C), np.nan), v, np.full((H, C), np.nan)]))
            y = p.get("truth", p["x"][:, 0])
            ys.append(np.concatenate([np.full(L, np.nan), y, np.full(H, np.nan)]))
            own.append(np.concatenate([np.zeros((L, H, 2)), np.nan_to_num(p["own"]), np.zeros((H, H, 2))]).astype(np.float32))
            slot.append((np.arange(-L, n + H) + p["slot"]) % DAY if p["slot"] >= 0 else np.full(L + n + H, DAY))
            begin.append(at + L)
            at += n + L + H
        x = np.concatenate(xs).astype(np.float32)
        self.begin, self.length = np.array(begin), np.array([len(p["x"]) for p in people])
        self.seen_np, self.now = np.isfinite(x), now
        y = np.concatenate(ys).astype(np.float32)
        self.y, self.y_seen = torch.tensor(np.nan_to_num(y), device=device), torch.tensor(np.isfinite(y), device=device)
        self.x, self.seen = torch.tensor(np.nan_to_num(x), device=device), torch.tensor(self.seen_np, device=device)
        self.slot, self.own = torch.tensor(np.concatenate(slot), device=device), torch.tensor(np.concatenate(own), device=device)
        v, s = np.nan_to_num(x.astype(np.float64)), self.seen_np.astype(np.float64)
        zero = np.zeros((1, C))
        self.n = np.concatenate([zero, np.cumsum(s, 0)])
        self.s1 = np.concatenate([zero, np.cumsum(v, 0)])
        self.s2 = np.concatenate([zero, np.cumsum(v * v, 0)])

    def origins(self, stride=1, meals_only=False):
        """(person, step) pairs with a glucose reading now and enough before it."""
        out = []
        for i, (b, n) in enumerate(zip(self.begin, self.length)):
            t = np.arange(HISTORY, n - 1, stride)
            k = b + t
            ok = self.now[i][t] & (self.n[k + 1, 0] - self.n[k + 1 - HISTORY, 0] >= MIN_SEEN)
            if meals_only:
                ok &= np.nan_to_num(self.people[i]["x"][t, 1]) >= 15
            out.append(np.stack([np.full(ok.sum(), i), t[ok]], 1))
        return np.concatenate(out)

    def window(self, origins, pop):
        begin = self.begin[origins[:, 0]]
        now = begin + origins[:, 1]
        n, s1, s2 = [a[now + 1] - a[begin] for a in (self.n, self.s1, self.s2)]
        loc, scale = np.zeros((len(now), C)), np.ones((len(now), C))
        mean, between, within = pop["glucose"]
        loc[:, 0] = (s1[:, 0] + PRIOR * mean) / (n[:, 0] + PRIOR)
        ss = s2[:, 0] - 2 * loc[:, 0] * s1[:, 0] + n[:, 0] * loc[:, 0] ** 2
        scale[:, 0] = np.sqrt((np.maximum(ss, 0) + PRIOR * within**2) / (n[:, 0] + PRIOR))
        scale[:, 1:] = GRAMS
        t = lambda a: torch.tensor(np.asarray(a, np.float32), device=self.device)
        at = torch.tensor(now, device=self.device)[:, None] + torch.arange(1 - HISTORY, HORIZON + 1, device=self.device)
        who = np.stack([(loc[:, 0] - mean) / between, np.log(scale[:, 0] / within),
                        n[:, 0] / (n[:, 0] + DAY)], 1)
        # The same time yesterday: a half hour around it, if the record goes back that far.
        y0 = now[:, None] + np.arange(1, HORIZON + 1) - DAY
        lo, hi = np.maximum(y0 - 3, begin[:, None]), np.maximum(y0 + 4, begin[:, None])
        yn = self.n[hi, 0] - self.n[lo, 0]
        yesterday = np.where(yn > 0, ((self.s1[hi, 0] - self.s1[lo, 0]) / np.maximum(yn, 1) - loc[:, :1]) / scale[:, :1], 0)
        # The same time on the days before, as far from the person's level: h 0 is now.
        total, days = np.zeros((len(now), HORIZON + 1)), np.zeros((len(now), HORIZON + 1))
        for d in range(1, HABIT + 1):
            y0 = now[:, None] + np.arange(HORIZON + 1) - d * DAY
            lo, hi = np.maximum(y0 - 3, begin[:, None]), np.maximum(y0 + 4, begin[:, None])
            k = self.n[hi, 0] - self.n[lo, 0]
            total += np.where(k > 0, (self.s1[hi, 0] - self.s1[lo, 0]) / np.maximum(k, 1) - loc[:, :1], 0)
            days += k > 0
        habit = total / (days + HABIT_PRIOR) / scale[:, :1]
        ahead = at[:, HISTORY:]
        return Window(self.x[at], self.seen[at], self.y[ahead], self.y_seen[ahead], t(loc), t(scale), t(who), self.slot[at] // 12, t(yesterday), t(habit), self.own[torch.tensor(now, device=self.device)])


class Window:
    def __init__(self, x, m, y, ym, loc, scale, who, clock, yesterday, habit, own):
        z = ((x - loc[:, None]) / scale[:, None]).clamp(-CLIP, CLIP) * m
        self.z, self.m = z[:, :HISTORY], m[:, :HISTORY].float()
        self.y, self.ym = ((y - loc[:, :1]) / scale[:, :1])[..., None], ym[..., None]
        self.future_z, self.future_m = z[:, HISTORY:], m[:, HISTORY:].float()
        self.loc, self.scale, self.who, self.clock = loc[:, 0], scale[:, 0], who, clock
        mine = (own[..., 0] - self.loc[:, None]) / self.scale[:, None]
        self.simple = torch.stack([yesterday, habit[:, 1:], habit[:, :1].expand_as(yesterday), mine, own[..., 1]], -1).clamp(-CLIP, CLIP)
        self.features = features(self.z, self.m, self.simple)


def features(z, m, simple):
    B, L, _ = z.shape
    g, gm = z[..., 0], m[..., 0]
    step = torch.arange(L, device=z.device, dtype=torch.float32)
    known = torch.where(gm > 0, step, torch.full_like(gm, -1)).cummax(1).values.long()  # last known at or before
    filled = torch.where(known >= 0, g.gather(1, known.clamp(min=0)), torch.zeros_like(g))
    f = [filled[:, L - 1 - k] for k in LAGS]
    for k in MEANS:
        f.append(g[:, -k:].sum(1) / gm[:, -k:].sum(1).clamp(min=1))
    for a, b in MEALS:
        f.append(z[:, L - b : L - a, 1].sum(1))
    f = torch.stack(f, -1)[:, None].expand(B, HORIZON, -1)
    return torch.cat([f, simple], -1)[:, :, None]


NAMES = ["last value", "personal level", "linear"]


def points(f, linear):
    lin = (f * linear[..., :-1]).sum(-1) + linear[..., -1]
    return torch.stack([f[..., 0], torch.zeros_like(lin), lin], -1)


def fit_baselines(windows, device):
    F1 = FEATURES + 1
    A, b = torch.zeros(HORIZON, 1, F1, F1, device=device), torch.zeros(HORIZON, 1, F1, device=device)
    windows = list(windows)
    for w in windows:
        f = torch.cat([w.features, torch.ones_like(w.features[..., :1])], -1)
        A += torch.einsum("bhci,bhcj,bhc->hcij", f, f, w.ym.float())
        b += torch.einsum("bhci,bhc,bhc->hci", f, w.y, w.ym.float())
    A = A.cpu().double() + 5.0 * torch.eye(F1, dtype=torch.float64)
    linear = torch.linalg.solve(A, b.cpu().double()[..., None])[..., 0].float().to(device)
    err = torch.cat([(w.y[..., None] - points(w.features, linear)).cpu() for w in windows]).numpy()
    m = torch.cat([w.ym.cpu() for w in windows]).numpy()
    q = np.stack([np.quantile(err[m[:, h, 0], h, 0], LEVELS, axis=0).T for h in range(HORIZON)])[:, None]
    return linear, torch.tensor(q, dtype=torch.float32, device=device)


def quantiles(w, fitted):
    return points(w.features, fitted[0])[..., None] + fitted[1]
