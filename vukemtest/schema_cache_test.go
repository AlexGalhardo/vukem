package vukemtest_test

import (
	"sync/atomic"
	"testing"

	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/schema"
	"github.com/AlexGalhardo/vukem/vukemtest"
)

func TestSchemaCacheMigratesOnceAndIsolatesEachTest(t *testing.T) {
	t.Parallel()

	var migrated atomic.Int32

	build := func(extra ...vukem.Option) (*vukem.App, error) {
		opts := []vukem.Option{
			vukem.WithMigrations([]schema.Migration{{
				ID: "20261230_create_notes",
				Up: func(s *schema.Schema) error {
					migrated.Add(1)
					return s.Create("notes", func(tbl *schema.Table) {
						tbl.ID()
						tbl.Text("body")
					})
				},
				Down: func(s *schema.Schema) error { return s.Drop("notes") },
			}}),
		}

		return vukem.New(append(opts, extra...)...)
	}

	cache := vukemtest.NewSchemaCache(build)
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("SchemaCache.Close() = %v", err)
		}
	})

	app1 := vukemtest.New(t, build, vukemtest.Options{SchemaCache: cache})
	migratedAfterFirst := migrated.Load()
	if migratedAfterFirst == 0 {
		t.Fatal("migration did not run for schema template")
	}

	db1, err := app1.DB()
	if err != nil {
		t.Fatalf("app1.DB() = %v", err)
	}
	if _, err := db1.ExecContext(t.Context(), "INSERT INTO notes (body) VALUES (?)", "only in app1"); err != nil {
		t.Fatalf("insert app1: %v", err)
	}

	app2 := vukemtest.New(t, build, vukemtest.Options{SchemaCache: cache})
	db2, err := app2.DB()
	if err != nil {
		t.Fatalf("app2.DB() = %v", err)
	}
	var count int
	if err := db2.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM notes").Scan(&count); err != nil {
		t.Fatalf("select count app2: %v", err)
	}
	if count != 0 {
		t.Errorf("app2 notes count = %d, want 0 (isolated from app1)", count)
	}
	if got := migrated.Load(); got != migratedAfterFirst {
		t.Errorf("migration callback count after app2 = %d, want %d (cached template)", got, migratedAfterFirst)
	}
}
