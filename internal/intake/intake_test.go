// SPDX-License-Identifier: AGPL-3.0-only

package intake

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/muktihari/fit/encoder"
	"github.com/muktihari/fit/profile/mesgdef"
	"github.com/muktihari/fit/profile/typedef"
	"github.com/muktihari/fit/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/soma-intelligence/open-health-sync/connectors/activityfiles"
	"github.com/soma-intelligence/open-health-sync/connectors/fileimport"
)

// sink records what a reading hands on.
type sink struct {
	samples []fileimport.Sample
	files   []string
	hc      []string
}

func (s *sink) Sample(x fileimport.Sample) error { s.samples = append(s.samples, x); return nil }
func (s *sink) ActivityFile(format string, _ activityfiles.Info, _ []byte) error {
	s.files = append(s.files, format)
	return nil
}
func (s *sink) HealthConnect(t string, _ []byte) error { s.hc = append(s.hc, t); return nil }

func (s *sink) byType() map[string][]fileimport.Sample {
	out := map[string][]fileimport.Sample{}
	for _, x := range s.samples {
		out[x.Type] = append(out[x.Type], x)
	}
	return out
}

type entry struct {
	name string
	data []byte
}

func zipOf(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.name)
		require.NoError(t, err)
		_, err = w.Write(e.data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func parse(t testing.TB, format string, data []byte) (*sink, Stats, error) {
	t.Helper()
	s := &sink{}
	st, err := Parse(context.Background(), bytes.NewReader(data), int64(len(data)), format, Limits{}, s, nil)
	return s, st, err
}

func detect(t testing.TB, data []byte) (Kind, error) {
	t.Helper()
	return Detect(bytes.NewReader(data), int64(len(data)), Limits{})
}

func activityFixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../connectors/activityfiles/testdata/" + name)
	require.NoError(t, err)
	return b
}

var day0 = time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC)

// monitoringFIT encodes a small FIT monitoring file: two heart rate readings
// and walking steps accumulating 100 then 250, the last at a 16 bit
// timestamp.
func monitoringFIT(t testing.TB) []byte {
	t.Helper()
	msgs := []proto.Message{
		mesgdef.NewFileId(nil).SetType(typedef.FileMonitoringB).SetManufacturer(typedef.ManufacturerGarmin).
			SetTimeCreated(day0).ToMesg(nil),
		mesgdef.NewMonitoring(nil).SetTimestamp(day0).SetHeartRate(61).ToMesg(nil),
		mesgdef.NewMonitoring(nil).SetTimestamp(day0.Add(time.Minute)).SetActivityType(typedef.ActivityTypeWalking).
			SetCycles(100).ToMesg(nil),
		mesgdef.NewMonitoring(nil).SetTimestamp(day0.Add(16 * time.Minute)).SetActivityType(typedef.ActivityTypeWalking).
			SetCycles(250).SetHeartRate(72).ToMesg(nil),
	}
	ts16 := uint16(day0.Add(20*time.Minute).Unix() - fitEpoch.Unix())
	msgs = append(msgs, mesgdef.NewMonitoring(nil).SetTimestamp16(ts16).SetHeartRate(80).ToMesg(nil))
	fit := proto.FIT{Messages: msgs}
	var buf bytes.Buffer
	require.NoError(t, encoder.New(&buf).Encode(&fit))
	return buf.Bytes()
}

func TestDetect(t *testing.T) {
	cases := map[string]struct {
		data []byte
		want string
		zip  bool
	}{
		"apple zip": {zipOf(t, entry{"apple_health_export/export.xml", []byte("<HealthData/>")}), FormatAppleHealth, true},
		"apple xml": {[]byte("\xef\xbb\xbf<?xml version=\"1.0\"?>\n<!DOCTYPE HealthData [\n<!ELEMENT HealthData ANY>\n]>\n<HealthData locale=\"en\"/>"), FormatAppleHealth, false},
		"takeout":   {zipOf(t, entry{"Takeout/Fit/All Data/raw_com.google.heart_rate.bpm_x.json", []byte("{}")}), FormatGoogleTakeout, true},
		"samsung":   {zipOf(t, entry{"samsunghealth_x/com.samsung.shealth.tracker.heart_rate.20260302.csv", []byte("x")}), FormatSamsungHealth, true},
		"hc db":     {zipOf(t, entry{"health_connect_export.db", []byte("SQLite format 3\x00")}), FormatHealthConnect, true},
		"hc ndjson": {zipOf(t, entry{"records.ndjson", []byte(`{"recordType":"Steps"}` + "\n")}), FormatHealthConnect, true},
		"garmin":    {zipOf(t, entry{"DI_CONNECT/DI-Connect-Fitness/x.json", []byte("{}")}), FormatGarmin, true},
		"fit zip":   {zipOf(t, entry{"rides/a.fit", []byte("x")}), FormatGarmin, true},
		"fit":       {monitoringFIT(t), FormatFIT, false},
		"gpx":       {activityFixture(t, "route.gpx"), FormatGPX, false},
		"tcx":       {activityFixture(t, "polar_run.tcx"), FormatTCX, false},
		"json":      {[]byte(`  [{"type":"heart_rate"}]`), FormatJSON, false},
		"csv":       {[]byte("timestamp,type,value,unit\n2026-03-02T08:00:00Z,heart_rate,61,bpm\n"), FormatCSV, false},
	}
	for name, c := range cases {
		k, err := detect(t, c.data)
		require.NoError(t, err, name)
		assert.Equal(t, c.want, k.Format, name)
		assert.Equal(t, c.zip, k.Zip, name)
	}
	for name, data := range map[string][]byte{
		"empty":       {},
		"text":        []byte("hello there"),
		"other xml":   []byte("<html><body/></html>"),
		"other zip":   zipOf(t, entry{"notes.txt", []byte("hello")}),
		"other csv":   []byte("date,steps\n2026-03-02,10\n"),
		"pdf":         []byte("%PDF-1.7\n"),
		"broken zip":  []byte("PK\x03\x04 truncated"),
		"fit no sign": append([]byte{14, 0x10, 0, 0, 0, 0, 0, 0}, []byte("NOPE")...),
	} {
		_, err := detect(t, data)
		require.Error(t, err, name)
		code := CodeOf(err)
		assert.Contains(t, []string{CodeUnknownFormat, CodeUnreadable}, code, name)
		assert.NotEmpty(t, Messages[code], name)
	}
}

// An entity a document declares is never expanded: the head still names
// the root, and nothing grows.
func TestXMLEntitiesAreNotExpanded(t *testing.T) {
	doc := `<?xml version="1.0"?>
<!DOCTYPE gpx [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;">]>
<gpx><trk><name>&b;</name></trk></gpx>`
	k, err := detect(t, []byte(doc))
	require.NoError(t, err)
	assert.Equal(t, FormatGPX, k.Format)
	_, st, err := parse(t, FormatGPX, []byte(doc))
	require.Error(t, err, "a document leaning on entities does not parse")
	assert.Zero(t, st.Records)
}

func TestLimits(t *testing.T) {
	// Too many entries.
	var many []entry
	for i := 0; i < 5; i++ {
		many = append(many, entry{name: "f/" + string(rune('a'+i)) + ".fit", data: []byte("x")})
	}
	z := zipOf(t, many...)
	_, err := Detect(bytes.NewReader(z), int64(len(z)), Limits{MaxEntries: 4})
	assert.Equal(t, CodeArchiveTooLarge, CodeOf(err))

	// A ratio over the cap: 4 MiB of zeros compress to a few KiB.
	bomb := zipOf(t, entry{"DI_CONNECT/zeros.fit", make([]byte, 4<<20)})
	_, err = detect(t, bomb)
	assert.Equal(t, CodeArchiveTooLarge, CodeOf(err))
	s := &sink{}
	_, err = Parse(context.Background(), bytes.NewReader(bomb), int64(len(bomb)), FormatGarmin, Limits{}, s, nil)
	assert.Equal(t, CodeArchiveTooLarge, CodeOf(err))

	// A total over the cap.
	big := zipOf(t, entry{"a.fit", bytes.Repeat([]byte("0123456789abcdef"), 1024)})
	_, err = Detect(bytes.NewReader(big), int64(len(big)), Limits{MaxUncompressed: 1024})
	assert.Equal(t, CodeArchiveTooLarge, CodeOf(err))

	// Unsafe paths.
	for _, name := range []string{"../evil.fit", "a/../../evil.fit", "/etc/passwd", "C:/x.fit", "a\\..\\b.fit"} {
		z := zipOf(t, entry{name, []byte("x")})
		_, err := detect(t, z)
		assert.Equal(t, CodeUnsafePath, CodeOf(err), name)
	}
	assert.True(t, SafeName("Takeout/Fit/All Data/x.json"))
	assert.True(t, SafeName("a/..b/c"))

	// One entry over MaxEntryBytes.
	csvZip := zipOf(t, entry{"com.samsung.shealth.tracker.heart_rate.1.csv", bytes.Repeat([]byte("a,b\n"), 1000)})
	_, err = Parse(context.Background(), bytes.NewReader(csvZip), int64(len(csvZip)), FormatSamsungHealth,
		Limits{MaxEntryBytes: 100}, &sink{}, nil)
	assert.Equal(t, CodeFileTooLarge, CodeOf(err))

	// A bare file over MaxEntryBytes.
	_, err = Parse(context.Background(), bytes.NewReader(make([]byte, 200)), 200, FormatCSV, Limits{MaxEntryBytes: 100}, &sink{}, nil)
	assert.Equal(t, CodeFileTooLarge, CodeOf(err))
}

func TestGenericCSV(t *testing.T) {
	data := "\xef\xbb\xbfTimestamp, Type, Value, Unit, End_Timestamp\n" +
		"2026-03-02T08:00:00+01:00,heart_rate,61,bpm,\n" +
		"1772438400,steps,1200,count,1772442000\n" +
		"2026-03-02T09:00:00Z,weight,154,lb,\n" +
		"2026-03-02T09:00:00Z,mystery_metric,1,,\n" +
		"2026-03-02 09:00:00,heart_rate,60,bpm,\n" +
		"2026-03-02T09:00:00Z,heart_rate,abc,bpm,\n" +
		"2026-03-02T09:00:00Z,body_temperature,98.6,F,\n"
	s, st, err := parse(t, FormatCSV, []byte(data))
	require.NoError(t, err)
	by := s.byType()
	require.Len(t, by["heart_rate"], 1)
	assert.Equal(t, time.Date(2026, 3, 2, 7, 0, 0, 0, time.UTC), by["heart_rate"][0].Start)
	assert.Equal(t, "csv_import", by["heart_rate"][0].Source)
	assert.Equal(t, FormatCSV, by["heart_rate"][0].Format)
	require.Len(t, by["step_count"], 1)
	assert.Equal(t, time.Hour, by["step_count"][0].End.Sub(by["step_count"][0].Start))
	require.Len(t, by["body_mass"], 1)
	assert.InDelta(t, 69.85, by["body_mass"][0].Value, 0.01)
	assert.Equal(t, "kg", by["body_mass"][0].Unit)
	assert.InDelta(t, 37.0, by["body_temperature"][0].Value, 0.01)
	assert.Equal(t, 1, st.Skipped["mystery_metric"])
	assert.Equal(t, 2, st.Invalid["heart_rate"])
	assert.Equal(t, 4, st.Records)

	_, _, err = parse(t, FormatCSV, []byte("date,steps\n2026-03-02,1\n"))
	assert.Equal(t, CodeFormatMismatch, CodeOf(err))
	_, _, err = parse(t, FormatCSV, []byte("timestamp,type,value\n"))
	assert.Equal(t, CodeNoRecords, CodeOf(err))
}

func TestJSON(t *testing.T) {
	omh := `[
 {"header":{"schema_id":{"namespace":"omh","name":"heart-rate","version":"2.0"}},
  "body":{"heart_rate":{"value":58,"unit":"beats/min"},"effective_time_frame":{"date_time":"2026-03-02T06:30:00Z"}}},
 {"header":{"schema_id":{"namespace":"omh","name":"step-count","version":"2.0"}},
  "body":{"step_count":{"value":800,"unit":"steps"},"effective_time_frame":{"time_interval":{"start_date_time":"2026-03-02T06:00:00Z","end_date_time":"2026-03-02T07:00:00Z"}}}},
 {"header":{"schema_id":{"namespace":"omh","name":"blood-pressure","version":"1.0"}},
  "body":{"systolic_blood_pressure":{"value":118,"unit":"mmHg"},"diastolic_blood_pressure":{"value":76,"unit":"mmHg"},"effective_time_frame":{"date_time":"2026-03-02T07:00:00Z"}}},
 {"header":{"schema_id":{"namespace":"omh","name":"sleep-episode","version":"1.0"}},"body":{}},
 {"header":{"schema_id":{"namespace":"omh","name":"heart-rate","version":"2.0"}},"body":{"heart_rate":{"value":58}}}
]`
	s, st, err := parse(t, FormatJSON, []byte(omh))
	require.NoError(t, err)
	by := s.byType()
	require.Len(t, by["heart_rate"], 1)
	assert.Equal(t, "bpm", by["heart_rate"][0].Unit)
	assert.Equal(t, "open_mhealth", by["heart_rate"][0].Source)
	require.Len(t, by["step_count"], 1)
	assert.Equal(t, 800.0, by["step_count"][0].Value)
	assert.Len(t, by["blood_pressure_systolic"], 1)
	assert.Len(t, by["blood_pressure_diastolic"], 1)
	assert.Equal(t, 1, st.Skipped["omh:sleep-episode"])
	assert.Equal(t, 1, st.Invalid["heart_rate"])

	// This server's own sample page.
	own := `{"data":[{"id":1,"type":"heart_rate","value":61,"unit":"bpm","start_date":"2026-03-02T08:00:00Z",
	  "end_date":null,"source_slug":"oura","metadata":{}}],"next_cursor":null}`
	s, _, err = parse(t, FormatJSON, []byte(own))
	require.NoError(t, err)
	require.Len(t, s.samples, 1)
	assert.Equal(t, "oura", s.samples[0].Source)

	// NDJSON of single data points.
	nd := `{"type":"step_count","value":10,"unit":"count","start_date":"2026-03-02T08:00:00Z"}
{"type":"step_count","value":12,"unit":"count","start_date":"2026-03-02T08:01:00Z"}`
	s, _, err = parse(t, FormatJSON, []byte(nd))
	require.NoError(t, err)
	assert.Len(t, s.samples, 2)

	_, _, err = parse(t, FormatJSON, []byte(`{"data":[`))
	assert.Equal(t, CodeUnreadable, CodeOf(err))
	_, _, err = parse(t, FormatJSON, []byte(`"text"`))
	assert.Equal(t, CodeFormatMismatch, CodeOf(err))
	_, _, err = parse(t, FormatJSON, []byte(`[]`))
	assert.Equal(t, CodeNoRecords, CodeOf(err))
}

func fitJSON(points ...string) []byte {
	return []byte(`{"Data Source":"x","Data Points":[` + strings.Join(points, ",") + `]}`)
}

func TestGoogleTakeout(t *testing.T) {
	ns := func(t time.Time) string { return itoa(t.UnixNano()) }
	hr := `{"fitValue":[{"value":{"fpVal":63.0}}],"originDataSourceId":"","endTimeNanos":` + ns(day0) +
		`,"dataTypeName":"com.google.heart_rate.bpm","startTimeNanos":` + ns(day0) + `}`
	steps := func(n int) string {
		return `{"fitValue":[{"value":{"intVal":` + itoa(int64(n)) + `}}],"endTimeNanos":` + ns(day0.Add(time.Minute)) +
			`,"dataTypeName":"com.google.step_count.delta","startTimeNanos":` + ns(day0) + `}`
	}
	act := `{"fitValue":[{"value":{"intVal":7}}],"endTimeNanos":` + ns(day0) +
		`,"dataTypeName":"com.google.activity.segment","startTimeNanos":` + ns(day0) + `}`
	z := zipOf(t,
		entry{"Takeout/Fit/All Data/raw_com.google.heart_rate.bpm_com.mc.miband.json", fitJSON(hr)},
		entry{"Takeout/Fit/All Data/raw_com.google.step_count.delta_com.google.android.gms.json", fitJSON(steps(999))},
		entry{"Takeout/Fit/All Data/derived_com.google.step_count.delta_com.google.android.gms_merge_step_deltas.json", fitJSON(steps(40))},
		entry{"Takeout/Fit/All Data/raw_com.google.activity.segment_x.json", fitJSON(act)},
		entry{"Takeout/Fit/Daily activity metrics/2026-03-02.csv", []byte("Start time,End time,Step count\n08:00:00.000+01:00,08:15:00.000+01:00,500\n")},
		entry{"Takeout/Fit/Activities/2026-03-02T08_00_00+01_00_RUNNING.tcx", activityFixture(t, "polar_run.tcx")},
	)
	s, st, err := parse(t, FormatGoogleTakeout, z)
	require.NoError(t, err)
	by := s.byType()
	require.Len(t, by["heart_rate"], 1)
	assert.Equal(t, "google_fit", by["heart_rate"][0].Source)
	require.Len(t, by["step_count"], 1, "the merged stream only, the daily metrics left out")
	assert.Equal(t, 40.0, by["step_count"][0].Value)
	assert.Equal(t, []string{FormatTCX}, s.files)
	assert.Equal(t, 1, st.Skipped["google_fit_file"])

	// Without All Data, the daily metrics are read.
	z = zipOf(t, entry{"Takeout/Fit/Daily activity metrics/2026-03-02.csv",
		[]byte("Start time,End time,Step count,Distance (m),Average heart rate (bpm)\n08:00:00.000+01:00,08:15:00.000+01:00,500,380.5,\n")})
	s, _, err = parse(t, FormatGoogleTakeout, z)
	require.NoError(t, err)
	by = s.byType()
	require.Len(t, by["step_count"], 1)
	assert.Equal(t, time.Date(2026, 3, 2, 7, 0, 0, 0, time.UTC), by["step_count"][0].Start)
	assert.Len(t, by["distance_walking_running"], 1)
	assert.Empty(t, by["heart_rate"])
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestSamsungHealth(t *testing.T) {
	hr := "com.samsung.shealth.tracker.heart_rate,6313005,3\n" +
		"source,tag_id,com.samsung.health.heart_rate.start_time,com.samsung.health.heart_rate.heart_rate,com.samsung.health.heart_rate.end_time,time_offset,\n" +
		",21313,2026-03-02 08:00:00.000,64,2026-03-02 08:00:00.000,UTC+0100,\n" +
		",21313,bad time,64,,UTC+0100,\n"
	ped := "com.samsung.shealth.tracker.pedometer_step_count,6315006,13\n" +
		"duration,run_step,walk_step,com.samsung.health.step_count.start_time,com.samsung.health.step_count.count,com.samsung.health.step_count.distance,com.samsung.health.step_count.end_time\n" +
		"60000,0,88,2026-03-02 08:00:00.000,88,61.5,2026-03-02 08:01:00.000\n"
	trend := "com.samsung.shealth.step_daily_trend,6313005,3\n" +
		"day_time,count,distance,calorie\n1772409600000,5000,3500,200\n"
	weight := "com.samsung.health.weight,6313005,3\n" +
		"start_time,weight,body_fat,height\n2026-03-02 07:00:00.000,70.2,18.5,\n"
	z := zipOf(t,
		entry{"samsunghealth_x_20260302/com.samsung.shealth.tracker.heart_rate.20260302101010.csv", []byte(hr)},
		entry{"samsunghealth_x_20260302/com.samsung.shealth.tracker.pedometer_step_count.20260302101010.csv", []byte(ped)},
		entry{"samsunghealth_x_20260302/com.samsung.shealth.step_daily_trend.20260302101010.csv", []byte(trend)},
		entry{"samsunghealth_x_20260302/com.samsung.health.weight.20260302101010.csv", []byte(weight)},
		entry{"samsunghealth_x_20260302/com.samsung.shealth.sleep.20260302101010.csv", []byte("x\ny\n")},
		entry{"samsunghealth_x_20260302/jsons/x.json", []byte("{}")},
	)
	s, st, err := parse(t, FormatSamsungHealth, z)
	require.NoError(t, err)
	by := s.byType()
	require.Len(t, by["heart_rate"], 1)
	assert.Equal(t, "samsung_health", by["heart_rate"][0].Source)
	require.Len(t, by["step_count"], 1, "the pedometer table only")
	assert.Equal(t, 88.0, by["step_count"][0].Value)
	assert.Len(t, by["distance_walking_running"], 1)
	assert.Len(t, by["body_mass"], 1)
	assert.Len(t, by["body_fat_percentage"], 1)
	assert.Empty(t, by["height"])
	assert.Equal(t, 1, st.Invalid["heart_rate"])
	assert.Equal(t, 1, st.Skipped["samsung:com.samsung.shealth.sleep"])
	assert.Equal(t, 1, st.Skipped["samsung:com.samsung.shealth.step_daily_trend"])

	// Without the pedometer table, the daily trend is read.
	z = zipOf(t, entry{"com.samsung.shealth.step_daily_trend.20260302101010.csv", []byte(trend)})
	s, _, err = parse(t, FormatSamsungHealth, z)
	require.NoError(t, err)
	require.Len(t, s.byType()["step_count"], 1)
	assert.Equal(t, 5000.0, s.byType()["step_count"][0].Value)
}

func TestHealthConnect(t *testing.T) {
	z := zipOf(t, entry{"export/records.ndjson", []byte(`{"recordType":"Steps","count":10}` + "\n\n" +
		`{"recordType":"HeartRate"}` + "\n" + `not json` + "\n" + `{"count":1}` + "\n")})
	s, st, err := parse(t, FormatHealthConnect, z)
	require.NoError(t, err)
	assert.Equal(t, []string{"Steps", "HeartRate"}, s.hc)
	assert.Equal(t, 2, st.Invalid["health_connect"])

	z = zipOf(t, entry{"health_connect_export.db", []byte("SQLite format 3\x00")})
	_, _, err = parse(t, FormatHealthConnect, z)
	assert.Equal(t, CodeHealthConnectDB, CodeOf(err))
}

func TestGarminAndFIT(t *testing.T) {
	mon := monitoringFIT(t)
	s, _, err := parse(t, FormatFIT, mon)
	require.NoError(t, err)
	by := s.byType()
	require.Len(t, by["heart_rate"], 3)
	assert.Equal(t, day0.Add(20*time.Minute), by["heart_rate"][2].Start, "the 16 bit timestamp resolved")
	assert.Equal(t, "garmin", by["heart_rate"][0].Source)
	require.Len(t, by["step_count"], 2)
	assert.Equal(t, 100.0, by["step_count"][0].Value)
	assert.Equal(t, 150.0, by["step_count"][1].Value, "the accumulated count, as a delta")
	assert.Equal(t, 15*time.Minute, by["step_count"][1].End.Sub(by["step_count"][1].Start))

	s, _, err = parse(t, FormatFIT, activityFixture(t, "garmin_run.gpx")[:0:0])
	assert.Error(t, err)
	s, _, err = parse(t, FormatFIT, activityFixture(t, "garmin_ride.fit"))
	require.NoError(t, err)
	assert.Equal(t, []string{FormatFIT}, s.files)
	_, _, err = parse(t, FormatFIT, activityFixture(t, "bad_crc.fit"))
	assert.Equal(t, CodeUnreadable, CodeOf(err))
	s, _, err = parse(t, FormatGPX, activityFixture(t, "garmin_run.gpx"))
	require.NoError(t, err)
	assert.Equal(t, []string{FormatGPX}, s.files)

	inner := zipOf(t, entry{"a.fit", activityFixture(t, "garmin_ride.fit")}, entry{"b.tcx", activityFixture(t, "polar_run.tcx")},
		entry{"deeper.zip", zipOf(t, entry{"c.fit", activityFixture(t, "garmin_ride.fit")})})
	z := zipOf(t,
		entry{"DI_CONNECT/DI-Connect-Uploaded-Files/UploadedFiles_0-_Part1.zip", inner},
		entry{"DI_CONNECT/DI-Connect-Monitor/m.fit", mon},
		entry{"DI_CONNECT/DI-Connect-Fitness/x_summarizedActivities.json", []byte("[]")},
	)
	s, st, err := parse(t, FormatGarmin, z)
	require.NoError(t, err)
	assert.Equal(t, []string{FormatFIT, FormatTCX}, s.files)
	assert.Len(t, s.byType()["heart_rate"], 3)
	assert.Equal(t, 1, st.Skipped["nested_zip"])
	assert.Equal(t, 1, st.Skipped["garmin_json"])
}

func TestFormatMismatch(t *testing.T) {
	_, _, err := parse(t, FormatSamsungHealth, []byte("timestamp,type,value\n"))
	assert.Equal(t, CodeFormatMismatch, CodeOf(err))
	_, _, err = parse(t, "pdf", []byte("x"))
	assert.Equal(t, CodeUnknownFormat, CodeOf(err))
	for _, f := range Formats {
		assert.True(t, ValidFormat(f))
	}
	assert.False(t, ValidFormat("pdf"))
	for code, msg := range Messages {
		assert.NotContains(t, msg, "\n", code)
		assert.NotContains(t, msg, "\u2014", code)
	}
}

func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	data := []byte("timestamp,type,value\n2026-03-02T08:00:00Z,heart_rate,61\n")
	_, err := Parse(ctx, bytes.NewReader(data), int64(len(data)), FormatCSV, Limits{}, &sink{}, nil)
	assert.ErrorIs(t, err, context.Canceled)
}
