package orm

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// Model hooks: implement them on *T to run code around writes. Returning an
// error aborts the write.
type (
	// BeforeCreator runs before INSERT.
	BeforeCreator interface {
		BeforeCreate(ctx context.Context) error
	}
	// AfterCreator runs after INSERT.
	AfterCreator interface {
		AfterCreate(ctx context.Context) error
	}
	// BeforeUpdater runs before UPDATE.
	BeforeUpdater interface {
		BeforeUpdate(ctx context.Context) error
	}
	// AfterUpdater runs after UPDATE.
	AfterUpdater interface {
		AfterUpdate(ctx context.Context) error
	}
	// BeforeDeleter runs before DELETE (or soft delete).
	BeforeDeleter interface {
		BeforeDelete(ctx context.Context) error
	}
)

// now is the clock used for timestamps; tests replace it via WithClock.
type clockKey struct{}

// WithClock makes writes in ctx use now for timestamps (tests).
func WithClock(ctx context.Context, now func() time.Time) context.Context {
	return context.WithValue(ctx, clockKey{}, now)
}

func clockFrom(ctx context.Context) time.Time {
	if f, ok := ctx.Value(clockKey{}).(func() time.Time); ok {
		return f().UTC()
	}

	return time.Now().UTC()
}

func hook[I any](ctx context.Context, v any, call func(I, context.Context) error) error {
	if h, ok := v.(I); ok {
		return call(h, ctx)
	}

	return nil
}

// Create inserts model, filling the auto-increment id and timestamps.
func Create[T any](ctx context.Context, ex database.Executor, model *T) error {
	m := metaOf[T]()

	if err := hook(ctx, model, BeforeCreator.BeforeCreate); err != nil {
		return err
	}

	rv := reflect.ValueOf(model).Elem()
	now := clockFrom(ctx)

	setTime(rv, m, "created_at", now, true)
	setTime(rv, m, "updated_at", now, true)
	startVersion(rv, m)

	if err := insertOne(ctx, ex, m, rv); err != nil {
		return err
	}

	return hook(ctx, model, AfterCreator.AfterCreate)
}

// insertOne inserts the row in rv and fills a generated primary key.
func insertOne(ctx context.Context, ex database.Executor, m *meta, rv reflect.Value) error {
	if err := checkDialect(ex); err != nil {
		return err
	}

	var (
		cols []string
		args []any
	)

	for _, f := range m.fields {
		fv := rv.FieldByIndex(f.index)
		if f.readonly || f.column == m.pk && m.autoID && fv.IsZero() {
			continue
		}

		v, err := bindValue(ex, m.table, f.column, fv.Interface())
		if err != nil {
			return err
		}

		cols = append(cols, ex.Dialect().Quote(f.column))
		args = append(args, v)
	}

	q := "INSERT INTO " + ex.Dialect().Quote(m.table) + " (" + strings.Join(cols, ", ") + ") VALUES (" +
		marks(len(cols)) + ")"

	pk := rv.FieldByIndex(m.byColumn[m.pk].index)

	switch {
	case m.autoID && pk.IsZero() && !capsOf(ex).Returning:
		// Without RETURNING (MySQL 8) the generated id comes back with the result.
		if err := insertLastID(ctx, ex, q, args, pk); err != nil {
			return fmt.Errorf("orm: insert %s: %w", m.table, err)
		}
	case m.autoID && pk.IsZero():
		q += " RETURNING " + ex.Dialect().Quote(m.pk)
		if err := queryRowWrite(ctx, ex, rebind(q, ex.Dialect()), args...).Scan(pk.Addr().Interface()); err != nil {
			return fmt.Errorf("orm: insert %s: %w", m.table, mapError(ex, err))
		}
	default:
		if _, err := ex.ExecContext(ctx, rebind(q, ex.Dialect()), args...); err != nil {
			return fmt.Errorf("orm: insert %s: %w", m.table, mapError(ex, err))
		}
	}

	return nil
}

func insertLastID(ctx context.Context, ex database.Executor, q string, args []any, pk reflect.Value) error {
	res, err := ex.ExecContext(ctx, q, args...)
	if err != nil {
		return mapError(ex, err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return err
	}

	return setID(pk, id)
}

func setID(pk reflect.Value, id int64) error {
	switch {
	case pk.CanInt():
		pk.SetInt(id)
	case pk.CanUint():
		pk.SetUint(uint64(id)) //nolint:gosec // G115: AUTO_INCREMENT ids are positive
	default:
		return fmt.Errorf("auto-increment key of kind %s", pk.Kind())
	}

	return nil
}

// Update writes every column of model (except the primary key,
// created_at and orm:"readonly" columns) and refreshes updated_at. A model
// with SoftDeletes whose row is in the trash is not written: Update returns
// ErrNotFound (use Query.OnlyTrashed().Update to change a trashed row). It
// overwrites columns another writer changed since model was read; UpdateOnly
// writes just the columns it is given.
func Update[T any](ctx context.Context, ex database.Executor, model *T) error {
	return updateColumns(ctx, ex, model, nil)
}

// UpdateOnly writes only cols of model (validated against the model) and
// refreshes updated_at; the BeforeUpdate and AfterUpdate hooks run as in
// Update. It never writes the key, created_at or orm:"readonly" columns, and
// like Update it skips a trashed row (ErrNotFound).
func UpdateOnly[T any](ctx context.Context, ex database.Executor, model *T, cols ...string) error {
	if len(cols) == 0 {
		return errors.New("orm: UpdateOnly needs at least one column")
	}

	m := metaOf[T]()

	var fields []field

	for _, c := range cols {
		name, err := m.column(c)
		if err != nil {
			return err
		}

		col := name[strings.LastIndex(name, ".")+1:]

		f, ok := m.byColumn[col]
		if !ok || !writableOnUpdate(m, f) { // "*" is not a column

			return fmt.Errorf("orm: UpdateOnly cannot write %q on %s", c, m.table)
		}

		if !slices.ContainsFunc(fields, func(g field) bool { return g.column == f.column }) {
			fields = append(fields, f)
		}
	}

	// updated_at is refreshed on every write; Update has it among its columns.
	if f, ok := m.byColumn["updated_at"]; ok &&
		!slices.ContainsFunc(fields, func(g field) bool { return g.column == f.column }) {
		fields = append(fields, f)
	}

	return updateColumns(ctx, ex, model, fields)
}

// writableOnUpdate reports whether Update may write f.
func writableOnUpdate(m *meta, f field) bool {
	return !f.readonly && !slices.Contains(m.keys, f.column) && f.column != "created_at" && f.column != m.version
}

// updateColumns runs the UPDATE of one model by key: every writable column
// when only is nil, else the columns in only.
func updateColumns[T any](ctx context.Context, ex database.Executor, model *T, only []field) error {
	m := metaOf[T]()

	if err := checkDialect(ex); err != nil {
		return err
	}

	if err := hook(ctx, model, BeforeUpdater.BeforeUpdate); err != nil {
		return err
	}

	rv := reflect.ValueOf(model).Elem()
	setTime(rv, m, "updated_at", clockFrom(ctx), false)

	fields := only
	if fields == nil {
		for _, f := range m.fields {
			if writableOnUpdate(m, f) {
				fields = append(fields, f)
			}
		}
	}

	var (
		sets []string
		args []any
	)

	for _, f := range fields {
		v, err := bindValue(ex, m.table, f.column, rv.FieldByIndex(f.index).Interface())
		if err != nil {
			return err
		}

		sets = append(sets, ex.Dialect().Quote(f.column)+" = ?")
		args = append(args, v)
	}

	where := make([]string, len(m.keys))
	for i, k := range m.keys {
		where[i] = ex.Dialect().Quote(k) + " = ?"
		args = append(args, rv.FieldByIndex(m.byColumn[k].index).Interface())
	}

	// Optimistic lock: bump the counter and only match the version the
	// model was read with.
	var version reflect.Value

	if m.version != "" {
		version = rv.FieldByIndex(m.byColumn[m.version].index)
		vcol := ex.Dialect().Quote(m.version)
		sets = slices.Concat(sets, []string{vcol + " = " + vcol + " + 1"})
		where = slices.Concat(where, []string{vcol + " = ?"})
		args = append(args, version.Int())
	}

	q := "UPDATE " + ex.Dialect().Quote(m.table) + " SET " + strings.Join(sets, ", ") +
		" WHERE " + strings.Join(where, " AND ")
	if m.soft {
		q += " AND " + ex.Dialect().Quote("deleted_at") + " IS NULL"
	}

	res, err := ex.ExecContext(ctx, rebind(q, ex.Dialect()), args...)
	if err != nil {
		return fmt.Errorf("orm: update %s: %w", m.table, mapError(ex, err))
	}

	n, _ := res.RowsAffected()
	if n == 0 && m.version != "" {
		return staleOrMissing(ctx, ex, m, rv)
	}

	if err := oneRow(m, "update", n); err != nil {
		return err
	}

	if m.version != "" {
		version.SetInt(version.Int() + 1)
	}

	return hook(ctx, model, AfterUpdater.AfterUpdate)
}

// Delete removes model, or sets deleted_at when the model embeds
// SoftDeletes.
func Delete[T any](ctx context.Context, ex database.Executor, model *T) error {
	m := metaOf[T]()

	if err := checkDialect(ex); err != nil {
		return err
	}

	if err := hook(ctx, model, BeforeDeleter.BeforeDelete); err != nil {
		return err
	}

	rv := reflect.ValueOf(model).Elem()

	if m.soft {
		now := clockFrom(ctx)

		n, err := byKey(QueryOf[T](ex), rv).Update(ctx, Set{"deleted_at": now})
		if err != nil {
			return err
		}

		if err := oneRow(m, "delete", n); err != nil {
			return err
		}

		rv.FieldByIndex(m.byColumn["deleted_at"].index).
			Set(reflect.ValueOf(NullTime{sql.Null[time.Time]{V: now, Valid: true}}))

		return nil
	}

	return ForceDelete(ctx, ex, model)
}

// ForceDelete removes model even when it uses soft deletes.
func ForceDelete[T any](ctx context.Context, ex database.Executor, model *T) error {
	n, err := byKey(QueryOf[T](ex).WithTrashed(), reflect.ValueOf(model).Elem()).Delete(ctx)
	if err != nil {
		return err
	}

	return oneRow(metaOf[T](), "delete", n)
}

// Restore clears deleted_at on a soft-deleted model.
func Restore[T any](ctx context.Context, ex database.Executor, model *T) error {
	m := metaOf[T]()
	if !m.soft {
		return fmt.Errorf("orm: %s does not use soft deletes", m.table)
	}

	rv := reflect.ValueOf(model).Elem()

	n, err := byKey(QueryOf[T](ex).OnlyTrashed(), rv).Update(ctx, Set{"deleted_at": nil})
	if err != nil {
		return err
	}

	if err := oneRow(m, "restore", n); err != nil {
		return err
	}

	rv.FieldByIndex(m.byColumn["deleted_at"].index).Set(reflect.Zero(reflect.TypeFor[NullTime]()))

	return nil
}

// Set is a column → value map for bulk updates.
type Set map[string]any

// Delta is a Set value that adds to the column in the database instead of
// storing a value: Set{"attempts": orm.Incr(1)} runs
// "attempts = attempts + ?". The addition happens in one statement, so
// concurrent updates never lose a count. A NULL column stays NULL.
type Delta struct{ n int64 }

// Incr returns a [Delta] adding n to the column (n may be negative).
func Incr(n int64) Delta { return Delta{n} }

// Update sets columns on every matching row and returns the count.
// updated_at is refreshed unless set explicitly. A [Delta] value adds to
// the column. The count makes a conditional update an atomic claim: see
// the docs for "UPDATE ... WHERE status = 'queued'".
func (q Query[T]) Update(ctx context.Context, set Set) (int64, error) {
	if q.err != nil {
		return 0, q.err
	}

	if err := checkDialect(q.ex); err != nil {
		return 0, err
	}

	if err := q.limited("Update"); err != nil {
		return 0, err
	}

	if len(set) == 0 {
		return 0, errors.New("orm: Update needs at least one column")
	}

	if q.m.hasUpdated {
		if _, ok := set["updated_at"]; !ok {
			set = mapsClone(set)
			set["updated_at"] = clockFrom(ctx)
		}
	}

	keys := make([]string, 0, len(set))
	for k := range set {
		if _, err := q.m.column(k); err != nil {
			return 0, err
		}

		keys = append(keys, k)
	}

	slices.Sort(keys)

	sets := make([]string, len(keys))
	args := make([]any, 0, len(keys))

	for i, k := range keys {
		if d, ok := set[k].(Delta); ok {
			sets[i] = q.quote(k) + " = " + q.quote(k) + " + ?"
			args = append(args, d.n)

			continue
		}

		v, err := bindValue(q.ex, q.m.table, bareColumn(k), set[k])
		if err != nil {
			return 0, err
		}

		sets[i] = q.quote(k) + " = ?"
		args = append(args, v)
	}

	if v := q.m.version; v != "" {
		if _, ok := set[v]; !ok {
			sets = slices.Concat(sets, []string{q.quote(v) + " = " + q.quote(v) + " + 1"})
		}
	}

	where, wargs := q.whereSQL()
	query, err := renumber(
		"UPDATE "+q.quote(q.m.table)+" SET "+strings.Join(sets, ", ")+q.resolve(where),
		q.ex.Dialect(),
	)
	if err != nil {
		return 0, err
	}

	res, err := q.ex.ExecContext(ctx, query, append(args, wargs...)...)
	if err != nil {
		return 0, fmt.Errorf("orm: update %s: %w", q.m.table, mapError(q.ex, err))
	}

	return res.RowsAffected()
}

// limited reports a write that would silently ignore its row limit.
func (q Query[T]) limited(op string) error {
	if len(q.joins) > 0 || len(q.groups) > 0 {
		return fmt.Errorf("orm: %s does not support joins or grouping; filter with WhereHas or WhereInQuery", op)
	}

	if len(q.orders) > 0 || q.limit >= 0 || q.offset > 0 {
		return fmt.Errorf("orm: %s applies to every matching row; remove OrderBy, Limit and Offset", op)
	}

	return nil
}

// Delete removes every matching row (soft-deleting for SoftDeletes models
// unless WithTrashed/OnlyTrashed was used, which deletes for real) and
// returns the count.
func (q Query[T]) Delete(ctx context.Context) (int64, error) {
	if q.err != nil {
		return 0, q.err
	}

	if err := checkDialect(q.ex); err != nil {
		return 0, err
	}

	if err := q.limited("Delete"); err != nil {
		return 0, err
	}

	if q.m.soft && q.trashed == 0 {
		return q.Update(ctx, Set{"deleted_at": clockFrom(ctx)})
	}

	where, args := q.whereSQL()

	query, err := renumber("DELETE FROM "+q.quote(q.m.table)+q.resolve(where), q.ex.Dialect())
	if err != nil {
		return 0, err
	}

	res, err := q.ex.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("orm: delete %s: %w", q.m.table, mapError(q.ex, err))
	}

	return res.RowsAffected()
}

func mapsClone(s Set) Set {
	out := make(Set, len(s)+1)
	maps.Copy(out, s)

	return out
}

func setTime(rv reflect.Value, m *meta, col string, t time.Time, onlyZero bool) {
	f, ok := m.byColumn[col]
	if !ok || f.typ != reflect.TypeFor[time.Time]() {
		return
	}

	fv := rv.FieldByIndex(f.index)
	if onlyZero && !fv.IsZero() {
		return
	}

	fv.Set(reflect.ValueOf(t))
}

// ErrConflict is returned (wrapped) when a write violates a unique
// constraint; it reports HTTP status 409 so handlers answer Conflict.
var ErrConflict error = &conflictError{}

// ErrStale reports that the row changed since the model was read: Update or
// UpdateOnly on a model with an orm:"version" column matched no row at the
// version the struct holds, although the row exists. It answers HTTP 409.
var ErrStale error = &staleError{}

type staleError struct{}

func (*staleError) Error() string {
	return "The record was changed by someone else; reload it and try again."
}

// HTTPStatus implements errs.StatusCoder.
func (*staleError) HTTPStatus() int { return 409 }

func (*staleError) Is(target error) bool { _, ok := target.(*staleError); return ok }

// startVersion gives a new row of a model with an orm:"version" column its
// first version.
func startVersion(rv reflect.Value, m *meta) {
	if m.version == "" {
		return
	}

	if v := rv.FieldByIndex(m.byColumn[m.version].index); v.Int() == 0 {
		v.SetInt(1)
	}
}

// staleOrMissing tells apart the two reasons a versioned update matched no
// row: the row is gone (ErrNotFound) or its version moved on (ErrStale).
func staleOrMissing(ctx context.Context, ex database.Executor, m *meta, rv reflect.Value) error {
	d := ex.Dialect()

	where := make([]string, len(m.keys))
	args := make([]any, len(m.keys))

	for i, k := range m.keys {
		where[i] = d.Quote(k) + " = ?"
		args[i] = rv.FieldByIndex(m.byColumn[k].index).Interface()
	}

	q := "SELECT 1 FROM " + d.Quote(m.table) + " WHERE " + strings.Join(where, " AND ")
	if m.soft {
		q += " AND " + d.Quote("deleted_at") + " IS NULL"
	}

	var one int

	err := ex.QueryRowContext(database.WithPrimary(ctx), rebind(q, d), args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}

	if err != nil {
		return fmt.Errorf("orm: update %s: %w", m.table, err)
	}

	return ErrStale
}

type conflictError struct{ cause error }

func (e *conflictError) Error() string {
	if e.cause != nil {
		return "unique constraint violated: " + e.cause.Error()
	}

	return "unique constraint violated"
}

func (e *conflictError) Unwrap() error { return e.cause }

// HTTPStatus implements errs.StatusCoder.
func (*conflictError) HTTPStatus() int { return 409 }

func (*conflictError) Is(target error) bool { _, ok := target.(*conflictError); return ok }

// mapError converts a unique violation into ErrConflict. An executor that
// knows its driver (*database.DB, *database.Tx) decides by the driver's error
// code, never by the error text, which can carry a column value; a wrapped
// executor (a test double, a query counter) does not, so its errors are
// matched by the text the built-in drivers produce.
func mapError(ex database.Executor, err error) error {
	if u, ok := ex.(interface{ UniqueViolation(error) bool }); ok {
		if u.UniqueViolation(err) {
			return &conflictError{cause: err}
		}

		return err
	}

	return mapErrorText(err)
}

func mapErrorText(err error) error {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "unique constraint") || strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "constraint failed: unique") || strings.Contains(msg, "duplicate entry") {
		return &conflictError{cause: err}
	}

	return err
}

// JSON stores T as JSON text in one column.
type JSON[T any] struct {
	V T
}

// Value implements driver.Valuer. It disables HTML escaping so characters
// like <, > and & are stored literally (matching WhereJSONContains on MariaDB
// text-backed JSON columns).
func (j JSON[T]) Value() (driver.Value, error) {
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(j.V); err != nil {
		return nil, err
	}

	return strings.TrimSuffix(b.String(), "\n"), nil
}

// Scan implements sql.Scanner.
func (j *JSON[T]) Scan(src any) error {
	switch s := src.(type) {
	case nil:
		var zero T
		j.V = zero

		return nil
	case string:
		return json.Unmarshal([]byte(s), &j.V)
	case []byte:
		return json.Unmarshal(s, &j.V)
	default:
		return fmt.Errorf("orm: cannot scan %T into JSON", src)
	}
}

// MarshalJSON encodes the inner value.
func (j JSON[T]) MarshalJSON() ([]byte, error) { return json.Marshal(j.V) }

// UnmarshalJSON decodes into the inner value.
func (j *JSON[T]) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &j.V) }

// ErrKeyNotUnique reports that Update, Delete, ForceDelete or Restore
// matched more than one row by the model's primary key: the model declares
// fewer key columns than the table's key (declare CompositeKeyer). The rows
// were already written; inside a transaction, returning the error rolls
// them back.
var ErrKeyNotUnique = errors.New("orm: the primary key matched more than one row")

// byKey filters q on every primary key column of the model in rv.
func byKey[T any](q Query[T], rv reflect.Value) Query[T] {
	q = q.grouped()

	for _, k := range q.m.keys {
		q = q.Where(k, rv.FieldByIndex(q.m.byColumn[k].index).Interface())
	}

	return q
}

// oneRow maps the rows a single-model write affected to its error.
func oneRow(m *meta, op string, n int64) error {
	switch {
	case n == 0:
		return ErrNotFound
	case n > 1:
		return fmt.Errorf(
			"orm: %s %s matched %d rows by %s: %w",
			op,
			m.table,
			n,
			strings.Join(m.keys, ", "),
			ErrKeyNotUnique,
		)
	default:
		return nil
	}
}
