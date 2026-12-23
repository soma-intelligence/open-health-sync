// SPDX-License-Identifier: AGPL-3.0-only

package read

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/soma-intelligence/open-health-sync/internal/fusion"
	"github.com/soma-intelligence/open-health-sync/internal/model"
	"github.com/soma-intelligence/open-health-sync/internal/twin"
)

// The digital twin's reads. Everything is computed when it is asked for, from
// the merged view of what the server holds at that moment: a forecast is
// never stored, and data that is deleted or no longer consented to is gone
// from the next one. See docs/twin.md.

// Reasons a figure is left out of a forecast.
const (
	TwinNotEnough   = "not_enough_data"     // too few days or readings
	TwinNotAccurate = "not_accurate_enough" // the model missed a gate on the test people
	TwinStale       = "stale"               // the last reading is too old
	TwinTooLate     = "too_late"            // the planned meal comes after the forecast's end
	TwinInsulin     = "insulin"             // the user has insulin records or a prescription: the model saw nobody who takes it
)

const (
	twinDaysBack    = twin.DailyYear
	twinStep        = 5 * time.Minute
	twinGlucoseBack = 14 * twin.GlucoseDay           // steps of glucose read
	twinGlucoseOld  = twin.GlucoseHorizon * twinStep // past it the whole forecast would be over
	twinWornHours   = 14                             // hours with a heart rate a day needs for its mean
	twinMealMinutes = twin.GlucoseHorizon * 5
	twinMeal        = "meal_scenario"
	twinReplayDays  = 60
	twinReplaySteps = 7 * twin.GlucoseDay
)

// TwinQuery is what the twin's reads take.
type TwinQuery struct {
	// Now is the moment the forecast is made at.
	Now time.Time
	// Location is the time zone of the user's days. Nil means the zone
	// stored for the user, else UTC.
	Location *time.Location
	// Policy ranks the user's sources; nil reads the stored orders.
	Policy *fusion.Policy
	// Meal is a meal the glucose forecast is made with as well; nil means none.
	Meal *TwinPlannedMeal
}

// TwinPlannedMeal is a meal some time from now.
type TwinPlannedMeal struct {
	Carbs float64 // grams
	In    time.Duration
}

// PlanTwinMeal checks a planned meal: its carbohydrates and the minutes until
// it is eaten. The error is for the caller of the API.
func PlanTwinMeal(carbs float64, minutes int) (*TwinPlannedMeal, error) {
	if !(carbs >= 1 && carbs <= twin.MaxMealCarbs) {
		return nil, fmt.Errorf("meal_carbs: 1 to %d grams of carbohydrates", twin.MaxMealCarbs)
	}
	if minutes < 0 || minutes > twinMealMinutes {
		return nil, fmt.Errorf("meal_in: 0 to %d minutes from now", twinMealMinutes)
	}
	return &TwinPlannedMeal{carbs, time.Duration(minutes) * time.Minute}, nil
}

// begin checks the user, fills the time zone in, and returns the context the
// pages are read under.
func (q *TwinQuery) begin(ctx context.Context, db Querier, tenantID, userID uuid.UUID) (context.Context, error) {
	ctx = HoistLookups(ctx)
	if err := userExists(ctx, db, tenantID, userID); err != nil || q.Location != nil {
		return ctx, err
	}
	var name string
	if err := db.QueryRow(ctx, `SELECT coalesce(timezone, '') FROM ohs_core.end_users WHERE tenant_id = $1 AND id = $2`,
		tenantID, userID).Scan(&name); err != nil {
		return ctx, fmt.Errorf("read: twin: time zone: %w", err)
	}
	// An empty name is UTC, as is one this server's zone data does not hold.
	if loc, err := time.LoadLocation(name); err == nil {
		q.Location = loc
	} else {
		q.Location = time.UTC
	}
	return ctx, nil
}

// TwinInterval is a forecast value: its median and the central intervals that
// hold the value in 50% and in 90% of cases.
type TwinInterval struct {
	Median float64 `json:"median"`
	Low50  float64 `json:"low_50"`
	High50 float64 `json:"high_50"`
	Low90  float64 `json:"low_90"`
	High90 float64 `json:"high_90"`
}

func twinInterval(f *twin.Forecast, h int) TwinInterval {
	l50, h50 := f.Interval(h, 0.5)
	l90, h90 := f.Interval(h, 0.9)
	return TwinInterval{round2(f.Median(h)), round2(l50), round2(h50), round2(l90), round2(h90)}
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// TwinLeftOut is a figure without a forecast, and why.
type TwinLeftOut struct {
	Metric string `json:"metric"`
	Reason string `json:"reason"`
}

// TwinDay is the forecast of one local day.
type TwinDay struct {
	Date string `json:"date"` // YYYY-MM-DD
	TwinInterval
}

// TwinDailyMetric is the forecast of one daily figure.
type TwinDailyMetric struct {
	Metric string `json:"metric"`
	Unit   string `json:"unit"`
	// DaysSeen is how many of the last 56 days hold the figure.
	DaysSeen int       `json:"days_seen"`
	Days     []TwinDay `json:"days"`
}

// TwinDaily is the daily forecast of a user.
type TwinDaily struct {
	Model    string `json:"model"`
	TimeZone string `json:"tz"`
	// LastDay is the last day read: yesterday, today being unfinished.
	LastDay string            `json:"last_day"`
	Metrics []TwinDailyMetric `json:"metrics"`
	LeftOut []TwinLeftOut     `json:"left_out"`
}

// TwinDailyForecast forecasts the user's daily figures for today and the 13
// days after it.
func TwinDailyForecast(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q TwinQuery) (TwinDaily, error) {
	m, err := twin.Daily()
	if err != nil {
		return TwinDaily{}, err
	}
	if ctx, err = q.begin(ctx, db, tenantID, userID); err != nil {
		return TwinDaily{}, err
	}
	days, last, err := twinDays(ctx, db, tenantID, userID, q)
	if err != nil {
		return TwinDaily{}, err
	}
	got, err := m.Forecast(days, last.Weekday())
	if err != nil {
		return TwinDaily{}, err
	}
	out := TwinDaily{Model: m.Version(), TimeZone: q.Location.String(), LastDay: last.Format(time.DateOnly),
		Metrics: []TwinDailyMetric{}, LeftOut: []TwinLeftOut{}}
	for c, metric := range m.Metrics() {
		if !metric.Served {
			out.LeftOut = append(out.LeftOut, TwinLeftOut{metric.Name, TwinNotAccurate})
			continue
		}
		if len(got) == 0 || got[0].Metric != metric.Name {
			out.LeftOut = append(out.LeftOut, TwinLeftOut{metric.Name, TwinNotEnough})
			continue
		}
		f := &got[0]
		got = got[1:]
		d := TwinDailyMetric{Metric: f.Metric, Unit: f.Unit, DaysSeen: twin.DaysSeen(days, c), Days: make([]TwinDay, len(f.Ahead))}
		for h := range f.Ahead {
			d.Days[h] = TwinDay{last.AddDate(0, 0, h+1).Format(time.DateOnly), twinInterval(f, h)}
		}
		out.Metrics = append(out.Metrics, d)
	}
	return out, nil
}

// TwinStep is the glucose forecast of one moment.
type TwinStep struct {
	At time.Time `json:"at"`
	TwinInterval
}

// TwinGlucose is the glucose forecast of a user.
type TwinGlucose struct {
	Model  string `json:"model"`
	Metric string `json:"metric"`
	Unit   string `json:"unit"`
	// LastReading is the reading the forecast starts from, nil without one.
	LastReading *time.Time `json:"last_reading"`
	Steps       []TwinStep `json:"steps"`
	// Meal is the same forecast once the planned meal is eaten, nil without one.
	Meal    *TwinMeal     `json:"meal"`
	LeftOut []TwinLeftOut `json:"left_out"`
}

// TwinMeal is a glucose forecast that knows of a meal to come.
type TwinMeal struct {
	At     time.Time  `json:"at"`
	CarbsG float64    `json:"carbs_g"`
	Steps  []TwinStep `json:"steps"`
}

// TwinGlucoseForecast forecasts the user's glucose for the two hours after
// the last reading, and once more with the query's meal.
func TwinGlucoseForecast(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q TwinQuery) (TwinGlucose, error) {
	m, err := twin.Glucose()
	if err != nil {
		return TwinGlucose{}, err
	}
	metric := m.Metric()
	out := TwinGlucose{Model: m.Version(), Metric: metric.Name, Unit: metric.Unit, Steps: []TwinStep{}, LeftOut: []TwinLeftOut{}}
	without := func(reason string) (TwinGlucose, error) {
		out.LeftOut = append(out.LeftOut, TwinLeftOut{metric.Name, reason})
		return out, nil
	}
	if ctx, err = q.begin(ctx, db, tenantID, userID); err != nil {
		return TwinGlucose{}, err
	}
	if !metric.Served {
		return without(TwinNotAccurate)
	}
	f, reason, err := twinSteps(ctx, db, tenantID, userID, q)
	if err != nil {
		return TwinGlucose{}, err
	}
	if reason != "" {
		return without(reason)
	}
	last := f.last.UTC()
	out.LastReading = &last
	if q.Now.Sub(last) >= twinGlucoseOld {
		return without(TwinStale)
	}
	got, err := m.Forecast(f.steps, f.slot)
	if errors.Is(err, twin.ErrNotEnough) {
		return without(TwinNotEnough)
	}
	if err != nil {
		return TwinGlucose{}, err
	}
	steps := func(f *twin.Forecast) []TwinStep {
		s := make([]TwinStep, len(f.Ahead))
		for h := range s {
			s[h] = TwinStep{last.Add(time.Duration(h+1) * twinStep), twinInterval(f, h)}
		}
		return s
	}
	out.Steps = steps(got)
	if q.Meal == nil {
		return out, nil
	}
	if !m.MealScenario().Served {
		out.LeftOut = append(out.LeftOut, TwinLeftOut{twinMeal, TwinNotAccurate})
		return out, nil
	}
	at := q.Now.Add(q.Meal.In).UTC()
	// A meal counts from the step it falls after, as in the training data; step 0
	// is five minutes after the last reading.
	ahead := max(int(at.Sub(last)/twinStep)-1, 0)
	if ahead >= twin.GlucoseHorizon {
		out.LeftOut = append(out.LeftOut, TwinLeftOut{twinMeal, TwinTooLate})
		return out, nil
	}
	with, err := m.WithMeal(got, ahead, q.Meal.Carbs)
	if err != nil {
		return TwinGlucose{}, err
	}
	out.Meal = &TwinMeal{at.Truncate(time.Second), q.Meal.Carbs, steps(with)}
	return out, nil
}

// TwinScore is how past forecasts of one figure, some way ahead, compare with
// what the user's devices recorded afterwards.
type TwinScore struct {
	Metric string `json:"metric"`
	Unit   string `json:"unit"`
	// Ahead is an ISO 8601 duration: P1D, PT30M.
	Ahead string `json:"ahead"`
	// Forecasts is how many were compared.
	Forecasts int `json:"forecasts"`
	// MeanError is the mean absolute error of the median, and
	// LastValueError that of repeating the last known value.
	MeanError      float64 `json:"mean_error"`
	LastValueError float64 `json:"last_value_error"`
	// Within90 is the share of values the 90% interval held.
	Within90 float64 `json:"within_90"`
}

// TwinAccuracy replays the user's own past.
type TwinAccuracy struct {
	Daily   []TwinScore `json:"daily"`
	Glucose []TwinScore `json:"glucose"`
}

// TwinAccuracyOf makes the forecasts the user would have had on each of the
// last 60 days, and every two hours of the last 7 days for glucose, from what was
// recorded before each, and compares them with what came after.
func TwinAccuracyOf(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q TwinQuery) (TwinAccuracy, error) {
	daily, err := twin.Daily()
	if err != nil {
		return TwinAccuracy{}, err
	}
	glucose, err := twin.Glucose()
	if err != nil {
		return TwinAccuracy{}, err
	}
	if ctx, err = q.begin(ctx, db, tenantID, userID); err != nil {
		return TwinAccuracy{}, err
	}
	out := TwinAccuracy{Daily: []TwinScore{}, Glucose: []TwinScore{}}
	days, last, err := twinDays(ctx, db, tenantID, userID, q)
	if err != nil {
		return TwinAccuracy{}, err
	}
	scores, err := daily.Replay(ctx, days, last.Weekday(), twinReplayDays, []int{1, 7, 14})
	if err != nil {
		return TwinAccuracy{}, err
	}
	for _, s := range scores {
		out.Daily = append(out.Daily, twinScore(s, fmt.Sprintf("P%dD", s.Ahead)))
	}
	f, reason, err := twinSteps(ctx, db, tenantID, userID, q)
	if err != nil {
		return TwinAccuracy{}, err
	}
	if reason != "" || !glucose.Metric().Served {
		return out, nil
	}
	scores, err = glucose.Replay(ctx, f.steps, f.slot, twinReplaySteps, twin.GlucoseHorizon, []int{6, 12, 24})
	if err != nil {
		return TwinAccuracy{}, err
	}
	for _, s := range scores {
		out.Glucose = append(out.Glucose, twinScore(s, fmt.Sprintf("PT%dM", 5*s.Ahead)))
	}
	return out, nil
}

func twinScore(s twin.Score, ahead string) TwinScore {
	return TwinScore{s.Metric, s.Unit, ahead, s.N, round2(s.MAE), round2(s.LastValueMAE), round2(s.Within90)}
}

// everyPage reads a list to its end.
func everyPage[T any](q Query, list func(Query) (Page[T], error), each func(*T)) error {
	q.Limit = MaxLimit
	for {
		p, err := list(q)
		if err != nil {
			return err
		}
		for i := range p.Records {
			each(&p.Records[i])
		}
		if p.NextCursor == "" {
			return nil
		}
		q.Cursor = p.NextCursor
	}
}

// twinSeries is one source of a daily figure, a value per day of the frame,
// NaN where it has none.
type twinSeries []float64

func newTwinSeries() twinSeries {
	s := make(twinSeries, twinDaysBack)
	for i := range s {
		s[i] = math.NaN()
	}
	return s
}

func (s twinSeries) set(i int, v *float64) {
	if v != nil && i >= 0 && i < len(s) {
		s[i] = *v
	}
}

func (s twinSeries) count() int {
	n := 0
	for _, v := range s {
		if !math.IsNaN(v) {
			n++
		}
	}
	return n
}

// longest is the series with the most days, the earlier one on a tie. A
// figure comes from one series only: two ways of measuring it, taken in turns,
// would read as changes of the person.
func longest(all ...twinSeries) twinSeries {
	best := all[0]
	for _, s := range all[1:] {
		if s.count() > best.count() {
			best = s
		}
	}
	return best
}

// twinDays reads the year of days that ended yesterday, oldest first, and the
// date of the last one (at midnight UTC).
func twinDays(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q TwinQuery) ([]twin.Day, time.Time, error) {
	loc := q.Location
	now := q.Now.In(loc)
	last := time.Date(now.Year(), now.Month(), now.Day()-1, 0, 0, 0, 0, time.UTC)
	first := last.AddDate(0, 0, 1-twinDaysBack)
	// local is the midnight that starts a day of the frame.
	local := func(i int) time.Time { return time.Date(first.Year(), first.Month(), first.Day()+i, 0, 0, 0, 0, loc) }
	index := func(t time.Time) int {
		y, m, d := t.In(loc).Date()
		return int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Sub(first) / (24 * time.Hour))
	}

	steps, resting, hrv := newTwinSeries(), newTwinSeries(), newTwinSeries()
	err := everyPage(Query{Start: first, End: last.AddDate(0, 0, 1), Policy: q.Policy},
		func(q Query) (Page[DailySummary], error) { return Daily(ctx, db, tenantID, userID, q) },
		func(d *DailySummary) {
			day, err := time.Parse(time.DateOnly, d.Date)
			if err != nil {
				return
			}
			i := int(day.Sub(first) / (24 * time.Hour))
			if d.StepCount != nil {
				v := float64(*d.StepCount)
				steps.set(i, &v)
			}
			resting.set(i, d.RestingHR)
			hrv.set(i, d.HRVAvgMs)
		})
	if err != nil {
		return nil, time.Time{}, err
	}

	var nights twinNights
	err = everyPage(Query{Start: local(-1), End: local(twinDaysBack), Policy: q.Policy},
		func(q Query) (Page[SleepSession], error) { return Sleep(ctx, db, tenantID, userID, q) },
		func(s *SleepSession) {
			if s.BedtimeEnd != nil {
				nights.add(index(*s.BedtimeEnd), s, loc)
			}
		})
	if err != nil {
		return nil, time.Time{}, err
	}

	stats := func(quantity, interval string, each func(*StatsBucket)) error {
		s, err := SampleStats(ctx, db, tenantID, userID, StatsQuery{Type: quantity, Interval: interval,
			Start: local(0), End: local(twinDaysBack), Location: loc, Policy: q.Policy})
		for i := range s.Buckets {
			each(&s.Buckets[i])
		}
		return err
	}
	mean := func(quantity string) (twinSeries, error) {
		s := newTwinSeries()
		return s, stats(quantity, IntervalDay, func(b *StatsBucket) { s.set(index(b.Start), &b.Avg) })
	}
	sum := func(quantities ...string) (twinSeries, error) {
		s := newTwinSeries()
		for _, quantity := range quantities {
			if err := stats(quantity, IntervalDay, func(b *StatsBucket) {
				i := index(b.Start)
				if i < 0 || i >= len(s) {
					return
				}
				if math.IsNaN(s[i]) {
					s[i] = 0
				}
				s[i] += b.Sum
			}); err != nil {
				return nil, err
			}
		}
		return s, nil
	}

	// The day's mean heart rate is the mean of its hours, so that a workout
	// recorded every second does not weigh more than the rest of the day.
	beats, hours := newTwinSeries(), make([]int, twinDaysBack)
	if err := stats(model.QTHeartRate, IntervalHour, func(b *StatsBucket) {
		if i := index(b.Start); i >= 0 && i < len(beats) {
			if hours[i]++; hours[i] == 1 {
				beats[i] = 0
			}
			beats[i] += b.Avg
		}
	}); err != nil {
		return nil, time.Time{}, err
	}
	for i, n := range hours {
		if beats[i] /= float64(n); n < twinWornHours {
			beats[i] = math.NaN()
		}
	}

	restingSamples, err := mean(model.QTRestingHeartRate)
	if err != nil {
		return nil, time.Time{}, err
	}
	hrvSamples, err := mean(model.QTHRVRMSSD)
	if err != nil {
		return nil, time.Time{}, err
	}
	breaths, err := mean(model.QTRespiratoryRate)
	if err != nil {
		return nil, time.Time{}, err
	}
	skin, err := mean(model.QTSkinTemperature)
	if err != nil {
		return nil, time.Time{}, err
	}
	wrist, err := mean("apple_sleeping_wrist_temperature")
	if err != nil {
		return nil, time.Time{}, err
	}
	active, err := sum(model.QTModerateActivityTime, model.QTVigorousActivityTime)
	if err != nil {
		return nil, time.Time{}, err
	}
	exercise, err := sum("apple_exercise_time")
	if err != nil {
		return nil, time.Time{}, err
	}

	n := nights.series()
	days := make([]twin.Day, twinDaysBack)
	put := func(c int, s twinSeries) {
		for i := range days {
			days[i][c] = s[i]
		}
	}
	put(twin.RestingHeartRate, longest(resting, restingSamples, n.resting))
	put(twin.HRV, longest(hrv, hrvSamples, n.hrv))
	put(twin.HeartRateMean, beats)
	put(twin.RespiratoryRate, longest(n.breaths, breaths))
	put(twin.SkinTemperatureDeviation, longest(skin, wrist).centred())
	put(twin.SleepMinutes, n.asleep)
	put(twin.AwakeMinutes, n.awake)
	put(twin.DeepMinutes, n.deep)
	put(twin.REMMinutes, n.rem)
	put(twin.SleepMidpoint, n.midpoint)
	put(twin.StepCount, steps)
	put(twin.ActiveMinutes, longest(active, exercise).zeroWhere(steps))
	return days, last, nil
}

// centred subtracts the mean, which turns a temperature into its deviation.
func (s twinSeries) centred() twinSeries {
	total, n := 0.0, 0.0
	for _, v := range s {
		if !math.IsNaN(v) {
			total, n = total+v, n+1
		}
	}
	for i := range s {
		s[i] -= total / max(n, 1)
	}
	return s
}

// zeroWhere sets the unknown days on which other is known to 0: a device that
// counts steps and exercise writes no exercise on a day without any. A series
// without a value stays unknown.
func (s twinSeries) zeroWhere(other twinSeries) twinSeries {
	if s.count() == 0 {
		return s
	}
	for i := range s {
		if math.IsNaN(s[i]) && !math.IsNaN(other[i]) {
			s[i] = 0
		}
	}
	return s
}

// twinNights adds up the sleep of each day: a sleep belongs to the local day
// it ends on. The longest one gives the midpoint and the vital signs.
type twinNights struct {
	days map[int]*twinNight
}

type twinNight struct {
	asleep, awake, deep, rem *float64 // minutes
	main                     *SleepSession
	midpoint                 float64
}

func (n *twinNights) add(day int, s *SleepSession, loc *time.Location) {
	if s.TotalSleepSeconds == nil {
		return
	}
	if n.days == nil {
		n.days = map[int]*twinNight{}
	}
	d := n.days[day]
	if d == nil {
		d = &twinNight{}
		n.days[day] = d
	}
	plus := func(dst **float64, seconds *int) {
		if seconds == nil {
			return
		}
		v := float64(*seconds) / 60
		if *dst != nil {
			v += **dst
		}
		*dst = &v
	}
	plus(&d.asleep, s.TotalSleepSeconds)
	plus(&d.awake, s.AwakeSeconds)
	plus(&d.deep, s.DeepSleepSeconds)
	plus(&d.rem, s.REMSleepSeconds)
	if d.main == nil || *s.TotalSleepSeconds > *d.main.TotalSleepSeconds {
		d.main = s
		end := s.BedtimeEnd.In(loc)
		midnight := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, loc)
		d.midpoint = (s.BedtimeStart.Sub(midnight) + s.BedtimeEnd.Sub(midnight)).Hours() / 2
	}
}

type twinNightSeries struct {
	asleep, awake, deep, rem, midpoint, resting, hrv, breaths twinSeries
}

func (n *twinNights) series() twinNightSeries {
	s := twinNightSeries{newTwinSeries(), newTwinSeries(), newTwinSeries(), newTwinSeries(), newTwinSeries(),
		newTwinSeries(), newTwinSeries(), newTwinSeries()}
	for i, d := range n.days {
		s.asleep.set(i, d.asleep)
		s.awake.set(i, d.awake)
		s.deep.set(i, d.deep)
		s.rem.set(i, d.rem)
		s.midpoint.set(i, &d.midpoint)
		s.resting.set(i, d.main.RestingHR)
		s.hrv.set(i, d.main.HRVAvgMs)
		s.breaths.set(i, d.main.RespiratoryRate)
	}
	return s
}

// twinGlucoseFrame is a record of glucose on a five minute grid that ends at
// the last reading.
type twinGlucoseFrame struct {
	steps []twin.GlucoseStep
	last  time.Time
	slot  int // the last step's place in its local day
}

// twinSteps reads the last 14 days of glucose and meals. A reason comes back
// instead of a frame when there is nothing to forecast from.
func twinSteps(ctx context.Context, db Querier, tenantID, userID uuid.UUID, q TwinQuery) (twinGlucoseFrame, string, error) {
	var insulin bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ohs_data.quantity_samples
		WHERE tenant_id = $1 AND user_id = $2 AND quantity_type = 'insulin_delivery')`, tenantID, userID).Scan(&insulin); err != nil {
		return twinGlucoseFrame{}, "", fmt.Errorf("read: twin: %w", err)
	}
	if !insulin {
		// A health system's record can name it when no device does.
		prescribed, _, err := ClinicalRecords(ctx, db, tenantID, userID, ClinicalFilter{Types: []string{"MedicationRequest"},
			Keep: func(r ClinicalRecord) bool { return namesInsulin(r.Resource) }}, 0, 1)
		if err != nil {
			return twinGlucoseFrame{}, "", err
		}
		insulin = len(prescribed) > 0
	}
	if insulin {
		return twinGlucoseFrame{}, TwinInsulin, nil
	}
	start, end := q.Now.Add(-twinGlucoseBack*twinStep), q.Now.Add(time.Nanosecond)
	var readings []twinReading
	if err := everyPage(Query{Type: "blood_glucose", Start: start, End: end, Policy: q.Policy},
		func(q Query) (Page[Sample], error) { return Samples(ctx, db, tenantID, userID, q) },
		func(s *Sample) { readings = append(readings, twinReading{s.StartDate, s.Value}) }); err != nil {
		return twinGlucoseFrame{}, "", err
	}
	if len(readings) == 0 {
		return twinGlucoseFrame{}, TwinNotEnough, nil
	}
	var meals []NutritionLog
	if err := everyPage(Query{Start: start, End: end, Policy: q.Policy},
		func(q Query) (Page[NutritionLog], error) { return Nutrition(ctx, db, tenantID, userID, q) },
		func(m *NutritionLog) { meals = append(meals, *m) }); err != nil {
		return twinGlucoseFrame{}, "", err
	}
	return glucoseGrid(readings, oneLog(meals), q.Location), "", nil
}

// insulins finds a prescription for insulin: by the word, by the start of its
// ATC code, or by a brand name.
var insulins = regexp.MustCompile(`(?i)insulin|"A10A|\b(abasaglar|actrapid|admelog|afrezza|apidra|basaglar|fiasp|humalog|humulin|` +
	`insuman|lantus|levemir|lyumjev|myxredlin|novolin|novolog|novomix|novorapid|rezvoglar|ryzodeg|semglee|soliqua|toujeo|tresiba|xultophy)\b`)

func namesInsulin(resource []byte) bool { return insulins.Match(resource) }

// oneLog keeps the meals of the provider that logged the most. Food has no
// merged view, and a meal two apps report must not count twice.
func oneLog(meals []NutritionLog) []NutritionLog {
	n := map[string]int{}
	best := ""
	for i := range meals {
		p := meals[i].Provider
		if n[p]++; n[p] > n[best] || n[p] == n[best] && p < best {
			best = p
		}
	}
	return slices.DeleteFunc(meals, func(m NutritionLog) bool { return m.Provider != best })
}

type twinReading struct {
	at    time.Time
	value float64 // mg/dL
}

// glucoseGrid lays readings (oldest first, at least one) and meals on the
// grid. Food counts as known, zeros included, on the local days with a log.
func glucoseGrid(readings []twinReading, meals []NutritionLog, loc *time.Location) twinGlucoseFrame {
	last := readings[len(readings)-1].at
	n := int(last.Sub(readings[0].at)/twinStep) + 1
	f := twinGlucoseFrame{steps: make([]twin.GlucoseStep, n), last: last}
	local := last.In(loc)
	f.slot = (local.Hour()*60 + local.Minute()) / 5
	day := func(t time.Time) string { return t.In(loc).Format(time.DateOnly) }
	logged := map[string]bool{}
	for i := range meals {
		logged[day(meals[i].StartDate)] = true
	}
	for i := range f.steps {
		f.steps[i] = twin.NoGlucoseStep()
		if s := &f.steps[i]; logged[day(last.Add(-time.Duration(n-1-i)*twinStep))] {
			s.Carbs, s.Protein, s.Fat = 0, 0, 0
		}
	}
	// The grid counts back from the last reading. A reading belongs to the step
	// closest to it, a meal to the step before it, as in the training data.
	back := func(t time.Time) float64 { return float64(last.Sub(t)) / float64(twinStep) }
	for _, r := range readings {
		if i := n - 1 - int(math.Round(back(r.at))); i >= 0 {
			f.steps[i].Glucose = r.value
		}
	}
	for i := range meals {
		m := &meals[i]
		k := n - 1 - int(math.Ceil(back(m.StartDate)))
		if k < 0 || k >= n {
			continue
		}
		for _, g := range []struct {
			dst *float64
			v   *float64
		}{{&f.steps[k].Carbs, m.CarbsG}, {&f.steps[k].Protein, m.ProteinG}, {&f.steps[k].Fat, m.FatG}} {
			if g.v != nil && *g.v > 0 {
				*g.dst += *g.v
			}
		}
	}
	return f
}
