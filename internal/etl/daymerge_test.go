// SPDX-License-Identifier: AGPL-3.0-only

package etl

import (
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
	a := DaySource{Source: "withings", DeviceID: "dev-a", Worn: true}
	b := DaySource{Source: "withings", DeviceID: "dev-b", Worn: true}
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
