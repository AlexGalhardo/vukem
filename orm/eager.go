package orm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/AlexGalhardo/vukem/database"
)

// eagerSource is where one eager-loading statement takes the related rows,
// and the key of the parent of each, from.
type eagerSource struct {
	model reflect.Type // the related model
	from  string       // FROM clause; "?" for the parents' keys
	in    string       // condition on the keys, when from does not hold them
	on    string       // the parent's key, as the statement names it
	// extraCond is an optional fixed predicate appended to WHERE (for example
	// the morph type check), with extraArgs bound right after the parent keys.
	extraCond string
	extraArgs []any
	// Exactly one of the two says how to read the parent's key from a row:
	// from a field of the related model, or from the vukem_parent column of
	// a link table, scanned into the Go type of the parent's key.
	field   *field
	keyType reflect.Type
}

// parentColumn is the extra column a linked source selects.
const parentColumn = "vukem_parent"

// keyedSource reads the rows of rm whose column col is one of n keys.
func keyedSource(d database.Dialect, rm *meta, col string, n int) eagerSource {
	return eagerSource{
		model: rm.typ,
		from:  d.Quote(rm.table),
		in:    d.Quote(col) + " IN (" + marks(n) + ")",
		on:    d.Quote(col),
	}
}

// linkedSource reads the rows of rm tied to their parents by link, a SELECT
// of vukem_parent and vukem_child, where vukem_child matches the column col
// of rm. The derived table exposes nothing else, so the unqualified columns
// of a restriction stay rm's.
func linkedSource(d database.Dialect, rm *meta, col, link string, keyType reflect.Type) eagerSource {
	return eagerSource{
		model: rm.typ,
		from: d.Quote(rm.table) + " INNER JOIN (" + link + ") AS vukem_link ON vukem_link.vukem_child = " +
			d.Quote(rm.table+"."+col),
		on:      parentColumn,
		keyType: keyType,
	}
}

// pivotSource links the two sides of a many-to-many relation for n parents.
func pivotSource(d database.Dialect, rm *meta, rel relation, n int) eagerSource {
	link := "SELECT " + d.Quote(rel.fk) + " AS " + parentColumn + ", " + d.Quote(rel.rk) + " AS vukem_child FROM " +
		d.Quote(rel.pivot) + " WHERE " + d.Quote(rel.fk) + " IN (" + marks(n) + ")"

	return linkedSource(d, rm, rm.pk, link, nil)
}

// eagerSQL renders the statement of an eager load with "?" placeholders, the
// keys first, and returns the arguments of the restriction. A limit per
// parent ranks the rows that pass every filter with ROW_NUMBER, ties broken
// by the primary key.
func eagerSQL(d database.Dialect, rm *meta, src eagerSource, spec *withSpec) (string, []any) {
	cols := make([]string, len(rm.fields), len(rm.fields)+1)
	for i, f := range rm.fields {
		cols[i] = d.Quote(f.column)
	}

	if src.field == nil && src.in == "" {
		cols = append(cols, parentColumn)
	}

	list := strings.Join(cols, ", ")

	var conds []string

	if src.in != "" {
		conds = append(conds, src.in)
	}

	if src.extraCond != "" {
		conds = append(conds, src.extraCond)
	}

	filter, args := spec.filter(d, rm)

	conds = append(conds, filter...)

	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}

	var orders []string
	if spec != nil {
		orders = spec.orders
	}

	if spec == nil || spec.limitPer == 0 {
		if len(orders) == 0 {
			orders = []string{d.Quote(rm.pk)}
		}

		return "SELECT " + list + " FROM " + src.from + where + " ORDER BY " + strings.Join(orders, ", "), args
	}

	orders = slices.Clone(orders)
	for _, k := range rm.keys {
		orders = append(orders, d.Quote(k))
	}

	return "SELECT " + list + " FROM (SELECT " + list + ", ROW_NUMBER() OVER (PARTITION BY " + src.on +
		" ORDER BY " + strings.Join(orders, ", ") + ") AS vukem_row FROM " + src.from + where +
		") AS vukem_ranked WHERE vukem_row <= " + strconv.Itoa(spec.limitPer) + " ORDER BY vukem_row", args
}

// selectEager returns the rows of rm that src finds for keys, grouped by the
// parent's key, each group in the order the statement returned it, and the
// parents' keys in the order they first appeared. Soft-deleted rows are
// excluded unless the restriction says otherwise.
func selectEager(
	ctx context.Context, ex database.Executor, rm *meta, keys []any, spec *withSpec, source func(n int) eagerSource,
) (map[any][]reflect.Value, []any, error) {
	out := map[any][]reflect.Value{}

	var order []any

	d := ex.Dialect()

	for chunk := range slices.Chunk(keys, eagerChunk) {
		src := source(len(chunk))
		if err := selectEagerChunk(ctx, ex, d, rm, chunk, spec, src, out, &order); err != nil {
			return nil, nil, err
		}
	}

	return out, order, nil
}

func selectEagerChunk(
	ctx context.Context, ex database.Executor, d database.Dialect, rm *meta, chunk []any, spec *withSpec,
	src eagerSource, out map[any][]reflect.Value, order *[]any,
) error {
	q, extra := eagerSQL(d, rm, src, spec)
	args := slices.Concat(chunk, src.extraArgs, extra)

	var (
		scan   func(*sql.Rows, reflect.Value) error
		parent reflect.Value
	)

	return eachRow(ctx, ex, rebind(q, d), args, func(rows *sql.Rows) error {
		if scan == nil {
			var err error
			if scan, parent, err = initEagerScanner(rows, ex, rm, src); err != nil {
				return err
			}
		}

		v := reflect.New(rm.typ).Elem()
		if err := scan(rows, v); err != nil {
			return err
		}

		if k, ok := eagerParentKey(src, v, parent); ok {
			if len(out[k]) == 0 {
				*order = append(*order, k)
			}

			out[k] = append(out[k], v)
		}

		return nil
	})
}

func initEagerScanner(
	rows *sql.Rows, ex database.Executor, rm *meta, src eagerSource,
) (func(*sql.Rows, reflect.Value) error, reflect.Value, error) {
	var (
		dest   map[string]any
		parent reflect.Value
	)

	if src.field == nil {
		parent = reflect.New(cmpType(src.keyType))
		dest = map[string]any{parentColumn: parent.Interface()}
	}

	scan, err := rm.scannerWith(rows, ex, dest)

	return scan, parent, err
}

func eagerParentKey(src eagerSource, v, parent reflect.Value) (any, bool) {
	if src.field != nil {
		return keyOf(v.FieldByIndex(src.field.index))
	}

	k, ok := keyOf(parent.Elem())
	if src.keyType == nil {
		k = normKey(k)
	}

	return k, ok
}

// cmpType is t, or any when the parent's key has no type of its own.
func cmpType(t reflect.Type) reflect.Type {
	if t == nil {
		return reflect.TypeFor[any]()
	}

	return t
}

// loadLinked loads a relation whose rows are tied to their parents through
// another table: one statement, whatever the number of parents.
func loadLinked(
	ctx context.Context, ex database.Executor, items []reflect.Value, rel relation, rm *meta, local field,
	spec *withSpec, source func(n int) eagerSource,
) error {
	keys := make([]any, 0, len(items))
	for i := range items {
		if k, ok := keyOf(items[i].FieldByIndex(local.index)); ok {
			keys = append(keys, k)
		}
	}

	byKey, _, err := selectEager(ctx, ex, rm, uniq(keys), spec, func(n int) eagerSource {
		src := source(n)
		src.keyType = local.typ

		return src
	})
	if err != nil {
		return err
	}

	for i := range items {
		var vals []reflect.Value
		if k, ok := keyOf(items[i].FieldByIndex(local.index)); ok {
			vals = byKey[k]
		}

		setRelation(items[i], rel, vals)
	}

	return nil
}

// LimitPer keeps the first n rows of each parent in an eager load, in the
// order of the query:
//
//	orm.QueryOf[Post](db).WithWhere("Comments", func(q orm.Query[Comment]) orm.Query[Comment] {
//		return q.OrderBy("created_at", orm.Desc).LimitPer(3)
//	})
//
// It needs OrderBy, and ties are broken by the primary key. It works only on
// the query WithWhere passes to its function, for HasMany, ManyToMany,
// HasManyThrough and MorphMany relations; anywhere else it is an error. The
// database needs window functions (database.Capabilities.WindowFunctions).
func (q Query[T]) LimitPer(n int) Query[T] {
	if !q.eager {
		return q.fail(errors.New("orm: LimitPer works only inside WithWhere; use Limit for a whole query"))
	}

	if n < 1 {
		return q.fail(fmt.Errorf("orm: LimitPer(%d): the limit must be at least 1", n))
	}

	q.limitPer = n

	return q
}

// checkLimitPer validates the LimitPer of a WithWhere restriction.
func checkLimitPer(ex database.Executor, rel relation, orders, limit int) error {
	switch {
	case limit == 0:
		return nil
	case !rel.countable():
		return fmt.Errorf("orm: LimitPer needs a to-many relation, not %s", rel.name)
	case orders == 0:
		return fmt.Errorf("orm: LimitPer on %s needs OrderBy: without an order there is no first row", rel.name)
	case ex == nil || !capsOf(ex).WindowFunctions:
		return errors.New("orm: LimitPer needs window functions, which this dialect does not report " +
			"(database.Capabilities.WindowFunctions)")
	}

	return nil
}
