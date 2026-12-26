package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

// recordingArchiver captures what the aggregation passes hand over.
type recordingArchiver struct {
	hours     int
	days      int
	routeRows int
	metric    int
	fail      error
}

func (a *recordingArchiver) PutHour(_ context.Context, _ time.Time, routes []RouteBucket, metrics []MetricBucket) error {
	if a.fail != nil {
		return a.fail
	}
	a.hours++
	a.routeRows += len(routes)
	a.metric += len(metrics)
	return nil
}

func (a *recordingArchiver) PutDay(_ context.Context, _ time.Time, routes []DailyRouteBucket, metrics []DailyMetricBucket) error {
	if a.fail != nil {
		return a.fail
	}
	a.days++
	a.routeRows += len(routes)
	a.metric += len(metrics)
	return nil
}

func TestArchiveHourCallsThrough(t *testing.T) {
	rec := &recordingArchiver{}
	SetRollupArchiver(rec)
	defer SetRollupArchiver(nil)

	hour := time.Date(2026, 12, 26, 19, 0, 0, 0, time.UTC)
	archiveHour(hour, []RouteBucket{{Route: "/a"}, {Route: "/b"}}, []MetricBucket{{Project: "p"}})

	if !RollupArchiveEnabled() {
		t.Fatal("archive should report enabled once installed")
	}
	if rec.hours != 1 || rec.routeRows != 2 || rec.metric != 1 {
		t.Fatalf("archiver was not called with the bucket's rows: %+v", rec)
	}
}

// An empty bucket is not an event: writing an object for it would put empty
// hours in the archive that a restore cannot distinguish from missing ones.
func TestArchiveHourSkipsEmptyBuckets(t *testing.T) {
	rec := &recordingArchiver{}
	SetRollupArchiver(rec)
	defer SetRollupArchiver(nil)

	archiveHour(time.Now(), nil, nil)

	if rec.hours != 0 {
		t.Fatalf("an empty bucket was archived: %+v", rec)
	}
}

// Archiving is best-effort by design: the rows are already in Postgres, and a
// bucket failing to copy out must never fail the aggregation pass that the
// charts depend on.
func TestArchiveHourSwallowsFailure(t *testing.T) {
	rec := &recordingArchiver{fail: errors.New("bucket unreachable")}
	SetRollupArchiver(rec)
	defer SetRollupArchiver(nil)

	archiveHour(time.Now(), []RouteBucket{{Route: "/a"}}, nil)
	archiveDay(time.Now(), []DailyRouteBucket{{Route: "/a"}}, nil)
}

func TestArchiveDayCallsThrough(t *testing.T) {
	rec := &recordingArchiver{}
	SetRollupArchiver(rec)
	defer SetRollupArchiver(nil)

	day := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	archiveDay(day, []DailyRouteBucket{{Route: "/a"}}, []DailyMetricBucket{{Project: "p"}})

	if rec.days != 1 || rec.routeRows != 1 || rec.metric != 1 {
		t.Fatalf("daily archive was not called: %+v", rec)
	}
}
