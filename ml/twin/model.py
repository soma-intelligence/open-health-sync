# SPDX-License-Identifier: AGPL-3.0-only
"""The twin's network: a small transformer over time steps.

One token per step (a day for the daily model, five minutes for the glucose
one). A history token carries the step's values and which of them exist; a
future token carries the plan, when a scenario gives one, and the simple
forecasts of the baseline. A future step sees the history and the steps before
it, never a later one.

The network does not forecast from nothing. It starts exactly at the linear
baseline and its error quantiles, and learns three corrections per future step
and target: a shift, and how much wider or narrower the lower and the upper
half of the distribution are. Quantiles can never cross.

internal/twin/net.go runs the same arithmetic in Go.
"""

from dataclasses import asdict, dataclass

import torch
from torch import nn
from torch.nn import functional as F

LEVELS = [0.025, 0.05, 0.1, 0.15, 0.2, 0.25, 0.3, 0.35, 0.4, 0.45, 0.5,
          0.55, 0.6, 0.65, 0.7, 0.75, 0.8, 0.85, 0.9, 0.95, 0.975]
MID = LEVELS.index(0.5)
Q = len(LEVELS)


def level_weights():
    """Trapezoid weights: sum(w * pinball) * 2 is the CRPS of the quantiles."""
    p = [0.0, *LEVELS, 1.0]
    return torch.tensor([(p[i + 2] - p[i]) / 2 for i in range(Q)])


@dataclass(frozen=True)
class Shape:
    history: int  # steps read
    horizon: int  # steps forecast
    channels: int  # values per step
    targets: int  # values forecast per step
    features: int  # simple forecasts per target
    who: int  # figures about the person and the window
    clock: int  # classes of the step's place in the week or the day


class Block(nn.Module):
    def __init__(self, d, heads, dropout):
        super().__init__()
        self.heads, self.p = heads, dropout
        self.n1, self.n2 = nn.LayerNorm(d), nn.LayerNorm(d)
        self.qkv, self.out = nn.Linear(d, 3 * d), nn.Linear(d, d)
        self.up, self.down = nn.Linear(d, 2 * d), nn.Linear(2 * d, d)

    def forward(self, x, allowed):
        B, T, D = x.shape
        q, k, v = self.qkv(self.n1(x)).view(B, T, 3, self.heads, D // self.heads).permute(2, 0, 3, 1, 4)
        a = F.scaled_dot_product_attention(q, k, v, attn_mask=allowed)
        x = x + F.dropout(self.out(a.transpose(1, 2).reshape(B, T, D)), self.p, self.training)
        return x + F.dropout(self.down(F.silu(self.up(self.n2(x)))), self.p, self.training)


class Twin(nn.Module):
    def __init__(self, shape, base, d=64, layers=2, heads=4, dropout=0.2):
        super().__init__()
        self.shape, self.dropout = shape, dropout
        self.config = {**asdict(shape), "d": d, "layers": layers, "heads": heads}
        self.step = nn.Linear(2 * shape.channels, d)
        self.who = nn.Linear(shape.who, d)
        self.simple = nn.Linear(shape.targets * shape.features, d)
        steps = shape.history + shape.horizon
        self.place = nn.Parameter(torch.randn(steps, d) * 0.02)
        self.clock = nn.Embedding(shape.clock, d)
        self.blocks = nn.ModuleList(Block(d, heads, dropout) for _ in range(layers))
        self.norm, self.head = nn.LayerNorm(d), nn.Linear(d, shape.targets * 3)
        nn.init.zeros_(self.head.weight)
        nn.init.zeros_(self.head.bias)
        linear, spread = base  # H, K, F+1 and H, K, Q, both fitted before training
        self.register_buffer("linear", linear.clone())
        self.register_buffer("spread", spread.clone())
        t = torch.arange(steps)
        self.register_buffer("order", (t[:, None] >= t[None]) | (t[None] < shape.history), persistent=False)

    def forward(self, w, plan, given):
        """w holds z and m (B, L, channels), features (B, H, K, F), who and clock;
        plan and given are (B, H, channels)."""
        s, B = self.shape, len(w.z)
        T = s.history + s.horizon
        past = self.step(torch.cat([w.z, w.m], -1))
        future = self.step(torch.cat([plan, given], -1)) + self.simple(w.features.flatten(2))
        x = torch.cat([past, future], 1) + self.who(w.who)[:, None] + self.place + self.clock(w.clock)
        x = F.dropout(x, self.dropout, self.training)
        # A step without any value is not attended to, except by itself.
        lived = torch.cat([w.m.sum(-1) > 0, torch.ones(B, s.horizon, dtype=torch.bool, device=x.device)], 1)
        allowed = self.order[None] & lived[:, None]
        allowed = (allowed | torch.eye(T, dtype=torch.bool, device=x.device))[:, None]
        for b in self.blocks:
            x = b(x, allowed)
        shift, low, up = self.head(self.norm(x[:, s.history :])).view(B, s.horizon, s.targets, 3).unbind(-1)
        mid = (w.features * self.linear[..., :-1]).sum(-1) + self.linear[..., -1] + self.spread[..., MID] + shift
        around = self.spread - self.spread[..., MID : MID + 1]
        width = torch.where(around < 0, low[..., None], up[..., None]).clamp(-3, 3).exp()
        return mid[..., None] + around * width


def pinball(q, y, levels):
    e = y[..., None] - q
    return torch.maximum(levels * e, (levels - 1) * e)
