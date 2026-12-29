package schema

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
)

func reversibleMig(id, table string) Migration {
	return Migration{
		ID:   id,
		Up:   createTable(table),
		Down: func(s *Schema) error { return s.Drop(table) },
	}
}

func TestRollbackToStopsAtTarget(t *testing.T) {
	t.Parallel()

	db := openDB(t)
	ctx := t.Context()

	m1 := reversibleMig("20260101_a", "a")
	m2 := reversibleMig("20260201_b", "b")
	m3 := reversibleMig("20260301_c", "c")
	m4 := reversibleMig("20260401_d", "d")

	// Apply m1 and m2 in batch 1, then m3 and m4 in batch 2 so RollbackTo
	// crosses a batch boundary.
	first, err := NewMigrator(db, []Migration{m1, m2})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := first.Up(ctx); err != nil {
		t.Fatal(err)
	}

	m, err := NewMigrator(db, []Migration{m1, m2, m3, m4})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}

	reverted, err := m.RollbackTo(ctx, "20260201_b")
	if err != nil {
		t.Fatalf("RollbackTo(20260201_b) = %v, want nil", err)
	}

	want := []string{"20260401_d", "20260301_c", "20260201_b"}
	if diff := cmp.Diff(want, reverted); diff != "" {
		t.Errorf("RollbackTo reverted (-want +got):\n%s", diff)
	}

	st, err := m.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var ran []string
	for _, s := range st {
		if s.Ran {
			ran = append(ran, s.ID)
		}
	}

	if diff := cmp.Diff([]string{"20260101_a"}, ran); diff != "" {
		t.Errorf("remaining applied migrations (-want +got):\n%s", diff)
	}

	sch := New(ctx, db)
	for _, tbl := range []struct {
		name string
		want bool
	}{{"a", true}, {"b", false}, {"c", false}, {"d", false}} {
		if got, err := sch.HasTable(tbl.name); err != nil || got != tbl.want {
			t.Errorf("HasTable(%q) = %v, %v, want %v", tbl.name, got, err, tbl.want)
		}
	}

	// Re-applying brings m2, m3, m4 back cleanly.
	reapplied, err := m.Up(ctx)
	if err != nil {
		t.Fatalf("Up() after RollbackTo = %v, want nil", err)
	}

	if diff := cmp.Diff([]string{"20260201_b", "20260301_c", "20260401_d"}, reapplied); diff != "" {
		t.Errorf("re-applied (-want +got):\n%s", diff)
	}

	// RollbackTo on the latest migration reverts only that migration.
	lastOnly, err := m.RollbackTo(ctx, "20260401_d")
	if err != nil {
		t.Fatalf("RollbackTo(20260401_d) = %v, want nil", err)
	}

	if diff := cmp.Diff([]string{"20260401_d"}, lastOnly); diff != "" {
		t.Errorf("RollbackTo(latest) (-want +got):\n%s", diff)
	}
}

func TestRollbackToErrorsWithoutRevertingWhenTargetNotApplied(t *testing.T) {
	t.Parallel()

	db := openDB(t)
	ctx := t.Context()

	m1 := reversibleMig("20260101_a", "a")
	m2 := reversibleMig("20260201_b", "b")
	m3 := reversibleMig("20260301_c", "c")
	m3.Deferred = true

	m, err := NewMigrator(db, []Migration{m1, m2, m3})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}

	// Known migration that has not been applied: error, nothing reverted.
	reverted, err := m.RollbackTo(ctx, "20260301_c")
	if err == nil || !strings.Contains(err.Error(), "not applied") {
		t.Errorf("RollbackTo(pending) = %v, %v, want not applied error", reverted, err)
	}

	// Unknown migration: wraps ErrUnknownMigration, nothing reverted.
	reverted, err = m.RollbackTo(ctx, "20269999_ghost")
	if !errors.Is(err, ErrUnknownMigration) {
		t.Errorf("RollbackTo(unknown) = %v, %v, want ErrUnknownMigration", reverted, err)
	}

	// Confirm m1 and m2 are still applied.
	st, err := m.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var ran []string
	for _, s := range st {
		if s.Ran {
			ran = append(ran, s.ID)
		}
	}

	if diff := cmp.Diff([]string{"20260101_a", "20260201_b"}, ran); diff != "" {
		t.Errorf("applied migrations after failed RollbackTo (-want +got):\n%s", diff)
	}

	// Roll back m2 once, then calling RollbackTo(m2) again must error without touching m1.
	if _, err := m.RollbackTo(ctx, "20260201_b"); err != nil {
		t.Fatalf("RollbackTo(20260201_b) = %v", err)
	}

	if _, err := m.RollbackTo(ctx, "20260201_b"); err == nil || !strings.Contains(err.Error(), "not applied") {
		t.Errorf("second RollbackTo(20260201_b) = %v, want not applied error", err)
	}

	if ok, err := New(ctx, db).HasTable("a"); err != nil || !ok {
		t.Errorf("HasTable(a) = %v, %v, want table a untouched", ok, err)
	}
}

func TestRollbackToRespectsMigrationLock(t *testing.T) {
	t.Parallel()

	for _, dl := range []database.Dialect{database.Postgres, database.MySQL} {
		db, _ := serverDialectDB(t, dl)
		db.SQL().SetMaxOpenConns(2)

		m, err := NewMigrator(db, migrations())
		if err != nil {
			t.Fatal(err)
		}

		if _, err := m.RollbackTo(t.Context(), "1_users"); err == nil ||
			!strings.Contains(err.Error(), "schema: lock migrations") {
			t.Errorf("%s RollbackTo() = %v, want the lock error", dl.Name(), err)
		}
	}
}
