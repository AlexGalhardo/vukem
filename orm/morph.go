package orm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/AlexGalhardo/vukem/database"
)

// Morpher gives a parent model the stable type name stored in a polymorphic
// relation's type column (for example "post" or "video"). Never rely on the Go
// struct name, which changes on rename or package move.
type Morpher interface {
	MorphName() string
}

// MorphMany is a polymorphic one-to-many relation: Post.Comments and
// Video.Comments both target comments via a shared (type, id) column pair.
// Declare both columns in the tag:
//
//	Comments orm.MorphMany[Comment] `json:"comments,omitzero" orm:"type:commentable_type,fk:commentable_id"`
//
// The parent model must implement [Morpher] with a non-empty MorphName().
type MorphMany[T any] struct {
	items  []T
	loaded bool
}

// MorphOne is the single-row counterpart of [MorphMany], such as an avatar or
// cover image shared across several parent models.
type MorphOne[T any] struct {
	v      *T
	loaded bool
}

func (MorphMany[T]) relKind() relKind          { return relMorphMany }
func (MorphMany[T]) relatedType() reflect.Type { return reflect.TypeFor[T]() }
func (MorphOne[T]) relKind() relKind           { return relMorphOne }
func (MorphOne[T]) relatedType() reflect.Type  { return reflect.TypeFor[T]() }

// Get returns the related models or ErrNotLoaded.
func (r MorphMany[T]) Get() ([]T, error) { return many(r.items, r.loaded) }

// Get returns the related model (nil when none) or ErrNotLoaded.
func (r MorphOne[T]) Get() (*T, error) { return one(r.v, r.loaded) }

// Loaded reports whether the relation was eager loaded.
func (r MorphMany[T]) Loaded() bool { return r.loaded }

// Loaded reports whether the relation was eager loaded.
func (r MorphOne[T]) Loaded() bool { return r.loaded }

// IsZero makes `json:",omitzero"` drop relations that were not loaded.
func (r MorphMany[T]) IsZero() bool { return !r.loaded }

// IsZero makes `json:",omitzero"` drop relations that were not loaded.
func (r MorphOne[T]) IsZero() bool { return !r.loaded }

// MarshalJSON encodes the related models ([] when loaded and empty).
func (r MorphMany[T]) MarshalJSON() ([]byte, error) { return marshalMany(r.items, r.loaded) }

// MarshalJSON encodes the related model (null when none or not loaded).
func (r MorphOne[T]) MarshalJSON() ([]byte, error) { return json.Marshal(r.v) }

func (r *MorphMany[T]) setLoaded(vs []reflect.Value) { r.items, r.loaded = all[T](vs), true }
func (r *MorphOne[T]) setLoaded(vs []reflect.Value)  { r.v, r.loaded = first[T](vs), true }

func (r *MorphMany[T]) loadedItems() []reflect.Value { return sliceItems(r.items) }
func (r *MorphOne[T]) loadedItems() []reflect.Value  { return ptrItem(r.v) }

func (r relation) isMorph() bool { return r.kind == relMorphOne || r.kind == relMorphMany }

func morphNameOf(rt reflect.Type) (string, bool) {
	if m, ok := reflect.TypeAssert[Morpher](reflect.New(rt)); ok {
		return m.MorphName(), true
	}

	return "", false
}

// checkMorph panics on a polymorphic relation of rt whose parent lacks a
// non-empty MorphName() or whose type/fk columns are missing on the related
// model.
func checkMorph(rt reflect.Type, r relation) {
	if r.related.Kind() != reflect.Struct {
		panic(fmt.Sprintf("orm: %s.%s relates structs only", rt, r.name))
	}

	name, ok := morphNameOf(rt)
	if !ok {
		panic(fmt.Sprintf("orm: %s.%s requires %s to implement orm.Morpher (MorphName() string)", rt, r.name, rt))
	}

	if strings.TrimSpace(name) == "" {
		panic(fmt.Sprintf("orm: %s.MorphName() returned an empty string", rt))
	}

	if r.morphType == "" || r.fk == "" {
		panic(fmt.Sprintf(
			"orm: %s.%s requires both type and fk in the orm tag (e.g. `orm:\"type:owner_type,fk:owner_id\"`)",
			rt, r.name,
		))
	}

	cols := columnNames(r.related)
	if !cols[r.morphType] {
		panic(fmt.Sprintf("orm: %s.%s needs morph type column %q on %s", rt, r.name, r.morphType, r.related))
	}

	if !cols[r.fk] {
		panic(fmt.Sprintf("orm: %s.%s needs foreign key column %q on %s", rt, r.name, r.fk, r.related))
	}
}

func morphSource(d database.Dialect, rm *meta, rel relation, n int) eagerSource {
	src := keyedSource(d, rm, rel.fk, n)
	src.extraCond = d.Quote(rel.morphType) + " = ?"
	src.extraArgs = []any{rel.morphName}

	return src
}

// loadMorph eager-loads a MorphOne or MorphMany relation on the shared loader.
func loadMorph(
	ctx context.Context, ex database.Executor, items []reflect.Value, rel relation, rm *meta,
	local field, spec *withSpec,
) error {
	keys := make([]any, 0, len(items))
	for i := range items {
		if k, ok := keyOf(items[i].FieldByIndex(local.index)); ok {
			keys = append(keys, k)
		}
	}

	var byKey map[any][]reflect.Value

	if len(keys) > 0 {
		f, ok := rm.byColumn[rel.fk]
		if !ok {
			return fmt.Errorf("%s has no column %q", rm.table, rel.fk)
		}

		var err error

		byKey, _, err = selectEager(ctx, ex, rm, uniq(keys), spec, func(n int) eagerSource {
			src := morphSource(ex.Dialect(), rm, rel, n)
			src.field = &f

			return src
		})
		if err != nil {
			return err
		}
	}

	for i := range items {
		item := items[i]

		var vals []reflect.Value
		if k, ok := keyOf(item.FieldByIndex(local.index)); ok {
			vals = byKey[k]
		}

		setRelation(item, rel, vals)
	}

	return nil
}

// ErrMorphType is returned by [MorphParent] when a child row's morph type
// column is empty, unknown, or does not match the requested parent model's
// [Morpher.MorphName].
var ErrMorphType = errors.New("orm: morph type does not match parent model")

// MorphOption configures [MorphParent].
type MorphOption func(*morphConfig)

type morphConfig struct {
	relation string
	typeCol  string
	fkCol    string
}

// MorphRelation selects the morph relation field on P when P declares more
// than one polymorphic relation targeting the same child model.
func MorphRelation(name string) MorphOption {
	return func(c *morphConfig) { c.relation = name }
}

// MorphColumns names the morph type and foreign-key columns on the child model
// directly (for example when P does not declare a MorphMany/MorphOne field
// targeting the child). Both columns are validated against the child model.
func MorphColumns(typeCol, fkCol string) MorphOption {
	return func(c *morphConfig) { c.typeCol, c.fkCol = typeCol, fkCol }
}

// MorphParent loads the parent model P of child (struct value or non-nil
// pointer to a struct). P must implement [Morpher] with a non-empty
// MorphName() and have a single-column primary key.
//
// By default MorphParent reads the type and foreign-key column names from P's
// single [MorphMany] or [MorphOne] relation targeting child's type; pass
// [MorphRelation] when P declares several morph relations to the same child
// type, or [MorphColumns] to name the columns on child explicitly.
//
// MorphParent fails closed: when child's morph type column is empty or does
// not match P.MorphName(), it returns an error wrapping [ErrMorphType] without
// querying the database.
func MorphParent[P any](ctx context.Context, ex database.Executor, child any, opts ...MorphOption) (P, error) {
	var zero P

	cv, err := unwrapMorphChild(child)
	if err != nil {
		return zero, err
	}

	pm := metaOf[P]()
	if err := pm.singleKey("MorphParent"); err != nil {
		return zero, err
	}

	wantType, ok := morphNameOf(pm.typ)
	if !ok || strings.TrimSpace(wantType) == "" {
		return zero, fmt.Errorf("orm: MorphParent: %s must implement orm.Morpher with a non-empty MorphName()", pm.typ)
	}

	var cfg morphConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	cm := metaOfType(cv.Type())

	typeCol, fkCol, err := resolveMorphColumns(pm, cm, cfg)
	if err != nil {
		return zero, err
	}

	gotType, err := morphTypeValue(cv, cm.byColumn[typeCol])
	if err != nil {
		return zero, err
	}

	if gotType == "" || gotType != wantType {
		return zero, fmt.Errorf("%w: got %q, want %q", ErrMorphType, gotType, wantType)
	}

	key, ok := keyOf(cv.FieldByIndex(cm.byColumn[fkCol].index))
	if !ok {
		return zero, ErrNotFound
	}

	return QueryOf[P](ex).Find(ctx, key)
}

func unwrapMorphChild(child any) (reflect.Value, error) {
	if child == nil {
		return reflect.Value{}, errors.New("orm: MorphParent requires a non-nil child model")
	}

	v := reflect.ValueOf(child)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, errors.New("orm: MorphParent requires a non-nil child model")
		}

		v = v.Elem()
	}

	if v.Kind() != reflect.Struct {
		return reflect.Value{}, fmt.Errorf("orm: MorphParent requires a struct child model, got %s", v.Type())
	}

	return v, nil
}

func resolveMorphColumns(pm, cm *meta, cfg morphConfig) (typeCol, fkCol string, err error) {
	if cfg.typeCol != "" || cfg.fkCol != "" {
		if cfg.typeCol == "" || cfg.fkCol == "" {
			return "", "", errors.New("orm: MorphColumns requires both type and fk column names")
		}

		if _, ok := cm.byColumn[cfg.typeCol]; !ok {
			return "", "", fmt.Errorf("orm: %s has no column %q", cm.typ.Name(), cfg.typeCol)
		}

		if _, ok := cm.byColumn[cfg.fkCol]; !ok {
			return "", "", fmt.Errorf("orm: %s has no column %q", cm.typ.Name(), cfg.fkCol)
		}

		return cfg.typeCol, cfg.fkCol, nil
	}

	if cfg.relation != "" {
		rel, ok := pm.relations[cfg.relation]
		if !ok || !rel.isMorph() {
			return "", "", fmt.Errorf("orm: %s has no polymorphic relation %q", pm.typ.Name(), cfg.relation)
		}

		if rel.related != cm.typ {
			return "", "", fmt.Errorf(
				"orm: relation %q on %s targets %s, not %s",
				cfg.relation, pm.typ.Name(), rel.related, cm.typ,
			)
		}

		return rel.morphType, rel.fk, nil
	}

	var matches []relation
	for name := range pm.relations {
		if rel := pm.relations[name]; rel.isMorph() && rel.related == cm.typ {
			matches = append(matches, rel)
		}
	}

	switch len(matches) {
	case 0:
		return "", "", fmt.Errorf(
			"orm: %s has no MorphOne or MorphMany relation to %s (pass orm.MorphColumns or declare the relation)",
			pm.typ.Name(), cm.typ.Name(),
		)
	case 1:
		return matches[0].morphType, matches[0].fk, nil
	default:
		names := make([]string, len(matches))
		for i := range matches {
			names[i] = matches[i].name
		}

		slices.Sort(names)

		return "", "", fmt.Errorf(
			"orm: %s has multiple morph relations to %s (%s); pass orm.MorphRelation",
			pm.typ.Name(), cm.typ.Name(), strings.Join(names, ", "),
		)
	}
}

func morphTypeValue(cv reflect.Value, f field) (string, error) {
	fv := cv.FieldByIndex(f.index)
	if fv.Kind() == reflect.Pointer {
		if fv.IsNil() {
			return "", nil
		}

		fv = fv.Elem()
	}

	if fv.Kind() != reflect.String {
		return "", fmt.Errorf("orm: morph type column %q must be a string, got %s", f.column, fv.Type())
	}

	return fv.String(), nil
}
