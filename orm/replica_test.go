package orm_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/AlexGalhardo/vukem/crypt"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/internal/testutil"
	"github.com/AlexGalhardo/vukem/orm"
)

type replicaTag struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
}

func (replicaTag) Table() string { return "r_tags" }

type replicaItem struct {
	ID      int64                      `db:"id"`
	Code    string                     `db:"code"`
	Secret  orm.Encrypted[string]      `db:"secret"`
	Version int64                      `db:"version" orm:"version"`
	Tags    orm.ManyToMany[replicaTag] `             orm:"pivot:r_item_tags,fk:item_id,rk:tag_id"`
}

func (replicaItem) Table() string { return "r_items" }

func initReplicaORMSchema(t *testing.T, rawURL string, enc database.Encrypter, seed bool) {
	t.Helper()

	var opts []database.Option
	if enc != nil {
		opts = append(opts, database.WithEncrypter(enc))
	}

	d, err := database.Open(t.Context(), rawURL, opts...)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	stmts := []string{
		`CREATE TABLE r_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL UNIQUE,
			secret TEXT,
			version INTEGER NOT NULL DEFAULT 1
		)`,
		`CREATE TABLE r_tags (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`,
		`CREATE TABLE r_item_tags (
			item_id INTEGER NOT NULL,
			tag_id INTEGER NOT NULL,
			PRIMARY KEY (item_id, tag_id)
		)`,
	}

	for _, s := range stmts {
		if _, err := d.ExecContext(ctx, s); err != nil {
			_ = d.Close()
			t.Fatal(err)
		}
	}

	if seed {
		item := replicaItem{ID: 1, Code: "ALPHA", Secret: orm.Encrypted[string]{V: "top-secret"}, Version: 2}
		if err := orm.Create(ctx, d, &item); err != nil {
			_ = d.Close()
			t.Fatal(err)
		}

		if _, err := d.ExecContext(ctx, `INSERT INTO r_tags (id, name) VALUES (10, 'go')`); err != nil {
			_ = d.Close()
			t.Fatal(err)
		}

		if _, err := d.ExecContext(ctx, `INSERT INTO r_item_tags (item_id, tag_id) VALUES (1, 10)`); err != nil {
			_ = d.Close()
			t.Fatal(err)
		}
	}

	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestORMPrimaryChecksWithReadReplicas(t *testing.T) {
	t.Parallel()

	oldKey := []byte("0123456789abcdef0123456789abcdef")
	newKey := []byte("fedcba9876543210fedcba9876543210")

	oldEnc, err := crypt.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}

	rotEnc, err := crypt.New(newKey, oldKey)
	if err != nil {
		t.Fatal(err)
	}

	dir := testutil.TempDir(t)
	primaryURL := "file:" + filepath.Join(dir, "primary.db")
	replicaURL := "file:" + filepath.Join(dir, "replica.db")

	// Primary holds the seeded row (sealed under oldKey); replica stays empty.
	initReplicaORMSchema(t, primaryURL, oldEnc, true)
	initReplicaORMSchema(t, replicaURL, nil, false)

	db, err := database.Open(
		t.Context(),
		primaryURL,
		database.WithEncrypter(rotEnc),
		database.WithReadReplicas(replicaURL),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := t.Context()

	// 1. Unique and Exists rules must query primary (not the empty replica).
	if err := orm.Validate(ctx, db, orm.Unique[replicaItem]("code", "ALPHA")); err == nil {
		t.Error("Unique on primary-only row = nil, want validation error")
	}

	if err := orm.Validate(ctx, db, orm.Exists[replicaItem]("code", "ALPHA")); err != nil {
		t.Errorf("Exists on primary-only row = %v, want nil", err)
	}

	// 2. staleOrMissing (versioned Update) must query primary -> ErrStale, not ErrNotFound.
	stale := replicaItem{ID: 1, Code: "ALPHA", Version: 1}
	if err := orm.Update(ctx, db, &stale); !errors.Is(err, orm.ErrStale) {
		t.Errorf("Update stale version = %v, want ErrStale", err)
	}

	// 3. pivotIDs (Attach) must query primary -> already attached tag 10 is skipped, no PK violation.
	item := replicaItem{ID: 1}
	if err := orm.Attach(ctx, db, &item, "Tags", int64(10)); err != nil {
		t.Errorf("Attach already-attached id on primary = %v, want nil", err)
	}

	// 4. Reseal must read rows from primary and re-encrypt them.
	n, err := orm.Reseal[replicaItem](ctx, db, 10)
	if err != nil {
		t.Fatalf("Reseal = %v, want nil", err)
	}

	if n != 1 {
		t.Errorf("Reseal count = %d, want 1", n)
	}
}
