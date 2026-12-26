package db

import (
	"context"
	"log"
	"time"

	"gorm.io/gorm"
)

// RollupArchiver receives a completed bucket's rollup rows so they can be kept
// somewhere other than the database host's disk.
//
// The rollup tables are the largest thing in this schema — route_buckets plus
// daily_route_buckets have been more than 200 GB — because every chart reads
// them and `route` is the full request path, query string included. They are
// also what has to survive: bounding them with retention deletes chart history,
// and the history is the product. An archiver is what makes retention safe:
// the bucket is copied out before the rows become old enough to prune.
//
// It is an interface here rather than a concrete object-store type so this
// package keeps no dependency on the S3 code, and so the archive can be a
// no-op by simply never being installed.
type RollupArchiver interface {
	// PutHour archives one completed hourly bucket. routes and metrics are
	// the exact rows written to route_buckets and metric_buckets.
	PutHour(ctx context.Context, bucketStart time.Time, routes []RouteBucket, metrics []MetricBucket) error

	// PutDay archives one completed daily bucket, once the day is over.
	PutDay(ctx context.Context, dayStart time.Time, routes []DailyRouteBucket, metrics []DailyMetricBucket) error
}

// rollupArchiver is process-wide because the aggregation worker is: there is
// one worker per process and it is started with the archiver already installed.
var rollupArchiver RollupArchiver

// SetRollupArchiver installs the archive. Passing nil disables archiving, which
// is the default for a deployment that has not configured a bucket.
func SetRollupArchiver(a RollupArchiver) { rollupArchiver = a }

// RollupArchiveEnabled reports whether completed buckets are being copied out.
func RollupArchiveEnabled() bool { return rollupArchiver != nil }

// RollupArchiveChecker is implemented by an archiver that can answer whether a
// bucket has already been copied out. The retention pass uses it to refuse to
// delete a bucket it cannot find in the archive.
//
// It is a separate interface rather than two more methods on RollupArchiver so
// that an archiver which cannot answer keeps the previous pruning behaviour
// instead of failing every check and pruning nothing.
type RollupArchiveChecker interface {
	// HasHour reports whether the hourly bucket starting at bucketStart has
	// been archived.
	HasHour(ctx context.Context, bucketStart time.Time) (bool, error)

	// HasDay reports whether the daily bucket starting at dayStart has been
	// archived.
	HasDay(ctx context.Context, dayStart time.Time) (bool, error)
}

// archiveHour copies one hourly bucket out. It is deliberately best-effort:
// a failure must not fail the aggregation pass, because the rows are already in
// Postgres and the charts must keep working. The failure is logged loudly and
// the hour stays unarchived, which `-rollup-backfill` can repair.
func archiveHour(bucketStart time.Time, routes []RouteBucket, metrics []MetricBucket) {
	if rollupArchiver == nil || (len(routes) == 0 && len(metrics) == 0) {
		return
	}
	if err := rollupArchiver.PutHour(context.Background(), bucketStart, routes, metrics); err != nil {
		log.Printf("rollup archive: hour %s NOT archived (%d routes, %d metrics): %v",
			bucketStart.UTC().Format(time.RFC3339), len(routes), len(metrics), err)
	}
}

// archiveDay copies one daily bucket out, on the same best-effort terms.
func archiveDay(dayStart time.Time, routes []DailyRouteBucket, metrics []DailyMetricBucket) {
	if rollupArchiver == nil || (len(routes) == 0 && len(metrics) == 0) {
		return
	}
	if err := rollupArchiver.PutDay(context.Background(), dayStart, routes, metrics); err != nil {
		log.Printf("rollup archive: day %s NOT archived (%d routes, %d metrics): %v",
			dayStart.UTC().Format("2006-01-02"), len(routes), len(metrics), err)
	}
}

// runDailyRollups builds one day's daily buckets and archives them.
//
// statusFromBuckets selects where the day's per-status histogram comes from:
// the hourly route buckets when raw events live in an object store, the events
// or the routes continuous aggregate when they live in Postgres. Both drivers
// and the daily backfill go through here, so a day is archived exactly when it
// is built whatever asked for it.
func runDailyRollups(db *gorm.DB, dayStart time.Time, statusFromBuckets bool) error {
	metrics, err := aggregateDailyMetrics(db, dayStart)
	if err != nil {
		return err
	}
	routes, err := aggregateDailyRoutes(db, dayStart, statusFromBuckets)
	if err != nil {
		return err
	}
	archiveDay(dayStart, routes, metrics)
	return nil
}
