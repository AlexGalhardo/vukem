package database

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/internal/testutil"
)

func seedSQLiteFile(t *testing.T, path, label string) string {
	t.Helper()

	rawURL := "file:" + path

	db, err := Open(t.Context(), rawURL)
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

func openPrimaryAndReplicas(t *testing.T, replicaLabels ...string) (*DB, *bytes.Buffer) {
	t.Helper()

	dir := testutil.TempDir(t)
	primaryURL := seedSQLiteFile(t, filepath.Join(dir, "primary.db"), "primary")

	replicaURLs := make([]string, len(replicaLabels))
	for i, lbl := range replicaLabels {
		replicaURLs[i] = seedSQLiteFile(t, filepath.Join(dir, "replica_"+lbl+".db"), lbl)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	db, err := Open(
		t.Context(),
		primaryURL,
		WithConfig(Config{Log: logger}),
		WithReadReplicas(replicaURLs...),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	return db, &logBuf
}

func queryFirstName(ctx context.Context, t *testing.T, db *DB) string {
	t.Helper()

	var name string
	if err := db.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&name); err != nil {
		t.Fatal(err)
	}

	return name
}

func queryAllNames(ctx context.Context, t *testing.T, db *DB, q string) []string {
	t.Helper()

	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		t.Fatal(err)
	}

	return scanNames(t, rows)
}

func scanNames(t *testing.T, rows *sql.Rows) []string {
	t.Helper()

	defer rows.Close()

	var out []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}

		out = append(out, name)
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	return out
}

func queryError(ctx context.Context, db *DB, q string) error {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()

	return rows.Err()
}

func TestReadReplicasRouting(t *testing.T) {
	t.Parallel()

	db, _ := openPrimaryAndReplicas(t, "replica")
	ctx := t.Context()

	// Plain SELECT routes to replica.
	if got := queryFirstName(ctx, t, db); got != "replica" {
		t.Errorf("QueryRowContext(SELECT) = %q, want %q", got, "replica")
	}

	if got := queryAllNames(ctx, t, db, "  -- lead\n/* c */ SELECT name FROM items WHERE id = 1;"); len(got) != 1 ||
		got[0] != "replica" {
		t.Errorf("QueryContext(commented SELECT) = %v, want [replica]", got)
	}

	// WithPrimary forces primary.
	if got := queryFirstName(WithPrimary(ctx), t, db); got != "primary" {
		t.Errorf("QueryRowContext(WithPrimary) = %q, want %q", got, "primary")
	}

	// QueryWriteContext and QueryRowWriteContext go to primary.
	var writeName string
	if err := db.QueryRowWriteContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&writeName); err != nil {
		t.Fatal(err)
	}

	if writeName != "primary" {
		t.Errorf("QueryRowWriteContext = %q, want %q", writeName, "primary")
	}

	rows, err := db.QueryWriteContext(ctx, `SELECT name FROM items WHERE id = 1`)
	if err != nil {
		t.Fatal(err)
	}

	if got := scanNames(t, rows); !slices.Equal(got, []string{"primary"}) {
		t.Errorf("QueryWriteContext = %v, want [primary]", got)
	}

	// Transactions (both read-write and read-only) run on primary.
	if err := db.Tx(ctx, func(tx *Tx) error {
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&name); err != nil {
			return err
		}

		if name != "primary" {
			t.Errorf("Tx QueryRowContext = %q, want %q", name, "primary")
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.TxWith(ctx, TxOptions{ReadOnly: true}, func(tx *Tx) error {
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&name); err != nil {
			return err
		}

		if name != "primary" {
			t.Errorf("ReadOnly Tx QueryRowContext = %q, want %q", name, "primary")
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// ExecContext writes to primary, leaving replica untouched.
	if _, err := db.ExecContext(ctx, `INSERT INTO items (name) VALUES ('added')`); err != nil {
		t.Fatal(err)
	}

	var addedID int64
	if err := db.QueryRowContext(
		ctx, `INSERT INTO items (name) VALUES ('ret') RETURNING id`,
	).Scan(&addedID); err != nil {
		t.Fatal(err)
	}

	if addedID <= 1 {
		t.Errorf("INSERT RETURNING id = %d, want > 1", addedID)
	}

	// Primary now has 3 rows, replica still has 1.
	if got := queryAllNames(WithPrimary(ctx), t, db, `SELECT name FROM items ORDER BY id`); len(got) != 3 {
		t.Errorf("primary row count = %d, want 3", len(got))
	}

	if got := queryAllNames(ctx, t, db, `SELECT name FROM items ORDER BY id`); len(got) != 1 || got[0] != "replica" {
		t.Errorf("replica rows = %v, want [replica]", got)
	}
}

func TestSecurity_ReplicaNeverRoutesUnsafeStatements(t *testing.T) {
	t.Parallel()

	unsafe := []struct {
		name   string
		sql    string
		family string
	}{
		{"multi_statement_delete", "SELECT name FROM items; DELETE FROM items", "sqlite"},
		{"multi_statement_select", "SELECT 1; SELECT 2", "postgres"},
		{"for_update", "SELECT name FROM items FOR UPDATE", "postgres"},
		{"for_update_comment", "SELECT name FROM items FOR /* lock */ UPDATE", "postgres"},
		{"for_share", "SELECT name FROM items FOR SHARE", "postgres"},
		{"for_no_key_update", "SELECT name FROM items FOR NO KEY UPDATE", "postgres"},
		{"for_key_share", "SELECT name FROM items FOR KEY SHARE", "postgres"},
		{"lock_in_share_mode", "SELECT name FROM items LOCK IN SHARE MODE", "mysql"},
		{"returning_insert", "INSERT INTO items (name) VALUES ('a') RETURNING id", "postgres"},
		{"returning_update", "UPDATE items SET name = 'b' RETURNING id", "postgres"},
		{"returning_in_select", "SELECT * FROM (DELETE FROM items RETURNING id)", "postgres"},
		{"nextval_call", "SELECT nextval('items_id_seq')", "postgres"},
		{"nextval_quoted_call", `SELECT "nextval"('items_id_seq')`, "postgres"},
		{"setval_call", "SELECT setval('items_id_seq', 10)", "postgres"},
		{"pg_advisory_lock", "SELECT pg_advisory_lock(1)", "postgres"},
		{"pg_try_advisory_xact_lock", "SELECT pg_try_advisory_xact_lock(1)", "postgres"},
		{"mysql_get_lock", "SELECT GET_LOCK('k', 5)", "mysql"},
		{"quoted_lock_call", `SELECT "pg_advisory_lock"(1)`, "postgres"},
		{"pg_notify", "SELECT pg_notify('ch', 'msg')", "postgres"},
		{"select_into", "SELECT name INTO backup FROM items", "postgres"},
		{"select_into_outfile", "SELECT name FROM items INTO OUTFILE '/tmp/x'", "mysql"},
		{"cte_write", "WITH d AS (DELETE FROM items RETURNING id) SELECT id FROM d", "postgres"},
		{"cte_read", "WITH c AS (SELECT 1) SELECT * FROM c", "postgres"},
		{"leading_paren", "(SELECT name FROM items)", "sqlite"},
		{"pragma", "PRAGMA table_info(items)", "sqlite"},
		{"show", "SHOW TABLES", "mysql"},
		{"unterminated_string", "SELECT 'unterminated", "sqlite"},
		{"unterminated_comment", "SELECT /* unterminated", "sqlite"},
		{"mysql_exec_comment", "SELECT /*!50000 1 */", "mysql"},
		{"unterminated_dollar", "SELECT $tag$unterminated", "postgres"},
		{"empty", "   ", "sqlite"},
	}

	for _, tc := range unsafe {
		t.Run("unsafe/"+tc.name, func(t *testing.T) {
			t.Parallel()

			if isReplicaSafe(tc.sql, tc.family) {
				t.Errorf("isReplicaSafe(%q, %q) = true, want false", tc.sql, tc.family)
			}
		})
	}

	safe := []struct {
		name   string
		sql    string
		family string
	}{
		{"plain", "SELECT name FROM items WHERE id = 1", "sqlite"},
		{"leading_comments_and_trailing_semi", "  -- c\n/* b */ SELECT name FROM items; -- end", "postgres"},
		{"keywords_in_string_literals", "SELECT 'a;b', 'FOR UPDATE', 'INTO', 'RETURNING' FROM items", "postgres"},
		{"quoted_ident_keywords", `SELECT "into", "returning", "nextval" FROM items`, "postgres"},
		{"column_ending_in_lock", "SELECT row_lock FROM items", "postgres"},
		{"mysql_escaped_quote", `SELECT 'it\'s; ok' FROM items`, "mysql"},
		{"postgres_dollar_string", "SELECT $q$FOR UPDATE; INTO$q$ FROM items", "postgres"},
	}

	for _, tc := range safe {
		t.Run("safe/"+tc.name, func(t *testing.T) {
			t.Parallel()

			if !isReplicaSafe(tc.sql, tc.family) {
				t.Errorf("isReplicaSafe(%q, %q) = false, want true", tc.sql, tc.family)
			}
		})
	}

	// Prove end-to-end on live SQLite pools that a multi-statement query never hits the replica.
	db, _ := openPrimaryAndReplicas(t, "replica")
	if got := queryAllNames(t.Context(), t, db, `SELECT 1; SELECT name FROM items WHERE id = 1`); len(got) != 1 ||
		got[0] != "primary" {
		t.Errorf("multi-statement query returned %v, want [primary]", got)
	}
}

func TestReadReplicasStickyReads(t *testing.T) {
	t.Parallel()

	db, _ := openPrimaryAndReplicas(t, "replica")

	t.Run("exec_pins_context", func(t *testing.T) {
		t.Parallel()

		ctx := WithStickyReads(t.Context())
		if got := queryFirstName(ctx, t, db); got != "replica" {
			t.Errorf("before write = %q, want %q", got, "replica")
		}

		if _, err := db.ExecContext(ctx, `UPDATE items SET name = 'primary' WHERE id = 1`); err != nil {
			t.Fatal(err)
		}

		if got := queryFirstName(ctx, t, db); got != "primary" {
			t.Errorf("after ExecContext = %q, want %q", got, "primary")
		}

		// A fresh sticky scope starts on the replica again.
		if got := queryFirstName(WithStickyReads(t.Context()), t, db); got != "replica" {
			t.Errorf("fresh sticky context = %q, want %q", got, "replica")
		}
	})

	t.Run("query_write_select_does_not_pin", func(t *testing.T) {
		t.Parallel()

		ctx := WithStickyReads(t.Context())

		var name string
		if err := db.QueryRowWriteContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&name); err != nil {
			t.Fatal(err)
		}

		if name != "primary" {
			t.Errorf("QueryRowWriteContext = %q, want %q", name, "primary")
		}

		if got := queryFirstName(ctx, t, db); got != "replica" {
			t.Errorf("after QueryRowWriteContext(SELECT) = %q, want %q", got, "replica")
		}
	})

	t.Run("query_write_returning_pins", func(t *testing.T) {
		t.Parallel()

		ctx := WithStickyReads(t.Context())

		var id int64
		if err := db.QueryRowWriteContext(ctx,
			`INSERT INTO items (name) VALUES ('sticky') RETURNING id`).Scan(&id); err != nil {
			t.Fatal(err)
		}

		if got := queryFirstName(ctx, t, db); got != "primary" {
			t.Errorf("after QueryRowWriteContext(INSERT RETURNING) = %q, want %q", got, "primary")
		}
	})

	t.Run("tx_readonly_does_not_pin_rw_tx_pins", func(t *testing.T) {
		t.Parallel()

		ctx := WithStickyReads(t.Context())

		if err := db.TxWith(ctx, TxOptions{ReadOnly: true}, func(tx *Tx) error {
			var n int
			return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}

		if got := queryFirstName(ctx, t, db); got != "replica" {
			t.Errorf("after ReadOnly Tx = %q, want %q", got, "replica")
		}

		if err := db.Tx(ctx, func(tx *Tx) error {
			var n int
			return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}

		if got := queryFirstName(ctx, t, db); got != "primary" {
			t.Errorf("after read-write Tx = %q, want %q", got, "primary")
		}
	})
}

type sliceObserver struct {
	mu      sync.Mutex
	queries []string
}

func (o *sliceObserver) ObserveQuery(_ context.Context, q Query) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.queries = append(o.queries, q.SQL)
}

func (o *sliceObserver) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()

	return len(o.queries)
}

func TestReadReplicasPrimaryView(t *testing.T) {
	t.Parallel()

	db, _ := openPrimaryAndReplicas(t, "replica")

	before := &sliceObserver{}
	db.AddQueryObserver(before)

	primary := db.Primary()

	// Observers added AFTER Primary() must still see statements run through primary.
	after := &sliceObserver{}
	db.AddQueryObserver(after)

	ctx := WithStickyReads(t.Context())

	// Reads on Primary() go to primary.
	if got := queryFirstName(ctx, t, primary); got != "primary" {
		t.Errorf("Primary().QueryRowContext = %q, want %q", got, "primary")
	}

	// Writes on Primary() must NOT pin the sticky context of the original DB.
	if _, err := primary.ExecContext(ctx, `UPDATE items SET name = 'primary' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	if got := queryFirstName(ctx, t, db); got != "replica" {
		t.Errorf("after Primary().ExecContext, db read = %q, want %q", got, "replica")
	}

	if before.count() != 3 || after.count() != 3 {
		t.Errorf("observer counts = (%d, %d), want (3, 3)", before.count(), after.count())
	}

	// Closing Primary() is a no-op; the original DB keeps working.
	if err := primary.Close(); err != nil {
		t.Errorf("Primary().Close() = %v, want nil", err)
	}

	if got := queryFirstName(WithPrimary(t.Context()), t, db); got != "primary" {
		t.Errorf("after Primary().Close(), db read = %q, want %q", got, "primary")
	}
}

func TestReadReplicasFailoverAndCooldown(t *testing.T) {
	t.Parallel()

	t.Run("single_replica_cooldown_and_fallback", func(t *testing.T) {
		t.Parallel()

		db, logBuf := openPrimaryAndReplicas(t, "replica")

		now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		db.now = func() time.Time { return now }

		ctx := t.Context()

		// Healthy SQL error does NOT mark replica unhealthy or fall back.
		if err := queryError(ctx, db, `SELECT * FROM no_such_table`); err == nil {
			t.Fatal("QueryContext(no_such_table) = nil, want error")
		}

		if !db.replicas[0].healthy(now) {
			t.Error("replica marked unhealthy on a SQL error while ping succeeded")
		}

		// Close the replica pool to simulate an outage.
		if err := db.replicas[0].pool.Close(); err != nil {
			t.Fatal(err)
		}

		// First read fails on replica, fails ping -> marks unhealthy for 10s, falls back to primary.
		if got := queryFirstName(ctx, t, db); got != "primary" {
			t.Errorf("fallback QueryRowContext = %q, want %q", got, "primary")
		}

		if db.replicas[0].healthy(now) {
			t.Error("replica still marked healthy after failed query and ping")
		}

		if !strings.Contains(logBuf.String(), "no healthy read replicas, falling back to primary") {
			t.Errorf("warning log missing fallback message: %q", logBuf.String())
		}

		// During cooldown, QueryContext also falls back directly to primary.
		now = now.Add(5 * time.Second)

		if got := queryAllNames(ctx, t, db, `SELECT name FROM items WHERE id = 1`); len(got) != 1 ||
			got[0] != "primary" {
			t.Errorf("during cooldown QueryContext = %v, want [primary]", got)
		}

		// After 10s cooldown expires, replica is considered eligible again.
		now = now.Add(6 * time.Second)
		if !db.replicas[0].healthy(now) {
			t.Error("replica still unhealthy after 10s cooldown expired")
		}
	})

	t.Run("round_robin_and_partial_outage", func(t *testing.T) {
		t.Parallel()

		db, _ := openPrimaryAndReplicas(t, "r1", "r2")
		ctx := t.Context()

		seen := map[string]int{}
		for range 4 {
			seen[queryFirstName(ctx, t, db)]++
		}

		if seen["r1"] != 2 || seen["r2"] != 2 {
			t.Errorf("round-robin counts = %v, want r1=2, r2=2", seen)
		}

		// Close r1; traffic shifts to r2 without falling back to primary.
		if err := db.replicas[0].pool.Close(); err != nil {
			t.Fatal(err)
		}

		for range 4 {
			if got := queryFirstName(ctx, t, db); got != "r2" {
				t.Errorf("with r1 down, read = %q, want %q", got, "r2")
			}
		}
	})
}

func TestReadReplicasValidation(t *testing.T) {
	t.Parallel()

	dir := testutil.TempDir(t)
	primaryURL := seedSQLiteFile(t, filepath.Join(dir, "primary.db"), "primary")

	// Dialect mismatch is refused.
	if _, err := Open(t.Context(), primaryURL, WithReadReplicas("postgres://localhost/app")); err == nil {
		t.Error("Open with mismatched dialect replica = nil, want error")
	}

	// Empty replica URL is refused.
	if _, err := Open(t.Context(), primaryURL, WithReadReplicas("   ")); err == nil {
		t.Error("Open with empty replica url = nil, want error")
	}

	// Driver with custom Open/Close hooks is refused.
	customDriver := Driver{
		Dialect: SQLite,
		Schemes: []string{"custom"},
		Open: func(_ context.Context, _ string) (*sql.DB, error) {
			return sql.Open("sqlite", ":memory:")
		},
		Close: func(context.Context) error { return nil },
	}
	if _, err := Open(
		t.Context(),
		"custom://primary",
		WithDriver(customDriver),
		WithReadReplicas("custom://replica"),
	); err == nil {
		t.Error("Open with custom Open/Close driver and replicas = nil, want error")
	}
}
