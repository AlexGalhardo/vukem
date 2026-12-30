package database_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/AlexGalhardo/vukem/database"
)

func TestWithSQLiteDesktopDefaults(t *testing.T) {
	t.Parallel()

	cfg := database.SQLiteDesktopConfig()
	if cfg.MaxOpen != 4 || cfg.MaxIdle != 2 || cfg.MaxLifetime != 0 {
		t.Fatalf("SQLiteDesktopConfig() = %+v", cfg)
	}

	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "desktop.db"))
	db, err := database.Open(t.Context(), dsn, database.WithSQLiteDesktopDefaults())
	if err != nil {
		t.Fatalf("Open(desktop defaults) = %v", err)
	}
	defer db.Close()

	var journalMode string
	if err := db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("journal_mode = %q, want wal", journalMode)
	}

	var busyTimeout int
	if err := db.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
	}

	var fk int
	if err := db.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}
}
