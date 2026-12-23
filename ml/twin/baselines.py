# SPDX-License-Identifier: AGPL-3.0-only
"""What the network has to beat.

Each baseline is a point forecast made probabilistic the same way: the spread
of its errors on the training people, in units of the person's own spread. The
linear one is fitted, per channel and day ahead, on every simple forecast at
once; it is the strongest and the one that counts.
"""

import numpy as np
import torch

from model import LEVELS
from windows import C, FEATURES, HORIZON, MEANS

NAMES = ["last value", "7 day mean", "28 day mean", "same weekday", "personal level", "linear"]


def points(f, linear):
    """f: B, H, C, F. Returns the point forecasts B, H, C, len(NAMES)."""
    lin = (f * linear[..., :-1]).sum(-1) + linear[..., -1]
    zero = torch.zeros_like(lin)
    return torch.stack([f[..., len(MEANS)], f[..., MEANS.index(7)], f[..., MEANS.index(28)],
                        f[..., len(MEANS) + 1], zero, lin], -1)


def fit(batches, device):
    """batches: windows of the training people. Returns the linear weights and
    the error quantiles of every baseline."""
    F1 = FEATURES + 1
    A = torch.zeros(HORIZON, C, F1, F1, device=device)
    b = torch.zeros(HORIZON, C, F1, device=device)
    batches = list(batches)
    for w in batches:
        f = torch.cat([w.features, torch.ones_like(w.features[..., :1])], -1)
        m = w.ym.float()
        A += torch.einsum("bhci,bhcj,bhc->hcij", f, f, m)
        b += torch.einsum("bhci,bhc,bhc->hci", f, w.y, m)
    A = A.cpu().double() + 20.0 * torch.eye(F1, dtype=torch.float64)
    linear = torch.linalg.solve(A, b.cpu().double()[..., None])[..., 0].float().to(device)
    err = torch.cat([(w.y[..., None] - points(w.features, linear)).cpu() for w in batches])
    m = torch.cat([w.ym.cpu() for w in batches])
    q = torch.zeros(HORIZON, C, len(NAMES), len(LEVELS))
    for h in range(HORIZON):
        for c in range(C):
            e = err[m[:, h, c], h, c]
            if len(e) > 50:
                q[h, c] = torch.tensor(np.quantile(e.numpy(), LEVELS, axis=0).T)
    return linear, q.to(device)


def quantiles(w, fitted):
    linear, q = fitted
    return points(w.features, linear)[..., None] + q  # B, H, C, baseline, level
