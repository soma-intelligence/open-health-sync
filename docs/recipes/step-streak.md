# Step goal streak

How many days did you reach your step goal, and what was your longest streak? This recipe
counts consecutive days that reached your goal over the last 30 completed calendar days.

Follow the [recipe setup](README.md#set-up-in-five-minutes) to configure your instance and key,
then run:

```sh
go run ./recipes/step-streak                     # 30 days, 8000 steps
go run ./recipes/step-streak -days 14 -goal 6000
```

Example output for the second command, with invented numbers:

```text
Daily goal: 6000 steps
Days at goal: 9 of 14
Days without a step count: 2
Longest streak (days): 4
```

## How it works

The recipe reads `GET /v1/users/{id}/daily` in the merged view, which picks one step count per
date from the best ranked source that has one. The window ends yesterday in your computer's
local calendar. A day below the goal or without a step count breaks the streak. If the window
has no daily step counts, the recipe explains that and exits with status 1.
