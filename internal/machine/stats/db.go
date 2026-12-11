package stats

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

// DBFileName is the metrics database in the machine's data directory. It's separate from the machine database so
// metric writes never wait on container records, and it can be deleted without losing anything else.
const DBFileName = "metrics.db"

// schemaVersion is stored in PRAGMA user_version. History is disposable, so a database with another version is
// emptied and recreated rather than migrated.
const schemaVersion = 1

// rollupWindow is how far back each rollup recomputes minutes, so a missed rollup is made up for.
const rollupWindow = 5 * time.Minute

// DB is the local metrics history: samples, per-minute averages and maxima, and the entities they're about.
type DB struct {
	db *sqlx.DB
}

// OpenDB opens or creates the metrics database.
func OpenDB(path string) (*DB, error) {
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, fmt.Errorf("create metrics database '%s': %w", path, err)
	} else {
		f.Close()
	}
	conn := path + "?_pragma=journal_mode=WAL&_pragma=synchronous=NORMAL&_pragma=busy_timeout=5000"
	db, err := sqlx.Connect("sqlite", conn)
	if err != nil {
		return nil, fmt.Errorf("open metrics database '%s': %w", path, err)
	}
	// One connection serialises the writes, and the reads are small.
	db.SetMaxOpenConns(1)

	var version int
	if err = db.Get(&version, "PRAGMA user_version"); err != nil {
		db.Close()
		return nil, fmt.Errorf("read metrics database version: %w", err)
	}
	if version != schemaVersion {
		if _, err = db.Exec(schema()); err != nil {
			db.Close()
			return nil, fmt.Errorf("create metrics database schema: %w", err)
		}
	}
	return &DB{db: db}, nil
}

func (d *DB) Close() error {
	return d.db.Close()
}

func schema() string {
	var samples, minutes strings.Builder
	for _, m := range Metrics {
		fmt.Fprintf(&samples, ",\n    %s REAL", m)
		fmt.Fprintf(&minutes, ",\n    %s_avg REAL", m)
		if !steady[m] {
			fmt.Fprintf(&minutes, ",\n    %s_max REAL", m)
		}
	}
	return fmt.Sprintf(`
DROP TABLE IF EXISTS entities;
DROP TABLE IF EXISTS samples;
DROP TABLE IF EXISTS minutes;
-- Rows refer to entities by number rather than by their IDs, which are up to 64 characters for containers.
CREATE TABLE entities (
    num          INTEGER NOT NULL PRIMARY KEY,
    id           TEXT    NOT NULL UNIQUE,
    kind         INTEGER NOT NULL,
    name         TEXT    NOT NULL DEFAULT '',
    service_id   TEXT    NOT NULL DEFAULT '',
    service_name TEXT    NOT NULL DEFAULT '',
    -- Unix time of the last sample, to drop entities whose history has aged out.
    last_seen    INTEGER NOT NULL
);
CREATE INDEX entities_service ON entities (service_id);
-- Samples are about 15 seconds apart. Times are Unix seconds.
CREATE TABLE samples (
    entity INTEGER NOT NULL,
    ts     INTEGER NOT NULL%s,
    PRIMARY KEY (entity, ts)
) WITHOUT ROWID;
CREATE INDEX samples_ts ON samples (ts);
-- Minutes are keyed by the start of the minute.
CREATE TABLE minutes (
    entity INTEGER NOT NULL,
    ts     INTEGER NOT NULL%s,
    PRIMARY KEY (entity, ts)
) WITHOUT ROWID;
CREATE INDEX minutes_ts ON minutes (ts);
PRAGMA user_version = %d;
`, samples.String(), minutes.String(), schemaVersion)
}

// Write stores a snapshot's samples.
func (d *DB) Write(ctx context.Context, snap Snapshot) error {
	ts := snap.Time.Unix()
	tx, err := d.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	entity, err := tx.PreparexContext(ctx, `
		INSERT INTO entities (id, kind, name, service_id, service_name, last_seen) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET kind = excluded.kind, name = excluded.name, service_id = excluded.service_id,
			service_name = excluded.service_name, last_seen = excluded.last_seen
		RETURNING num`)
	if err != nil {
		return err
	}
	defer entity.Close()
	sample, err := tx.PreparexContext(ctx, fmt.Sprintf(
		"INSERT OR REPLACE INTO samples (entity, ts, %s) VALUES (?, ?%s)",
		strings.Join(Metrics, ", "), strings.Repeat(", ?", len(Metrics))))
	if err != nil {
		return err
	}
	defer sample.Close()

	args := make([]any, 2+len(Metrics))
	for _, s := range snap.Samples {
		e := s.Entity
		var num int64
		if err = entity.GetContext(ctx, &num, e.ID, e.Kind, e.Name, e.ServiceID, e.ServiceName, ts); err != nil {
			return fmt.Errorf("write entity: %w", err)
		}
		args[0], args[1] = num, ts
		for i, m := range Metrics {
			if v, ok := s.Values[m]; ok && !math.IsNaN(v) && !math.IsInf(v, 0) {
				if !fractional[m] {
					v = math.Round(v)
				}
				args[2+i] = v
			} else {
				args[2+i] = nil
			}
		}
		if _, err = sample.ExecContext(ctx, args...); err != nil {
			return fmt.Errorf("write sample: %w", err)
		}
	}
	return tx.Commit()
}

// Rollup computes the per-minute averages and maxima of the minutes completed before now, recomputing the last few in
// case a rollup was missed.
func (d *DB) Rollup(ctx context.Context, now time.Time) error {
	end := now.Truncate(time.Minute)
	start := end.Add(-rollupWindow)
	cols := make([]string, 0, 2*len(Metrics))
	aggs := make([]string, 0, 2*len(Metrics))
	for _, m := range Metrics {
		cols = append(cols, m+"_avg")
		if fractional[m] {
			aggs = append(aggs, "avg("+m+")")
		} else {
			aggs = append(aggs, "round(avg("+m+"))")
		}
		if !steady[m] {
			cols = append(cols, m+"_max")
			aggs = append(aggs, "max("+m+")")
		}
	}
	_, err := d.db.ExecContext(ctx, fmt.Sprintf(`
		INSERT OR REPLACE INTO minutes (entity, ts, %s)
		SELECT entity, ts / 60 * 60, %s FROM samples WHERE ts >= ? AND ts < ? GROUP BY entity, ts / 60`,
		strings.Join(cols, ", "), strings.Join(aggs, ", ")), start.Unix(), end.Unix())
	return err
}

// Trim drops history older than the retention, and entities without any history left.
func (d *DB) Trim(ctx context.Context, r Retention, now time.Time) error {
	for _, q := range []struct {
		sql string
		age time.Duration
	}{
		{"DELETE FROM samples WHERE ts < ?", r.Samples},
		{"DELETE FROM minutes WHERE ts < ?", r.Minutes},
		{"DELETE FROM entities WHERE last_seen < ?", max(r.Samples, r.Minutes)},
	} {
		if _, err := d.db.ExecContext(ctx, q.sql, now.Add(-q.age).Unix()); err != nil {
			return err
		}
	}
	return nil
}

// Resolution is which table a query reads.
type Resolution int

const (
	ResolutionSamples Resolution = iota + 1
	ResolutionMinutes
)

// Query is a history request.
type Query struct {
	Start, End time.Time
	Resolution Resolution
	// EntityIDs and ServiceIDs select the entities. Both empty means all.
	EntityIDs  []string
	ServiceIDs []string
	// Metrics to return. Empty means all.
	Metrics []string
}

// Series is one entity's history as columns.
type Series struct {
	Entity  Entity
	Times   []int64
	Columns []Column
}

// Column is one metric's values, NaN where missing. Max is only set for minutes, and not for steady metrics such as
// totals, which don't change within a minute.
type Column struct {
	Metric string
	Values []float64
	Max    []float64
}

// Query reads history. Series come in entity ID order with times ascending.
func (d *DB) Query(ctx context.Context, q Query) ([]Series, error) {
	metrics := q.Metrics
	if len(metrics) == 0 {
		metrics = Metrics
	}
	for _, m := range metrics {
		if _, ok := metricIndex[m]; !ok {
			return nil, fmt.Errorf("unknown metric '%s'", m)
		}
	}

	// maxCol is the index in cols of each metric's maximum, -1 if there's none.
	table, cols, valCol, maxCol := "samples", make([]string, 0, 2*len(metrics)), make([]int, len(metrics)),
		make([]int, len(metrics))
	for i, m := range metrics {
		valCol[i], maxCol[i] = len(cols), -1
		if q.Resolution != ResolutionMinutes {
			cols = append(cols, "s."+m)
			continue
		}
		cols = append(cols, "s."+m+"_avg")
		if !steady[m] {
			maxCol[i] = len(cols)
			cols = append(cols, "s."+m+"_max")
		}
	}
	if q.Resolution == ResolutionMinutes {
		table = "minutes"
	}

	where, args := []string{"s.ts >= ?", "s.ts <= ?"}, []any{q.Start.Unix(), q.End.Unix()}
	var sel []string
	if len(q.EntityIDs) > 0 {
		sel = append(sel, "e.id IN (?"+strings.Repeat(", ?", len(q.EntityIDs)-1)+")")
		for _, id := range q.EntityIDs {
			args = append(args, id)
		}
	}
	if len(q.ServiceIDs) > 0 {
		sel = append(sel, "e.service_id IN (?"+strings.Repeat(", ?", len(q.ServiceIDs)-1)+")")
		for _, id := range q.ServiceIDs {
			args = append(args, id)
		}
	}
	if len(sel) > 0 {
		where = append(where, "("+strings.Join(sel, " OR ")+")")
	}

	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT e.id, e.kind, e.name, e.service_id, e.service_name, s.ts, %s
		FROM %s s JOIN entities e ON e.num = s.entity
		WHERE %s ORDER BY e.id, s.ts`, strings.Join(cols, ", "), table, strings.Join(where, " AND ")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Series
	vals := make([]sql.NullFloat64, len(cols))
	dest := make([]any, 6+len(cols))
	for i := range vals {
		dest[6+i] = &vals[i]
	}
	for rows.Next() {
		var e Entity
		var ts int64
		dest[0], dest[1], dest[2], dest[3], dest[4], dest[5] = &e.ID, &e.Kind, &e.Name, &e.ServiceID, &e.ServiceName, &ts
		if err = rows.Scan(dest...); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Entity.ID != e.ID {
			s := Series{Entity: e, Columns: make([]Column, len(metrics))}
			for i, m := range metrics {
				s.Columns[i].Metric = m
			}
			out = append(out, s)
		}
		s := &out[len(out)-1]
		s.Times = append(s.Times, ts)
		for i := range metrics {
			s.Columns[i].Values = append(s.Columns[i].Values, nanIfNull(vals[valCol[i]]))
			if maxCol[i] >= 0 {
				s.Columns[i].Max = append(s.Columns[i].Max, nanIfNull(vals[maxCol[i]]))
			}
		}
	}
	return out, rows.Err()
}

func nanIfNull(v sql.NullFloat64) float64 {
	if !v.Valid {
		return math.NaN()
	}
	return v.Float64
}
