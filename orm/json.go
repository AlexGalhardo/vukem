package orm

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// WhereJSON compares the value at path inside a JSON column:
// WhereJSON("options", "language", "pt") or
// WhereJSON("options", "retries", ">=", 3). The operators are = != <> < <=
// > >=.
//
// path is a dot-separated list of object keys ("video.codec"), each of
// ASCII letters, digits, "_" or "-" and not starting with a digit or "-";
// "" is the whole document. Array positions cannot be addressed: use
// WhereJSONContains. The value is a string, a boolean, a number or nil, and
// the meaning is the same on every dialect:
//
//   - Types are strict: the number 1 does not equal the string "1", and
//     true does not equal "true". 1 equals 1.0.
//   - A nil value with = matches a missing key, a JSON null and a NULL
//     column; with != it matches any other value.
//   - != matches a value that is present, not null and not equal (a value of
//     another type is not equal). A missing key or a null never matches.
//   - < <= > >= compare numbers with numbers and strings with strings, byte
//     by byte, and match nothing else.
//
// Strings compare exactly: case and trailing spaces count.
func (q Query[T]) WhereJSON(col, path string, args ...any) Query[T] {
	return q.whereJSON(false, col, path, args)
}

// OrWhereJSON is WhereJSON joined with OR.
func (q Query[T]) OrWhereJSON(col, path string, args ...any) Query[T] {
	return q.whereJSON(true, col, path, args)
}

// WhereJSONContains keeps the rows whose JSON array at path holds value: a
// string, a boolean, a number or nil (a JSON null), with the types of
// WhereJSON. A path that is missing or holds something that is not an array
// matches nothing; "" is a column that holds an array itself.
func (q Query[T]) WhereJSONContains(col, path string, value any) Query[T] {
	return q.whereJSONContains(false, col, path, value)
}

// OrWhereJSONContains is WhereJSONContains joined with OR.
func (q Query[T]) OrWhereJSONContains(col, path string, value any) Query[T] {
	return q.whereJSONContains(true, col, path, value)
}

type jsonKind int

const (
	jsonNull jsonKind = iota
	jsonString
	jsonNumber
	jsonBool
)

// jsonValue is a scalar to compare with; v is a string, bool, int64, uint64
// or float64, and nil for jsonNull.
type jsonValue struct {
	v    any
	kind jsonKind
}

var jsonKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// jsonKeys splits a path into its keys. The allow-list is what makes a key
// safe to write into a quoted SQL literal (no quote, backslash or "?"), and
// a literal is what lets a database use an expression index on the path.
func jsonKeys(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}

	keys := strings.Split(path, ".")
	for _, k := range keys {
		if !jsonKeyRe.MatchString(k) {
			return nil, fmt.Errorf("orm: invalid JSON path %q: keys are letters, digits, _ and -, "+
				"separated by dots", path)
		}
	}

	return keys, nil
}

func jsonScalar(value any) (jsonValue, error) {
	if valuer, ok := value.(driver.Valuer); ok {
		if rv := reflect.ValueOf(value); rv.Kind() != reflect.Pointer || !rv.IsNil() {
			v, err := valuer.Value()
			if err != nil {
				return jsonValue{}, fmt.Errorf("orm: JSON value: %w", err)
			}

			value = v
		}
	}

	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return jsonValue{kind: jsonNull}, nil
		}

		rv = rv.Elem()
	}

	switch rv.Kind() {
	case reflect.Invalid:
		return jsonValue{kind: jsonNull}, nil
	case reflect.String:
		if !utf8.ValidString(rv.String()) {
			return jsonValue{}, errors.New("orm: JSON strings must be valid UTF-8")
		}

		return jsonValue{kind: jsonString, v: rv.String()}, nil
	case reflect.Bool:
		return jsonValue{kind: jsonBool, v: rv.Bool()}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return jsonValue{kind: jsonNumber, v: rv.Int()}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return jsonValue{kind: jsonNumber, v: rv.Uint()}, nil
	case reflect.Float32, reflect.Float64:
		return jsonFloat(rv.Float(), rv.Type().Bits())
	default:
		kind := rv.Type().String()
		if rv.Type() == reflect.TypeFor[time.Time]() {
			kind = "time.Time (format it as the document stores it)"
		}

		return jsonValue{}, fmt.Errorf(
			"orm: a JSON comparison needs a scalar (string, bool, number or nil), not %s", kind,
		)
	}
}

// jsonFloat keeps the shortest form of the number, so float32(0.1) still
// equals the 0.1 written in the document.
func jsonFloat(f float64, bits int) (jsonValue, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return jsonValue{}, fmt.Errorf("orm: %v is not a JSON number", f)
	}

	short, err := strconv.ParseFloat(strconv.FormatFloat(f, 'g', -1, bits), 64)
	if err != nil {
		return jsonValue{}, fmt.Errorf("orm: JSON number: %w", err)
	}

	return jsonValue{kind: jsonNumber, v: short}, nil
}

// encode is the JSON text of the value, without HTML escaping.
func (v jsonValue) encode() (string, error) {
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(v.v); err != nil {
		return "", fmt.Errorf("orm: JSON value: %w", err)
	}

	return strings.TrimSuffix(b.String(), "\n"), nil
}

// jsonTarget is the path of one JSON column of a query.
type jsonTarget struct {
	family string
	col    string // the column, as q.tok writes it
	full   string // the column with its table, for a correlated subquery
	keys   []string
}

func (q Query[T]) jsonTarget(colName, path string) (jsonTarget, error) {
	if q.ex == nil {
		return jsonTarget{}, errors.New(
			"orm: JSON predicates need the executor's dialect; build the query with QueryOf",
		)
	}

	if err := checkDialect(q.ex); err != nil {
		return jsonTarget{}, err
	}

	col, err := q.column(colName)
	if err != nil {
		return jsonTarget{}, err
	}

	if col == "*" {
		return jsonTarget{}, errors.New("orm: a JSON predicate needs a column")
	}

	if err := q.checkPlain(col); err != nil {
		return jsonTarget{}, fmt.Errorf("orm: JSON predicate on encrypted column %q", col)
	}

	keys, err := jsonKeys(path)
	if err != nil {
		return jsonTarget{}, err
	}

	full := col
	if !strings.Contains(full, ".") {
		full = q.m.table + "." + full
	}

	return jsonTarget{family: capsOf(q.ex).Family, col: q.tok(col), full: q.quote(full), keys: keys}, nil
}

// path is the SQLite and MySQL path literal: '$."a"."b"'.
func (t jsonTarget) path() string {
	var b strings.Builder

	b.WriteString("'$")

	for _, k := range t.keys {
		b.WriteString(`."` + k + `"`)
	}

	b.WriteString("'")

	return b.String()
}

// pgPath calls fn with the keys of the path as literals.
func (t jsonTarget) pgPath(fn string) string {
	return fn + "(" + t.col + "::jsonb, '" + strings.Join(t.keys, "', '") + "')"
}

// node is the JSON value at the path.
func (t jsonTarget) node() string {
	switch t.family {
	case "postgres":
		if len(t.keys) == 0 {
			return t.col + "::jsonb"
		}

		return t.pgPath("jsonb_extract_path")
	case "mysql":
		return "JSON_EXTRACT(" + t.col + ", " + t.path() + ")"
	default:
		return "json_extract(" + t.col + ", " + t.path() + ")"
	}
}

// typeOf is the SQL that names the JSON type at the path: NULL when the path
// is missing.
func (t jsonTarget) typeOf() string {
	switch t.family {
	case "postgres":
		return "jsonb_typeof(" + t.node() + ")"
	case "mysql":
		return "JSON_TYPE(" + t.node() + ")"
	default:
		return "json_type(" + t.col + ", " + t.path() + ")"
	}
}

func (t jsonTarget) nullType() string {
	if t.family == "mysql" {
		return "'NULL'"
	}

	return "'null'"
}

// isNull matches a missing path or a JSON null; not, everything else.
func (t jsonTarget) isNull(not bool) string {
	op := " = "
	if not {
		op = " <> "
	}

	return "COALESCE(" + t.typeOf() + ", " + t.nullType() + ")" + op + t.nullType()
}

// compare is "path op value" for a value that is not nil.
func (t jsonTarget) compare(op string, v jsonValue) (string, []any, error) {
	switch t.family {
	case "postgres":
		return t.comparePostgres(op, v)
	case "mysql":
		frag, args := t.compareMySQL(op, v)
		return frag, args, nil
	default:
		frag, args := t.compareSQLite(op, v)
		return frag, args, nil
	}
}

func (t jsonTarget) compareSQLite(op string, v jsonValue) (string, []any) {
	switch v.kind {
	case jsonString:
		return t.typeOf() + " = 'text' AND " + t.node() + " " + op + " ?", []any{v.v}
	case jsonBool:
		// The second term is what an expression index on the path serves.
		if v.v == true {
			return t.typeOf() + " = 'true' AND " + t.node() + " = 1", nil
		}

		return t.typeOf() + " = 'false' AND " + t.node() + " = 0", nil
	default:
		return t.typeOf() + " IN ('integer', 'real') AND " + t.node() + " " + op + " ?", []any{v.v}
	}
}

func (t jsonTarget) comparePostgres(op string, v jsonValue) (string, []any, error) {
	// jsonb equality is already strict about types; ordering is not.
	if op != "=" && v.kind == jsonString {
		text := t.col + "::jsonb #>> '{}'"
		if len(t.keys) > 0 {
			text = t.pgPath("jsonb_extract_path_text")
		}

		return t.typeOf() + " = 'string' AND " + text + ` COLLATE "C" ` + op + " ?", []any{v.v}, nil
	}

	enc, err := v.encode()
	if err != nil {
		return "", nil, err
	}

	frag := t.node() + " " + op + " ?::jsonb"
	if op != "=" {
		frag = t.typeOf() + " = 'number' AND " + frag
	}

	return frag, []any{enc}, nil
}

func (t jsonTarget) compareMySQL(op string, v jsonValue) (string, []any) {
	text := "JSON_UNQUOTE(" + t.node() + ")"

	switch v.kind {
	case jsonString:
		// The column's collation pads trailing spaces, so the bytes are
		// compared too; the plain "=" is what an index on the path serves.
		binary := "CAST(" + text + " AS BINARY) " + op + " ?"
		if op != "=" {
			return t.typeOf() + " = 'STRING' AND " + binary, []any{v.v}
		}

		return t.typeOf() + " = 'STRING' AND " + text + " = ? AND " + binary, []any{v.v, v.v}
	case jsonBool:
		return t.typeOf() + " = 'BOOLEAN' AND " + text + " = '" + strconv.FormatBool(v.v == true) + "'", nil
	default:
		return t.typeOf() + " IN ('INTEGER', 'UNSIGNED INTEGER', 'DOUBLE', 'DECIMAL') AND " +
			t.node() + " " + op + " ?", []any{v.v}
	}
}

func (q Query[T]) whereJSON(or bool, colName, path string, args []any) Query[T] {
	t, err := q.jsonTarget(colName, path)
	if err != nil {
		return q.fail(err)
	}

	op, raw := "=", any(nil)

	switch len(args) {
	case 1:
		raw = args[0]
	case 2:
		s, ok := args[0].(string)
		if !ok || !joinOperators[s] {
			return q.fail(fmt.Errorf("orm: invalid operator %v in WhereJSON (use = != <> < <= > >=)", args[0]))
		}

		op, raw = s, args[1]
	default:
		return q.fail(fmt.Errorf("orm: WhereJSON(%q, %q) needs 1 or 2 arguments", colName, path))
	}

	v, err := jsonScalar(raw)
	if err != nil {
		return q.fail(err)
	}

	negate := op == "!=" || op == "<>"
	ordering := !negate && op != "="

	switch {
	case ordering && v.kind != jsonString && v.kind != jsonNumber:
		return q.fail(fmt.Errorf("orm: WhereJSON %q orders numbers and strings only", op))
	case v.kind == jsonNull:
		return q.addCond(or, "("+t.isNull(negate)+")")
	}

	cmpOp := op
	if negate {
		cmpOp = "="
	}

	frag, fargs, err := t.compare(cmpOp, v)
	if err != nil {
		return q.fail(err)
	}

	if negate {
		// A missing path has a NULL type, so the first term excludes it.
		frag = t.typeOf() + " <> " + t.nullType() + " AND NOT (" + frag + ")"
	}

	return q.addCond(or, "("+frag+")", fargs...)
}

func (q Query[T]) whereJSONContains(or bool, colName, path string, value any) Query[T] {
	t, err := q.jsonTarget(colName, path)
	if err != nil {
		return q.fail(err)
	}

	v, err := jsonScalar(value)
	if err != nil {
		return q.fail(err)
	}

	enc, err := v.encode()
	if err != nil {
		return q.fail(err)
	}

	switch t.family {
	case "postgres":
		return q.addCond(or, "("+t.typeOf()+" = 'array' AND "+t.node()+" @> ?::jsonb)", "["+enc+"]")
	case "mysql":
		return q.addCond(or, "("+t.typeOf()+" = 'ARRAY' AND JSON_CONTAINS("+t.node()+", ?))", enc)
	}

	// json_each's own "type" and "value" columns shadow the model's, which is
	// why the column is written with its table.
	var (
		element string
		args    []any
	)

	switch v.kind {
	case jsonNull:
		element = "type = 'null'"
	case jsonBool:
		element = "type = '" + strconv.FormatBool(v.v == true) + "'"
	case jsonString:
		element, args = "type = 'text' AND value = ?", []any{v.v}
	default:
		element, args = "type IN ('integer', 'real') AND value = ?", []any{v.v}
	}

	return q.addCond(or, "("+t.typeOf()+" = 'array' AND EXISTS (SELECT 1 FROM json_each("+t.full+", "+
		t.path()+") WHERE "+element+"))", args...)
}
