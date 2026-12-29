package orm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/errs"
	"github.com/AlexGalhardo/vukem/internal/sqlscan"
)

// ErrNotFound is returned when First/Find match no row. It matches
// errs.ErrNotFound, so handlers answer 404 by returning it.
var ErrNotFound = &errs.HTTPError{Status: 404, Message: "Record not found."}

// Direction orders results.
type Direction string

// Sort directions.
const (
	Asc  Direction = "ASC"
	Desc Direction = "DESC"
)

var operators = map[string]bool{
	"=": true, "!=": true, "<>": true, "<": true, "<=": true, ">": true, ">=": true,
	"LIKE": true, "NOT LIKE": true, "ILIKE": true,
}

type cond struct {
	or   bool
	sql  string // with "?" placeholders, renumbered at build time
	args []any
}

// Query builds a SELECT for model T. Builders are values: every method
// returns a modified copy, so a base query can be shared and refined.
type Query[T any] struct {
	ex      database.Executor
	m       *meta
	selects []string
	conds   []cond
	orders  []string
	keys    []orderKey // the OrderBy columns, for CursorPaginate
	limit   int
	offset  int
	trashed int // 0 exclude, 1 include, 2 only
	withs   []withSpec
	lock    string // "", "UPDATE" or "SHARE"
	wait    string // "", "SKIP LOCKED" or "NOWAIT"
	// maxPerPage bounds Paginate and CursorPaginate; 0 means
	// DefaultMaxPerPage.
	maxPerPage int
	eager      bool // the restriction query of a WithWhere
	limitPer   int  // LimitPer, on an eager query only
	err        error

	joins    []join   // InnerJoin/LeftJoin, in call order
	scope    []*meta  // metas of joined models, for column validation
	exprs    []string // SelectAs/SelectExpr, rendered
	distinct bool     // SELECT DISTINCT
	groups   []string // GroupBy columns
	havings  []cond   // Having/HavingRaw
	counts   []string // WithCount relation names
}

// QueryOf starts a query for model T on ex.
func QueryOf[T any](ex database.Executor) Query[T] {
	return Query[T]{ex: ex, m: metaOf[T](), limit: -1}
}

func (q Query[T]) clone() Query[T] {
	q.selects = slices.Clip(q.selects)
	q.conds = slices.Clip(q.conds)
	q.orders = slices.Clip(q.orders)
	q.keys = slices.Clip(q.keys)
	q.withs = slices.Clip(q.withs)
	q.joins = slices.Clip(q.joins)
	q.scope = slices.Clip(q.scope)
	q.exprs = slices.Clip(q.exprs)
	q.groups = slices.Clip(q.groups)
	q.havings = slices.Clip(q.havings)
	q.counts = slices.Clip(q.counts)

	return q
}

func (q Query[T]) fail(err error) Query[T] {
	if q.err == nil {
		q.err = err
	}

	return q
}

// Select limits the selected columns (validated against the model).
func (q Query[T]) Select(cols ...string) Query[T] {
	q = q.clone()

	for _, c := range cols {
		col, err := q.column(c)
		if err != nil {
			return q.fail(err)
		}

		q.selects = append(q.selects, col)
	}

	return q
}

// Where adds "col = value", or "col op value" when three arguments are
// given: Where("age", ">=", 18). Operators are allow-listed.
func (q Query[T]) Where(col string, args ...any) Query[T] { return q.where(false, col, args) }

// OrWhere is Where joined with OR.
func (q Query[T]) OrWhere(col string, args ...any) Query[T] { return q.where(true, col, args) }

func (q Query[T]) where(or bool, colName string, args []any) Query[T] {
	col, err := q.column(colName)
	if err != nil {
		return q.fail(err)
	}

	op, val := "=", any(nil)

	switch len(args) {
	case 1:
		val = args[0]
	case 2:
		s, ok := args[0].(string)
		if !ok || !operators[strings.ToUpper(s)] {
			if ok && strings.EqualFold(s, "IN") || ok && strings.EqualFold(s, "NOT IN") {
				return q.fail(fmt.Errorf("orm: invalid operator %q in Where: use WhereIn or WhereNotIn for lists", s))
			}

			return q.fail(fmt.Errorf("orm: invalid operator %v", args[0]))
		}

		op, val = strings.ToUpper(s), args[1]

		// MySQL has no ILIKE and SQLite rejects it; both compare LIKE
		// case-insensitively (MySQL's default collations, SQLite for ASCII).
		if op == "ILIKE" && q.ex != nil && !capsOf(q.ex).ILike {
			op = "LIKE"
		}
	default:
		return q.fail(fmt.Errorf("orm: Where(%q) needs 1 or 2 arguments", colName))
	}

	if val == nil {
		switch op {
		case "=":
			return q.addCond(or, q.tok(col)+" IS NULL")
		case "!=", "<>":
			return q.addCond(or, q.tok(col)+" IS NOT NULL")
		}
	}

	return q.addCond(or, q.tok(col)+" "+op+" ?", val)
}

func (q Query[T]) addCond(or bool, sqlFrag string, args ...any) Query[T] {
	q = q.clone()

	args = slices.Clone(args)
	for i, a := range args {
		args[i] = utc(a)
	}

	q.conds = append(q.conds, cond{or: or, sql: sqlFrag, args: args})

	return q
}

func (q Query[T]) quote(col string) string { return q.ex.Dialect().Quote(col) }

// WhereIn adds "col IN (...)". An empty list matches nothing.
func (q Query[T]) WhereIn(col string, values ...any) Query[T] {
	return q.whereIn(false, col, values, false)
}

// OrWhereIn is WhereIn joined with OR.
func (q Query[T]) OrWhereIn(col string, values ...any) Query[T] {
	return q.whereIn(true, col, values, false)
}

// WhereNotIn adds "col NOT IN (...)". An empty list matches everything.
func (q Query[T]) WhereNotIn(col string, values ...any) Query[T] {
	return q.whereIn(false, col, values, true)
}

// OrWhereNotIn is WhereNotIn joined with OR.
func (q Query[T]) OrWhereNotIn(col string, values ...any) Query[T] {
	return q.whereIn(true, col, values, true)
}

func (q Query[T]) whereIn(or bool, colName string, values []any, not bool) Query[T] {
	col, err := q.column(colName)
	if err != nil {
		return q.fail(err)
	}

	values = flatten(values)

	if len(values) == 0 {
		if not {
			// NOT IN () is true: a no-op under AND, the whole filter under OR.
			if or {
				return q.addCond(true, "1 = 1")
			}

			return q
		}

		return q.addCond(or, "1 = 0")
	}

	kw := " IN ("
	if not {
		kw = " NOT IN ("
	}

	return q.addCond(or, q.tok(col)+kw+marks(len(values))+")", values...)
}

// flatten expands a single slice argument: WhereIn("id", ids) or WhereIn("id", 1, 2).
func flatten(values []any) []any {
	if len(values) != 1 {
		return values
	}

	rv := reflect.ValueOf(values[0])
	if rv.Kind() != reflect.Slice || rv.Type().Elem().Kind() == reflect.Uint8 {
		return values
	}

	out := make([]any, rv.Len())
	for i := range out {
		out[i] = rv.Index(i).Interface()
	}

	return out
}

// WhereNull adds "col IS NULL".
func (q Query[T]) WhereNull(col string) Query[T] { return q.Where(col, nil) }

// OrWhereNull is WhereNull joined with OR.
func (q Query[T]) OrWhereNull(col string) Query[T] { return q.OrWhere(col, nil) }

// WhereNotNull adds "col IS NOT NULL".
func (q Query[T]) WhereNotNull(col string) Query[T] { return q.Where(col, "!=", nil) }

// OrWhereNotNull is WhereNotNull joined with OR.
func (q Query[T]) OrWhereNotNull(col string) Query[T] { return q.OrWhere(col, "!=", nil) }

// WhereBetween adds "col BETWEEN low AND high".
func (q Query[T]) WhereBetween(colName string, low, high any) Query[T] {
	return q.whereBetween(false, colName, low, high)
}

// OrWhereBetween is WhereBetween joined with OR.
func (q Query[T]) OrWhereBetween(colName string, low, high any) Query[T] {
	return q.whereBetween(true, colName, low, high)
}

func (q Query[T]) whereBetween(or bool, colName string, low, high any) Query[T] {
	col, err := q.column(colName)
	if err != nil {
		return q.fail(err)
	}

	return q.addCond(or, q.tok(col)+" BETWEEN ? AND ?", low, high)
}

// WhereRaw adds a raw condition. It must use "?" placeholders for every
// value; never concatenate input into sql. Placeholders are found the way
// the dialect lexes SQL (database.Rebind's rules): "?" inside literals,
// quoted identifiers, comments and PostgreSQL dollar-quoted bodies does not
// count, and "??" is a literal "?" on PostgreSQL. A fragment that ends
// inside a literal, identifier or comment (including a "--" comment without
// a newline) is rejected, since it would swallow the SQL appended after it,
// and so are explicit PostgreSQL "$n" parameters. Without an executor the
// fragment is lexed with SQLite's rules.
func (q Query[T]) WhereRaw(sqlFrag string, args ...any) Query[T] {
	return q.whereRaw(false, sqlFrag, args)
}

// OrWhereRaw is WhereRaw joined with OR.
func (q Query[T]) OrWhereRaw(sqlFrag string, args ...any) Query[T] {
	return q.whereRaw(true, sqlFrag, args)
}

func (q Query[T]) whereRaw(or bool, sqlFrag string, args []any) Query[T] {
	if !rawFragmentOK(sqlFrag) {
		return q.fail(errors.New("orm: WhereRaw fragment holds a reserved control character"))
	}

	dialect := ""
	if q.ex != nil {
		dialect = capsOf(q.ex).Family
	}

	scan := sqlscan.Scan(dialect, sqlFrag, nil)
	if !scan.Terminated {
		return q.fail(
			fmt.Errorf("orm: WhereRaw(%q) ends inside an unterminated literal, identifier or comment", sqlFrag),
		)
	}

	if scan.DollarParams > 0 {
		// The orm renumbers every "?" of the statement, so a "$1" here would
		// bind another condition's value.
		return q.fail(fmt.Errorf("orm: WhereRaw(%q) uses $n parameters; write ? placeholders", sqlFrag))
	}

	if scan.Placeholders != len(args) {
		return q.fail(
			fmt.Errorf("orm: WhereRaw(%q) has %d placeholders but %d args", sqlFrag, scan.Placeholders, len(args)),
		)
	}

	return q.addCond(or, "("+sqlFrag+")", args...)
}

// WhereGroup adds a parenthesised group built by fn.
func (q Query[T]) WhereGroup(fn func(g Query[T]) Query[T]) Query[T] { return q.whereGroup(false, fn) }

// OrWhereGroup is WhereGroup joined with OR.
func (q Query[T]) OrWhereGroup(fn func(g Query[T]) Query[T]) Query[T] { return q.whereGroup(true, fn) }

func (q Query[T]) whereGroup(or bool, fn func(g Query[T]) Query[T]) Query[T] {
	g := fn(Query[T]{ex: q.ex, m: q.m, limit: -1})
	if g.err != nil {
		return q.fail(g.err)
	}

	if len(g.conds) == 0 {
		return q
	}

	frag, args := joinConds(g.conds)

	return q.addCond(or, "("+frag+")", args...)
}

func joinConds(conds []cond) (string, []any) {
	var (
		b    strings.Builder
		args []any
	)

	for i, c := range conds {
		if i > 0 {
			if c.or {
				b.WriteString(" OR ")
			} else {
				b.WriteString(" AND ")
			}
		}

		b.WriteString(c.sql)
		args = append(args, c.args...)
	}

	return b.String(), args
}

// normalizeDirection canonicalizes Asc/Desc case-insensitively and rejects all
// other values so SQL ordering stays strictly allowlisted.
func normalizeDirection(dir Direction) (Direction, bool) {
	switch strings.ToUpper(string(dir)) {
	case string(Asc):
		return Asc, true
	case string(Desc):
		return Desc, true
	default:
		return "", false
	}
}

// OrderBy adds an ORDER BY column (validated) and direction. Both orm.Asc /
// orm.Desc and case-insensitive "asc" / "desc" literals are accepted.
func (q Query[T]) OrderBy(colName string, dir Direction) Query[T] {
	col, err := q.column(colName)
	if err != nil {
		return q.fail(err)
	}

	norm, ok := normalizeDirection(dir)
	if !ok {
		return q.fail(fmt.Errorf("orm: invalid direction %q (want orm.Asc or orm.Desc)", dir))
	}

	q = q.clone()
	q.orders = append(q.orders, q.tok(col)+" "+string(norm))
	q.keys = append(q.keys, orderKey{col, norm})

	return q
}

// Latest orders by created_at (or the primary key) descending.
func (q Query[T]) Latest() Query[T] {
	if q.m.hasCreated {
		return q.OrderBy("created_at", Desc).OrderBy(q.m.pk, Desc)
	}

	return q.OrderBy(q.m.pk, Desc)
}

// Limit sets the maximum number of rows.
func (q Query[T]) Limit(n int) Query[T] { q.limit = n; return q }

// Offset skips n rows.
func (q Query[T]) Offset(n int) Query[T] { q.offset = n; return q }

// Scope applies reusable query functions: q.Scope(Published, ByAuthor(id)).
func (q Query[T]) Scope(fns ...func(Query[T]) Query[T]) Query[T] {
	for _, fn := range fns {
		q = fn(q)
	}

	return q
}

// WithTrashed includes soft-deleted rows.
func (q Query[T]) WithTrashed() Query[T] { q.trashed = 1; return q }

// OnlyTrashed returns only soft-deleted rows.
func (q Query[T]) OnlyTrashed() Query[T] { q.trashed = 2; return q }

// ErrLockOutsideTx is returned when a locking query (LockForUpdate,
// ForShare) runs on a *database.DB instead of a *database.Tx: the lock
// would be released as soon as the statement ends.
var ErrLockOutsideTx = errors.New("orm: row locks need a transaction (run the query on a *database.Tx)")

// LockForUpdate appends FOR UPDATE: matching rows stay locked against
// other writers until the transaction ends. The query must run on a
// *database.Tx. On SQLite it is a no-op, because SQLite has no row locks
// and a write transaction (BEGIN IMMEDIATE) already locks the database.
func (q Query[T]) LockForUpdate() Query[T] { q.lock = "UPDATE"; return q }

// ForShare appends FOR SHARE (LOCK IN SHARE MODE on MySQL, which MariaDB
// also understands): matching rows can be read but not changed by other
// transactions until this one ends. Like LockForUpdate it needs a
// *database.Tx and is a no-op on SQLite.
func (q Query[T]) ForShare() Query[T] { q.lock = "SHARE"; return q }

// SkipLocked makes the lock skip rows other transactions hold instead of
// waiting (work queues). Call it after LockForUpdate or ForShare. Like the
// lock itself it is a no-op on SQLite.
func (q Query[T]) SkipLocked() Query[T] { return q.lockWait("SKIP LOCKED") }

// NoWait makes the lock fail at once when a row is held by another
// transaction instead of waiting. Call it after LockForUpdate or ForShare.
// It is a no-op on SQLite, where it never fails: a second writer waits for
// the database lock (busy timeout) instead.
func (q Query[T]) NoWait() Query[T] { return q.lockWait("NOWAIT") }

func (q Query[T]) lockWait(mode string) Query[T] {
	if q.lock == "" {
		return q.fail(fmt.Errorf("orm: %s needs LockForUpdate or ForShare first", mode))
	}

	q.wait = mode

	return q
}

func (q Query[T]) lockSQL() string {
	if q.lock == "" {
		return ""
	}

	caps := capsOf(q.ex)
	if !caps.RowLocks {
		return ""
	}

	// FOR SHARE is MySQL 8 only; LOCK IN SHARE MODE runs on MySQL and
	// MariaDB but takes no SKIP LOCKED/NOWAIT on MySQL.
	if caps.Family == "mysql" && q.lock == "SHARE" && q.wait == "" {
		return " LOCK IN SHARE MODE"
	}

	out := " FOR " + q.lock
	if q.wait != "" {
		out += " " + q.wait
	}

	return out
}

// checkLock rejects a lock on a pool: without a transaction the rows are
// unlocked as soon as the statement returns, which silently breaks the
// caller's invariant. Other executors (wrappers, test doubles) pass.
func (q Query[T]) checkLock() error {
	if q.lock == "" {
		return nil
	}

	if _, ok := q.ex.(*database.DB); ok {
		return ErrLockOutsideTx
	}

	return nil
}

// build renders the WHERE clause with dialect placeholders.
func (q Query[T]) whereSQL() (string, []any) {
	conds := slices.Clone(q.conds)

	if q.m.soft {
		switch q.trashed {
		case 0:
			conds = append([]cond{{sql: q.tok("deleted_at") + " IS NULL"}}, wrapOr(conds)...)
		case 2:
			conds = append([]cond{{sql: q.tok("deleted_at") + " IS NOT NULL"}}, wrapOr(conds)...)
		}
	}

	if len(conds) == 0 {
		return "", nil
	}

	frag, args := joinConds(conds)

	return " WHERE " + frag, args
}

// grouped returns q with an OR filter wrapped in parentheses, so a condition
// appended after it (a key, a keyset predicate) applies to the whole filter:
// "a OR b AND pk = ?" would match every row satisfying a.
func (q Query[T]) grouped() Query[T] {
	q = q.clone()
	q.conds = wrapOr(q.conds)

	return q
}

// wrapOr groups user conditions when they contain OR so the soft-delete
// filter cannot be bypassed by operator precedence.
func wrapOr(conds []cond) []cond {
	if !slices.ContainsFunc(conds, func(c cond) bool { return c.or }) {
		return conds
	}

	frag, args := joinConds(conds)

	return []cond{{sql: "(" + frag + ")", args: args}}
}

func (q Query[T]) selectSQL(cols string) (string, []any, error) {
	if err := checkDialect(q.ex); err != nil {
		return "", nil, err
	}

	text, args := q.rawSelectSQL(cols)

	s, err := renumber(text, q.ex.Dialect())

	return s, args, err
}

// rawSelectSQL renders the SELECT with "?" placeholders, the column markers
// resolved, so a subquery can be embedded in an outer statement that is
// renumbered once.
func (q Query[T]) rawSelectSQL(cols string) (string, []any) {
	where, args := q.whereSQL()

	var b strings.Builder

	b.WriteString("SELECT ")

	if q.distinct {
		b.WriteString("DISTINCT ")
	}

	b.WriteString(cols + " FROM " + q.quote(q.m.table))

	for _, j := range q.joins {
		target := j.source
		if target == "" {
			target = q.quote(j.table)
		}

		b.WriteString(" " + j.kind + " JOIN " + target + " ON " + j.on)
	}

	b.WriteString(where)

	if len(q.groups) > 0 {
		toks := make([]string, len(q.groups))
		for i, g := range q.groups {
			toks[i] = q.tok(g)
		}

		b.WriteString(" GROUP BY " + strings.Join(toks, ", "))
	}

	if len(q.havings) > 0 {
		frag, hargs := joinConds(q.havings)
		b.WriteString(" HAVING " + frag)

		args = append(args, hargs...)
	}

	if len(q.orders) > 0 {
		b.WriteString(" ORDER BY " + strings.Join(q.orders, ", "))
	}

	if q.limit >= 0 {
		b.WriteString(" LIMIT " + strconv.Itoa(q.limit))
	}

	if q.offset > 0 {
		if q.limit < 0 {
			// SQLite and MySQL need a LIMIT before OFFSET.
			if lim := capsOf(q.ex).LimitForOffset; lim != "" {
				b.WriteString(" LIMIT " + lim)
			}
		}

		b.WriteString(" OFFSET " + strconv.Itoa(q.offset))
	}

	b.WriteString(q.lockSQL())

	return q.resolve(b.String()), args
}

// Column markers: a column of the query's own model is written into
// conditions as markOpen+name+markClose and resolved when the statement is
// rendered, because a join added later must qualify it with the table. The
// names are validated identifiers; raw fragments from callers may not carry
// the marker bytes.
const (
	markOpen  = '\x01'
	markClose = '\x02'
)

// tok is the SQL for a validated column name: "table.column" quoted, "*", or
// a marker for a column of the query's model.
func (q Query[T]) tok(name string) string {
	if name == "*" {
		return name
	}

	if strings.Contains(name, ".") {
		return q.quote(name)
	}

	return string(markOpen) + name + string(markClose)
}

// resolve replaces the column markers of sqlText: the quoted column, or
// "table"."column" when the query has joins.
func (q Query[T]) resolve(sqlText string) string {
	if !strings.ContainsRune(sqlText, markOpen) {
		return sqlText
	}

	var b strings.Builder

	for {
		i := strings.IndexRune(sqlText, markOpen)
		if i < 0 {
			break
		}

		k := strings.IndexRune(sqlText[i:], markClose)
		if k < 0 {
			break
		}

		b.WriteString(sqlText[:i])

		col := sqlText[i+1 : i+k]
		if len(q.joins) > 0 {
			b.WriteString(q.quote(q.m.table) + ".")
		}

		b.WriteString(q.quote(col))

		sqlText = sqlText[i+k+1:]
	}

	b.WriteString(sqlText)

	return b.String()
}

// rawFragmentOK rejects a caller's raw SQL fragment that carries the column
// marker bytes.
func rawFragmentOK(frag string) bool { return !strings.ContainsAny(frag, "\x01\x02") }

func (q Query[T]) columnList() string {
	var cols []string

	switch {
	case len(q.selects) > 0 || len(q.exprs) > 0:
		for _, c := range q.selects {
			cols = append(cols, q.tok(c))
		}

		cols = append(cols, q.exprs...)
	default:
		cols = make([]string, len(q.m.fields))
		for i, f := range q.m.fields {
			cols[i] = q.tok(f.column)
		}
	}

	return strings.Join(cols, ", ")
}

// errUnterminatedSQL fails a statement whose raw part ends inside a
// literal, identifier or comment, which would swallow the generated SQL
// after it (WhereRaw rejects such fragments first; this is the backstop).
var errUnterminatedSQL = errors.New("orm: statement ends inside an unterminated literal, identifier or comment")

// rebind converts the "?" placeholders of a statement built only from
// validated, quoted identifiers (inserts, pivots, relations), which cannot
// end inside a literal or comment. Statements with a WHERE clause, which
// may hold WhereRaw fragments, go through renumber.
func rebind(sqlText string, d database.Dialect) string { return database.Rebind(d, sqlText) }

// renumber converts "?" placeholders to the dialect's style, with the
// lexer database.Rebind uses, and fails closed on unterminated SQL.
func renumber(sqlText string, d database.Dialect) (string, error) {
	var ph func(int) string
	if d.Placeholder(1) != "?" {
		ph = d.Placeholder
	}

	r := sqlscan.Scan(database.MustCapabilities(d).Family, sqlText, ph)
	if !r.Terminated {
		return "", errUnterminatedSQL
	}

	return r.SQL, nil
}

// SQL returns the SELECT statement and its arguments (debugging, tests).
func (q Query[T]) SQL() (string, []any, error) {
	if q.err != nil {
		return "", nil, q.err
	}

	return q.selectSQL(q.columnList())
}

// Get returns every matching row.
func (q Query[T]) Get(ctx context.Context) ([]T, error) {
	var out []T
	if q.limit > 0 {
		// Bounded so a huge Limit with few rows does not over-allocate.
		out = make([]T, 0, min(q.limit, 256))
	}

	for v, err := range q.Each(ctx) {
		if err != nil {
			return nil, err
		}

		out = append(out, v)
	}

	if out == nil {
		out = []T{}
	}

	if len(q.withs) > 0 || len(q.counts) > 0 {
		if err := loadRelations(ctx, q.ex, q.m, reflect.ValueOf(out), q.withs, q.counts); err != nil {
			return nil, err
		}
	}

	return out, nil
}

// Each streams rows without loading them all; breaking out of the loop
// closes the rows.
//
//	for post, err := range orm.QueryOf[Post](db).Each(ctx) { ... }
func (q Query[T]) Each(ctx context.Context) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T

		if q.err != nil {
			yield(zero, q.err)
			return
		}

		if len(q.exprs) > 0 || len(q.groups) > 0 {
			yield(zero, errProjected)
			return
		}

		if err := q.checkLock(); err != nil {
			yield(zero, err)
			return
		}

		query, args, err := q.selectSQL(q.columnList())
		if err != nil {
			yield(zero, err)
			return
		}

		rows, err := q.ex.QueryContext(ctx, query, args...)
		if err != nil {
			yield(zero, fmt.Errorf("orm: query %s: %w", q.m.table, err))
			return
		}
		defer rows.Close()

		scan, err := q.m.scanner(rows, q.ex)
		if err != nil {
			yield(zero, err)
			return
		}

		for rows.Next() {
			var v T
			if err := scan(rows, reflect.ValueOf(&v).Elem()); err != nil {
				yield(zero, err)
				return
			}

			if !yield(v, nil) {
				return
			}
		}

		if err := rows.Err(); err != nil {
			yield(zero, fmt.Errorf("orm: rows %s: %w", q.m.table, err))
		}
	}
}

// First returns the first matching row or ErrNotFound.
func (q Query[T]) First(ctx context.Context) (T, error) {
	if len(q.orders) == 0 {
		for _, k := range q.m.keys {
			q = q.OrderBy(k, Asc)
		}
	}

	items, err := q.Limit(1).Get(ctx)
	if err != nil || len(items) == 0 {
		var zero T

		if err == nil {
			err = ErrNotFound
		}

		return zero, err
	}

	return items[0], nil
}

// Find returns the row with the given primary key or ErrNotFound.
func (q Query[T]) Find(ctx context.Context, id any) (T, error) {
	if err := q.m.singleKey("Find"); err != nil {
		var zero T
		return zero, err
	}

	return q.grouped().Where(q.m.pk, id).First(ctx)
}

// Count returns the number of matching rows. It ignores LockForUpdate and
// ForShare: PostgreSQL rejects row locks on aggregates, so lock the rows
// with Get or Pluck when the count must stay stable.
func (q Query[T]) Count(ctx context.Context) (int64, error) {
	if q.err != nil {
		return 0, q.err
	}

	query, args, err := q.countSQL()
	if err != nil {
		return 0, err
	}

	var n int64
	if err := q.ex.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("orm: count %s: %w", q.m.table, err)
	}

	return n, nil
}

func (q Query[T]) countSQL() (string, []any, error) {
	if len(q.groups) > 0 || len(q.exprs) > 0 {
		return "", nil, errors.New("orm: Count does not support GroupBy or projections; use Scan")
	}

	q.orders, q.limit, q.offset, q.lock, q.wait = nil, -1, 0, "", ""

	if !q.distinct {
		return q.selectSQL("COUNT(*)")
	}

	if err := checkDialect(q.ex); err != nil {
		return "", nil, err
	}

	inner, args := q.rawSelectSQL(q.columnList())
	s, err := renumber("SELECT COUNT(*) FROM ("+inner+") AS t", q.ex.Dialect())

	return s, args, err
}

// Exists reports whether any row matches (without row locks, see Count).
func (q Query[T]) Exists(ctx context.Context) (bool, error) {
	if q.err != nil {
		return false, q.err
	}

	q.orders, q.offset, q.lock, q.wait = nil, 0, "", ""
	q.limit = 1

	query, args, err := q.selectSQL("1")
	if err != nil {
		return false, err
	}

	var one int

	err = q.ex.QueryRowContext(ctx, query, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("orm: exists %s: %w", q.m.table, err)
	}

	return true, nil
}

// Pluck returns one column of every matching row as []V.
func (q Query[T]) Pluck[V any](ctx context.Context, colName string) ([]V, error) {
	col, err := q.column(colName)
	if err != nil {
		return nil, err
	}

	if q.err != nil {
		return nil, q.err
	}

	if err := q.checkLock(); err != nil {
		return nil, err
	}

	query, args, err := q.selectSQL(q.tok(col))
	if err != nil {
		return nil, err
	}

	rows, err := q.ex.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("orm: pluck %s.%s: %w", q.m.table, col, err)
	}
	defer rows.Close()

	out := []V{}
	lite := isSQLite(q.ex)

	for rows.Next() {
		var v V

		if o, ok := any(&v).(opener); ok {
			var token sql.NullString
			if err := rows.Scan(&token); err != nil {
				return nil, fmt.Errorf("orm: pluck %s.%s: %w", q.m.table, col, err)
			}

			if err := openValue(encrypterOf(q.ex), o, token, q.m.table, bareColumn(col)); err != nil {
				return nil, err
			}
		} else if err := rows.Scan(pluckDest(&v, lite)); err != nil {
			return nil, fmt.Errorf("orm: pluck %s.%s: %w", q.m.table, col, err)
		}

		out = append(out, v)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("orm: pluck %s.%s: %w", q.m.table, col, err)
	}

	return out, nil
}

// GroupCount returns how many matching rows hold each value of the column:
// SELECT col, COUNT(*) ... GROUP BY col. K is the column's Go type (string,
// int64, bool...). It ignores OrderBy, Limit, Offset and locks, honours
// Where and soft deletes, and returns an empty map for no rows. NULL
// values are not supported: filter them out with WhereNotNull.
func (q Query[T]) GroupCount[K comparable](ctx context.Context, colName string) (map[K]int64, error) {
	col, err := q.column(colName)
	if err != nil {
		return nil, err
	}

	if q.err != nil {
		return nil, q.err
	}

	var k K
	if _, ok := any(&k).(opener); ok {
		return nil, fmt.Errorf("orm: cannot group by encrypted column %s.%s", q.m.table, col)
	}

	q.orders, q.limit, q.offset, q.lock, q.wait = nil, -1, 0, "", ""
	q.groups = []string{col}

	query, args, err := q.selectSQL(q.tok(col) + ", COUNT(*)")
	if err != nil {
		return nil, err
	}

	rows, err := q.ex.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("orm: group count %s.%s: %w", q.m.table, col, err)
	}
	defer rows.Close()

	out := map[K]int64{}
	lite := isSQLite(q.ex)

	for rows.Next() {
		var (
			key K
			n   int64
		)

		if err := rows.Scan(pluckDest(&key, lite), &n); err != nil {
			return nil, fmt.Errorf("orm: group count %s.%s: %w", q.m.table, col, err)
		}

		out[key] = n
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("orm: group count %s.%s: %w", q.m.table, col, err)
	}

	return out, nil
}

// Chunk processes rows in batches of size ordered by primary key; fn may
// stop early by returning an error. Batches are read by keyset (primary
// key greater than the last one seen), not OFFSET, so fn may delete or
// update the rows it receives without making Chunk skip rows. The query
// must not have its own OrderBy, Limit or Offset.
func (q Query[T]) Chunk(ctx context.Context, size int, fn func([]T) error) error {
	if size <= 0 {
		return errors.New("orm: chunk size must be positive")
	}

	if err := q.m.singleKey("Chunk"); err != nil {
		return err
	}

	if len(q.orders) > 0 || q.limit >= 0 || q.offset > 0 {
		return errors.New("orm: Chunk orders and pages by the primary key; remove OrderBy, Limit and Offset")
	}

	if len(q.selects) > 0 && !slices.Contains(q.selects, q.m.pk) {
		// Without the key every batch would restart from the same row.
		return fmt.Errorf("orm: Chunk needs %s in the selected columns", q.m.pk)
	}

	// Group an OR filter so the keyset condition applies to all of it:
	// "a OR b AND pk > ?" would re-read the rows matching a forever.
	q = q.clone()
	q.conds = wrapOr(q.conds)

	pkIndex := q.m.byColumn[q.m.pk].index
	next := q

	for {
		batch, err := next.OrderBy(q.m.pk, Asc).Limit(size).Get(ctx)
		if err != nil {
			return err
		}

		if len(batch) == 0 {
			return nil
		}

		if len(batch) == size {
			last := reflect.ValueOf(&batch[size-1]).Elem().FieldByIndex(pkIndex)
			next = q.Where(q.m.pk, ">", last.Interface())
		}

		if err := fn(batch); err != nil {
			return err
		}

		if len(batch) < size {
			return nil
		}
	}
}

// Page is one page of results.
type Page[T any] struct {
	Items    []T   `json:"data"`
	Total    int64 `json:"total"`
	Page     int   `json:"page"`
	PerPage  int   `json:"per_page"`
	LastPage int   `json:"last_page"`
}

// DefaultMaxPerPage bounds perPage in Paginate and CursorPaginate unless
// the query sets MaxPerPage, so a per_page taken from a request cannot
// make one call load a whole table.
const DefaultMaxPerPage = 100

// MaxPerPage sets the largest perPage Paginate and CursorPaginate accept
// for this query (default DefaultMaxPerPage); a larger perPage is lowered
// to n, and Page.PerPage reports the value used. n < 1 is an error.
func (q Query[T]) MaxPerPage(n int) Query[T] {
	if n < 1 {
		return q.fail(fmt.Errorf("orm: MaxPerPage(%d) must be at least 1", n))
	}

	q.maxPerPage = n

	return q
}

// perPage clamps n to 1..MaxPerPage.
func (q Query[T]) perPage(n int) int {
	limit := q.maxPerPage
	if limit == 0 {
		limit = DefaultMaxPerPage
	}

	return min(max(n, 1), limit)
}

// Paginate returns page (1-based) with perPage items and the total count.
// perPage is clamped to 1..DefaultMaxPerPage (see MaxPerPage).
func (q Query[T]) Paginate(ctx context.Context, page, perPage int) (Page[T], error) {
	page = max(page, 1)
	perPage = q.perPage(perPage)

	total, err := q.Count(ctx)
	if err != nil {
		return Page[T]{}, err
	}

	last := max(int((total+int64(perPage)-1)/int64(perPage)), 1)

	// Past the last page there is nothing to read: skip the query so a huge
	// page cannot overflow the offset or make the database scan to it.
	if page > last {
		return Page[T]{Items: []T{}, Total: total, Page: page, PerPage: perPage, LastPage: last}, nil
	}

	items, err := q.Limit(perPage).Offset((page - 1) * perPage).Get(ctx)
	if err != nil {
		return Page[T]{}, err
	}

	return Page[T]{Items: items, Total: total, Page: page, PerPage: perPage, LastPage: last}, nil
}

// scanner maps result columns to struct fields once per query. Encrypted
// columns are scanned as ciphertext and opened with ex's encrypter; on
// SQLite, time fields also accept text timestamps.
func (m *meta) scanner(rows *sql.Rows, ex database.Executor) (func(*sql.Rows, reflect.Value) error, error) {
	return m.scannerWith(rows, ex, nil)
}

// scannerWith is scanner with destinations for result columns that are not
// the model's, by name.
func (m *meta) scannerWith(
	rows *sql.Rows, ex database.Executor, others map[string]any,
) (func(*sql.Rows, reflect.Value) error, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("orm: columns %s: %w", m.table, err)
	}

	enc, lite := encrypterOf(ex), isSQLite(ex)
	idx := make([][]int, len(cols))
	encrypted := make([]bool, len(cols))
	times := make([]bool, len(cols))
	anyEncrypted := false

	for i, c := range cols {
		if f, ok := m.byColumn[c]; ok {
			idx[i] = f.index
			encrypted[i] = reflect.PointerTo(f.typ).Implements(reflect.TypeFor[opener]())
			times[i] = lite && isTimeType(f.typ)
			anyEncrypted = anyEncrypted || encrypted[i]
		}
	}

	// Rows are scanned one at a time and Scan keeps no reference to its
	// destinations, so the buffers are shared by every row of the query.
	dest := make([]any, len(cols))
	ignored := new(any)

	var tokens []sql.NullString
	if anyEncrypted {
		tokens = make([]sql.NullString, len(cols))
	}

	return func(rows *sql.Rows, v reflect.Value) error {
		for i, index := range idx {
			switch {
			case index == nil:
				dest[i] = ignored
				if other, ok := others[cols[i]]; ok {
					dest[i] = other
				}
			case encrypted[i]:
				dest[i] = &tokens[i]
			case times[i]:
				dest[i] = timeDest(v.FieldByIndex(index).Addr().Interface())
			default:
				dest[i] = v.FieldByIndex(index).Addr().Interface()
			}
		}

		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("orm: scan %s: %w", m.table, err)
		}

		for i, index := range idx {
			if !encrypted[i] {
				continue
			}

			o, _ := reflect.TypeAssert[opener](v.FieldByIndex(index).Addr())
			if err := openValue(enc, o, tokens[i], m.table, cols[i]); err != nil {
				return err
			}
		}

		return nil
	}, nil
}
