package s3store

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gorm.io/datatypes"

	dbpkg "apiinsight/internal/db"
)

// RollupArchive writes completed rollup buckets to the object store as well as
// to Postgres, so the pre-aggregated history has a durable copy that does not
// have to fit on the database host's disk.
//
// # Why
//
// Postgres holds the raw stream's summary whether or not the raw stream itself
// moved to an object store: every chart reads the rollups, and they are the
// thing that actually fills the disk (route_buckets alone has been >200 GB).
// Retention can therefore not be enabled without losing history unless the
// history exists somewhere else first. This is that somewhere else.
//
// # The contract
//
// Postgres stays the *queryable* store: the dashboard reads it, and the
// retained window is what the charts can reach. The archive is the record of
// everything the retention pass is allowed to delete, written before the rows
// are, so enabling retention can never destroy data that was not archived.
// Restoring is a deliberate command, not an automatic read path — see
// `-rollup-restore` in main.
//
// # Layout
//
// One object per table per hour, because an hour of route buckets tops out
// around 600k rows — tens of megabytes, cheap to write and to read whole:
//
//	rollups/dt=2026-12-26/hour=19/route-buckets.ndjson.gz
//	rollups/dt=2026-12-26/hour=19/metric-buckets.ndjson.gz
//
// The daily tables are an order of magnitude larger per bucket (~7.6M rows at
// the raw-route cardinality this service stores), so a day is chunked into
// parts of partRows rows:
//
//	rollups-daily/dt=2026-12-26/route-buckets-part-00000.ndjson.gz
//	rollups-daily/dt=2026-12-26/metric-buckets-part-00000.ndjson.gz
//
// # Determinism
//
// Rows are sorted before encoding, so re-archiving the same bucket produces
// byte-identical objects and an overwrite is safe to repeat. That is what makes
// the backfill resumable: it can simply be run again.
type RollupArchive struct {
	store ObjectStore

	// prefix is the hourly prefix ("rollups"); the daily tables live under
	// prefix+"-daily" so that one listing can never mix the two granularities.
	prefix      string
	dailyPrefix string

	// partRows bounds one daily object.
	partRows int
}

// rollupPartRows bounds one daily object. 500k rows is roughly 100 MB
// uncompressed, ~25 MB gzipped: large enough that a day is a handful of
// objects, small enough that a restore streams rather than allocates a gigabyte.
const rollupPartRows = 500000

// NewRollupArchive builds an archive over an already-open ObjectStore. An empty
// prefix means "rollups".
func NewRollupArchive(store ObjectStore, prefix string) *RollupArchive {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	if p == "" {
		p = "rollups"
	}
	return &RollupArchive{
		store:       store,
		prefix:      p,
		dailyPrefix: p + "-daily",
		partRows:    rollupPartRows,
	}
}

// HasHour reports whether an hour bucket has been archived. It stops at the
// first key: the question is existence, not contents, and every list operation
// is billed.
func (a *RollupArchive) HasHour(ctx context.Context, bucketStart time.Time) (bool, error) {
	if a == nil || a.store == nil {
		return false, ErrNoStore
	}
	return a.hasObjects(ctx, a.HourPrefix(bucketStart))
}

// HasDay reports whether a day bucket has been archived.
func (a *RollupArchive) HasDay(ctx context.Context, dayStart time.Time) (bool, error) {
	if a == nil || a.store == nil {
		return false, ErrNoStore
	}
	return a.hasObjects(ctx, a.DayPrefix(dayStart))
}

// errStopListing unwinds a List call once the answer is known.
var errStopListing = errors.New("s3store: done listing")

func (a *RollupArchive) hasObjects(ctx context.Context, prefix string) (bool, error) {
	found := false
	err := a.store.List(ctx, prefix, func(string) error {
		found = true
		return errStopListing
	})
	if errors.Is(err, errStopListing) {
		err = nil
	}
	if err != nil {
		return false, err
	}
	return found, nil
}

// Prefix reports the hourly key prefix, for startup logging.
func (a *RollupArchive) Prefix() string { return a.prefix }

// Describe renders a redacted one-line summary. Credentials are never part of
// it, and neither is the bucket, which the caller already logged.
func (a *RollupArchive) Describe() string {
	return fmt.Sprintf("rollup archive prefix=%s daily_prefix=%s part_rows=%d",
		a.prefix, a.dailyPrefix, a.partRows)
}

// HourPrefix is the listing prefix for one hour bucket.
func (a *RollupArchive) HourPrefix(hour time.Time) string {
	h := hour.UTC().Truncate(time.Hour)
	return fmt.Sprintf("%s/dt=%s/hour=%s/", a.prefix, h.Format(keyTimeLayout), h.Format(keyHourLayout))
}

// DayPrefix is the listing prefix for one day bucket.
func (a *RollupArchive) DayPrefix(day time.Time) string {
	d := day.UTC().Truncate(24 * time.Hour)
	return fmt.Sprintf("%s/dt=%s/", a.dailyPrefix, d.Format(keyTimeLayout))
}

// PutHour archives one completed hour. Any previous objects for that hour are
// replaced; an hour with no traffic writes nothing at all rather than an empty
// object, so "no object" and "no rows" mean the same thing on restore.
func (a *RollupArchive) PutHour(ctx context.Context, bucketStart time.Time, routes []dbpkg.RouteBucket, metrics []dbpkg.MetricBucket) error {
	if a == nil || a.store == nil {
		return ErrNoStore
	}
	hour := bucketStart.UTC().Truncate(time.Hour)
	prefix := a.HourPrefix(hour)

	if len(routes) > 0 {
		data, err := encodeRouteRows(routes)
		if err != nil {
			return err
		}
		if err := a.store.Put(ctx, prefix+"route-buckets.ndjson.gz", data); err != nil {
			return err
		}
	}
	if len(metrics) > 0 {
		data, err := encodeMetricRows(metrics)
		if err != nil {
			return err
		}
		if err := a.store.Put(ctx, prefix+"metric-buckets.ndjson.gz", data); err != nil {
			return err
		}
	}
	return nil
}

// PutDay archives one completed day, chunked into parts.
//
// A re-archive can produce fewer parts than a previous run (a re-aggregation
// over a partially expired window, say), so stale trailing parts are deleted
// rather than left to be picked up by a restore as duplicates. Parts below the
// new count are overwritten in place.
func (a *RollupArchive) PutDay(ctx context.Context, dayStart time.Time, routes []dbpkg.DailyRouteBucket, metrics []dbpkg.DailyMetricBucket) error {
	if a == nil || a.store == nil {
		return ErrNoStore
	}
	day := dayStart.UTC().Truncate(24 * time.Hour)
	prefix := a.DayPrefix(day)

	routeParts := chunkCount(len(routes), a.partRows)
	metricParts := chunkCount(len(metrics), a.partRows)

	for part := 0; part < routeParts; part++ {
		rows := routes[part*a.partRows : min((part+1)*a.partRows, len(routes))]
		data, err := encodeDailyRouteRows(rows)
		if err != nil {
			return err
		}
		if err := a.store.Put(ctx, fmt.Sprintf("%sroute-buckets-part-%05d.ndjson.gz", prefix, part), data); err != nil {
			return err
		}
	}
	for part := 0; part < metricParts; part++ {
		rows := metrics[part*a.partRows : min((part+1)*a.partRows, len(metrics))]
		data, err := encodeDailyMetricRows(rows)
		if err != nil {
			return err
		}
		if err := a.store.Put(ctx, fmt.Sprintf("%smetric-buckets-part-%05d.ndjson.gz", prefix, part), data); err != nil {
			return err
		}
	}

	return a.deleteStaleParts(ctx, prefix, routeParts, metricParts)
}

// deleteStaleParts removes parts a shorter re-archive no longer writes.
func (a *RollupArchive) deleteStaleParts(ctx context.Context, prefix string, routeParts, metricParts int) error {
	var doomed []string
	err := a.store.List(ctx, prefix, func(key string) error {
		switch {
		case strings.Contains(key, "/route-buckets-part-"):
			if partIndex(key, "route-buckets-part-") >= routeParts {
				doomed = append(doomed, key)
			}
		case strings.Contains(key, "/metric-buckets-part-"):
			if partIndex(key, "metric-buckets-part-") >= metricParts {
				doomed = append(doomed, key)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(doomed) == 0 {
		return nil
	}
	return a.store.Delete(ctx, doomed)
}

// partIndex parses the numeric index out of a part key. An unparseable index
// reports -1 so it is never treated as stale: leaving an unrecognised object
// alone is always safer than deleting it.
func partIndex(key, marker string) int {
	i := strings.LastIndex(key, marker)
	if i < 0 {
		return -1
	}
	n := 0
	digits := 0
	for _, c := range key[i+len(marker):] {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		digits++
	}
	if digits == 0 {
		return -1
	}
	return n
}

func chunkCount(n, per int) int {
	if n == 0 || per <= 0 {
		return 0
	}
	return (n + per - 1) / per
}

// ReadHour decodes one archived hour. A missing object is not an error: an hour
// with no traffic has no object, and so does an hour archived before this
// deployment existed.
func (a *RollupArchive) ReadHour(ctx context.Context, hour time.Time) ([]dbpkg.RouteBucket, []dbpkg.MetricBucket, error) {
	if a == nil || a.store == nil {
		return nil, nil, ErrNoStore
	}
	prefix := a.HourPrefix(hour)

	routes, err := a.getRouteRows(ctx, prefix+"route-buckets.ndjson.gz")
	if err != nil {
		return nil, nil, err
	}
	metrics, err := a.getMetricRows(ctx, prefix+"metric-buckets.ndjson.gz")
	if err != nil {
		return nil, nil, err
	}
	return routes, metrics, nil
}

// ReadDay decodes one archived day, walking its parts in order.
func (a *RollupArchive) ReadDay(ctx context.Context, day time.Time) ([]dbpkg.DailyRouteBucket, []dbpkg.DailyMetricBucket, error) {
	if a == nil || a.store == nil {
		return nil, nil, ErrNoStore
	}
	prefix := a.DayPrefix(day)

	var routeKeys, metricKeys []string
	err := a.store.List(ctx, prefix, func(key string) error {
		switch {
		case strings.Contains(key, "/route-buckets-part-"):
			routeKeys = append(routeKeys, key)
		case strings.Contains(key, "/metric-buckets-part-"):
			metricKeys = append(metricKeys, key)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	// Lexical order is part order because the index is zero-padded.
	sort.Strings(routeKeys)
	sort.Strings(metricKeys)

	var routes []dbpkg.DailyRouteBucket
	for _, key := range routeKeys {
		rows, err := a.getDailyRouteRows(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		routes = append(routes, rows...)
	}
	var metrics []dbpkg.DailyMetricBucket
	for _, key := range metricKeys {
		rows, err := a.getDailyMetricRows(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		metrics = append(metrics, rows...)
	}
	return routes, metrics, nil
}

func (a *RollupArchive) getRouteRows(ctx context.Context, key string) ([]dbpkg.RouteBucket, error) {
	data, err := a.store.Get(ctx, key)
	if errors.Is(err, ErrObjectNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeRouteRows(data)
}

func (a *RollupArchive) getMetricRows(ctx context.Context, key string) ([]dbpkg.MetricBucket, error) {
	data, err := a.store.Get(ctx, key)
	if errors.Is(err, ErrObjectNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeMetricRows(data)
}

func (a *RollupArchive) getDailyRouteRows(ctx context.Context, key string) ([]dbpkg.DailyRouteBucket, error) {
	data, err := a.store.Get(ctx, key)
	if errors.Is(err, ErrObjectNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeDailyRouteRows(data)
}

func (a *RollupArchive) getDailyMetricRows(ctx context.Context, key string) ([]dbpkg.DailyMetricBucket, error) {
	data, err := a.store.Get(ctx, key)
	if errors.Is(err, ErrObjectNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeDailyMetricRows(data)
}

// ---------------------------------------------------------------------------
// Wire format
// ---------------------------------------------------------------------------

// The field names are one or two characters for the same reason wireEvent's
// are: `route` is repeated once per row, and at millions of rows a day
// `total_count` versus `t` is real money. They are fixed; a change needs a
// version, not a rename.

type wireRouteRow struct {
	U string           `json:"u,omitempty"` // user_id
	P string           `json:"p,omitempty"` // project
	R string           `json:"r,omitempty"` // route, full path and query string
	B int64            `json:"b"`           // bucket_start, unix seconds UTC
	T int64            `json:"t"`           // total_count
	E int64            `json:"e,omitempty"` // error_count
	D float64          `json:"d,omitempty"` // avg_duration_ms
	S map[string]int64 `json:"s,omitempty"` // status_counts
}

type wireMetricRow struct {
	U   string `json:"u,omitempty"`
	P   string `json:"p,omitempty"`
	B   int64  `json:"b"`
	T   int64  `json:"t"`
	E   int64  `json:"e,omitempty"`
	P50 int64  `json:"p50,omitempty"`
	P95 int64  `json:"p95,omitempty"`
	P99 int64  `json:"p99,omitempty"`
}

// sortRouteBuckets returns a copy in a fixed order, so encoding the same bucket
// twice yields the same bytes and an overwrite is idempotent.
func sortRouteBuckets(rows []dbpkg.RouteBucket) []dbpkg.RouteBucket {
	out := make([]dbpkg.RouteBucket, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		return a.Route < b.Route
	})
	return out
}

func sortMetricBuckets(rows []dbpkg.MetricBucket) []dbpkg.MetricBucket {
	out := make([]dbpkg.MetricBucket, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		return a.Project < b.Project
	})
	return out
}

func sortDailyRouteBuckets(rows []dbpkg.DailyRouteBucket) []dbpkg.DailyRouteBucket {
	out := make([]dbpkg.DailyRouteBucket, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		return a.Route < b.Route
	})
	return out
}

func sortDailyMetricBuckets(rows []dbpkg.DailyMetricBucket) []dbpkg.DailyMetricBucket {
	out := make([]dbpkg.DailyMetricBucket, len(rows))
	copy(out, rows)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		return a.Project < b.Project
	})
	return out
}

func statusCountsToWire(in datatypes.JSONMap) map[string]int64 {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int64, len(in))
	for k, v := range in {
		switch n := v.(type) {
		case int64:
			out[k] = n
		case int:
			out[k] = int64(n)
		case float64:
			out[k] = int64(n)
		case json.Number:
			if i, err := n.Int64(); err == nil {
				out[k] = i
			}
		}
	}
	return out
}

func statusCountsFromWire(in map[string]int64) datatypes.JSONMap {
	if len(in) == 0 {
		return nil
	}
	out := make(datatypes.JSONMap, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func routeToWire(r dbpkg.RouteBucket) wireRouteRow {
	return wireRouteRow{
		U: r.UserID,
		P: r.Project,
		R: r.Route,
		B: r.BucketStart.UTC().Unix(),
		T: r.TotalCount,
		E: r.ErrorCount,
		D: r.AvgDurationMs,
		S: statusCountsToWire(r.StatusCounts),
	}
}

func routeFromWire(w wireRouteRow) dbpkg.RouteBucket {
	return dbpkg.RouteBucket{
		UserID:        w.U,
		Project:       w.P,
		Route:         w.R,
		BucketStart:   time.Unix(w.B, 0).UTC(),
		TotalCount:    w.T,
		ErrorCount:    w.E,
		AvgDurationMs: w.D,
		StatusCounts:  statusCountsFromWire(w.S),
	}
}

func metricToWire(m dbpkg.MetricBucket) wireMetricRow {
	return wireMetricRow{
		U: m.UserID, P: m.Project, B: m.BucketStart.UTC().Unix(),
		T: m.TotalCount, E: m.ErrorCount,
		P50: m.DurationP50Ms, P95: m.DurationP95Ms, P99: m.DurationP99Ms,
	}
}

func metricFromWire(w wireMetricRow) dbpkg.MetricBucket {
	return dbpkg.MetricBucket{
		UserID: w.U, Project: w.P, BucketStart: time.Unix(w.B, 0).UTC(),
		TotalCount: w.T, ErrorCount: w.E,
		DurationP50Ms: w.P50, DurationP95Ms: w.P95, DurationP99Ms: w.P99,
	}
}

func dailyRouteToWire(r dbpkg.DailyRouteBucket) wireRouteRow {
	return wireRouteRow{
		U: r.UserID, P: r.Project, R: r.Route,
		B: r.BucketDate.UTC().Unix(),
		T: r.TotalCount, E: r.ErrorCount, D: r.AvgDurationMs,
		S: statusCountsToWire(r.StatusCounts),
	}
}

func dailyRouteFromWire(w wireRouteRow) dbpkg.DailyRouteBucket {
	return dbpkg.DailyRouteBucket{
		UserID: w.U, Project: w.P, Route: w.R,
		BucketDate: time.Unix(w.B, 0).UTC(),
		TotalCount: w.T, ErrorCount: w.E, AvgDurationMs: w.D,
		StatusCounts: statusCountsFromWire(w.S),
	}
}

func dailyMetricToWire(m dbpkg.DailyMetricBucket) wireMetricRow {
	return wireMetricRow{
		U: m.UserID, P: m.Project, B: m.BucketDate.UTC().Unix(),
		T: m.TotalCount, E: m.ErrorCount,
		P50: m.DurationP50Ms, P95: m.DurationP95Ms, P99: m.DurationP99Ms,
	}
}

func dailyMetricFromWire(w wireMetricRow) dbpkg.DailyMetricBucket {
	return dbpkg.DailyMetricBucket{
		UserID: w.U, Project: w.P, BucketDate: time.Unix(w.B, 0).UTC(),
		TotalCount: w.T, ErrorCount: w.E,
		DurationP50Ms: w.P50, DurationP95Ms: w.P95, DurationP99Ms: w.P99,
	}
}

// ---------------------------------------------------------------------------
// Codec
// ---------------------------------------------------------------------------

func encodeRows[T any](rows []T, toWire func(T) any) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("s3store: gzip writer: %w", err)
	}
	enc := json.NewEncoder(zw)
	for i := range rows {
		if err := enc.Encode(toWire(rows[i])); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("s3store: encode rollup row %d: %w", i, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("s3store: finish gzip: %w", err)
	}
	return buf.Bytes(), nil
}

func decodeRows[T any](data []byte, fromWire func(json.RawMessage) (T, error)) ([]T, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("s3store: gunzip: %w", err)
	}
	defer zr.Close()

	rows := make([]T, 0, 1024)
	dec := json.NewDecoder(zr)
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("s3store: decode rollup row %d: %w", len(rows), err)
		}
		row, err := fromWire(raw)
		if err != nil {
			return nil, fmt.Errorf("s3store: decode rollup row %d: %w", len(rows), err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func encodeRouteRows(rows []dbpkg.RouteBucket) ([]byte, error) {
	return encodeRows(sortRouteBuckets(rows), func(r dbpkg.RouteBucket) any { return routeToWire(r) })
}

func decodeRouteRows(data []byte) ([]dbpkg.RouteBucket, error) {
	return decodeRows(data, func(raw json.RawMessage) (dbpkg.RouteBucket, error) {
		var w wireRouteRow
		if err := json.Unmarshal(raw, &w); err != nil {
			return dbpkg.RouteBucket{}, err
		}
		return routeFromWire(w), nil
	})
}

func encodeMetricRows(rows []dbpkg.MetricBucket) ([]byte, error) {
	return encodeRows(sortMetricBuckets(rows), func(m dbpkg.MetricBucket) any { return metricToWire(m) })
}

func decodeMetricRows(data []byte) ([]dbpkg.MetricBucket, error) {
	return decodeRows(data, func(raw json.RawMessage) (dbpkg.MetricBucket, error) {
		var w wireMetricRow
		if err := json.Unmarshal(raw, &w); err != nil {
			return dbpkg.MetricBucket{}, err
		}
		return metricFromWire(w), nil
	})
}

func encodeDailyRouteRows(rows []dbpkg.DailyRouteBucket) ([]byte, error) {
	return encodeRows(sortDailyRouteBuckets(rows), func(r dbpkg.DailyRouteBucket) any { return dailyRouteToWire(r) })
}

func decodeDailyRouteRows(data []byte) ([]dbpkg.DailyRouteBucket, error) {
	return decodeRows(data, func(raw json.RawMessage) (dbpkg.DailyRouteBucket, error) {
		var w wireRouteRow
		if err := json.Unmarshal(raw, &w); err != nil {
			return dbpkg.DailyRouteBucket{}, err
		}
		return dailyRouteFromWire(w), nil
	})
}

func encodeDailyMetricRows(rows []dbpkg.DailyMetricBucket) ([]byte, error) {
	return encodeRows(sortDailyMetricBuckets(rows), func(m dbpkg.DailyMetricBucket) any { return dailyMetricToWire(m) })
}

func decodeDailyMetricRows(data []byte) ([]dbpkg.DailyMetricBucket, error) {
	return decodeRows(data, func(raw json.RawMessage) (dbpkg.DailyMetricBucket, error) {
		var w wireMetricRow
		if err := json.Unmarshal(raw, &w); err != nil {
			return dbpkg.DailyMetricBucket{}, err
		}
		return dailyMetricFromWire(w), nil
	})
}
