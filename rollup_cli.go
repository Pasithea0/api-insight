package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	dbpkg "apiinsight/internal/db"
	"apiinsight/internal/s3store"
)

// The rollup archive has two manual jobs, because the two things it cannot do
// on its own are both one-off:
//
//   - backfill: the archive starts empty on the day it is switched on, while the
//     database already holds weeks of history that retention is about to make
//     prunable. Backfilling copies that history out before any window is set.
//   - restore: reading archived history back into Postgres, for a drill or to
//     serve a range the retention window no longer covers.
//
// Both are deliberately CLI-only. Wiring either into the read path would turn
// every dashboard query into a bucket listing, and the archive is a record, not
// a query source.

// rollupPageSize bounds one page of rows read from Postgres, so neither job
// holds more than a page at a time in addition to the bucket it is archiving.
const rollupPageSize = 50000

// rollupJob is a parsed `-rollup` invocation.
type rollupJob struct {
	mode   string // "backfill" or "restore"
	from   time.Time
	to     time.Time
	hourly bool
	daily  bool
	force  bool
}

// rollupJobFromArgs parses the command line. It returns nil when no job was
// requested, which is the normal case: the same binary is the server.
func rollupJobFromArgs() *rollupJob {
	mode := flag.String("rollup", "", "run a rollup archive job instead of the server: backfill|restore")
	from := flag.String("from", "", "first bucket, inclusive (YYYY-MM-DD, or YYYY-MM-DDTHH for an hour)")
	to := flag.String("to", "", "end of the range, exclusive (YYYY-MM-DD, or YYYY-MM-DDTHH for an hour)")
	hourly := flag.Bool("hourly", true, "include the hourly tables (route_buckets, metric_buckets)")
	daily := flag.Bool("daily", true, "include the daily tables (daily_route_buckets, daily_metric_buckets)")
	flag.Parse()

	if *mode == "" {
		return nil
	}
	if *mode != "backfill" && *mode != "restore" {
		fmt.Fprintf(os.Stderr, "-rollup %q: expected backfill or restore\n", *mode)
		os.Exit(2)
	}
	if *from == "" || *to == "" {
		fmt.Fprintln(os.Stderr, "-from and -to are required: this job never guesses a range")
		os.Exit(2)
	}
	if !*hourly && !*daily {
		fmt.Fprintln(os.Stderr, "both -hourly=false and -daily=false: nothing to do")
		os.Exit(2)
	}

	fromTime, err := parseRollupBoundary(*from)
	if err != nil {
		fmt.Fprintf(os.Stderr, "-from: %v\n", err)
		os.Exit(2)
	}
	toTime, err := parseRollupBoundary(*to)
	if err != nil {
		fmt.Fprintf(os.Stderr, "-to: %v\n", err)
		os.Exit(2)
	}
	if !toTime.After(fromTime) {
		fmt.Fprintln(os.Stderr, "-to must be after -from")
		os.Exit(2)
	}
	return &rollupJob{mode: *mode, from: fromTime, to: toTime, hourly: *hourly, daily: *daily}
}

// parseRollupBoundary accepts a day (UTC midnight) or an hour (UTC). An hour is
// the unit the hourly tables are keyed on, so specifying one is not a special
// case to work around — it is the natural way to backfill a single bucket.
func parseRollupBoundary(v string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02T15", "2006-01-02T15:04", time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not YYYY-MM-DD, YYYY-MM-DDTHH or RFC3339", v)
}

// runRollupJob dispatches a parsed job and reports what it did.
func runRollupJob(db *gorm.DB, archive *s3store.RollupArchive, job *rollupJob, zlog zerolog.Logger) error {
	ctx := context.Background()
	zlog.Info().
		Str("job", job.mode).
		Str("from", job.from.Format(time.RFC3339)).
		Str("to", job.to.Format(time.RFC3339)).
		Bool("hourly", job.hourly).
		Bool("daily", job.daily).
		Str("archive", archive.Describe()).
		Msg("rollup job starting")

	if job.mode == "restore" {
		return restoreRollups(ctx, db, archive, job, zlog)
	}
	return backfillRollups(ctx, db, archive, job, zlog)
}

// backfillRollups copies every bucket in the range out to the object store.
//
// It is idempotent: an object is a full snapshot of its bucket, encoded in a
// fixed order, so running the same range twice rewrites the same bytes. That is
// what makes it safe to interrupt and resume with a narrower range.
func backfillRollups(ctx context.Context, db *gorm.DB, archive *s3store.RollupArchive, job *rollupJob, zlog zerolog.Logger) error {
	if job.hourly {
		hours, buckets, rows := 0, 0, 0
		for hour := job.from.Truncate(time.Hour); hour.Before(job.to); hour = hour.Add(time.Hour) {
			// The day buckets are handled below; an hourly pass would
			// otherwise also try the day boundary the range happens to cross.
			routes, metrics, err := fetchHourRows(db, hour)
			if err != nil {
				return fmt.Errorf("backfill hour %s: %w", hour.Format(time.RFC3339), err)
			}
			if len(routes) == 0 && len(metrics) == 0 {
				continue
			}
			if err := archive.PutHour(ctx, hour, routes, metrics); err != nil {
				return fmt.Errorf("archive hour %s: %w", hour.Format(time.RFC3339), err)
			}
			hours++
			buckets += 1 + len(metrics)
			rows += len(routes) + len(metrics)
			if hours%50 == 0 {
				zlog.Info().Int("hours", hours).Int("rows", rows).
					Str("at", hour.Format(time.RFC3339)).Msg("rollup backfill: progress")
			}
		}
		zlog.Info().Int("hours", hours).Int("buckets", buckets).Int("rows", rows).
			Msg("rollup backfill: hourly buckets archived")
	}

	if job.daily {
		days, rows := 0, 0
		for day := job.from.Truncate(24 * time.Hour); day.Before(job.to); day = day.Add(24 * time.Hour) {
			routes, metrics, err := fetchDayRows(db, day)
			if err != nil {
				return fmt.Errorf("backfill day %s: %w", day.Format("2006-01-02"), err)
			}
			if len(routes) == 0 && len(metrics) == 0 {
				continue
			}
			if err := archive.PutDay(ctx, day, routes, metrics); err != nil {
				return fmt.Errorf("archive day %s: %w", day.Format("2006-01-02"), err)
			}
			days++
			rows += len(routes) + len(metrics)
			zlog.Info().Int("day", days).Int("rows", rows).
				Str("at", day.Format("2006-01-02")).Msg("rollup backfill: day archived")
		}
		zlog.Info().Int("days", days).Int("rows", rows).Msg("rollup backfill: daily buckets archived")
	}
	return nil
}

// fetchHourRows reads one hour bucket out of Postgres, paging by id so the
// result set never has to fit in memory twice.
func fetchHourRows(db *gorm.DB, hour time.Time) ([]dbpkg.RouteBucket, []dbpkg.MetricBucket, error) {
	var routes []dbpkg.RouteBucket
	var lastID uint
	for {
		var page []dbpkg.RouteBucket
		err := db.Where("bucket_start = ? AND id > ?", hour, lastID).
			Order("id").Limit(rollupPageSize).Find(&page).Error
		if err != nil {
			return nil, nil, err
		}
		if len(page) == 0 {
			break
		}
		routes = append(routes, page...)
		lastID = page[len(page)-1].ID
		if len(page) < rollupPageSize {
			break
		}
	}
	var metrics []dbpkg.MetricBucket
	if err := db.Where("bucket_start = ?", hour).Order("id").Find(&metrics).Error; err != nil {
		return nil, nil, err
	}
	return routes, metrics, nil
}

// fetchDayRows reads one day's daily buckets. A day is read whole for the same
// reason the daily aggregation pass reads it whole: the rollup is computed in
// memory either way, so paging would add a query per page and change nothing.
func fetchDayRows(db *gorm.DB, day time.Time) ([]dbpkg.DailyRouteBucket, []dbpkg.DailyMetricBucket, error) {
	var routes []dbpkg.DailyRouteBucket
	if err := db.Where("bucket_date = ?", day).Order("id").Find(&routes).Error; err != nil {
		return nil, nil, err
	}
	var metrics []dbpkg.DailyMetricBucket
	if err := db.Where("bucket_date = ?", day).Order("id").Find(&metrics).Error; err != nil {
		return nil, nil, err
	}
	return routes, metrics, nil
}

// restoreRollups reads archived buckets back into Postgres. The upsert is the
// same one the aggregation worker uses, so restoring over live rows replaces
// them rather than duplicating them.
func restoreRollups(ctx context.Context, db *gorm.DB, archive *s3store.RollupArchive, job *rollupJob, zlog zerolog.Logger) error {
	if job.hourly {
		for hour := job.from.Truncate(time.Hour); hour.Before(job.to); hour = hour.Add(time.Hour) {
			routes, metrics, err := archive.ReadHour(ctx, hour)
			if err != nil {
				return fmt.Errorf("read archived hour %s: %w", hour.Format(time.RFC3339), err)
			}
			if len(routes) == 0 && len(metrics) == 0 {
				continue
			}
			if err := restoreHourRows(db, hour, routes, metrics); err != nil {
				return fmt.Errorf("restore hour %s: %w", hour.Format(time.RFC3339), err)
			}
			zlog.Info().Int("routes", len(routes)).Int("metrics", len(metrics)).
				Str("hour", hour.Format(time.RFC3339)).Msg("rollup restore: hour restored")
		}
	}
	if job.daily {
		for day := job.from.Truncate(24 * time.Hour); day.Before(job.to); day = day.Add(24 * time.Hour) {
			routes, metrics, err := archive.ReadDay(ctx, day)
			if err != nil {
				return fmt.Errorf("read archived day %s: %w", day.Format("2006-01-02"), err)
			}
			if len(routes) == 0 && len(metrics) == 0 {
				continue
			}
			if err := restoreDayRows(db, day, routes, metrics); err != nil {
				return fmt.Errorf("restore day %s: %w", day.Format("2006-01-02"), err)
			}
			zlog.Info().Int("routes", len(routes)).Int("metrics", len(metrics)).
				Str("day", day.Format("2006-01-02")).Msg("rollup restore: day restored")
		}
	}
	return nil
}

// restoreBatch is how many rows one INSERT carries. Row-at-a-time would turn a
// 7.6M-row day into 7.6M round trips.
const restoreBatch = 500

func restoreHourRows(db *gorm.DB, hour time.Time, routes []dbpkg.RouteBucket, metrics []dbpkg.MetricBucket) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(routes); start += restoreBatch {
			end := min(start+restoreBatch, len(routes))
			values := make([]string, 0, end-start)
			args := make([]any, 0, (end-start)*8)
			for _, r := range routes[start:end] {
				values = append(values, "(?,?,?,?,?,?,?,?::jsonb)")
				status, err := json.Marshal(jsonOrEmpty(r.StatusCounts))
				if err != nil {
					return err
				}
				args = append(args, r.UserID, r.Project, r.Route, r.BucketStart,
					r.TotalCount, r.ErrorCount, r.AvgDurationMs, string(status))
			}
			stmt := `INSERT INTO route_buckets
				(user_id, project, route, bucket_start, total_count, error_count, avg_duration_ms, status_counts)
				VALUES ` + joinComma(values) + `
				ON CONFLICT (user_id, project, route, bucket_start) DO UPDATE SET
					total_count = EXCLUDED.total_count,
					error_count = EXCLUDED.error_count,
					avg_duration_ms = EXCLUDED.avg_duration_ms,
					status_counts = EXCLUDED.status_counts`
			if err := tx.Exec(stmt, args...).Error; err != nil {
				return err
			}
		}
		for start := 0; start < len(metrics); start += restoreBatch {
			end := min(start+restoreBatch, len(metrics))
			values := make([]string, 0, end-start)
			args := make([]any, 0, (end-start)*8)
			for _, m := range metrics[start:end] {
				values = append(values, "(?,?,?,?,?,?,?,?)")
				args = append(args, m.UserID, m.Project, m.BucketStart, m.TotalCount, m.ErrorCount,
					m.DurationP50Ms, m.DurationP95Ms, m.DurationP99Ms)
			}
			stmt := `INSERT INTO metric_buckets
				(user_id, project, bucket_start, total_count, error_count, duration_p50_ms, duration_p95_ms, duration_p99_ms)
				VALUES ` + joinComma(values) + `
				ON CONFLICT (user_id, project, bucket_start) DO UPDATE SET
					total_count = EXCLUDED.total_count,
					error_count = EXCLUDED.error_count,
					duration_p50_ms = EXCLUDED.duration_p50_ms,
					duration_p95_ms = EXCLUDED.duration_p95_ms,
					duration_p99_ms = EXCLUDED.duration_p99_ms`
			if err := tx.Exec(stmt, args...).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func restoreDayRows(db *gorm.DB, day time.Time, routes []dbpkg.DailyRouteBucket, metrics []dbpkg.DailyMetricBucket) error {
	return db.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(routes); start += restoreBatch {
			end := min(start+restoreBatch, len(routes))
			values := make([]string, 0, end-start)
			args := make([]any, 0, (end-start)*8)
			for _, r := range routes[start:end] {
				values = append(values, "(?,?,?,?,?,?,?,?::jsonb)")
				status, err := json.Marshal(jsonOrEmpty(r.StatusCounts))
				if err != nil {
					return err
				}
				args = append(args, r.UserID, r.Project, r.Route, r.BucketDate,
					r.TotalCount, r.ErrorCount, r.AvgDurationMs, string(status))
			}
			stmt := `INSERT INTO daily_route_buckets
				(user_id, project, route, bucket_date, total_count, error_count, avg_duration_ms, status_counts)
				VALUES ` + joinComma(values) + `
				ON CONFLICT (user_id, project, route, bucket_date) DO UPDATE SET
					total_count = EXCLUDED.total_count,
					error_count = EXCLUDED.error_count,
					avg_duration_ms = EXCLUDED.avg_duration_ms,
					status_counts = EXCLUDED.status_counts`
			if err := tx.Exec(stmt, args...).Error; err != nil {
				return err
			}
		}
		for start := 0; start < len(metrics); start += restoreBatch {
			end := min(start+restoreBatch, len(metrics))
			values := make([]string, 0, end-start)
			args := make([]any, 0, (end-start)*8)
			for _, m := range metrics[start:end] {
				values = append(values, "(?,?,?,?,?,?,?,?)")
				args = append(args, m.UserID, m.Project, m.BucketDate, m.TotalCount, m.ErrorCount,
					m.DurationP50Ms, m.DurationP95Ms, m.DurationP99Ms)
			}
			stmt := `INSERT INTO daily_metric_buckets
				(user_id, project, bucket_date, total_count, error_count, duration_p50_ms, duration_p95_ms, duration_p99_ms)
				VALUES ` + joinComma(values) + `
				ON CONFLICT (user_id, project, bucket_date) DO UPDATE SET
					total_count = EXCLUDED.total_count,
					error_count = EXCLUDED.error_count,
					duration_p50_ms = EXCLUDED.duration_p50_ms,
					duration_p95_ms = EXCLUDED.duration_p95_ms,
					duration_p99_ms = EXCLUDED.duration_p99_ms`
			if err := tx.Exec(stmt, args...).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// jsonOrEmpty renders a status histogram for a jsonb column. An empty map is
// written as {} rather than NULL, so a restored row is indistinguishable from
// one the aggregation worker wrote.
func jsonOrEmpty(counts datatypes.JSONMap) map[string]interface{} {
	if counts == nil {
		return map[string]interface{}{}
	}
	return map[string]interface{}(counts)
}

func joinComma(values []string) string {
	out := ""
	for i, v := range values {
		if i > 0 {
			out += ","
		}
		out += v
	}
	return out
}
