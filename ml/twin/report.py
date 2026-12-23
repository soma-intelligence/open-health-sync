# SPDX-License-Identifier: AGPL-3.0-only
"""Writes docs/twin/report.md from the results of the locked test people.

    python report.py VERSION RESULTS_DIR ../../docs/twin/report.md

Every figure comes from the evaluation. A failed gate is printed like a passed one.
"""

import json
import sys
from pathlib import Path

import data
import glucose_data
import today
from stats import COVERAGE_ALL, COVERAGE_GROUP, GROUP

DAILY = [
    ("nethealth", "NetHealth", "University of Notre Dame students, Fitbit, 2015 to 2019", "CC BY 4.0", "https://doi.org/10.5281/zenodo.21904040"),
    ("lifesnaps", "LifeSnaps", "Fitbit Sense, four months of 2021", "CC BY 4.0", "https://doi.org/10.5281/zenodo.6832242"),
    ("pulse", "PULSE", "Fitbit", "CC BY 4.0", "https://doi.org/10.5281/zenodo.20780805"),
    ("fatigue", "Novartis and Evidation fatigue study", "Fitbit", "CC BY 4.0", "https://doi.org/10.5281/zenodo.8018238"),
    ("barkams", "BarKA-MS", "people with multiple sclerosis, Fitbit", "CC BY 4.0", "https://doi.org/10.5281/zenodo.17485784"),
    ("mturk", "Crowd-sourced Fitbit datasets", "Fitbit, 2016", "CC BY 4.0", "https://doi.org/10.5281/zenodo.53894"),
    ("nof1", "One person, 6.7 years", "training only", "CC BY 4.0", "https://doi.org/10.5281/zenodo.24760005"),
    ("affect", "Labbaf et al. 2024", "college students, Oura ring, 2020", "CC0 1.0", "https://doi.org/10.5281/zenodo.10458511"),
    ("ssaqs", "Garcia Ceja et al. 2026", "university students, Fitbit", "CC BY 4.0", "https://doi.org/10.5281/zenodo.18706837"),
    ("dime", "DIME pilot study", "Fitbit, sleep", "CC BY 4.0", "https://doi.org/10.5281/zenodo.8268744"),
]
GLUCOSE = [
    ("but", "BUT CGM", "Brno University of Technology, CGM and meals", "CC BY 4.0", "https://physionet.org/content/but-cgm/"),
    ("bigideas", "BIG IDEAs glycemic variability", "Dexcom G6 and food log", "ODC-By 1.0", "https://physionet.org/content/big-ideas-glycemic-wearable/"),
    ("hall", "Hall et al. 2018", "Dexcom G4, PLoS Biology, supplementary data", "CC BY 4.0", "https://doi.org/10.1371/journal.pbio.2005143"),
    ("klick", "Ng et al. 2022", "Freestyle Libre, PLOS Digital Health, supplementary data", "CC BY 4.0", "https://doi.org/10.1371/journal.pdig.0000072"),
    ("dime", "DIME pilot study", "Freestyle Libre", "CC BY 4.0", "https://doi.org/10.5281/zenodo.8268744"),
    ("colas", "Colas et al. 2019", "Medtronic iPro, PLoS ONE, supplementary data", "CC BY 4.0", "https://doi.org/10.1371/journal.pone.0225817"),
    ("stratify", "Sugimoto 2025", "Medtronic iPro", "CC BY 4.0", "https://doi.org/10.5281/zenodo.17678505"),
]


NAME = {key: name for key, name, *_ in DAILY + GLUCOSE}


def pct(s):
    return "n/a" if s is None else f"{100 * s[0]:+.1f}% ({100 * s[1]:+.1f} to {100 * s[2]:+.1f})"


def share(v):
    return f"{100 * v:.1f}%"


def groups(g):
    return ", ".join(f"{NAME[d]} {share(c)} ({n})" for d, (c, n, _) in g.items()) or "no dataset with so many"


def reason(why):
    for key, name in NAME.items():
        why = why.replace(f" in {key}", f" in {name}").replace(f", {key}", f", {name}")
    return why


def num(v):
    return f"{v:,.0f}" if abs(v) >= 1000 else f"{v:.2f}" if abs(v) < 10 else f"{v:.1f}"


def daily_part(d):
    out = ["## Daily figures", "",
           f"{sum(d['people']['train+val'].values())} people to train and calibrate, {d['test_people']} locked people to test, "
           f"{d['test_origins']:,} forecasts.", "",
           "Error is the mean absolute error of the median. The gain is the drop in CRPS, a score of the whole distribution, "
           "with the 95% interval of a bootstrap over people: against the best simple guess (last value, mean of the last 7 "
           "days or same weekday, whichever is best) and against a linear regression on the same history, which is itself a "
           "good model.", "",
           "Every forecast is made in the morning. Day 1 is the first day not known then: today for the figures of the day (steps, "
           "activity, mean heart rate), and tomorrow for those of the night, last night being on record.", "",
           "| Figure | Served | People | Error, 1 day | Simple guess, 1 day | Error, 8 to 14 days | Simple guess | Gain over the simple guess | Gain over the linear model | In the 90% interval |",
           "|---|---|---|---|---|---|---|---|---|---|"]
    for name, g in d["gates"].items():
        r = {x["days"]: x for x in d["rows"] if x["metric"] == name}
        if not r:
            out.append(f"| `{name}` | no | {g['people']} | | | | | | | |")
            continue
        w, one, far = r["1-14"], r["1"], r["8-14"]
        out.append(f"| `{name}` ({w['unit']}) | {'yes' if g['served'] else '**no**'} | {g['people']} | {num(one['mae'])} | {num(one['naive_mae'])} | "
                   f"{num(far['mae'])} | {num(far['naive_mae'])} | {pct(w['skill_naive'])} | {pct(w['skill_linear'])} | {share(w['coverage90'])} |")
    out += ["", "### Not served", ""]
    failed = [f"- `{n}`: {reason(g['why'])}." for n, g in d["gates"].items() if not g["served"]]
    out += failed or ["Every figure passed."]
    out += ["", "### By distance", "", "| Figure | Days ahead | Error | Best simple guess | Its error | Gain over it | Gain over the linear model | In the 90% interval |",
            "|---|---|---|---|---|---|---|---|"]
    for x in d["rows"]:
        out.append(f"| `{x['metric']}` | {x['days'].replace('-', ' to ')} | {num(x['mae'])} | {x['best_naive']} | {num(x['naive_mae'])} | "
                   f"{pct(x['skill_naive'])} | {pct(x['skill_linear'])} | {share(x['coverage90'])} |")
    out += ["", "### Interval by group of people", "", "The share of values inside the 90% interval in each dataset with 5 test people or more, 1 to 14 days ahead.", "",
            "| Figure | Share (people) |", "|---|---|"]
    out += [f"| `{x['metric']}` | {groups(x['groups'])} |" for x in d["rows"] if x["days"] == "1-14"]
    late = [(x, x["evening"]) for x in d["rows"] if x["days"] == "1" and x["evening"]]
    out += ["", "### A night that is not on record yet", "",
            "Until last night is synced, the figures of the night are forecast from the evening before, with yesterday's activity known. "
            "Day 1 is then the night that just ended. The gates ask the same of these forecasts, over 1 to 14 days.", "",
            "| Figure | Error, 1 day | Gain over the simple guess, 1 day | In the 90% interval |", "|---|---|---|---|"]
    out += [f"| `{x['metric']}` | {num(e['mae'])} | {pct(e['skill_naive'])} | {share(e['coverage90'])} |" for x, e in late]
    out += ["", "### Telling the model what is planned", "",
            "How much better the forecast of the other figures gets when the steps, sleep and activity of the coming days are "
            "told in advance. This is what goes together in the data, not what a change would cause.", "",
            "| Figure | Gain, 1 to 14 days |", "|---|---|"]
    out += [f"| `{x['metric']}` | {pct(x['skill_told'])} |" for x in d["rows"] if x["days"] == "1-14" and x["skill_told"]]
    return out


def today_part(d):
    a, b = d["rows"][0]["guesses"]
    out = ["## The day in progress", "",
           "Steps and mean heart rate of today, from the hours so far. The forecast of the morning is the daily model's; the other guess "
           "adds what the person's days usually hold after this hour to what today holds already. Four datasets tell the hours, so few "
           "people test it, and the gate on the 90% interval is wider: "
           f"{today.COVERAGE[0]:.0%} to {today.COVERAGE[1]:.0%}. The forecast has to beat both guesses over all hours.", ""]
    for name, g in d["gates"].items():
        out.append(f"- `{name}`: " + ("served." if g["served"] else f"**not served** ({reason(g['why'])})."))
    out += ["", "| Figure | At | People | Error | Error of the morning's forecast | Error of so far, then as usual | Gain over the first | Gain over the second | In the 90% interval |",
            "|---|---|---|---|---|---|---|---|---|"]
    for x in d["rows"]:
        g, h = x["guesses"][a], x["guesses"][b]
        out.append(f"| `{x['metric']}` | {str(x['hour']) + ':00' if x['hour'] else 'all hours'} | {x['people']} | {num(x['mae'])} | {num(g['mae'])} | "
                   f"{num(h['mae'])} | {pct(g['skill'])} | {pct(h['skill'])} | {share(x['coverage90'])} |")
    return out


def glucose_part(d):
    g = d["gates"]["blood_glucose"]
    whole = [x for x in d["rows"] if x["ahead"] == "0-120 min"]
    out = ["## Glucose", "",
           f"{sum(d['people']['train'].values())} people to train and calibrate, {d['test_people']} locked people to test. Nobody takes insulin.",
           "", f"Served: {'yes' if g['served'] else '**no** (' + g['why'] + ')'}.", "",
           "RMSE in mg/dL, the mean over people first. MARD is the mean error as a share of the reading.", "",
           f"{' and '.join(NAME[d] for d in glucose_data.SMOOTHED)} used a sensor that is calibrated after the fact, which smooths its curve "
           "and makes it easier to forecast. A server reads live sensors, so the rows without those people are the ones to expect.", "",
           "| Forecasts made | Ahead | People | RMSE | Last value | Linear model | MARD | Gain over the simple guess | Gain over the linear model | In the 90% interval |",
           "|---|---|---|---|---|---|---|---|---|---|"]
    for x in d["rows"]:
        out.append(f"| {x['origins']} | {x['ahead'].replace('-', ' to ')} | {x['people']} | {x['rmse']:.1f} | {x['rmse_last']:.1f} | {x['rmse_linear']:.1f} | "
                   f"{share(x['mard'])} | {pct(x['skill_naive'])} | {pct(x['skill_linear'])} | {share(x['coverage90'])} |")
    out += ["", "### Interval by group of people", "", "| Forecasts made | Share (people) |", "|---|---|"]
    out += [f"| {x['origins']} | {groups(x['groups'])} |" for x in whole]
    m, r = d["gates"]["meal_scenario"], {x["ahead"]: x for x in d["rows"] if x["origins"] == "before a meal"}
    rise = d["meal"]["rise"]
    top = max(range(len(rise)), key=rise.__getitem__)
    out += ["", "### A planned meal", "",
            f"Served: {'yes' if m['served'] else '**no** (' + m['why'] + ')'}. Forecasts made in the half hour before a meal of 15 g of "
            f"carbohydrates or more, without and with the meal ({m['people']} people).", "",
            "| Ahead | RMSE without | RMSE with | Gain | In the 90% interval, without | With |", "|---|---|---|---|---|---|"]
    out += [f"| {k.replace('-', ' to ')} | {x['rmse']:.1f} | {x['rmse_told']:.1f} | {pct(x['skill_told'])} | {share(x['coverage90'])} | {share(x['coverage90_told'])} |"
            for k, x in r.items()]
    out += ["", f"The model adds a rise of {rise[top]:.0f} mg/dL at its highest, {5 * top} minutes after a meal of 50 g, and it grows with the square root "
            "of the carbohydrates."]
    return out


def aside(people):
    test = sum(people["test"].values())
    return test / sum(sum(v.values()) for v in people.values())


def known(people, source):
    """Locked people who come from a dataset of model 2, where they were development people."""
    return sum(people["test"][d] for d in source.MODEL_2)


def main():
    version, results, out = sys.argv[1], Path(sys.argv[2]), Path(sys.argv[3])
    daily, hours, glucose = (json.loads((results / f"{n}.json").read_text()) for n in ("daily", "today", "glucose"))
    goal = [n for n, g in {**daily["gates"], **glucose["gates"]}.items() if g.get("goal_met")]
    asked = [n for n, g in {**daily["gates"], **glucose["gates"]}.items() if "goal_met" in g]
    page = [f"# Accuracy of the digital twin, model {version}", "",
            "How the models of the [digital twin](../twin.md) did on people they never saw. In every dataset, people chosen by a hash of "
            f"their id were set aside before the work began ({share(aside(daily['people']))} of them for the daily figures, "
            f"{share(aside(glucose['people']))} for glucose), and opened once, after every choice was made. This page is written by "
            "`ml/twin/report.py` from that evaluation, failures included.", "",
            "The people who tested an earlier model are in training now: their results were known, so they could not test again. "
            f"No dataset was added since model 2: all {known(daily['people'], data)} locked people of the daily figures and all "
            f"{known(glucose['people'], glucose_data)} of glucose helped to choose the settings of the models before this one. The networks "
            "of this model never trained on them, and nothing new in it was chosen on them.", "",
            "## Gates", "",
            "A figure is served only when, on the locked people and over the whole horizon:", "",
            "- its forecast beats the best simple guess, with the whole 95% interval above zero, and is better than it in every dataset with "
            f"{GROUP} test people or more;",
            f"- its 90% interval holds {COVERAGE_ALL[0]:.0%} to {COVERAGE_ALL[1]:.0%} of the values, and {COVERAGE_GROUP[0]:.0%} to "
            f"{COVERAGE_GROUP[1]:.0%} in every dataset with {GROUP} test people or more;",
            "- for a figure of the night, both hold as well when last night is not on record yet.", "",
            "Groups with fewer people are printed below and not judged: a sound forecast fails there by chance.", "",
            f"The goal set before the work was a gain of 15% over the best simple guess. {len(goal)} of {len(asked)} figures reach it"
            + (": " + ", ".join(f"`{n}`" for n in goal) if goal else "") + ".", "",
            *daily_part(daily), "", *today_part(hours), "", *glucose_part(glucose), "", "## Data", "",
            "The people of these open datasets made the models possible. Their data stays out of this repository, and out of the "
            "model files, which hold only weights and population means.", "",
            "| Dataset | For | What | Licence | People to train | People to test |", "|---|---|---|---|---|---|"]
    for use, sets, people in (("days", DAILY, daily["people"]), ("glucose", GLUCOSE, glucose["people"])):
        for key, name, what, licence, url in sets:
            train, test = [n[key] for n in people.values()]
            page.append(f"| [{name}]({url}) | {use} | {what} | {licence} | {train} | {test} |")
    page += ["", "## Limits", "",
             "- Most people here are healthy adults with a Fitbit, many of them students. Another device, age or health condition "
             "can do worse. `GET /v1/users/{id}/twin/accuracy` measures it for one person.",
             "- Heart rate variability, breathing rate, skin temperature and the hours of a day come from few people.",
             "- The glucose model saw nobody who takes insulin, and few people who logged their food.",
             "- The figures are for wellness. Nothing here was tested for diagnosis or treatment."]
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text("\n".join(page) + "\n")


if __name__ == "__main__":
    main()
