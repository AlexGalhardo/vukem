package workflow

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/schema"
)

// Default table names used when [Options] leaves them empty.
const (
	DefaultRunsTable  = "workflow_runs"
	DefaultStepsTable = "workflow_steps"
	DefaultWaitsTable = "workflow_waits"
)

// MigrationID names the schema migration returned by [Migrations].
const MigrationID = "20261228000002_vukem_create_workflow_tables"

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func tableNames(o Options) (runs, steps, waits string) {
	return cmp.Or(o.RunsTable, DefaultRunsTable),
		cmp.Or(o.StepsTable, DefaultStepsTable),
		cmp.Or(o.WaitsTable, DefaultWaitsTable)
}

func checkTables(names ...string) error {
	for _, t := range names {
		if !identRe.MatchString(t) {
			return fmt.Errorf("workflow: invalid table name %q", t)
		}
	}

	return nil
}

func renderSQL(dl database.Dialect, runs, steps, waits, sqlText string) string {
	sqlText = strings.ReplaceAll(sqlText, "{r}", dl.Quote(runs))
	sqlText = strings.ReplaceAll(sqlText, "{s}", dl.Quote(steps))
	sqlText = strings.ReplaceAll(sqlText, "{w}", dl.Quote(waits))

	var b strings.Builder

	n := 0

	for _, ch := range sqlText {
		if ch == '?' {
			n++
			b.WriteString(dl.Placeholder(n))

			continue
		}

		b.WriteRune(ch)
	}

	return b.String()
}

func (e *Engine) q(dl database.Dialect, sqlText string) string {
	return renderSQL(dl, e.runsTable, e.stepsTable, e.waitsTable, sqlText)
}

func tableDDL(dl database.Dialect, runs, steps, waits string) []string {
	if database.MustCapabilities(dl).Family == "mysql" {
		return mysqlTableDDL(dl, runs, steps, waits)
	}

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS {r} (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			input TEXT NOT NULL,
			status TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			lease_owner TEXT NOT NULL DEFAULT '',
			lease_until BIGINT NOT NULL DEFAULT 0,
			wake_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL,
			completed_at BIGINT NOT NULL DEFAULT 0,
			scope TEXT NOT NULL DEFAULT '',
			carried TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS ` + dl.Quote(runs+"_scope_created") + ` ON {r} (scope, created_at)`,
		`CREATE INDEX IF NOT EXISTS ` + dl.Quote(runs+"_status_lease") + ` ON {r} (status, lease_until, wake_at)`,
		`CREATE INDEX IF NOT EXISTS ` + dl.Quote(runs+"_name_created") + ` ON {r} (name, created_at)`,
		`CREATE TABLE IF NOT EXISTS {s} (
			run_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			name TEXT NOT NULL,
			kind TEXT NOT NULL,
			status TEXT NOT NULL,
			output TEXT NOT NULL DEFAULT '',
			wait_id TEXT NOT NULL DEFAULT '',
			wake_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			completed_at BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY (run_id, seq),
			UNIQUE (run_id, name)
		)`,
		`CREATE TABLE IF NOT EXISTS {w} (
			id TEXT PRIMARY KEY,
			run_id TEXT NOT NULL,
			step_seq INTEGER NOT NULL,
			token_hash TEXT NOT NULL,
			expires_at BIGINT NOT NULL DEFAULT 0,
			consumed_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS ` + dl.Quote(waits+"_run") + ` ON {w} (run_id)`,
	}

	for i, stmt := range stmts {
		stmts[i] = renderSQL(dl, runs, steps, waits, stmt)
	}

	return stmts
}

func mysqlTableDDL(dl database.Dialect, runs, steps, waits string) []string {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS {r} (
			id VARBINARY(255) NOT NULL PRIMARY KEY,
			name VARCHAR(255) NOT NULL,
			input LONGTEXT NOT NULL,
			status VARCHAR(32) NOT NULL,
			attempts INT NOT NULL DEFAULT 0,
			last_error LONGTEXT NOT NULL,
			lease_owner VARCHAR(128) NOT NULL,
			lease_until BIGINT NOT NULL DEFAULT 0,
			wake_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL,
			completed_at BIGINT NOT NULL DEFAULT 0,
			scope VARCHAR(64) NOT NULL,
			carried LONGTEXT NOT NULL,
			INDEX ` + dl.Quote(runs+"_scope_created") + ` (scope, created_at),
			INDEX ` + dl.Quote(runs+"_status_lease") + ` (status, lease_until, wake_at),
			INDEX ` + dl.Quote(runs+"_name_created") + ` (name, created_at)
		)`,
		`CREATE TABLE IF NOT EXISTS {s} (
			run_id VARBINARY(255) NOT NULL,
			seq INT NOT NULL,
			name VARCHAR(255) NOT NULL,
			kind VARCHAR(32) NOT NULL,
			status VARCHAR(32) NOT NULL,
			output LONGTEXT NOT NULL,
			wait_id VARCHAR(128) NOT NULL,
			wake_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			completed_at BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY (run_id, seq),
			UNIQUE KEY ` + dl.Quote(steps+"_run_name") + ` (run_id, name)
		)`,
		`CREATE TABLE IF NOT EXISTS {w} (
			id VARBINARY(255) NOT NULL PRIMARY KEY,
			run_id VARBINARY(255) NOT NULL,
			step_seq INT NOT NULL,
			token_hash VARCHAR(64) NOT NULL,
			expires_at BIGINT NOT NULL DEFAULT 0,
			consumed_at BIGINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			INDEX ` + dl.Quote(waits+"_run") + ` (run_id)
		)`,
	}

	for i, stmt := range stmts {
		stmts[i] = renderSQL(dl, runs, steps, waits, stmt)
	}

	return stmts
}

// CreateTables creates the workflow tables and indexes if missing. Apps that
// manage tables with vukem migrate can pass [Migrations] instead; both run the
// exact same statements.
func (e *Engine) CreateTables(ctx context.Context) error {
	dl := e.db.Dialect()
	for _, stmt := range tableDDL(dl, e.runsTable, e.stepsTable, e.waitsTable) {
		if _, err := e.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("workflow: create tables: %w", err)
		}
	}

	return nil
}

// Migrations returns the schema migration that creates the workflow tables
// configured by o.
func Migrations(o Options) []schema.Migration {
	runs, steps, waits := tableNames(o)

	return []schema.Migration{{
		ID:       MigrationID,
		AnyOrder: true,
		Up: func(s *schema.Schema) error {
			if err := checkTables(runs, steps, waits); err != nil {
				return err
			}

			has, err := s.HasTable(runs)
			if err != nil {
				return fmt.Errorf("workflow: look for table %s: %w", runs, err)
			}

			if has {
				return nil
			}

			for _, stmt := range tableDDL(s.SQLDialect(), runs, steps, waits) {
				if err := s.Raw(stmt); err != nil {
					return err
				}
			}

			return nil
		},
		Down: func(s *schema.Schema) error {
			if err := checkTables(runs, steps, waits); err != nil {
				return err
			}

			if err := s.DropIfExists(waits); err != nil {
				return err
			}

			if err := s.DropIfExists(steps); err != nil {
				return err
			}

			return s.DropIfExists(runs)
		},
	}}
}
