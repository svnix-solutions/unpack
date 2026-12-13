package snapshot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

// RunsDBFileName is the scheduled runs' history in the machine's data directory.
const RunsDBFileName = "snapshots.db"

// runsSchemaVersion is stored in PRAGMA user_version. The history is a record, not state the machine needs, so a
// database with another version is emptied and recreated rather than migrated.
const runsSchemaVersion = 1

const (
	// maxRunLog is the most of a run's log that's kept: the end, where the result is.
	maxRunLog = 64 << 10
	// keepRuns is how many runs of each schedule are kept, and keepRunsFor how long.
	keepRuns    = 200
	keepRunsFor = 90 * 24 * time.Hour
)

// Run statuses, as stored.
const (
	runRunning     = "running"
	runSucceeded   = "succeeded"
	runFailed      = "failed"
	runSkipped     = "skipped"
	runInterrupted = "interrupted"
)

// Run is a scheduled snapshot that ran, or was skipped.
type Run struct {
	ID          int64      `db:"id"`
	ScheduleID  string     `db:"schedule_id"`
	Volume      string     `db:"volume"`
	Target      string     `db:"target"`
	Consistency string     `db:"consistency"`
	Due         time.Time  `db:"due"`
	Started     time.Time  `db:"started"`
	Finished    *time.Time `db:"finished"`
	Status      string     `db:"status"`
	Error       string     `db:"error"`
	CatchUp     bool       `db:"catch_up"`
	Key         string     `db:"key"`
	Size        int64      `db:"size"`
	VolumeBytes int64      `db:"volume_bytes"`
	Log         string     `db:"log"`
}

// RunsDB is the history of this machine's scheduled runs, and when each schedule last ran.
type RunsDB struct {
	db *sqlx.DB
}

// OpenRunsDB opens or creates the runs database, and marks runs that were going when unpackd stopped as interrupted.
func OpenRunsDB(path string) (*RunsDB, error) {
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, fmt.Errorf("create snapshot runs database '%s': %w", path, err)
	} else {
		f.Close()
	}
	conn := path + "?_pragma=journal_mode=WAL&_pragma=synchronous=NORMAL&_pragma=busy_timeout=5000"
	db, err := sqlx.Connect("sqlite", conn)
	if err != nil {
		return nil, fmt.Errorf("open snapshot runs database '%s': %w", path, err)
	}
	db.SetMaxOpenConns(1)

	var version int
	if err = db.Get(&version, "PRAGMA user_version"); err != nil {
		db.Close()
		return nil, fmt.Errorf("read snapshot runs database version: %w", err)
	}
	if version != runsSchemaVersion {
		if _, err = db.Exec(runsSchema); err != nil {
			db.Close()
			return nil, fmt.Errorf("create snapshot runs database schema: %w", err)
		}
	}
	r := &RunsDB{db: db}
	if _, err = db.Exec(`UPDATE runs SET status = ?, finished = ?, error = ? WHERE status = ?`,
		runInterrupted, time.Now().UTC(), "unpackd stopped during the run", runRunning); err != nil {
		db.Close()
		return nil, fmt.Errorf("mark interrupted snapshot runs: %w", err)
	}
	return r, nil
}

var runsSchema = fmt.Sprintf(`
DROP TABLE IF EXISTS runs;
DROP TABLE IF EXISTS schedule_state;
CREATE TABLE runs (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	schedule_id  TEXT NOT NULL,
	volume       TEXT NOT NULL,
	target       TEXT NOT NULL,
	consistency  TEXT NOT NULL,
	due          TIMESTAMP NOT NULL,
	started      TIMESTAMP NOT NULL,
	finished     TIMESTAMP,
	status       TEXT NOT NULL,
	error        TEXT NOT NULL DEFAULT '',
	catch_up     BOOLEAN NOT NULL DEFAULT FALSE,
	key          TEXT NOT NULL DEFAULT '',
	size         INTEGER NOT NULL DEFAULT 0,
	volume_bytes INTEGER NOT NULL DEFAULT 0,
	log          TEXT NOT NULL DEFAULT ''
);
CREATE INDEX runs_schedule ON runs (schedule_id, id);
CREATE INDEX runs_volume ON runs (volume, id);
-- When each schedule last ran or was skipped: times up to it are never due again.
CREATE TABLE schedule_state (
	schedule_id TEXT PRIMARY KEY,
	last_due    TIMESTAMP NOT NULL
);
PRAGMA user_version = %d;
`, runsSchemaVersion)

// Close closes the database.
func (r *RunsDB) Close() error {
	return r.db.Close()
}

// lastDue returns when a schedule last ran, or the zero time.
func (r *RunsDB) lastDue(ctx context.Context, scheduleID string) (time.Time, error) {
	var t time.Time
	err := r.db.GetContext(ctx, &t, `SELECT last_due FROM schedule_state WHERE schedule_id = ?`, scheduleID)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return t.UTC(), err
}

// start records a run and when its schedule ran, in one transaction, so a restart never runs the same time twice.
func (r *RunsDB) start(ctx context.Context, run Run, ranAt time.Time) (int64, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO schedule_state (schedule_id, last_due) VALUES (?, ?)
		ON CONFLICT (schedule_id) DO UPDATE SET last_due = excluded.last_due`, run.ScheduleID, ranAt.UTC()); err != nil {
		return 0, err
	}
	res, err := tx.NamedExecContext(ctx, `INSERT INTO runs
		(schedule_id, volume, target, consistency, due, started, finished, status, error, catch_up)
		VALUES (:schedule_id, :volume, :target, :consistency, :due, :started, :finished, :status, :error, :catch_up)`,
		run)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// finish records a run's result, and trims old runs of its schedule.
func (r *RunsDB) finish(ctx context.Context, run Run) error {
	if len(run.Log) > maxRunLog {
		run.Log = "…" + run.Log[len(run.Log)-maxRunLog:]
	}
	if _, err := r.db.NamedExecContext(ctx, `UPDATE runs SET finished = :finished, status = :status, error = :error,
		key = :key, size = :size, volume_bytes = :volume_bytes, log = :log WHERE id = :id`, run); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, `DELETE FROM runs WHERE status != ? AND (started < ? OR (schedule_id = ? AND id <=
		(SELECT id FROM runs WHERE schedule_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?)))`,
		runRunning, time.Now().UTC().Add(-keepRunsFor), run.ScheduleID, run.ScheduleID, keepRuns)
	return err
}

// forgetExcept removes the state of schedules that aren't in ids: deleted ones. Their runs stay until they age out.
func (r *RunsDB) forgetExcept(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		_, err := r.db.ExecContext(ctx, `DELETE FROM schedule_state`)
		return err
	}
	q, args, err := sqlx.In(`DELETE FROM schedule_state WHERE schedule_id NOT IN (?)`, ids)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, q, args...)
	return err
}

// list returns runs newest first.
func (r *RunsDB) list(ctx context.Context, volume, scheduleID string, limit int, logs bool) ([]Run, error) {
	cols := "id, schedule_id, volume, target, consistency, due, started, finished, status, error, catch_up, key, size, " +
		"volume_bytes"
	if logs {
		cols += ", log"
	}
	var where []string
	var args []any
	if volume != "" {
		where, args = append(where, "volume = ?"), append(args, volume)
	}
	if scheduleID != "" {
		where, args = append(where, "schedule_id = ?"), append(args, scheduleID)
	}
	q := "SELECT " + cols + " FROM runs"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	var runs []Run
	if err := r.db.SelectContext(ctx, &runs, q, append(args, limit)...); err != nil {
		return nil, err
	}
	for i := range runs {
		runs[i].Due, runs[i].Started = runs[i].Due.UTC(), runs[i].Started.UTC()
	}
	return runs, nil
}
