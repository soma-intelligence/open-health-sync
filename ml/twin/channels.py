# SPDX-License-Identifier: AGPL-3.0-only
"""The daily channels of the twin: names, units, transforms and plausible ranges.

internal/twin/channels.go holds the same table; the export writes it into the
model file and a Go test compares the two.
"""

from dataclasses import dataclass

import numpy as np


@dataclass(frozen=True)
class Channel:
    name: str
    unit: str
    transform: str  # "id", "log" or "sqrt": the space the network works in
    low: float  # a day outside [low, high] is treated as missing
    high: float
    plan: bool = False  # a person can decide it, so a scenario may set it


CHANNELS = [
    Channel("resting_heart_rate", "bpm", "id", 30, 130),
    Channel("hrv_rmssd", "ms", "log", 3, 300),
    Channel("heart_rate_mean", "bpm", "id", 35, 150),
    Channel("respiratory_rate", "breaths/min", "id", 6, 35),
    Channel("skin_temperature_deviation", "degC", "id", -6, 6),
    Channel("sleep_minutes", "min", "id", 90, 960, plan=True),
    Channel("awake_minutes", "min", "sqrt", 0, 360),
    Channel("deep_minutes", "min", "sqrt", 0, 360),
    Channel("rem_minutes", "min", "sqrt", 0, 360),
    Channel("sleep_midpoint", "h", "id", -6, 14, plan=True),
    Channel("step_count", "count", "sqrt", 100, 80000, plan=True),
    Channel("active_minutes", "min", "sqrt", 0, 720, plan=True),
]
NAMES = [c.name for c in CHANNELS]
INDEX = {c.name: i for i, c in enumerate(CHANNELS)}
PLAN = [i for i, c in enumerate(CHANNELS) if c.plan]


def forward(name: str, x):
    t = CHANNELS[INDEX[name]].transform
    return np.log(x) if t == "log" else np.sqrt(x) if t == "sqrt" else x


def inverse(name: str, z):
    t = CHANNELS[INDEX[name]].transform
    return np.exp(z) if t == "log" else np.square(np.maximum(z, 0)) if t == "sqrt" else z
