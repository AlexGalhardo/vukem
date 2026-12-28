// Package dbtest is the database conformance suite: the same schema, ORM,
// transaction and migration checks run against every dialect (SQLite in
// core, Postgres and others in their driver modules).
//
//	func TestConformance(t *testing.T) {
//		db := open(t) // *database.DB for the dialect under test
//		dbtest.Run(t, db)
//	}
//
// Run creates and drops its own tables (prefixed "dbt_"), so point it at a
// throwaway database.
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/database.md.
package dbtest

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/errs"
	"github.com/AlexGalhardo/vukem/orm"
	"github.com/AlexGalhardo/vukem/schema"
)

// meta is a JSON column payload.
type meta struct {
	Tags []string `json:"tags"`
}

// author is the main conformance model.
type author struct {
	orm.Model
	orm.SoftDeletes

	Name   string
	Email  *string
	Active bool
	Score  float64
	Meta   orm.JSON[meta]

	Books     orm.HasMany[book] `json:"books,omitzero"`
	FirstBook orm.HasOne[book]  `json:"first_book,omitzero" orm:"fk:author_id"`
}

// Table implements orm.Tabler.
func (author) Table() string { return "dbt_authors" }

// book belongs to an author (foreign key with cascade).
type book struct {
	orm.Model

	AuthorID  int64
	Title     string
	Pages     int
	Published *time.Time

	Author orm.BelongsTo[author] `json:"author,omitzero"`
	Tags   orm.ManyToMany[tag]   `json:"tags,omitzero"   orm:"pivot:dbt_book_tag"`
}

// Table implements orm.Tabler.
func (book) Table() string { return "dbt_books" }

var migrations = []schema.Migration{
	{
		ID: "dbt_1_authors",
		Up: func(s *schema.Schema) error {
			return s.Create("dbt_authors", func(t *schema.Table) {
				t.ID()
				t.String("name").Unique()
				t.String("email").Nullable()
				t.Boolean("active").Default(false)
				t.Float("score").Default(0)
				t.JSON("meta").Nullable()
				t.Timestamps()
				t.SoftDeletes()
			})
		},
		Down: func(s *schema.Schema) error { return s.DropIfExists("dbt_authors") },
	},
	{
		ID: "dbt_2_books",
		Up: func(s *schema.Schema) error {
			return s.Create("dbt_books", func(t *schema.Table) {
				t.ID()
				t.ForeignID("author_id").Constrained("dbt_authors").CascadeOnDelete()
				t.String("title")
				t.Integer("pages").Default(0)
				t.Timestamp("published").Nullable()
				t.Timestamps()
				t.Index("title")
			})
		},
		Down: func(s *schema.Schema) error { return s.DropIfExists("dbt_books") },
	},
	tagsMigration,
}

// SubtestTimeout bounds each top-level subtest of Run: its context is
// cancelled after it, so a statement stuck on a lock or a slow server
// fails the subtest with context.DeadlineExceeded.
const SubtestTimeout = 2 * time.Minute

// Run executes the conformance suite against db. Subtests run in order and
// share tables, so they are not parallel.
func Run(t *testing.T, db *database.DB) {
	t.Helper()

	ctx := t.Context()
	clean(ctx, t, db)
	t.Cleanup(func() { clean(context.Background(), t, db) })

	run := func(name string, fn func(context.Context, *testing.T, *database.DB)) {
		t.Run(name, func(t *testing.T) {
			// A lock wait or a slow server fails this subtest instead of
			// hanging the run until go test's global timeout.
			ctx, cancel := context.WithTimeout(ctx, SubtestTimeout)
			defer cancel()

			fn(ctx, t, db)
		})
	}

	run("Migrations", testMigrations)
	run("ORM", testORM)
	run("Transactions", testTransactions)
	run("Relations", testRelations)
	run("QueryFeatures", testQueryFeatures)
	run("Upsert", testUpsert)
	run("SchemaAlter", testAlter)
	run("Inspect", testInspect)
	run("InspectViews", testInspectViews)
	run("Queue", testQueue)
	run("BulkLocksChecks", testBulkLocksChecks)
	run("PartialIndexRebind", testPartialIndexRebind)
	run("AggregateTimes", testAggregateTimes)
	run("RawRebindChunk", testRawRebindChunk)
	run("Conflict", testConflict)
	run("JSON", testJSON)
	run("LimitPer", testLimitPer)
	run("Through", testThrough)
	run("Morph", testMorph)
}

func clean(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	s := schema.New(ctx, db)
	if _, err := db.ExecContext(ctx, "DROP VIEW IF EXISTS dbt_view_names"); err != nil {
		t.Fatalf("drop view dbt_view_names: %v", err)
	}

	for _, table := range []string{"dbt_book_tag", "dbt_tags", "dbt_books", "dbt_authors", "dbt_tmp", "dbt_renamed", "dbt_jobs", "dbt_failed_jobs", "dbt_old_jobs", "dbt_old_failed_jobs", "dbt_numbers", "dbt_desc", "dbt_events", "dbt_chunks", "dbt_conflict", "dbt_upserts", "dbt_trash_upserts", "dbt_versioned", "dbt_inspect_members", "dbt_inspect", "dbt_inspect_owners", "dbt_view_base", "dbt_qbook_tag", "dbt_qreviews", "dbt_qtags", "dbt_qbooks", "dbt_qauthors", "dbt_documents", "dbt_entries", "dbt_members", "dbt_regions", "dbt_morph_notes", "dbt_morph_covers", "dbt_morph_posts", "dbt_morph_clips"} {
		if err := s.DropIfExists(table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}

	// Forget this suite's rows in the shared migrations table.
	if has, err := s.HasTable("migrations"); err == nil && has {
		if _, err := db.ExecContext(ctx, "DELETE FROM migrations WHERE id LIKE 'dbt_%'"); err != nil {
			t.Fatalf("clean migrations: %v", err)
		}
	}
}

func migrator(t *testing.T, db *database.DB) *schema.Migrator {
	t.Helper()

	m, err := schema.NewMigrator(db, migrations)
	if err != nil {
		t.Fatal(err)
	}

	return m
}

func testMigrations(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	m := migrator(t, db)

	ran, err := m.Up(ctx)
	if err != nil || len(ran) != len(migrations) {
		t.Fatalf("Up = %v, %v", ran, err)
	}

	if again, err := m.Up(ctx); err != nil || len(again) != 0 {
		t.Fatalf("second Up = %v, %v", again, err)
	}

	st, err := m.Status(ctx)
	last := len(migrations) - 1

	if err != nil || len(st) != len(migrations) || !st[0].Ran || !st[last].Ran || st[last].Changed {
		t.Fatalf("Status = %+v, %v", st, err)
	}

	rolled, err := m.Rollback(ctx, 1)
	if err != nil || !slices.Equal(rolled, []string{migrations[last].ID}) {
		t.Fatalf("Rollback = %v, %v", rolled, err)
	}

	if has, err := schema.New(ctx, db).HasTable("dbt_tags"); err != nil || has {
		t.Fatalf("tags after rollback: has=%v err=%v", has, err)
	}

	if _, err := m.Fresh(ctx); err != nil {
		t.Fatalf("Fresh: %v", err)
	}

	for _, table := range []string{"dbt_authors", "dbt_books", "dbt_tags", "dbt_book_tag"} {
		if has, err := schema.New(ctx, db).HasTable(table); err != nil || !has {
			t.Fatalf("%s after Fresh: has=%v err=%v", table, has, err)
		}
	}
}

func testORM(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	fixed := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	ctx = orm.WithClock(ctx, func() time.Time { return fixed })

	email := "ana@example.com"
	authors := []author{
		{
			Name:   "Ana",
			Email:  &email,
			Active: true,
			Score:  9.5,
			Meta:   orm.JSON[meta]{V: meta{Tags: []string{"go", "sql"}}},
		},
		{Name: "Bob", Score: 7},
		{Name: "Cid", Active: true, Score: 8.25},
	}

	for i := range authors {
		if err := orm.Create(ctx, db, &authors[i]); err != nil {
			t.Fatalf("Create %s: %v", authors[i].Name, err)
		}
	}

	if authors[0].ID == 0 || authors[2].ID <= authors[1].ID || !authors[0].CreatedAt.Equal(fixed) {
		t.Fatalf("ids/timestamps = %+v", authors)
	}

	// Round trip of every column type.
	got, err := orm.QueryOf[author](db).Find(ctx, authors[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.Name != "Ana" || got.Email == nil || *got.Email != email || !got.Active || got.Score != 9.5 ||
		!slices.Equal(got.Meta.V.Tags, []string{"go", "sql"}) || !got.CreatedAt.Equal(fixed) {
		t.Fatalf("round trip = %+v", got)
	}

	if bob, _ := orm.QueryOf[author](db).Where("name", "Bob").First(ctx); bob.Email != nil || bob.Active {
		t.Fatalf("nullable/default columns = %+v", bob)
	}

	// Queries.
	count := func(q orm.Query[author]) int64 {
		t.Helper()

		n, err := q.Count(ctx)
		if err != nil {
			t.Fatal(err)
		}

		return n
	}

	base := orm.QueryOf[author](db)
	checks := map[string]struct {
		q    orm.Query[author]
		want int64
	}{
		"where bool": {base.Where("active", true), 2},
		"operator":   {base.Where("score", ">=", 8), 2},
		"in":         {base.WhereIn("name", "Ana", "Cid", "Zed"), 2},
		"not in":     {base.WhereNotIn("name", "Ana"), 2},
		"null":       {base.WhereNull("email"), 2},
		"not null":   {base.WhereNotNull("email"), 1},
		"between":    {base.WhereBetween("score", 7.5, 9), 1},
		"like":       {base.Where("name", "LIKE", "%i%"), 1},
		"or group": {
			base.WhereGroup(
				func(g orm.Query[author]) orm.Query[author] { return g.Where("name", "Bob").OrWhere("name", "Cid") },
			),
			2,
		},
		"raw":      {base.WhereRaw("score > ?", 8), 2},
		"no match": {base.Where("name", "Nobody"), 0},
	}

	for name := range checks {
		if n := count(checks[name].q); n != checks[name].want {
			t.Errorf("%s: count = %d, want %d", name, n, checks[name].want)
		}
	}

	ordered, err := base.OrderBy("score", orm.Desc).Get(ctx)
	if err != nil || len(ordered) != 3 || ordered[0].Name != "Ana" || ordered[2].Name != "Bob" {
		t.Fatalf("order = %v %v", ordered, err)
	}

	names, err := base.OrderBy("name", orm.Asc).Pluck[string](ctx, "name")
	if err != nil || !slices.Equal(names, []string{"Ana", "Bob", "Cid"}) {
		t.Fatalf("Pluck = %v %v", names, err)
	}

	page, err := base.OrderBy("id", orm.Asc).Paginate(ctx, 2, 2)
	if err != nil || page.Total != 3 || page.LastPage != 2 || len(page.Items) != 1 || page.Items[0].Name != "Cid" {
		t.Fatalf("Paginate = %+v %v", page, err)
	}

	cp, err := base.CursorPaginate(ctx, "", 2, orm.Asc)
	if err != nil || len(cp.Items) != 2 || cp.NextCursor == "" {
		t.Fatalf("CursorPaginate = %+v %v", cp, err)
	}

	if next, err := base.CursorPaginate(
		ctx,
		cp.NextCursor,
		2,
		orm.Asc,
	); err != nil || len(next.Items) != 1 ||
		next.NextCursor != "" {
		t.Fatalf("CursorPaginate next = %+v %v", next, err)
	}

	// Unique violation → 409.
	dup := author{Name: "Ana"}
	if err := orm.Create(ctx, db, &dup); !errors.Is(err, orm.ErrConflict) || errs.Status(err) != 409 {
		t.Fatalf("duplicate = %v", err)
	}

	// Updates.
	got.Score = 10
	if err := orm.Update(ctx, db, &got); err != nil {
		t.Fatal(err)
	}

	if n, err := base.Where("active", false).Update(ctx, orm.Set{"score": 1}); err != nil || n != 1 {
		t.Fatalf("bulk Update = %d %v", n, err)
	}

	if s, _ := base.Where("name", "Bob").First(ctx); s.Score != 1 {
		t.Fatalf("bulk update not applied: %+v", s)
	}

	// Foreign keys cascade; soft deletes hide rows.
	published := fixed.Add(-time.Hour)
	created := book{AuthorID: authors[1].ID, Title: "Go", Pages: 300, Published: &published}

	if err := orm.Create(ctx, db, &created); err != nil {
		t.Fatal(err)
	}

	if b, err := orm.QueryOf[book](
		db,
	).Find(ctx, created.ID); err != nil || b.Published == nil ||
		!b.Published.Equal(published) {
		t.Fatalf("book = %+v %v", b, err)
	}

	orphan := book{AuthorID: 999_999, Title: "Orphan"}
	if err := orm.Create(ctx, db, &orphan); err == nil {
		t.Fatal("foreign key not enforced")
	}

	bob := authors[1]
	if err := orm.Delete(ctx, db, &bob); err != nil {
		t.Fatal(err)
	}

	if n := count(base); n != 2 {
		t.Fatalf("after soft delete count = %d", n)
	}

	if n := count(base.WithTrashed()); n != 3 {
		t.Fatalf("WithTrashed count = %d", n)
	}

	if err := orm.Restore(ctx, db, &bob); err != nil || count(base) != 3 {
		t.Fatalf("Restore: %v", err)
	}

	if err := orm.ForceDelete(ctx, db, &bob); err != nil {
		t.Fatal(err)
	}

	if n, _ := orm.QueryOf[book](db).Count(ctx); n != 0 {
		t.Fatalf("books after cascade = %d", n)
	}

	if _, err := base.Find(ctx, bob.ID); !errors.Is(err, orm.ErrNotFound) {
		t.Fatalf("Find deleted = %v", err)
	}

	if n, err := base.Where("name", "Cid").Delete(ctx); err != nil || n != 1 || count(base) != 1 {
		t.Fatalf("query Delete = %d %v", n, err)
	}

	testVersioned(ctx, t, db)
}

func testTransactions(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	boom := errors.New("boom")

	err := db.Tx(ctx, func(tx *database.Tx) error {
		a := author{Name: "InTx"}
		if err := orm.Create(ctx, tx, &a); err != nil {
			return err
		}

		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Tx error = %v", err)
	}

	if n, _ := orm.QueryOf[author](db).Where("name", "InTx").Count(ctx); n != 0 {
		t.Fatal("rolled back insert is visible")
	}

	err = db.Tx(ctx, func(tx *database.Tx) error {
		return database.RunInTx(ctx, tx, func(inner *database.Tx) error {
			a := author{Name: "Committed"}
			return orm.Create(ctx, inner, &a)
		})
	})
	if err != nil {
		t.Fatal(err)
	}

	if n, _ := orm.QueryOf[author](db).Where("name", "Committed").Count(ctx); n != 1 {
		t.Fatal("committed insert missing")
	}

	func() {
		defer func() { _ = recover() }()

		_ = db.Tx(ctx, func(tx *database.Tx) error {
			a := author{Name: "Panicked"}
			_ = orm.Create(ctx, tx, &a)
			panic("boom")
		})
	}()

	if n, _ := orm.QueryOf[author](db).Where("name", "Panicked").Count(ctx); n != 0 {
		t.Fatal("insert before panic is visible")
	}

	// A savepoint undoes only its own work; Nested on a Tx is a savepoint.
	err = db.Tx(ctx, func(tx *database.Tx) error {
		outer := author{Name: "SpOuter"}
		if err := orm.Create(ctx, tx, &outer); err != nil {
			return err
		}

		_ = tx.Savepoint(ctx, func(sp *database.Tx) error {
			inner := author{Name: "SpInner"}
			if err := orm.Create(ctx, sp, &inner); err != nil {
				return err
			}

			return boom
		})

		kept := author{Name: "SpKept"}

		return database.Nested(ctx, tx, func(sp *database.Tx) error { return orm.Create(ctx, sp, &kept) })
	})
	if err != nil {
		t.Fatalf("savepoint transaction: %v", err)
	}

	for name, want := range map[string]int64{"SpOuter": 1, "SpInner": 0, "SpKept": 1} {
		if n, _ := orm.QueryOf[author](db).Where("name", name).Count(ctx); n != want {
			t.Errorf("%s rows = %d, want %d", name, n, want)
		}
	}

	// Options: a read-only transaction reads and refuses writes, on every
	// dialect. A refused write aborts the transaction on PostgreSQL, so the
	// function returns it and the transaction rolls back.
	var writeErr error

	err = db.TxWith(ctx, database.TxOptions{ReadOnly: true}, func(tx *database.Tx) error {
		if n, err := orm.QueryOf[author](tx).Where("name", "SpOuter").Count(ctx); err != nil || n != 1 {
			t.Errorf("read-only transaction Count = %d, %v", n, err)
		}

		writeErr = orm.Create(ctx, tx, &author{Name: "ReadOnlyWrite"})

		return writeErr
	})

	if writeErr == nil || err == nil {
		t.Errorf(
			"a write in a read-only transaction: write error %v, transaction error %v; want both set",
			writeErr,
			err,
		)
	}
}

func testAlter(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	s := schema.New(ctx, db)

	if err := s.Create("dbt_tmp", func(t *schema.Table) {
		t.ID()
		t.String("code", 20)
		t.UniqueIndex("code")
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.Table("dbt_tmp", func(t *schema.Table) {
		t.Integer("qty").Default(0)
		t.RenameColumn("code", "sku")
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, "INSERT INTO dbt_tmp (sku, qty) VALUES ("+
		db.Dialect().Placeholder(1)+", "+db.Dialect().Placeholder(2)+")", "A1", 3); err != nil {
		t.Fatalf("insert into altered table: %v", err)
	}

	if _, err := db.ExecContext(
		ctx,
		"INSERT INTO dbt_tmp (sku) VALUES ("+db.Dialect().Placeholder(1)+")",
		"A1",
	); err == nil {
		t.Fatal("unique index lost after rename")
	}

	if err := s.Rename("dbt_tmp", "dbt_renamed"); err != nil {
		t.Fatal(err)
	}

	if has, err := s.HasTable("dbt_renamed"); err != nil || !has {
		t.Fatalf("renamed: has=%v err=%v", has, err)
	}

	// Column.Change: widen a column and make it nullable (not on SQLite,
	// which rebuilds the table instead).
	if database.MustCapabilities(db.Dialect()).Family != "sqlite" {
		if err := s.Table("dbt_renamed", func(t *schema.Table) {
			t.String("sku", 60).Nullable().Change()
		}); err != nil {
			t.Fatalf("Change: %v", err)
		}

		info, _, err := schema.InspectTable(ctx, db, "dbt_renamed")
		if err != nil {
			t.Fatal(err)
		}

		for _, c := range info.Columns {
			if c.Name == "sku" && (c.Length != 60 || !c.Nullable) {
				t.Errorf("sku after Change = %+v, want varchar(60) nullable", c)
			}
		}
	}

	if err := s.Drop("dbt_renamed"); err != nil {
		t.Fatal(err)
	}
}

// testPartialIndexRebind checks Index(...).Where on the dialects that have
// partial indexes (MySQL must refuse it) and runs the inserts through
// database.Rebind, including a "?" inside a string literal.
func testPartialIndexRebind(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	s := schema.New(ctx, db)

	err := s.Create("dbt_reservations", func(t *schema.Table) {
		t.ID()
		t.Integer("number_id")
		t.String("status", 20)
		t.UniqueIndex("number_id").Where("status = 'live'")
	})
	if database.MustCapabilities(db.Dialect()).Family == "mysql" {
		if err == nil {
			_ = s.DropIfExists("dbt_reservations")
			t.Fatal("mysql accepted a partial index")
		}

		return
	}

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.DropIfExists("dbt_reservations") })

	insert := database.Rebind(db.Dialect(),
		"INSERT INTO dbt_reservations (number_id, status) VALUES (?, CASE WHEN ? THEN 'live' ELSE 'gone?' END)")

	for _, live := range []bool{false, false, true} {
		if _, err := db.ExecContext(ctx, insert, 7, live); err != nil {
			t.Fatalf("insert live=%v: %v", live, err)
		}
	}

	if _, err := db.ExecContext(ctx, insert, 7, true); err == nil {
		t.Fatal("second live reservation accepted; partial unique index missing")
	}

	var n int
	if err := db.QueryRowContext(ctx, database.Rebind(
		db.Dialect(),
		"SELECT COUNT(*) FROM dbt_reservations WHERE status = 'gone?' AND number_id = ?",
	), 7).Scan(&n); err != nil || n != 2 {
		t.Fatalf("count = %d, %v, want 2", n, err)
	}
}

// testAggregateTimes checks that MIN/MAX/COALESCE over a timestamp column
// scan through database.ScanTime into every time destination on every
// dialect. SQLite reports no declared type for an aggregate, so its driver
// hands back the stored text, which a bare Scan cannot store in a
// time.Time.
func testAggregateTimes(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	s := schema.New(ctx, db)

	if err := s.Create("dbt_events", func(t *schema.Table) {
		t.ID()
		t.String("name")
		t.Timestamp("happened_at")
		t.Timestamp("closed_at").Nullable()
	}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = schema.New(context.Background(), db).DropIfExists("dbt_events") })

	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	last := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	insert := database.Rebind(db.Dialect(), "INSERT INTO dbt_events (name, happened_at) VALUES (?, ?)")

	for name, at := range map[string]time.Time{"2026-01-02": first, "zeta": last} {
		if _, err := db.ExecContext(ctx, insert, name, at); err != nil {
			t.Fatal(err)
		}
	}

	scanRow := func(t *testing.T, query string, dest any) {
		t.Helper()

		if err := db.QueryRowContext(ctx, query).Scan(dest); err != nil {
			t.Fatalf("%s: Scan = %v", query, err)
		}
	}

	t.Run("time.Time", func(t *testing.T) {
		var lo, hi time.Time

		scanRow(t, "SELECT MIN(happened_at) FROM dbt_events", database.ScanTime(&lo))
		scanRow(t, "SELECT MAX(happened_at) FROM dbt_events", database.ScanTime(&hi))

		if !lo.Equal(first) || !hi.Equal(last) {
			t.Fatalf("MIN, MAX = %v, %v, want %v, %v", lo, hi, first, last)
		}
	})

	t.Run("pointer", func(t *testing.T) {
		var lo, none *time.Time

		scanRow(t, "SELECT COALESCE(MIN(happened_at), MAX(happened_at)) FROM dbt_events", database.ScanTime(&lo))
		scanRow(t, "SELECT MIN(closed_at) FROM dbt_events", database.ScanTime(&none))

		if lo == nil || !lo.Equal(first) || none != nil {
			t.Fatalf("COALESCE(MIN), MIN(NULL) = %v, %v, want %v, nil", lo, none, first)
		}
	})

	t.Run("sql.NullTime", func(t *testing.T) {
		var lo, none sql.NullTime

		scanRow(t, "SELECT MIN(happened_at) FROM dbt_events", database.ScanTime(&lo))
		scanRow(t, "SELECT MAX(closed_at) FROM dbt_events", database.ScanTime(&none))

		if !lo.Valid || !lo.Time.Equal(first) || none.Valid {
			t.Fatalf("MIN, MAX(NULL) = %+v, %+v, want %v and invalid", lo, none, first)
		}
	})

	t.Run("orm.NullTime", func(t *testing.T) {
		var lo orm.NullTime

		scanRow(t, "SELECT (SELECT MIN(happened_at) FROM dbt_events) AS lo", database.ScanTime(&lo.Null))

		if !lo.Valid || !lo.V.Equal(first) {
			t.Fatalf("MIN = %+v, want %v", lo, first)
		}
	})

	t.Run("text stays text", func(t *testing.T) {
		var lo, hi string

		scanRow(t, "SELECT MIN(name) FROM dbt_events", &lo)
		scanRow(t, "SELECT MAX(name) FROM dbt_events", &hi)

		if lo != "2026-01-02" || hi != "zeta" {
			t.Fatalf("MIN(name), MAX(name) = %q, %q, want 2026-01-02, zeta", lo, hi)
		}
	})
}

// chunkRow is a plain model for testRawRebindChunk.
type chunkRow struct {
	ID   int64
	Name string
}

// Table implements orm.Tabler.
func (chunkRow) Table() string { return "dbt_chunks" }

// testRawRebindChunk checks that schema.Raw rebinds "?" arguments for the
// dialect and that Chunk visits every row when its callback deletes the
// rows it receives (keyset, not OFFSET).
func testRawRebindChunk(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	s := schema.New(ctx, db)
	if err := s.Create("dbt_chunks", func(t *schema.Table) {
		t.ID()
		t.String("name", 50)
	}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = schema.New(context.Background(), db).DropIfExists("dbt_chunks") })

	want := []string{"a", "b", "c", "d", "e"}
	for _, name := range want {
		if err := s.Raw("INSERT INTO dbt_chunks (name) VALUES (?)", name); err != nil {
			t.Fatalf("Raw insert: %v", err)
		}
	}

	var seen []string
	err := orm.QueryOf[chunkRow](db).Chunk(ctx, 2, func(rows []chunkRow) error {
		for i := range rows {
			seen = append(seen, rows[i].Name)
			if err := orm.Delete(ctx, db, &rows[i]); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil || !slices.Equal(seen, want) {
		t.Fatalf("Chunk deleting its rows visited %v (%v), want %v", seen, err, want)
	}
}

// conflictRow has a unique code and a CHECK that refuses the code "bad".
type conflictRow struct {
	ID   int64
	Code string
	Note string
}

// Table implements orm.Tabler.
func (conflictRow) Table() string { return "dbt_conflict" }

// testConflict checks that a unique violation becomes orm.ErrConflict on
// every dialect, through the driver's error code, and that no other
// constraint error does, even when its message carries a column value that
// reads like a unique violation.
func testConflict(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	if err := schema.New(ctx, db).Create("dbt_conflict", func(t *schema.Table) {
		t.ID()
		t.String("code", 20).Unique()
		t.String("note", 40).Default("")
		t.Check("dbt_conflict_code_check", "code <> 'bad'")
	}); err != nil {
		t.Fatal(err)
	}

	if err := orm.Create(ctx, db, &conflictRow{Code: "a"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := orm.Create(ctx, db, &conflictRow{Code: "a"}); !errors.Is(err, orm.ErrConflict) {
		t.Errorf("duplicate Create = %v, want ErrConflict", err)
	}

	err := db.Tx(ctx, func(tx *database.Tx) error {
		return orm.Create(ctx, tx, &conflictRow{Code: "a"})
	})
	if !errors.Is(err, orm.ErrConflict) {
		t.Errorf("duplicate Create in a transaction = %v, want ErrConflict", err)
	}

	// The CHECK violation is not a unique violation, whatever its message
	// says: PostgreSQL echoes the failing row, which holds this note.
	err = orm.Create(ctx, db, &conflictRow{Code: "bad", Note: "duplicate key"})
	if err == nil || errors.Is(err, orm.ErrConflict) {
		t.Errorf("check violation = %v, want an error that is not ErrConflict", err)
	}
}

// versioned has an orm:"version" counter for optimistic locking.
type versioned struct {
	ID      int64 `db:"id"`
	Code    string
	Title   string
	Version int64 `        orm:"version"`
}

// Table implements orm.Tabler.
func (versioned) Table() string { return "dbt_versioned" }

// testVersioned checks the optimistic lock on every dialect: two readers of
// one row, the second to write is stale.
func testVersioned(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	mustOK(t, "create versioned", schema.New(ctx, db).Create("dbt_versioned", func(t *schema.Table) {
		t.ID()
		t.String("code").Unique()
		t.String("title")
		t.BigInteger("version").Default(0)
	}))

	row := versioned{Code: "v1", Title: "first"}
	mustOK(t, "create", orm.Create(ctx, db, &row))

	if row.Version != 1 {
		t.Fatalf("created version = %d, want 1", row.Version)
	}

	one, err := orm.QueryOf[versioned](db).Find(ctx, row.ID)
	mustOK(t, "first reader", err)

	two := one

	one.Title = "by one"
	mustOK(t, "first write", orm.Update(ctx, db, &one))

	two.Title = "by two"
	if err := orm.Update(ctx, db, &two); !errors.Is(err, orm.ErrStale) {
		t.Errorf("second write = %v, want ErrStale", err)
	}

	if err := orm.Update(
		ctx,
		db,
		&versioned{ID: row.ID + 1000, Title: "x", Version: 1},
	); !errors.Is(
		err,
		orm.ErrNotFound,
	) {
		t.Errorf("write to a missing row = %v, want ErrNotFound", err)
	}

	got, err := orm.QueryOf[versioned](db).Find(ctx, row.ID)
	mustOK(t, "read back", err)

	if got.Title != "by one" || got.Version != 2 {
		t.Errorf("row = %+v, want the first writer's change at version 2", got)
	}

	// An Upsert that updates the row bumps the version too, so a reader from
	// before it cannot overwrite it silently.
	up := versioned{Code: "v1", Title: "by upsert"}
	mustOK(t, "upsert", orm.Upsert(ctx, db, &up, orm.OnConflict{Columns: []string{"code"}, Update: []string{"title"}}))

	if up.Version != 3 {
		t.Errorf("version after an updating Upsert = %d, want 3", up.Version)
	}

	got.Title = "late write"
	if err := orm.Update(ctx, db, &got); !errors.Is(err, orm.ErrStale) {
		t.Errorf("write by a reader from before the Upsert = %v, want ErrStale", err)
	}
}
