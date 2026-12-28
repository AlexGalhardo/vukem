package queue_test

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/internal/testutil"
	"github.com/AlexGalhardo/vukem/queue"
)

func seedQueueReplicaFile(t *testing.T, path, label string) string {
	t.Helper()

	rawURL := "file:" + path

	db, err := database.Open(t.Context(), rawURL)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO items (name) VALUES (?)`, label); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	return rawURL
}

type writeReadJob struct{}

func (writeReadJob) Kind() string { return "test.write_read" }

type readOnlyJob struct{}

func (readOnlyJob) Kind() string { return "test.read_only" }

func TestWorkerStickyReadsIsolatedPerJob(t *testing.T) {
	t.Parallel()

	dir := testutil.TempDir(t)
	primaryURL := seedQueueReplicaFile(t, filepath.Join(dir, "primary.db"), "primary")
	replicaURL := seedQueueReplicaFile(t, filepath.Join(dir, "replica.db"), "replica")

	db, err := database.Open(t.Context(), primaryURL, database.WithReadReplicas(replicaURL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	drv, err := queue.NewDatabase(db, queue.DatabaseOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if err := drv.CreateTables(t.Context()); err != nil {
		t.Fatal(err)
	}

	var job1Before, job1After, job2Read string

	q := queue.New(drv, slog.New(slog.DiscardHandler))
	if err := q.Register(
		queue.Handle(func(ctx context.Context, _ writeReadJob) error {
			if err := db.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&job1Before); err != nil {
				return err
			}

			if _, err := db.ExecContext(ctx, `UPDATE items SET name = 'primary' WHERE id = 1`); err != nil {
				return err
			}

			return db.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&job1After)
		}),
		queue.Handle(func(ctx context.Context, _ readOnlyJob) error {
			return db.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&job2Read)
		}),
	); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	if err := q.Dispatch(ctx, writeReadJob{}); err != nil {
		t.Fatal(err)
	}

	if err := q.Dispatch(ctx, readOnlyJob{}); err != nil {
		t.Fatal(err)
	}

	if err := q.Work(ctx, queue.WorkOptions{StopWhenEmpty: true}); err != nil {
		t.Fatal(err)
	}

	if job1Before != "replica" {
		t.Errorf("job1 read before write = %q, want %q", job1Before, "replica")
	}

	if job1After != "primary" {
		t.Errorf("job1 read after write = %q, want %q", job1After, "primary")
	}

	if job2Read != "replica" {
		t.Errorf("job2 read = %q, want %q (sticky mark leaked across jobs)", job2Read, "replica")
	}
}
