# SPDX-License-Identifier: AGPL-3.0-only
"""Cuts people into windows: a history of days, and the days after it.

A row holds a day's activity and the night after it, which ends on the next
morning: a forecast made in the morning knows the night that just ended, and
the first day ahead is today's activity and tomorrow morning's night.

Everything a forecast may use is computed from the history alone. The same
arithmetic is written again in Go (internal/twin/daily.go), checked against
this one by golden windows.
"""

import numpy as np
import torch

from channels import CHANNELS, DAY, NAMES, NIGHT, PLAN, forward
from model import Shape

HISTORY = 56  # days the network reads
HORIZON = 14  # days it forecasts
MIN_SEEN = 7  # days a channel needs in the history before it is forecast
FEW = 14  # days in the history under which a channel's interval is calibrated apart
PRIOR_DAYS = 7.0  # weight of the population's day to day spread in the personal one
CLIP = 8.0
MEANS = (3, 7, 14, 28, HISTORY)
YEAR = 365  # days the long memory reaches back
SPEEDS = (0.05, 0.1, 0.2, 0.35, 0.6, 1.0)  # how fast a personal level follows the last days
SPEED_PRIOR = 7.0  # days the population's errors weigh in the choice of a person's speed
FEATURES = len(MEANS) + 4  # the means, the last value, the same weekday's mean, the year's mean, the followed level
C = len(CHANNELS)
SHAPE = Shape(HISTORY, HORIZON, C, C, FEATURES, 4 * C, 8)  # the clock is the weekday, or 7 when unknown


def pair(x):
    """Days by channel to rows: a row holds a day and the night after it. The
    first row holds only the night before the first day, the last only a day."""
    out = np.full((len(x) + 1, x.shape[1]), np.nan)
    out[1:, DAY] = x[:, DAY]
    out[:-1, NIGHT] = x[:, NIGHT]
    return out


class Days:
    """The people of a split, laid end to end, on the training device."""

    def __init__(self, people, device):
        self.people, self.device = people, device
        pad_l, pad_r = HISTORY, HORIZON
        xs, wd, self.start = [], [], []
        at = 0
        for p in people:
            z = pair(np.stack([forward(name, p["x"][:, i]) for i, name in enumerate(NAMES)], 1))
            n = len(z)
            xs.append(np.concatenate([np.full((pad_l, C), np.nan), z, np.full((pad_r, C), np.nan)]))
            day = np.arange(-pad_l, n + pad_r)
            wd.append((day - 1 + p["weekday"]) % 7 if p["weekday"] >= 0 else np.full(len(day), 7))
            self.start.append(at + pad_l)
            at += n + pad_l + pad_r
        x = np.concatenate(xs).astype(np.float32)
        self.seen = torch.tensor(np.isfinite(x), device=device)
        self.x = torch.tensor(np.nan_to_num(x), device=device)
        self.weekday = torch.tensor(np.concatenate(wd), device=device, dtype=torch.long)
        self.length = [len(p["x"]) + 1 for p in people]
        # Running sums for the year's mean, centred so that 32 bits are enough.
        x64, s64 = np.nan_to_num(x.astype(np.float64)), np.isfinite(x).astype(np.float64)
        self.centre = x64.sum(0) / np.maximum(s64.sum(0), 1)
        zero = np.zeros((1, C))
        self.sums = np.concatenate([zero, np.cumsum((x64 - self.centre) * s64, 0)])
        self.counts = np.concatenate([zero, np.cumsum(s64, 0)])

    def origins(self, stride=1, first=13):
        """(person, row) pairs: every row from which something can be forecast."""
        out = [(i, d) for i, n in enumerate(self.length) for d in range(first, n - 1, stride)]
        return np.array(out, dtype=np.int64)

    def window(self, origins, pop, keep=None, hide=None):
        """keep: per window, how many days of the history stay visible (all if None).
        hide: per window, whether the night that just ended is not known yet."""
        begin = np.array(self.start)[origins[:, 0]]
        now = begin + origins[:, 1]
        start = torch.tensor(now, device=self.device)
        at = start[:, None] + torch.arange(1 - HISTORY, HORIZON + 1, device=self.device)
        x, m, wd = self.x[at], self.seen[at], self.weekday[at]
        h, hm = x[:, :HISTORY], m[:, :HISTORY]
        if keep is not None:
            age = torch.arange(HISTORY - 1, -1, -1, device=self.device)
            hm = hm & (age[None] < keep[:, None])[..., None]
        if hide is not None:
            last = torch.zeros_like(hm)
            last[:, -1, NIGHT] = True
            hm = hm & ~(last & hide[:, None, None])
        back = np.maximum(begin, now + 1 - YEAR)
        n = self.counts[now + 1] - self.counts[back]
        year = (self.sums[now + 1] - self.sums[back]) / np.maximum(n, 1) + self.centre
        year = torch.tensor(year.astype(np.float32), device=self.device)
        # Without days before the window, the year says nothing new.
        older = torch.tensor(now + 1 - back > HISTORY, device=self.device)[:, None] & torch.tensor(n > 0, device=self.device)
        if keep is not None:
            older = older & (keep == HISTORY)[:, None]
        return Window(h, hm, x[:, HISTORY:], m[:, HISTORY:], wd, pop, year, older)


class Window:
    def __init__(self, h, hm, y, ym, weekday, pop, year, older):
        hm_f = hm.float()
        self.n = hm_f.sum(1)
        n = self.n.clamp(min=1)
        self.loc = (h * hm_f).sum(1) / n
        var = (((h - self.loc[:, None]) ** 2) * hm_f).sum(1)
        self.scale = torch.sqrt((PRIOR_DAYS * pop["within"] ** 2 + var) / (PRIOR_DAYS + self.n))
        self.z = ((h - self.loc[:, None]) / self.scale[:, None]).clamp(-CLIP, CLIP) * hm_f
        self.m = hm_f
        self.raw = y
        self.y = ((y - self.loc[:, None]) / self.scale[:, None]).clamp(-CLIP, CLIP)
        # A channel is scored only where the history holds enough of it.
        self.ym = ym & (self.n >= MIN_SEEN)[:, None]
        self.future_seen = ym & (self.n >= 1)[:, None]
        self.clock = weekday
        level, error = followed(self.z, self.m, pop["speeds"])
        self.who = torch.cat([(self.loc - pop["mean"]) / pop["between"] * (self.n > 0),
                              torch.log(self.scale / pop["within"]), self.n / HISTORY, error], -1)
        year = ((year - self.loc) / self.scale).clamp(-CLIP, CLIP) * older
        self.features = features(self.z, self.m, year, level)


def features(z, m, year, level):
    """Per future day and channel: recent means, the last value, the same weekday's
    mean, the mean of the year before, and the followed level.

    A mean without a day falls back to the next longer one, and the longest to
    zero, the person's own level.
    """
    B, L, _ = z.shape
    means, prev = [], torch.zeros_like(z[:, 0])
    for k in reversed(MEANS):
        n = m[:, -k:].sum(1)
        prev = torch.where(n > 0, (z[:, -k:] * m[:, -k:]).sum(1) / n.clamp(min=1), prev)
        means.append(prev)
    means = means[::-1]
    age = torch.arange(L - 1, -1, -1, device=z.device, dtype=torch.float32)
    newest = torch.where(m > 0, age[None, :, None], torch.full_like(m, 1e9)).argmin(1, keepdim=True)
    last = torch.where(m.sum(1) > 0, z.gather(1, newest)[:, 0], prev)
    base = torch.stack(means + [last], -1)
    out = []
    for h in range(1, HORIZON + 1):
        same = ((age + h) % 7 == 0).float()[None, :, None] * m
        n = same.sum(1)
        week = torch.where(n > 0, (z * same).sum(1) / n.clamp(min=1), means[-1])
        out.append(torch.cat([base, week[..., None], year[..., None], level[..., None]], -1))
    return torch.stack(out, 1)  # B, H, C, F


def follow(z, m):
    """Levels that move towards each new day by a share of the distance, one per
    speed. Returns them, the sum of their squared errors a day ahead, and how
    many days those errors are from. A level starts at the first value."""
    a = torch.tensor(SPEEDS, device=z.device)
    level = torch.zeros(len(z), C, len(SPEEDS), device=z.device)
    sq, n, begun = torch.zeros_like(level), torch.zeros_like(level[..., :1]), torch.zeros_like(level[..., :1])
    for t in range(z.shape[1]):
        v, seen = z[:, t, :, None], m[:, t, :, None]
        e = v - level
        sq, n = sq + e * e * seen * begun, n + seen * begun
        level = torch.where(begun > 0, level + a * e * seen, v * seen)
        begun = torch.maximum(begun, seen)
    return level, sq, n


def followed(z, m, prior):
    """One level per channel: the speeds are mixed by how well each would have
    forecast this person, a day ahead. prior holds the population's squared
    errors. Also returns the log of the mix's error."""
    level, sq, n = follow(z, m)
    mse = (sq + SPEED_PRIOR * prior) / (n + SPEED_PRIOR)
    w = torch.softmax(-0.5 * (n + SPEED_PRIOR) * torch.log(mse), -1)
    return (w * level).sum(-1), 0.5 * torch.log((w * mse).sum(-1))


def population(people):
    """Level and spread of each channel over the training people."""
    mean, between, within = [], [], []
    for i, name in enumerate(NAMES):
        v = [forward(name, p["x"][np.isfinite(p["x"][:, i]), i]) for p in people]
        v = [a for a in v if len(a) >= 14]
        lv = np.array([a.mean() for a in v])
        mean.append(lv.mean()), between.append(lv.std()), within.append(np.sqrt(np.mean([a.var() for a in v])))
    return {"mean": np.array(mean, np.float32), "between": np.array(between, np.float32),
            "within": np.array(within, np.float32)}


def to_device(pop, device):
    return {k: torch.tensor(v, device=device) for k, v in pop.items()}


def plans(w, share, eve):
    """What the network is told of the days ahead. For a share of the windows, a
    scenario: the plan channels of every day. For another, eve, the activity of
    the first day alone: a night is forecast this way while it is not known.
    Returns the values and their mask, zero elsewhere."""
    row = torch.rand(len(w.z), 1, 1, device=w.z.device)
    channel = torch.rand(len(w.z), 1, C, device=w.z.device) < 0.7
    can = torch.zeros(C, device=w.z.device)
    can[PLAN] = 1
    given = torch.maximum(((row < share) & channel).float() * can, (row > 1 - eve).float() * first_day(w))
    given = given * w.future_seen.float()
    return w.y * given, given


def first_day(w):
    """The mask of the activity of the first day ahead."""
    out = torch.zeros_like(w.y)
    out[:, 0, DAY] = 1
    return out
