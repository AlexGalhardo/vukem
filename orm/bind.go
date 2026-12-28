package orm

import (
	"context"
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/ulid"
)

// ParamReader reads a route parameter and its request context. *web.Ctx
// satisfies it directly so handlers can pass c without orm importing web.
type ParamReader interface {
	Context() context.Context
	Param(name string) string
}

// BindOption configures [FromParam] and [Query.FromParam].
type BindOption func(*bindConfig)

type bindConfig struct {
	col         string
	requireULID bool
}

// ByColumn looks up the model by column col instead of its primary key
// (for example, orm.ByColumn("slug")). col is validated against the model's
// columns.
func ByColumn(col string) BindOption {
	return func(c *bindConfig) { c.col = col }
}

// AsULID requires the route parameter to be a valid 26-character ULID
// ([ulid.Valid]); an invalid value returns [ErrNotFound] without querying
// the database. A string field tagged `orm:"ulid"` enforces this
// automatically without passing AsULID.
func AsULID() BindOption {
	return func(c *bindConfig) { c.requireULID = true }
}

var textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()

// FromParam loads the model T identified by route parameter name from ex.
// By default it looks up T's single-column primary key; pass [ByColumn] to
// look up another column.
//
// When the parameter is empty or does not fit the column's Go type (signed
// or unsigned integer, [encoding.TextUnmarshaler] such as uuid.UUID, or a
// ULID via `orm:"ulid"` or [AsULID]), FromParam returns [ErrNotFound]
// without querying the database. For scoped lookups (tenancy, ownership,
// soft deletes, eager loading), use [Query.FromParam] on a scoped [Query].
func FromParam[T any](p ParamReader, ex database.Executor, name string, opts ...BindOption) (T, error) {
	return QueryOf[T](ex).FromParam(p, name, opts...)
}

// FromParam loads the single row matching the scoped query q and route
// parameter name. Tenancy, ownership, soft-delete and eager-load modifiers
// already on q stay in force, and any OR clauses on q are parenthesized so
// they cannot bypass the parameter filter.
//
// When the parameter is empty or does not match the lookup column's Go type
// (integer, [encoding.TextUnmarshaler] such as uuid.UUID, or ULID via
// `orm:"ulid"` or [AsULID]), FromParam returns [ErrNotFound] without
// hitting the database. Composite-key models are refused unless [ByColumn]
// names a single column.
func (q Query[T]) FromParam(p ParamReader, name string, opts ...BindOption) (T, error) {
	var zero T

	if q.err != nil {
		return zero, q.err
	}

	if p == nil {
		return zero, errors.New("orm: FromParam requires a non-nil ParamReader")
	}

	var cfg bindConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	col, plainCol, err := q.bindColumn(cfg.col)
	if err != nil {
		return zero, err
	}

	fd := q.m.byColumn[plainCol]

	val, ok := parseParamValue(p.Param(name), fd, cfg.requireULID)
	if !ok {
		return zero, ErrNotFound
	}

	return q.grouped().Where(col, val).First(p.Context())
}

func (q Query[T]) bindColumn(override string) (col, plain string, err error) {
	if override == "" {
		if err := q.m.singleKey("FromParam"); err != nil {
			return "", "", err
		}

		return q.m.pk, q.m.pk, nil
	}

	if override == "*" {
		return "", "", fmt.Errorf("orm: FromParam column cannot be %q", override)
	}

	col, err = q.m.column(override)
	if err != nil {
		return "", "", err
	}

	plain = col
	if _, after, ok := strings.Cut(col, "."); ok {
		plain = after
	}

	return col, plain, nil
}

// parseParamValue validates and converts a route parameter string to match
// fd's Go type so malformed keys return ErrNotFound without hitting the DB.
func parseParamValue(raw string, fd field, requireULID bool) (any, bool) {
	if raw == "" {
		return nil, false
	}

	if requireULID || fd.ulid {
		if !ulid.Valid(raw) {
			return nil, false
		}

		if fd.typ.Kind() == reflect.String {
			v := reflect.New(fd.typ).Elem()
			v.SetString(raw)

			return v.Interface(), true
		}

		return raw, true
	}

	typ := fd.typ
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	if reflect.PointerTo(typ).Implements(textUnmarshalerType) {
		ptr := reflect.New(typ)

		u, ok := reflect.TypeAssert[encoding.TextUnmarshaler](ptr)
		if !ok {
			return nil, false
		}

		if err := u.UnmarshalText([]byte(raw)); err != nil {
			return nil, false
		}

		return ptr.Elem().Interface(), true
	}

	switch typ.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(raw, 10, typ.Bits())
		if err != nil {
			return nil, false
		}

		v := reflect.New(typ).Elem()
		v.SetInt(n)

		return v.Interface(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(raw, 10, typ.Bits())
		if err != nil {
			return nil, false
		}

		v := reflect.New(typ).Elem()
		v.SetUint(n)

		return v.Interface(), true
	case reflect.String:
		v := reflect.New(typ).Elem()
		v.SetString(raw)

		return v.Interface(), true
	default:
		return raw, true
	}
}
