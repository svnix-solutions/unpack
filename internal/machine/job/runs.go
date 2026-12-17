package job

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

// RunsDBFileName is the jobs' run history in the machine's data directory.
const RunsDBFileName = "jobs.db"

// runsSchemaVersion is stored in PRAGMA user_version. The history is a record, not state the machine needs, so a
// database with another version is emptied and recreated rather than migrated.
const runsSchemaVersion = 1

const (
	// maxRunLog is the most of a run's output that's kept: the end, where the result usually is.
	maxRunLog = 64 << 10
	// keepRuns is how many runs of each job are kept, and keepRunsFor how long.
	keepRuns    = 200
	keepRunsFor = 90 * 24 * time.Hour
)

// Run statuses, as stored.
const (
	runRunning     = "running"
	runSucceeded   = "succeeded"
	runFailed      = "failed"
	runSkipped     = "skipped"
	runTimedOut    = "timed_out"
	runInterrupted = "interrupted"
	runStopped     = "stopped"
)

// Run is one run of a job, or a skipped one.
type Run struct {
	ID       int64      `db:"id"`
	JobID    string     `db:"job_id"`
	JobName  string     `db:"job_name"`
	Due      time.Time  `db:"due"`
	Started  time.Time  `db:"started"`
	Finished *time.Time `db:"finished"`
	Status   string     `db:"status"`
	ExitCode int        `db:"exit_code"`
	Error    string     `db:"error"`
	CatchUp  bool       `db:"catch_up"`
	Manual   bool       `db:"manual"`
	Image    string     `db:"image"`
	Log      string     `db:"log"`
}

// RunsDB is the history of this machine's job runs, and when each job last became due.
type RunsDB struct {
	db *sqlx.DB
}

// OpenRunsDB opens or creates the runs database, and marks runs that were going when unpackd stopped as interrupted.
func OpenRunsDB(path string) (*RunsDB, error) {
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, fmt.Errorf("create job runs database '%s': %w", path, err)
	} else {
		f.Close()
	}
	conn := path + "?_pragma=journal_mode=WAL&_pragma=synchronous=NORMAL&_pragma=busy_timeout=5000"
	db, err := sqlx.Connect("sqlite", conn)
	if err != nil {
		return nil, fmt.Errorf("open job runs database '%s': %w", path, err)
	}
	db.SetMaxOpenConns(1)

	var version int
	if err = db.Get(&version, "PRAGMA user_version"); err != nil {
		db.Close()
		return nil, fmt.Errorf("read job runs database version: %w", err)
	}
	if version != runsSchemaVersion {
		if _, err = db.Exec(runsSchema); err != nil {
			db.Close()
			return nil, fmt.Errorf("create job runs database schema: %w", err)
		}
	}
	if _, err = db.Exec(`UPDATE runs SET status = ?, finished = ?, error = ? WHERE status = ?`,
		runInterrupted, time.Now().UTC(), "unpackd stopped during the run", runRunning); err != nil {
		db.Close()
		return nil, fmt.Errorf("mark interrupted job runs: %w", err)
	}
	return &RunsDB{db: db}, nil
}

var runsSchema = fmt.Sprintf(`
DROP TABLE IF EXISTS runs;
DROP TABLE IF EXISTS job_state;
CREATE TABLE runs (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id    TEXT NOT NULL,
	job_name  TEXT NOT NULL,
	due       TIMESTAMP NOT NULL,
	started   TIMESTAMP NOT NULL,
	finished  TIMESTAMP,
	status    TEXT NOT NULL,
	exit_code INTEGER NOT NULL DEFAULT -1,
	error     TEXT NOT NULL DEFAULT '',
	catch_up  BOOLEAN NOT NULL DEFAULT FALSE,
	manual    BOOLEAN NOT NULL DEFAULT FALSE,
	image     TEXT NOT NULL DEFAULT '',
	log       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX runs_job ON runs (job_id, id);
CREATE INDEX runs_job_name ON runs (job_name, id);
-- When each job last became due, whether it ran or was skipped: times up to it are never due again.
CREATE TABLE job_state (
	job_id   TEXT PRIMARY KEY,
	last_due TIMESTAMP NOT NULL
);
PRAGMA user_version = %d;
`, runsSchemaVersion)

// Close closes the database.
func (r *RunsDB) Close() error {
	return r.db.Close()
}

// lastDue returns when a job last became due, or the zero time.
func (r *RunsDB) lastDue(ctx context.Context, jobID string) (time.Time, error) {
	var t time.Time
	err := r.db.GetContext(ctx, &t, `SELECT last_due FROM job_state WHERE job_id = ?`, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return t.UTC(), err
}

// setLastDue records that a job's times up to at are done with, without a run: a missed run it doesn't catch up.
func (r *RunsDB) setLastDue(ctx context.Context, jobID string, at time.Time) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO job_state (job_id, last_due) VALUES (?, ?)
		ON CONFLICT (job_id) DO UPDATE SET last_due = excluded.last_due`, jobID, at.UTC())
	return err
}

// start records a run. A scheduled run also records that its job ran at ranAt, in the same transaction, so a restart
// never runs the same time twice. A manual run leaves the schedule alone.
func (r *RunsDB) start(ctx context.Context, run Run, ranAt time.Time) (int64, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if !run.Manual {
		if _, err = tx.ExecContext(ctx, `INSERT INTO job_state (job_id, last_due) VALUES (?, ?)
			ON CONFLICT (job_id) DO UPDATE SET last_due = excluded.last_due`, run.JobID, ranAt.UTC()); err != nil {
			return 0, err
		}
	}
	res, err := tx.NamedExecContext(ctx, `INSERT INTO runs
		(job_id, job_name, due, started, finished, status, exit_code, error, catch_up, manual, image)
		VALUES (:job_id, :job_name, :due, :started, :finished, :status, :exit_code, :error, :catch_up, :manual, :image)`,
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

// finish records a run's result, and trims old runs of its job.
func (r *RunsDB) finish(ctx context.Context, run Run) error {
	if len(run.Log) > maxRunLog {
		run.Log = "…" + run.Log[len(run.Log)-maxRunLog:]
	}
	if _, err := r.db.NamedExecContext(ctx, `UPDATE runs SET finished = :finished, status = :status,
		exit_code = :exit_code, error = :error, log = :log WHERE id = :id`, run); err != nil {
		return err
	}
	_, err := r.db.ExecContext(ctx, `DELETE FROM runs WHERE status != ? AND (started < ? OR (job_id = ? AND id <=
		(SELECT id FROM runs WHERE job_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?)))`,
		runRunning, time.Now().UTC().Add(-keepRunsFor), run.JobID, run.JobID, keepRuns)
	return err
}

// forgetExcept removes the state and finished runs of jobs that aren't in ids: removed ones. A run still going is
// removed once it has finished, at a later call.
func (r *RunsDB) forgetExcept(ctx context.Context, ids []string) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(ids) == 0 {
		if _, err = tx.ExecContext(ctx, `DELETE FROM job_state`); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM runs WHERE status != ?`, runRunning); err != nil {
			return err
		}
		return tx.Commit()
	}
	q, args, err := sqlx.In(`DELETE FROM job_state WHERE job_id NOT IN (?)`, ids)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, q, args...); err != nil {
		return err
	}
	q, args, err = sqlx.In(`DELETE FROM runs WHERE status != ? AND job_id NOT IN (?)`, runRunning, ids)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, q, args...); err != nil {
		return err
	}
	return tx.Commit()
}

// list returns runs newest first: a job's (by ID, or else by name), one run, or all.
func (r *RunsDB) list(ctx context.Context, jobID, jobName string, runID int64, limit int, logs bool) ([]Run, error) {
	cols := "id, job_id, job_name, due, started, finished, status, exit_code, error, catch_up, manual, image"
	if logs {
		cols += ", log"
	}
	var where []string
	var args []any
	switch {
	case jobID != "":
		where, args = append(where, "job_id = ?"), append(args, jobID)
	case jobName != "":
		where, args = append(where, "job_name = ?"), append(args, jobName)
	}
	if runID != 0 {
		where, args = append(where, "id = ?"), append(args, runID)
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
		if runs[i].Finished != nil {
			f := runs[i].Finished.UTC()
			runs[i].Finished = &f
		}
	}
	return runs, nil
}
