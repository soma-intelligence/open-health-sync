// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dayRec(src DaySource, zone, from, to string, v float64) dayRecord {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		panic(err)
	}
	at := func(s string) time.Time {
		t, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			panic(err)
		}
		return t.UTC()
	}
	return dayRecord{start: at(from), end: at(to), value: v, zone: loc, source: src}
}

func TestMergeDayType(t *testing.T) {
	watch := DaySource{Source: "apple_health", BundleID: "com.apple.health.W", ProductType: "Watch7,1", Worn: true}
	phone := DaySource{Source: "apple_health", BundleID: "com.apple.health.P", ProductType: "iPhone16,1"}
	diary := DaySource{Source: "apple_health", BundleID: "com.example.diary"}
	day := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	paris, tokyo := "Europe/Paris", "Asia/Tokyo"
	yes := true
	typed := dayRec(diary, paris, "2026-05-10 09:00", "2026-05-10 10:00", 2000)
	typed.typed = &yes

	for name, tc := range map[string]struct {
		recs    []dayRecord
		want    float64
		records int
		shares  []float64
	}{
		"the phone goes on where the watch stops": {[]dayRecord{
			dayRec(watch, paris, "2026-05-10 08:00", "2026-05-10 09:00", 3000),
			dayRec(phone, paris, "2026-05-10 08:00", "2026-05-10 09:00", 2500),
			dayRec(phone, paris, "2026-05-10 18:00", "2026-05-10 19:00", 4000),
		}, 7000, 2, []float64{4000.0 / 7000, 3000.0 / 7000}},
		"a day total written at midnight does not count twice": {[]dayRecord{
			dayRec(watch, paris, "2026-05-10 08:00", "2026-05-10 09:00", 3000),
			dayRec(diary, paris, "2026-05-10 00:00", "2026-05-10 23:59", 6000),
		}, 3000, 1, []float64{1}},
		"a record of the day before covers what it overlaps": {[]dayRecord{
			dayRec(watch, paris, "2026-05-09 23:50", "2026-05-10 00:10", 100),
			dayRec(phone, paris, "2026-05-10 00:05", "2026-05-10 00:15", 90),
			dayRec(phone, paris, "2026-05-10 09:00", "2026-05-10 09:10", 500),
		}, 500, 1, []float64{1}},
		"records that only touch are two": {[]dayRecord{
			dayRec(watch, paris, "2026-05-10 09:00", "2026-05-10 09:10", 500),
			dayRec(phone, paris, "2026-05-10 09:10", "2026-05-10 09:20", 600),
		}, 1100, 2, []float64{600.0 / 1100, 500.0 / 1100}},
		"a flight: each record by its own local date": {[]dayRecord{
			dayRec(watch, paris, "2026-05-10 10:00", "2026-05-10 11:00", 1000),
			dayRec(watch, tokyo, "2026-05-10 21:00", "2026-05-10 22:00", 700),
			dayRec(watch, tokyo, "2026-05-11 08:00", "2026-05-11 09:00", 900),
		}, 1700, 2, []float64{1}},
	} {
		t.Run(name, func(t *testing.T) {
			for range 20 { // any order of arrival
				rand.Shuffle(len(tc.recs), func(i, j int) { tc.recs[i], tc.recs[j] = tc.recs[j], tc.recs[i] })
				got, ok := mergeDayType(day, tc.recs, []string{"apple_health"})
				require.True(t, ok)
				assert.Equal(t, tc.want, got.Value)
				assert.Equal(t, tc.records, got.Records)
				var shares []float64
				for _, s := range got.Sources {
					shares = append(shares, s.Share)
				}
				assert.InDeltaSlice(t, tc.shares, shares, 1e-9)
			}
		})
	}

	got, ok := mergeDayType(day, []dayRecord{typed, dayRec(phone, paris, "2026-05-10 09:30", "2026-05-10 09:40", 300)}, nil)
	require.True(t, ok)
	assert.Equal(t, 2000.0, got.Value, "the diary covers more of the day")
	require.NotNil(t, got.Measured)
	assert.Equal(t, 300.0, *got.Measured, "without it, what it hid counts again")
	assert.True(t, got.Unknown, "the phone's record does not say")

	_, ok = mergeDayType(day, []dayRecord{dayRec(watch, paris, "2026-05-09 10:00", "2026-05-09 11:00", 10)}, nil)
	assert.False(t, ok, "no record of the day")
}

// Two devices of one provider, both worn and told apart by device id only,
// are two sources: the one that recorded more of the day goes first, and the
// other only fills what the first did not record.
func TestMergeDayTypeTwoDevicesOfOneProvider(t *testing.T) {
	a := DaySource{Source: "withings", Name: "Withings", DeviceID: "dev-a", Worn: true}
	b := DaySource{Source: "withings", Name: "Withings", DeviceID: "dev-b", Worn: true}
	day := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	recs := []dayRecord{
		dayRec(a, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 12:00", 4000),
		dayRec(b, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 10:00", 900),
		dayRec(b, "Europe/Paris", "2026-05-10 15:00", "2026-05-10 16:00", 800),
	}
	for range 20 {
		rand.Shuffle(len(recs), func(i, j int) { recs[i], recs[j] = recs[j], recs[i] })
		got, ok := mergeDayType(day, recs, []string{"withings"})
		require.True(t, ok)
		assert.Equal(t, 4800.0, got.Value)
		assert.Equal(t, 2, got.Records)
		require.Len(t, got.Sources, 2)
		assert.Equal(t, "dev-a", got.Sources[0].DeviceID)
		assert.Equal(t, 800.0, got.Min)
		assert.Equal(t, 4000.0, got.Max)
	}
}

func TestMergeDayTypeIgnoresNonFiniteValues(t *testing.T) {
	src := DaySource{Source: "apple_health", BundleID: "com.apple.health.W"}
	day := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	got, ok := mergeDayType(day, []dayRecord{
		dayRec(src, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 09:00", math.NaN()),
		dayRec(src, "Europe/Paris", "2026-05-10 10:00", "2026-05-10 11:00", math.Inf(1)),
		dayRec(src, "Europe/Paris", "2026-05-10 12:00", "2026-05-10 13:00", 40),
	}, nil)
	require.True(t, ok)
	assert.Equal(t, 40.0, got.Value)
	assert.Equal(t, 1, got.Records)
}

var (
	testDay   = time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	testOrder = []string{"apple_health"}
)

func shuffled(recs []dayRecord) []dayRecord {
	out := append([]dayRecord(nil), recs...)
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// A device renamed during the day is still one source.
func TestMergeDayTypeRenamedDeviceIsOneSource(t *testing.T) {
	old := DaySource{Source: "apple_health", BundleID: "com.example.tracker", Name: "Pixel"}
	renamed := DaySource{Source: "apple_health", BundleID: "com.example.tracker", Name: "Pixel 2"}
	recs := []dayRecord{
		dayRec(old, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 09:00", 4000),
		dayRec(renamed, "Europe/Paris", "2026-05-10 08:30", "2026-05-10 09:30", 2000),
	}
	got, ok := mergeDayType(testDay, recs, testOrder)
	require.True(t, ok)
	assert.Equal(t, 6000.0, got.Value)
	assert.Len(t, got.Sources, 1)
}

// Two day totals of one provider that cover the same time: the larger goes
// first, not the one whose device id sorts first.
func TestMergeDayTypeEqualCoverageLargerTotalWins(t *testing.T) {
	small := DaySource{Source: "withings", Name: "Withings", DeviceID: "dev-1"}
	large := DaySource{Source: "withings", Name: "Withings", DeviceID: "dev-2"}
	recs := []dayRecord{
		dayRec(small, "Europe/Paris", "2026-05-10 00:00", "2026-05-10 23:59", 900),
		dayRec(large, "Europe/Paris", "2026-05-10 00:00", "2026-05-10 23:59", 9000),
	}
	for range 20 {
		got, ok := mergeDayType(testDay, shuffled(recs), []string{"withings"})
		require.True(t, ok)
		assert.Equal(t, 9000.0, got.Value)
	}
}

// The descriptive fields of a source do not depend on which record arrives first.
func TestMergeDayTypeSourceFieldsDoNotDependOnArrival(t *testing.T) {
	base := DaySource{Source: "apple_health", BundleID: "com.example.tracker"}
	first, second, third := base, base, base
	first.Name, first.ProductType = "Old", "Watch7,1"
	second.Name = "New"
	third.Name, third.DeviceType = "New", "watch"
	recs := []dayRecord{
		dayRec(first, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 09:00", 10),
		dayRec(second, "Europe/Paris", "2026-05-10 10:00", "2026-05-10 11:00", 20),
		dayRec(third, "Europe/Paris", "2026-05-10 10:00", "2026-05-10 11:00", 30),
	}
	want, ok := mergeDayType(testDay, recs, testOrder)
	require.True(t, ok)
	require.Len(t, want.Sources, 1)
	assert.Equal(t, "New", want.Sources[0].Name)
	assert.Equal(t, "Watch7,1", want.Sources[0].ProductType)
	assert.Equal(t, "watch", want.Sources[0].DeviceType)
	for range 30 {
		got, _ := mergeDayType(testDay, shuffled(recs), testOrder)
		assert.Equal(t, want, got)
	}
}

func TestMergeDayTypeOrderOfSources(t *testing.T) {
	x := DaySource{Source: "x", BundleID: "bx"}
	y := DaySource{Source: "y", BundleID: "by"}
	recs := []dayRecord{
		dayRec(x, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 09:00", 10),
		dayRec(y, "Europe/Paris", "2026-05-10 08:30", "2026-05-10 09:30", 20),
	}
	got, _ := mergeDayType(testDay, recs, []string{"x", "y"})
	assert.Equal(t, 10.0, got.Value)
	got, _ = mergeDayType(testDay, recs, []string{"y", "x"})
	assert.Equal(t, 20.0, got.Value)
}

// The time a source covers counts an overlap once.
func TestMergeDayTypeCoverageCountsOverlapOnce(t *testing.T) {
	a := DaySource{Source: "apple_health", BundleID: "a"}
	b := DaySource{Source: "apple_health", BundleID: "b"}
	recs := []dayRecord{
		dayRec(a, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 09:00", 10),
		dayRec(a, "Europe/Paris", "2026-05-10 08:10", "2026-05-10 09:10", 10),
		dayRec(b, "Europe/Paris", "2026-05-10 08:30", "2026-05-10 10:00", 50),
	}
	got, _ := mergeDayType(testDay, recs, testOrder)
	assert.Equal(t, 50.0, got.Value)
}

// Only what is dated on the day counts as coverage of the day.
func TestMergeDayTypeCoverageIsLimitedToTheDay(t *testing.T) {
	a := DaySource{Source: "apple_health", BundleID: "a"}
	b := DaySource{Source: "apple_health", BundleID: "b"}
	recs := []dayRecord{
		dayRec(a, "Europe/Paris", "2026-05-09 23:00", "2026-05-10 07:00", 5),
		dayRec(a, "Europe/Paris", "2026-05-10 10:00", "2026-05-10 10:30", 1),
		dayRec(b, "Europe/Paris", "2026-05-10 10:15", "2026-05-10 11:45", 100),
	}
	got, _ := mergeDayType(testDay, recs, testOrder)
	assert.Equal(t, 100.0, got.Value)
}

func TestMergeDayTypePointsAndBackwardRecords(t *testing.T) {
	a := DaySource{Source: "apple_health", BundleID: "a"}
	b := DaySource{Source: "apple_health", BundleID: "b"}
	got, _ := mergeDayType(testDay, []dayRecord{
		dayRec(a, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 08:00", 10),
		dayRec(b, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 08:00", 20),
	}, testOrder)
	assert.Equal(t, 1, got.Records, "two points at one instant are one record")

	worn := a
	worn.Worn = true
	got, _ = mergeDayType(testDay, []dayRecord{
		dayRec(worn, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 08:00", 10),
		dayRec(b, "Europe/Paris", "2026-05-10 08:30", "2026-05-10 09:30", 20),
	}, testOrder)
	assert.Equal(t, 1, got.Records, "an end before the start is a point at the start, and it hides what contains it")
	assert.Equal(t, 10.0, got.Value)
}

func TestMergeDayTypeUnknownAndMeasured(t *testing.T) {
	no, yes := false, true
	a := DaySource{Source: "apple_health", BundleID: "a"}
	r1 := dayRec(a, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 09:00", 10)
	r1.typed = &no
	r2 := dayRec(a, "Europe/Paris", "2026-05-10 10:00", "2026-05-10 11:00", 20)
	r2.typed = &no
	got, _ := mergeDayType(testDay, []dayRecord{r1, r2}, testOrder)
	assert.False(t, got.Unknown)
	assert.Nil(t, got.Measured)

	// A typed record that a better source hides still says the day has typed data.
	b := DaySource{Source: "apple_health", BundleID: "b"}
	hidden := dayRec(b, "Europe/Paris", "2026-05-10 08:10", "2026-05-10 08:20", 7)
	hidden.typed = &yes
	got, _ = mergeDayType(testDay, []dayRecord{r1, r2, hidden}, []string{"apple_health"})
	require.NotNil(t, got.Measured)
	assert.Equal(t, got.Value, *got.Measured)
}

func TestMergeDayTypeSumIsExact(t *testing.T) {
	a := DaySource{Source: "apple_health", BundleID: "a"}
	got, _ := mergeDayType(testDay, []dayRecord{
		dayRec(a, "Europe/Paris", "2026-05-10 08:00", "2026-05-10 09:00", 0.1),
		dayRec(a, "Europe/Paris", "2026-05-10 10:00", "2026-05-10 11:00", 0.2),
	}, testOrder)
	assert.Equal(t, 0.3, got.Value)
}

func TestMergeDayTypeDaysOf23And25Hours(t *testing.T) {
	a := DaySource{Source: "apple_health", BundleID: "a"}
	spring := time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC)
	got, _ := mergeDayType(spring, []dayRecord{
		dayRec(a, "Europe/Paris", "2026-03-28 23:30", "2026-03-28 23:50", 1),
		dayRec(a, "Europe/Paris", "2026-03-29 00:30", "2026-03-29 00:40", 2),
		dayRec(a, "Europe/Paris", "2026-03-29 23:30", "2026-03-29 23:50", 4),
		dayRec(a, "Europe/Paris", "2026-03-30 00:30", "2026-03-30 00:40", 8),
	}, testOrder)
	assert.Equal(t, 6.0, got.Value)
	autumn := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	got, _ = mergeDayType(autumn, []dayRecord{
		dayRec(a, "Europe/Paris", "2026-10-24 23:30", "2026-10-24 23:50", 1),
		dayRec(a, "Europe/Paris", "2026-10-25 00:30", "2026-10-25 00:40", 2),
		dayRec(a, "Europe/Paris", "2026-10-25 23:30", "2026-10-25 23:50", 4),
		dayRec(a, "Europe/Paris", "2026-10-26 00:30", "2026-10-26 00:40", 8),
	}, testOrder)
	assert.Equal(t, 6.0, got.Value)
}

// A record longer than the rule's span does not hide what overlaps it.
func TestMergeDayTypeVeryLongRecordHidesNothing(t *testing.T) {
	watch := DaySource{Source: "apple_health", BundleID: "w", Worn: true}
	phone := DaySource{Source: "apple_health", BundleID: "p"}
	got, _ := mergeDayType(testDay, []dayRecord{
		dayRec(watch, "Europe/Paris", "2026-05-08 00:00", "2026-05-11 00:00", 99),
		dayRec(phone, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 09:10", 500),
	}, testOrder)
	assert.Equal(t, 500.0, got.Value)
}

// One long record in a better source must not make every lookup return the day.
func TestDayStreamNearReturnsFewRecords(t *testing.T) {
	watch := DaySource{Source: "apple_health", BundleID: "w", Worn: true}
	phone := DaySource{Source: "apple_health", BundleID: "p"}
	midnight := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	recs := []dayRecord{{start: midnight, end: midnight.Add(12 * time.Hour), value: 1, zone: time.UTC, source: watch}}
	for i := range 400 {
		start := midnight.Add(12*time.Hour + time.Duration(i)*time.Second)
		recs = append(recs, dayRecord{start: start, end: start.Add(time.Second / 2), value: 1, zone: time.UTC, source: watch})
	}
	streams := dayStreams(testDay, recs, testOrder)
	require.Len(t, streams, 1)
	var phones []dayRecord
	for _, at := range []time.Duration{3 * time.Hour, 12*time.Hour + 100*time.Second + 100*time.Millisecond, 13 * time.Hour, 20 * time.Hour} {
		start := midnight.Add(at)
		phones = append(phones, dayRecord{start: start, end: start.Add(time.Millisecond), source: phone})
	}
	for _, p := range phones {
		assert.LessOrEqual(t, len(streams[0].near(p.start, p.end)), 1)
	}
}

// A record longer than 25 hours hides what overlaps it when it started no
// more than 25 hours before that record, as /samples does.
func TestMergeDayTypeLongRecordHidesWhatItStartedNear(t *testing.T) {
	watch := DaySource{Source: "apple_health", BundleID: "w", Worn: true}
	phone := DaySource{Source: "apple_health", BundleID: "p"}
	got, _ := mergeDayType(testDay, []dayRecord{
		dayRec(watch, "Europe/Paris", "2026-05-10 00:00", "2026-05-11 06:00", 99),
		dayRec(phone, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 09:10", 500),
	}, testOrder)
	assert.Equal(t, 99.0, got.Value)
}

// Measured is set only when typed data changes the day.
func TestMergeDayTypeMeasuredOnlyWhenTypedDataMatters(t *testing.T) {
	yes := true
	diary := DaySource{Source: "apple_health", BundleID: "d", Worn: true}
	phone := DaySource{Source: "apple_health", BundleID: "p"}
	next := dayRec(diary, "Europe/Paris", "2026-05-11 09:00", "2026-05-11 10:00", 70)
	next.typed = &yes
	got, _ := mergeDayType(testDay, []dayRecord{next, dayRec(phone, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 09:10", 500)}, testOrder)
	assert.Equal(t, 500.0, got.Value)
	assert.Nil(t, got.Measured, "a typed record of another day that hides nothing")

	edge := dayRec(diary, "Europe/Paris", "2026-05-09 23:50", "2026-05-10 00:10", 100)
	edge.typed = &yes
	got, _ = mergeDayType(testDay, []dayRecord{edge,
		dayRec(phone, "Europe/Paris", "2026-05-10 00:05", "2026-05-10 00:15", 90),
		dayRec(phone, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 09:10", 500),
	}, testOrder)
	assert.Equal(t, 500.0, got.Value)
	require.NotNil(t, got.Measured)
	assert.Equal(t, 590.0, *got.Measured)
}

// A typed record of the day before that hides a record without changing the
// total says nothing of the day: neither does the record it hides.
func TestMergeDayTypeHiddenByATypedRecordThatChangesNothing(t *testing.T) {
	yes, no := true, false
	diary := DaySource{Source: "apple_health", BundleID: "d", Worn: true}
	phone := DaySource{Source: "apple_health", BundleID: "p"}
	edge := dayRec(diary, "Europe/Paris", "2026-05-09 23:50", "2026-05-10 00:10", 100)
	edge.typed = &yes
	known := dayRec(phone, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 09:10", 500)
	known.typed = &no
	got, _ := mergeDayType(testDay, []dayRecord{edge, known,
		dayRec(phone, "Europe/Paris", "2026-05-10 00:05", "2026-05-10 00:15", 0)}, testOrder)
	assert.Equal(t, 500.0, got.Value)
	assert.Nil(t, got.Measured)
	assert.False(t, got.Unknown)
}

// A source is described by the records of the day, not by a later day.
func TestMergeDayTypeSourceDescribedByTheDay(t *testing.T) {
	before := DaySource{Source: "apple_health", BundleID: "w", Name: "Watch"}
	after := DaySource{Source: "apple_health", BundleID: "w", Name: "Renamed"}
	got, _ := mergeDayType(testDay, []dayRecord{
		dayRec(before, "Europe/Paris", "2026-05-10 09:00", "2026-05-10 10:00", 10),
		dayRec(after, "Europe/Paris", "2026-05-11 09:00", "2026-05-11 10:00", 20),
	}, testOrder)
	require.Len(t, got.Sources, 1)
	assert.Equal(t, "Watch", got.Sources[0].Name)
}

func TestDayTotalJSONNames(t *testing.T) {
	m := 4.0
	b, err := json.Marshal(DayTotal{Value: 5, Measured: &m, Unknown: true, Records: 2, Min: 1, Max: 4, Sources: []DaySource{{
		Source: "s", Name: "n", BundleID: "b", DeviceID: "d", ProductType: "p", DeviceType: "t", Worn: true, Share: 1,
	}}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"value":5,"measured":4,"unknown":true,"records":2,"min":1,"max":4,"sources":[{"source":"s","source_name":"n","source_bundle_id":"b","device_id":"d","product_type":"p","device_type":"t","worn":true,"share":1}]}`, string(b))
}

func TestRatOf(t *testing.T) {
	for v, want := range map[float64]string{0: "0", 7: "7", -12: "-12", 999999999999999: "999999999999999", 1e15: "1000000000000000",
		0.1: "1/10", 2.5: "5/2", 0.1 + 0.2: "3/10"} {
		assert.Equal(t, want, ratOf(v).RatString())
	}
}
