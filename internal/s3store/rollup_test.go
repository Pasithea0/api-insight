package s3store

import (
	"bytes"
	"context"
	"testing"
	"time"

	"gorm.io/datatypes"

	dbpkg "apiinsight/internal/db"
)

func testHour() time.Time {
	return time.Date(2026, 12, 26, 19, 0, 0, 0, time.UTC)
}

func testRoutes() []dbpkg.RouteBucket {
	return []dbpkg.RouteBucket{
		{
			UserID: "user-1", Project: "svc", Route: "/v4/media?tvdb_id=1",
			BucketStart: testHour(), TotalCount: 12, ErrorCount: 3, AvgDurationMs: 41.5,
			StatusCounts: datatypes.JSONMap{"200": 9, "404": 3},
		},
		{
			UserID: "user-1", Project: "svc", Route: "/v4/media?tvdb_id=2",
			BucketStart: testHour(), TotalCount: 4, AvgDurationMs: 9,
			StatusCounts: datatypes.JSONMap{"200": 4},
		},
	}
}

// The archive has to hold the numbers a chart reads, not a summary of them: a
// restore that loses status_counts silently changes an error-rate chart.
func TestRollupHourRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	archive := NewRollupArchive(store, "rollups")

	metrics := []dbpkg.MetricBucket{{
		UserID: "user-1", Project: "svc", BucketStart: testHour(),
		TotalCount: 16, ErrorCount: 3, DurationP50Ms: 20, DurationP95Ms: 90, DurationP99Ms: 120,
	}}
	if err := archive.PutHour(ctx, testHour(), testRoutes(), metrics); err != nil {
		t.Fatalf("PutHour: %v", err)
	}

	routes, gotMetrics, err := archive.ReadHour(ctx, testHour())
	if err != nil {
		t.Fatalf("ReadHour: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("want 2 route rows, got %d", len(routes))
	}
	// Rows come back sorted by (user, project, route), so the second row is the
	// one with tvdb_id=2.
	if routes[0].Route != "/v4/media?tvdb_id=1" || routes[1].Route != "/v4/media?tvdb_id=2" {
		t.Fatalf("rows not in the archived order: %q, %q", routes[0].Route, routes[1].Route)
	}
	if !routes[0].BucketStart.Equal(testHour()) {
		t.Errorf("bucket_start: want %s, got %s", testHour(), routes[0].BucketStart)
	}
	if routes[0].TotalCount != 12 || routes[0].ErrorCount != 3 {
		t.Errorf("counts lost: %+v", routes[0])
	}
	if routes[0].AvgDurationMs != 41.5 {
		t.Errorf("avg duration lost: %v", routes[0].AvgDurationMs)
	}
	if got := routes[0].StatusCounts["404"]; got == nil {
		t.Errorf("status_counts lost: %v", routes[0].StatusCounts)
	}
	if len(gotMetrics) != 1 || gotMetrics[0].DurationP99Ms != 120 {
		t.Errorf("metric row lost: %+v", gotMetrics)
	}
}

// A time range is how the archive is navigated, so the key layout is part of the
// contract, not an implementation detail.
func TestRollupKeyLayout(t *testing.T) {
	store := newMemStore()
	archive := NewRollupArchive(store, "rollups")
	ctx := context.Background()

	if err := archive.PutHour(ctx, testHour(), testRoutes(), nil); err != nil {
		t.Fatalf("PutHour: %v", err)
	}
	want := "rollups/dt=2026-12-26/hour=19/route-buckets.ndjson.gz"
	if got := store.keys(); len(got) != 1 || got[0] != want {
		t.Fatalf("want exactly %q, got %v", want, got)
	}

	if err := archive.PutDay(ctx, testHour().Truncate(24*time.Hour), []dbpkg.DailyRouteBucket{{
		UserID: "user-1", Project: "svc", Route: "/v4/media?tvdb_id=1",
		BucketDate: testHour().Truncate(24 * time.Hour), TotalCount: 40,
	}}, nil); err != nil {
		t.Fatalf("PutDay: %v", err)
	}
	wantDay := "rollups-daily/dt=2026-12-26/route-buckets-part-00000.ndjson.gz"
	found := false
	for _, k := range store.keys() {
		if k == wantDay {
			found = true
		}
	}
	if !found {
		t.Fatalf("want %q among %v", wantDay, store.keys())
	}
}

// Re-archiving a bucket is the normal case (a retried hour, a resumed
// backfill), so it must produce the same bytes. Otherwise an "unchanged" object
// still costs an upload and can never be compared.
func TestRollupEncodeIsDeterministic(t *testing.T) {
	rows := testRoutes()
	forward, err := encodeRouteRows(rows)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	reversed, err := encodeRouteRows([]dbpkg.RouteBucket{rows[1], rows[0]})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !bytes.Equal(forward, reversed) {
		t.Fatal("row order changed the encoded bytes; the sort is not applied")
	}
}

// A day bigger than one part has to come back whole, and a shorter rewrite has
// to remove the parts it no longer writes — otherwise a restore replays rows
// that the newest aggregation no longer contains.
func TestRollupDayPartsAndStaleCleanup(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	archive := NewRollupArchive(store, "rollups")
	archive.partRows = 2

	day := testHour().Truncate(24 * time.Hour)
	rows := make([]dbpkg.DailyRouteBucket, 5)
	for i := range rows {
		rows[i] = dbpkg.DailyRouteBucket{
			UserID: "user-1", Project: "svc", Route: "/r/" + string(rune('a'+i)),
			BucketDate: day, TotalCount: int64(i + 1),
		}
	}
	if err := archive.PutDay(ctx, day, rows, nil); err != nil {
		t.Fatalf("PutDay: %v", err)
	}
	parts := 0
	for _, k := range store.keys() {
		if bytes.Contains([]byte(k), []byte("route-buckets-part-")) {
			parts++
		}
	}
	if parts != 3 {
		t.Fatalf("want 3 parts for 5 rows at 2 per part, got %d (%v)", parts, store.keys())
	}

	got, _, err := archive.ReadDay(ctx, day)
	if err != nil {
		t.Fatalf("ReadDay: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("want 5 rows back, got %d", len(got))
	}
	if got[0].TotalCount != 1 || got[4].TotalCount != 5 {
		t.Fatalf("rows lost or reordered: %+v", got)
	}

	// Rewrite with a single part.
	if err := archive.PutDay(ctx, day, rows[:1], nil); err != nil {
		t.Fatalf("PutDay (shorter): %v", err)
	}
	parts = 0
	for _, k := range store.keys() {
		if bytes.Contains([]byte(k), []byte("route-buckets-part-")) {
			parts++
		}
	}
	if parts != 1 {
		t.Fatalf("stale parts were not deleted: %v", store.keys())
	}
	got, _, err = archive.ReadDay(ctx, day)
	if err != nil {
		t.Fatalf("ReadDay after rewrite: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 row after rewrite, got %d", len(got))
	}
}

// An hour with no traffic has no rows and must not leave an empty object behind:
// "no object" is then unambiguous on restore.
func TestRollupEmptyBucketWritesNothing(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	archive := NewRollupArchive(store, "rollups")

	if err := archive.PutHour(ctx, testHour(), nil, nil); err != nil {
		t.Fatalf("PutHour: %v", err)
	}
	if n := store.count(); n != 0 {
		t.Fatalf("want no objects for an empty hour, got %d", n)
	}

	routes, metrics, err := archive.ReadHour(ctx, testHour())
	if err != nil {
		t.Fatalf("ReadHour: %v", err)
	}
	if len(routes) != 0 || len(metrics) != 0 {
		t.Fatalf("want empty results, got %d routes and %d metrics", len(routes), len(metrics))
	}
}

// The default prefix is what an operator gets without configuring anything.
func TestRollupDefaultPrefix(t *testing.T) {
	if got := NewRollupArchive(newMemStore(), "").Prefix(); got != "rollups" {
		t.Fatalf("default prefix: want rollups, got %q", got)
	}
	if got := NewRollupArchive(newMemStore(), "/custom/").Prefix(); got != "custom" {
		t.Fatalf("prefix should be trimmed of slashes, got %q", got)
	}
	// The daily prefix must not collide with the hourly listing prefix.
	a := NewRollupArchive(newMemStore(), "rollups")
	if a.HourPrefix(testHour()) == a.DayPrefix(testHour()) {
		t.Fatal("hourly and daily prefixes must differ")
	}
}

// partIndex decides what gets deleted, so an unrecognised key must never parse
// as a number: leaving a foreign object alone is always safer than removing it.
func TestPartIndexNeverGuesses(t *testing.T) {
	cases := map[string]int{
		"rollups-daily/dt=2026-12-26/route-buckets-part-00007.ndjson.gz": 7,
		"rollups-daily/dt=2026-12-26/route-buckets-part-00000.ndjson.gz": 0,
		"rollups-daily/dt=2026-12-26/route-buckets-part-.ndjson.gz":      -1,
		"rollups-daily/dt=2026-12-26/unrelated.ndjson.gz":                -1,
	}
	for key, want := range cases {
		if got := partIndex(key, "route-buckets-part-"); got != want {
			t.Errorf("partIndex(%q) = %d, want %d", key, got, want)
		}
	}
}

// The retention pass asks this before deleting anything, so a false negative
// destroys history and a false positive keeps an expired bucket. Both
// directions are asserted against the real key layout.
func TestRollupHasBucket(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	archive := NewRollupArchive(store, "rollups")

	if got, err := archive.HasHour(ctx, testHour()); err != nil || got {
		t.Fatalf("empty archive reported hour present: %v, %v", got, err)
	}
	if err := archive.PutHour(ctx, testHour(), testRoutes(), nil); err != nil {
		t.Fatalf("PutHour: %v", err)
	}
	if got, err := archive.HasHour(ctx, testHour()); err != nil || !got {
		t.Fatalf("archived hour reported missing: %v, %v", got, err)
	}
	// A neighbouring hour must not answer for it: the prefix includes the hour.
	if got, _ := archive.HasHour(ctx, testHour().Add(time.Hour)); got {
		t.Fatal("the next hour reported present")
	}
	// Hourly and daily prefixes must not answer for each other.
	if got, _ := archive.HasDay(ctx, testHour()); got {
		t.Fatal("daily lookup answered from the hourly prefix")
	}

	day := testHour().Truncate(24 * time.Hour)
	if err := archive.PutDay(ctx, day, []dbpkg.DailyRouteBucket{{
		UserID: "user-1", Project: "svc", Route: "/r", BucketDate: day, TotalCount: 1,
	}}, nil); err != nil {
		t.Fatalf("PutDay: %v", err)
	}
	if got, err := archive.HasDay(ctx, day); err != nil || !got {
		t.Fatalf("archived day reported missing: %v, %v", got, err)
	}
	// Hourly must not answer from the daily prefix either.
	if got, _ := archive.HasHour(ctx, day); got {
		t.Fatal("hourly lookup answered from the daily prefix")
	}
}
