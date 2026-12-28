// Package schema builds DDL with a fluent, dialect-aware API (SQLite,
// PostgreSQL and MySQL/MariaDB) and runs versioned migrations with batches
// and checksums.
//
//	s.Create("users", func(t *schema.Table) {
//		t.ID()
//		t.String("email").Unique()
//		t.Timestamps()
//	})
//
// A [Schema] builds and runs DDL on any database.Executor. A [Migration]
// pairs Up and Down functions under a sortable ID; a [Migrator] applies
// them (Up, Rollback, Reset, Fresh, Status) and is what vukem migrate
// runs. Apps pass their migrations with vukem.WithMigrations.
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/database.md#migrations.
package schema

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/AlexGalhardo/vukem/database"
)

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func checkIdent(kind, name string) error {
	if !identRe.MatchString(name) {
		return fmt.Errorf("schema: invalid %s name %q", kind, name)
	}

	return nil
}

// Schema runs DDL on an executor. In recording mode (used for checksums)
// statements are collected instead of executed.
type Schema struct {
	ctx    context.Context
	ex     database.Executor
	d      database.Dialect
	record *[]string
	model  *schemaModel // FindConflicts: replay on a model of the schema instead of running
	// liveColumns and lost serve Destructive: while recording, Rebuild asks
	// for the columns the table has and notes the ones it leaves out.
	liveColumns func(table string) []string
	lost        []string
	// executed counts the statements that ran, for the error of a
	// migration that fails half-way on a database without transactional DDL.
	executed int
}

// primaryExecutor unwraps a *database.DB to its primary view so DDL and schema
// inspection never hit read replicas or pin sticky contexts.
func primaryExecutor(ex database.Executor) database.Executor {
	if db, ok := ex.(*database.DB); ok {
		return db.Primary()
	}

	return ex
}

// New returns a Schema bound to ctx and ex.
func New(ctx context.Context, ex database.Executor) *Schema {
	ex = primaryExecutor(ex)
	return &Schema{ctx: ctx, ex: ex, d: ex.Dialect()}
}

func recorder(d database.Dialect) (*Schema, *[]string) {
	var stmts []string
	return &Schema{ctx: context.Background(), d: d, record: &stmts}, &stmts
}

// Record returns the statements up generates for dialect d without
// running them: the SQL [Migrator.Checksum] hashes, so a migration can be
// reviewed or diffed against DDL written elsewhere. Queries are not run
// while recording, so [Schema.HasTable] and [Schema.HasColumn] report
// false and up records the statements for an empty database.
func Record(d database.Dialect, up func(s *Schema) error) ([]string, error) {
	rec, stmts := recorder(d)
	if err := up(rec); err != nil {
		return nil, err
	}

	return *stmts, nil
}

// Dialect returns the dialect name ("sqlite", "postgres", "mysql").
func (s *Schema) Dialect() string { return s.d.Name() }

// Context returns the context the migration runs with: the one given to
// Up or [Migrator.RunDeferred], so a Migration.Deferred can read what it
// waited for from it. It is context.Background while recording.
func (s *Schema) Context() context.Context { return s.ctx }

// Recording reports whether s only records statements (Migrator.Checksum,
// Record, Destructive) instead of running them. Every Up is called that
// way too, so one that works outside the Schema (reading rows through its
// own handle) does that work only when Recording is false.
func (s *Schema) Recording() bool { return s.record != nil || s.model != nil }

// SQLDialect returns the dialect the Schema builds DDL for, so a package
// can render one set of statements for both a migration and a non-migration
// path, such as a store's boot-time CREATE TABLE IF NOT EXISTS.
func (s *Schema) SQLDialect() database.Dialect { return s.d }

func (s *Schema) exec(stmt string, args ...any) error {
	if s.model != nil {
		return nil // Raw statements are opaque to the conflict check
	}

	if s.record != nil {
		*s.record = append(*s.record, stmt)
		return nil
	}

	if _, err := s.ex.ExecContext(s.ctx, stmt, args...); err != nil {
		return fmt.Errorf("schema: %w\n%s", err, stmt)
	}

	s.executed++

	return nil
}

func (s *Schema) q(ident string) string { return s.d.Quote(ident) }

func (s *Schema) caps() database.Capabilities { return database.MustCapabilities(s.d) }

func (s *Schema) mysql() bool { return s.caps().Family == "mysql" }

// Create creates table with the columns and indexes defined by fn.
func (s *Schema) Create(table string, fn func(t *Table)) error {
	if err := checkIdent("table", table); err != nil {
		return err
	}

	t := &Table{name: table, s: s}
	fn(t)

	if t.err != nil {
		return t.err
	}

	if err := t.checkPrimary(); err != nil {
		return err
	}

	if s.model != nil {
		s.model.create(table, t)
		return nil
	}

	stmt := s.createTableSQL(t, table)
	if err := s.exec(stmt); err != nil {
		return err
	}

	return s.createIndexes(t)
}

// VirtualTable creates a SQLite virtual table of module, such as the FTS5
// full-text index: CREATE VIRTUAL TABLE name USING module(args...). The
// arguments are the module's own (for FTS5 the column names and options like
// "tokenize='porter'") and are written as given, so they must not hold
// untrusted text. Drop it with Drop or DropIfExists. SQLite only: the other
// dialects return an error.
//
// A virtual table has no foreign keys, so ON DELETE CASCADE does not reach
// its rows; delete them in the code that deletes the parent row.
func (s *Schema) VirtualTable(name, module string, args ...string) error {
	if err := checkIdent("table", name); err != nil {
		return err
	}

	if err := checkIdent("module", module); err != nil {
		return err
	}

	if s.caps().Family != "sqlite" {
		return fmt.Errorf("schema: VirtualTable is sqlite only (%s has no virtual tables)", s.d.Name())
	}

	for _, a := range args {
		if strings.TrimSpace(a) == "" {
			return fmt.Errorf("schema: virtual table %s: empty module argument", name)
		}
	}

	if s.model != nil {
		t := &Table{name: name, s: s}

		for _, a := range args {
			if identRe.MatchString(a) {
				t.cols = append(t.cols, &Column{t: t, name: a})
			}
		}

		s.model.create(name, t)

		return nil
	}

	return s.exec("CREATE VIRTUAL TABLE " + s.q(name) + " USING " + module + "(" + strings.Join(args, ", ") + ")")
}

// createTableSQL is the CREATE TABLE statement for the definition in t,
// written under the table name ddlName.
func (s *Schema) createTableSQL(t *Table, ddlName string) string {
	defs := make([]string, 0, len(t.cols)+len(t.fks))
	for _, c := range t.cols {
		defs = append(defs, s.columnDef(c))
	}

	for _, fk := range t.fks {
		defs = append(defs, s.foreignKeyDef(fk))
	}

	for _, c := range t.checks {
		defs = append(defs, s.checkDef(c))
	}

	if len(t.primary) > 0 {
		cols := make([]string, len(t.primary))
		for i, c := range t.primary {
			cols[i] = s.q(c)
		}

		// Ahead of foreign keys and checks, where readers look for it.
		defs = slices.Insert(defs, len(t.cols), "PRIMARY KEY ("+strings.Join(cols, ", ")+")")
	}

	return "CREATE TABLE " + s.q(ddlName) + " (\n  " + strings.Join(defs, ",\n  ") + "\n)"
}

// Table alters table: added columns, renames, drops and indexes.
func (s *Schema) Table(table string, fn func(t *Table)) error {
	if err := checkIdent("table", table); err != nil {
		return err
	}

	t := &Table{name: table, s: s, alter: true}
	fn(t)

	if t.err != nil {
		return t.err
	}

	if s.model != nil {
		s.model.alter(table, t)
		return nil
	}

	for _, c := range t.cols {
		if c.change {
			if err := s.changeColumn(table, c); err != nil {
				return err
			}

			continue
		}

		if c.kind == kindID {
			return fmt.Errorf("schema: cannot add a primary key column to existing table %s", table)
		}

		stmt := "ALTER TABLE " + s.q(table) + " ADD COLUMN " + s.columnDef(c)

		// MySQL parses but ignores inline REFERENCES, so the key is a
		// separate clause of the same ALTER TABLE.
		if s.mysql() && c.ref != nil && c.refInline {
			stmt += ", ADD " + s.foreignKeyDef(c.ref)
		}

		if err := s.exec(stmt); err != nil {
			return err
		}
	}

	if err := s.alterDrops(table, t); err != nil {
		return err
	}

	if err := s.createIndexes(t); err != nil {
		return err
	}

	for _, c := range t.checks {
		if err := s.exec("ALTER TABLE " + s.q(table) + " ADD " + s.checkDef(c)); err != nil {
			return err
		}
	}

	return nil
}

// sqliteTriggerDropRe matches the SQLite error for a DROP COLUMN that leaves a
// trigger pointing at a missing column.
var sqliteTriggerDropRe = regexp.MustCompile(`error in trigger (\S+) after drop column`)

// alterDrops runs the check drops, renames, index drops and column drops of
// an alter, in the order that keeps each valid.
func (s *Schema) alterDrops(table string, t *Table) error {
	// Drop checks before renames and column drops: a check that references
	// a dropped column would otherwise block the drop.
	for _, name := range t.dropChk {
		if err := s.exec("ALTER TABLE " + s.q(table) + " DROP CONSTRAINT " + s.q(name)); err != nil {
			return err
		}
	}

	for _, r := range t.renames {
		if err := s.exec("ALTER TABLE " + s.q(table) + " RENAME COLUMN " + s.q(r[0]) + " TO " + s.q(r[1])); err != nil {
			return err
		}
	}

	for _, name := range t.dropIdx {
		stmt := "DROP INDEX " + s.q(name)
		if s.mysql() {
			stmt += " ON " + s.q(table) // MySQL indexes are per table
		}

		if err := s.exec(stmt); err != nil {
			return err
		}
	}

	// SQLite can only DROP COLUMN for columns without indexes, UNIQUE or
	// foreign keys; Schema.Rebuild recreates the table when a drop needs it.
	for _, col := range t.drops {
		if err := s.exec("ALTER TABLE " + s.q(table) + " DROP COLUMN " + s.q(col)); err != nil {
			if m := sqliteTriggerDropRe.FindStringSubmatch(err.Error()); m != nil {
				return fmt.Errorf(
					"schema: cannot drop column %s.%s: trigger %s names it; drop that trigger first, "+
						"or Rebuild the table with schema.DropTriggers() (which drops every trigger on it, "+
						"to recreate afterwards): %w",
					table, col, strings.Trim(m[1], "\"`'[]"), err,
				)
			}

			return err
		}
	}

	return nil
}

// changeColumn alters an existing column to the definition of c.
func (s *Schema) changeColumn(table string, c *Column) error {
	if c.unique || c.ref != nil || c.indexed || c.generated != "" {
		return fmt.Errorf("schema: Change on %s.%s cannot be combined with Unique, Index, Constrained or StoredAs; "+
			"change keys and indexes with their own methods", table, c.name)
	}

	alter := "ALTER TABLE " + s.q(table)

	if s.mysql() {
		return s.exec(alter + " MODIFY COLUMN " + s.columnDef(c))
	}

	col := alter + " ALTER COLUMN " + s.q(c.name)
	stmts := []string{col + " TYPE " + s.sqlType(c)}

	if c.nullable {
		stmts = append(stmts, col+" DROP NOT NULL")
	} else {
		stmts = append(stmts, col+" SET NOT NULL")
	}

	if c.hasDefault {
		stmts = append(stmts, col+" SET DEFAULT "+s.defaultSQL(c))
	} else {
		stmts = append(stmts, col+" DROP DEFAULT")
	}

	for _, st := range stmts {
		if err := s.exec(st); err != nil {
			return err
		}
	}

	return nil
}

func (s *Schema) checkDef(c check) string {
	return "CONSTRAINT " + s.q(c.name) + " CHECK (" + c.expr + ")"
}

func (s *Schema) createIndexes(t *Table) error {
	for _, stmt := range s.indexStmts(t) {
		if err := s.exec(stmt); err != nil {
			return err
		}
	}

	return nil
}

// indexStmts are the CREATE INDEX statements of the indexes declared in t.
func (s *Schema) indexStmts(t *Table) []string {
	out := make([]string, 0, len(t.indexes))

	for _, ix := range t.indexes {
		kw := "CREATE INDEX "
		if ix.unique {
			kw = "CREATE UNIQUE INDEX "
		}

		cols := make([]string, len(ix.cols))
		for i, c := range ix.cols {
			cols[i] = s.q(c)
		}

		stmt := kw + s.q(ix.name) + " ON " + s.q(t.name)
		if ix.method != "" {
			stmt += " USING " + ix.method
		}

		stmt += " (" + strings.Join(cols, ", ") + ")"
		if ix.where != "" {
			stmt += " WHERE " + ix.where
		}

		out = append(out, stmt)
	}

	return out
}

// Drop drops table.
func (s *Schema) Drop(table string) error {
	if err := checkIdent("table", table); err != nil {
		return err
	}

	if s.model != nil {
		s.model.drop(table, false)
		return nil
	}

	return s.exec("DROP TABLE " + s.q(table) + s.cascade())
}

// DropIfExists drops table when it exists.
func (s *Schema) DropIfExists(table string) error {
	if err := checkIdent("table", table); err != nil {
		return err
	}

	if s.model != nil {
		s.model.drop(table, true)
		return nil
	}

	return s.exec("DROP TABLE IF EXISTS " + s.q(table) + s.cascade())
}

func (s *Schema) cascade() string {
	if s.caps().Family == "postgres" {
		return " CASCADE"
	}

	return ""
}

// Rename renames a table.
func (s *Schema) Rename(from, to string) error {
	if err := checkIdent("table", from); err != nil {
		return err
	}

	if err := checkIdent("table", to); err != nil {
		return err
	}

	if s.model != nil {
		s.model.rename(from, to)
		return nil
	}

	return s.exec("ALTER TABLE " + s.q(from) + " RENAME TO " + s.q(to))
}

// Raw runs any SQL statement (data migrations, views, triggers). With
// args, "?" placeholders are rebound to the dialect (database.RebindChecked),
// so the same data migration runs on SQLite, MySQL and PostgreSQL; a query
// mixing "?" with "$n" or ending inside a literal is an error. Without
// args the statement runs as written, so PostgreSQL's jsonb "?" operators
// in DDL keep working. The migration checksum covers the query as written.
func (s *Schema) Raw(sql string, args ...any) error {
	if len(args) == 0 || s.record != nil {
		return s.exec(sql, args...)
	}

	bound, err := database.RebindChecked(s.d, sql)
	if err != nil {
		return fmt.Errorf("schema: raw: %w", err)
	}

	return s.exec(bound, args...)
}

// HasTable reports whether table exists (false while recording).
func (s *Schema) HasTable(table string) (bool, error) {
	if s.model != nil {
		_, ok := s.model.tables[table]
		return ok, nil
	}

	if s.record != nil {
		return false, nil
	}

	return hasTable(s.ctx, s.ex, table)
}

func hasTable(ctx context.Context, ex database.Executor, table string) (bool, error) {
	var q string

	switch database.MustCapabilities(ex.Dialect()).Family {
	case "postgres":
		q = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1"
	case "mysql":
		q = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?"
	default:
		q = "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?"
	}

	var n int
	if err := ex.QueryRowContext(ctx, q, table).Scan(&n); err != nil {
		return false, fmt.Errorf("schema: has table: %w", err)
	}

	return n > 0, nil
}

// Inspect reads the definition of table as the database has it now: columns,
// primary key, indexes, foreign keys and, on SQLite, the triggers and the
// text of each CHECK. The bool is false when the table does not exist, and
// always while recording (queries are not run then, as in HasTable). On the
// model FindConflicts builds it knows only the column names of the tables the
// earlier migrations left.
func (s *Schema) Inspect(table string) (TableInfo, bool, error) {
	if err := checkIdent("table", table); err != nil {
		return TableInfo{}, false, err
	}

	if s.model != nil {
		mt, ok := s.model.tables[table]
		if !ok {
			return TableInfo{}, false, nil
		}

		info := TableInfo{Name: table}

		for _, c := range slices.Sorted(maps.Keys(mt.cols)) {
			info.Columns = append(info.Columns, ColumnInfo{Name: c})
		}

		return info, true, nil
	}

	if s.record != nil {
		return TableInfo{}, false, nil
	}

	return InspectTable(s.ctx, s.ex, table)
}

// HasColumn reports whether table has column (false while recording, and
// for a missing table), so an upgrade migration can add a column only to
// tables created before it existed.
func (s *Schema) HasColumn(table, column string) (bool, error) {
	if err := checkIdent("table", table); err != nil {
		return false, err
	}

	if err := checkIdent("column", column); err != nil {
		return false, err
	}

	if s.model != nil {
		mt, ok := s.model.tables[table]
		return ok && has(mt.cols, column), nil
	}

	if s.record != nil {
		return false, nil
	}

	t, ok, err := InspectTable(s.ctx, s.ex, table)
	if err != nil {
		return false, fmt.Errorf("schema: has column: %w", err)
	}

	if !ok {
		return false, nil
	}

	return slices.ContainsFunc(t.Columns, func(c ColumnInfo) bool { return c.Name == column }), nil
}

// ------------------------------------------------------------------ DDL

func (s *Schema) columnDef(c *Column) string {
	var b strings.Builder

	b.WriteString(s.q(c.name) + " " + s.sqlType(c))

	if c.kind == kindID {
		return b.String()
	}

	if c.generated != "" {
		b.WriteString(" GENERATED ALWAYS AS (" + c.generated + ") STORED")
	}

	if !c.nullable {
		b.WriteString(" NOT NULL")
	}

	if c.hasDefault {
		b.WriteString(" DEFAULT " + s.defaultSQL(c))
	}

	if c.unique {
		b.WriteString(" UNIQUE")
	}

	if c.kind == kindEnum {
		vals := make([]string, len(c.enum))
		for i, v := range c.enum {
			vals[i] = literal(v)
		}

		b.WriteString(" CHECK (" + s.q(c.name) + " IN (" + strings.Join(vals, ", ") + "))")
	}

	if c.ref != nil && c.refInline && !s.mysql() {
		b.WriteString(" " + s.referenceClause(c.ref))
	}

	return b.String()
}

func (s *Schema) defaultSQL(c *Column) string {
	lit := literal(c.def)
	if !s.mysql() {
		return lit
	}

	switch c.kind {
	case kindText, kindJSON, kindBinary:
		// MySQL 8 only accepts expression defaults on TEXT, JSON and BLOB.
		return "(" + lit + ")"
	case kindTimestamp:
		// DATETIME(6) needs a CURRENT_TIMESTAMP of the same precision.
		if e, ok := c.def.(Expr); ok && strings.EqualFold(strings.TrimSpace(string(e)), "CURRENT_TIMESTAMP") {
			return "CURRENT_TIMESTAMP(6)"
		}

		return lit
	default:
		return lit
	}
}

func (s *Schema) foreignKeyDef(fk *reference) string {
	return "FOREIGN KEY (" + s.q(fk.column) + ") " + s.referenceClause(fk)
}

func (s *Schema) referenceClause(r *reference) string {
	out := "REFERENCES " + s.q(r.table) + " (" + s.q(r.refCol) + ")"
	if r.onDelete != "" {
		out += " ON DELETE " + r.onDelete
	}

	return out
}

func (s *Schema) sqlType(c *Column) string {
	if s.mysql() {
		return mysqlType(c)
	}

	pg := s.caps().Family == "postgres"

	switch c.kind {
	case kindID:
		if pg {
			return "BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY"
		}

		return "INTEGER PRIMARY KEY AUTOINCREMENT"
	case kindString:
		return "VARCHAR(" + strconv.Itoa(c.length) + ")"
	case kindText, kindEnum:
		return "TEXT"
	case kindInteger:
		return "INTEGER"
	case kindSmallInteger:
		return "SMALLINT"
	case kindBigInteger:
		if pg {
			return "BIGINT"
		}

		return "INTEGER"
	case kindBoolean:
		return "BOOLEAN"
	case kindDecimal:
		return "NUMERIC(" + strconv.Itoa(c.precision) + ", " + strconv.Itoa(c.scale) + ")"
	case kindFloat:
		if pg {
			return "DOUBLE PRECISION"
		}

		return "REAL"
	case kindDate:
		return "DATE"
	case kindTimestamp:
		if pg {
			return "TIMESTAMPTZ"
		}

		return "TIMESTAMP"
	case kindJSON:
		if pg {
			return "JSONB"
		}

		return "TEXT"
	case kindUUID:
		if pg {
			return "UUID"
		}

		return "TEXT"
	case kindULID:
		return "CHAR(26)"
	case kindBinary:
		if pg {
			return "BYTEA"
		}

		return "BLOB"
	default:
		return "TEXT"
	}
}

// mysqlType maps column kinds for MySQL 8 and MariaDB 11. Timestamps are
// DATETIME(6) (no 2038 limit, microseconds, no session time zone
// conversion); enums are VARCHAR so they can be indexed and defaulted.
func mysqlType(c *Column) string {
	switch c.kind {
	case kindID:
		return "BIGINT AUTO_INCREMENT PRIMARY KEY"
	case kindString:
		return "VARCHAR(" + strconv.Itoa(c.length) + ")"
	case kindText:
		return "LONGTEXT"
	case kindEnum:
		return "VARCHAR(255)"
	case kindInteger:
		return "INT"
	case kindSmallInteger:
		return "SMALLINT"
	case kindBigInteger:
		return "BIGINT"
	case kindBoolean:
		return "BOOLEAN"
	case kindDecimal:
		return "DECIMAL(" + strconv.Itoa(c.precision) + ", " + strconv.Itoa(c.scale) + ")"
	case kindFloat:
		return "DOUBLE"
	case kindDate:
		return "DATE"
	case kindTimestamp:
		return "DATETIME(6)"
	case kindJSON:
		return "JSON"
	case kindUUID:
		return "CHAR(36)"
	case kindULID:
		return "CHAR(26)"
	case kindBinary:
		return "LONGBLOB"
	default:
		return "LONGTEXT"
	}
}

// Expr is a raw SQL default such as schema.Expr("CURRENT_TIMESTAMP").
type Expr string

func literal(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case Expr:
		return string(x)
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	case bool:
		if x {
			return "TRUE"
		}

		return "FALSE"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return fmt.Sprint(x)
	case float32, float64:
		return strconv.FormatFloat(toFloat(x), 'f', -1, 64)
	default:
		return "'" + strings.ReplaceAll(fmt.Sprint(x), "'", "''") + "'"
	}
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float32:
		return float64(x)
	case float64:
		return x
	default:
		return 0
	}
}
