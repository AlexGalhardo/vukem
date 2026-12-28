package orm

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/internal/naming"
)

// HasManyThrough is a relation to the models reached through another one:
// Country.Posts through users, with users.country_id and posts.user_id. The
// tag names the two keys: `orm:"fk:country_id,through_fk:user_id"`, where fk
// is the column of Through that holds this model's key and through_fk the
// column of T that holds Through's key. They default to the snake_case type
// names with "_id". Soft-deleted rows of Through are never traversed.
type HasManyThrough[T, Through any] struct {
	items  []T
	loaded bool
}

// HasOneThrough is HasManyThrough for one row: Supplier.History through an
// account. With several matches it holds the first by primary key, or by the
// OrderBy of WithWhere.
type HasOneThrough[T, Through any] struct {
	v      *T
	loaded bool
}

// throughField is a relation field that goes through another model.
type throughField interface{ throughType() reflect.Type }

func (HasManyThrough[T, Through]) relKind() relKind          { return relHasManyThrough }
func (HasManyThrough[T, Through]) relatedType() reflect.Type { return reflect.TypeFor[T]() }
func (HasManyThrough[T, Through]) throughType() reflect.Type { return reflect.TypeFor[Through]() }
func (HasOneThrough[T, Through]) relKind() relKind           { return relHasOneThrough }
func (HasOneThrough[T, Through]) relatedType() reflect.Type  { return reflect.TypeFor[T]() }
func (HasOneThrough[T, Through]) throughType() reflect.Type  { return reflect.TypeFor[Through]() }

// Get returns the related models or ErrNotLoaded.
func (r HasManyThrough[T, Through]) Get() ([]T, error) { return many(r.items, r.loaded) }

// Get returns the related model (nil when none) or ErrNotLoaded.
func (r HasOneThrough[T, Through]) Get() (*T, error) { return one(r.v, r.loaded) }

// Loaded reports whether the relation was eager loaded.
func (r HasManyThrough[T, Through]) Loaded() bool { return r.loaded }

// Loaded reports whether the relation was eager loaded.
func (r HasOneThrough[T, Through]) Loaded() bool { return r.loaded }

// IsZero makes `json:",omitzero"` drop relations that were not loaded.
func (r HasManyThrough[T, Through]) IsZero() bool { return !r.loaded }

// IsZero makes `json:",omitzero"` drop relations that were not loaded.
func (r HasOneThrough[T, Through]) IsZero() bool { return !r.loaded }

// MarshalJSON encodes the related models ([] when loaded and empty).
func (r HasManyThrough[T, Through]) MarshalJSON() ([]byte, error) {
	return marshalMany(r.items, r.loaded)
}

// MarshalJSON encodes the related model (null when none or not loaded).
func (r HasOneThrough[T, Through]) MarshalJSON() ([]byte, error) { return json.Marshal(r.v) }

func (r *HasManyThrough[T, Through]) setLoaded(vs []reflect.Value) {
	r.items, r.loaded = all[T](vs), true
}

func (r *HasOneThrough[T, Through]) setLoaded(vs []reflect.Value) { r.v, r.loaded = first[T](vs), true }

func (r *HasManyThrough[T, Through]) loadedItems() []reflect.Value { return sliceItems(r.items) }
func (r *HasOneThrough[T, Through]) loadedItems() []reflect.Value  { return ptrItem(r.v) }

// isThrough reports a has-one-through or has-many-through relation.
func (r relation) isThrough() bool { return r.kind == relHasOneThrough || r.kind == relHasManyThrough }

// throughKeys sets the default keys of a through relation of model rt.
func (r *relation) throughKeys(rt reflect.Type, field reflect.Type) {
	through, _ := reflect.TypeAssert[throughField](reflect.New(field).Elem())
	r.through = through.throughType()
	r.fk = naming.Snake(rt.Name()) + "_id"
	r.throughFK = naming.Snake(r.through.Name()) + "_id"
}

// columnNames lists the columns rt maps. Checking another model's columns
// must not build its metadata, whose relations may lead back here.
func columnNames(rt reflect.Type) map[string]bool {
	out := map[string]bool{}

	for _, f := range reflect.VisibleFields(rt) {
		if !f.IsExported() || f.Anonymous && f.Type.Kind() == reflect.Struct || isRelation(f.Type) {
			continue
		}

		col := f.Tag.Get("db")
		if col == "-" {
			continue
		}

		if _, _, count, _ := columnTag(rt, f); count != "" {
			continue
		}

		if col == "" {
			col = naming.Snake(f.Name)
		}

		out[col] = true
	}

	return out
}

// checkThrough panics on a through relation of rt whose keys do not exist.
func checkThrough(rt reflect.Type, r relation) {
	if r.through.Kind() != reflect.Struct || r.related.Kind() != reflect.Struct {
		panic(fmt.Sprintf("orm: %s.%s relates structs only", rt, r.name))
	}

	if keys := keysOf(r.through); len(keys) != 1 {
		panic(fmt.Sprintf("orm: %s.%s goes through %s, which has a composite primary key (%s)",
			rt, r.name, r.through, strings.Join(keys, ", ")))
	}

	if !columnNames(r.through)[r.fk] {
		panic(fmt.Sprintf("orm: %s.%s needs a %q column on %s (or an orm:\"fk:...\" tag)",
			rt, r.name, r.fk, r.through))
	}

	if !columnNames(r.related)[r.throughFK] {
		panic(fmt.Sprintf("orm: %s.%s needs a %q column on %s (or an orm:\"through_fk:...\" tag)",
			rt, r.name, r.throughFK, r.related))
	}
}

// throughLink selects, for every live row of the through model, the key of
// the parent it belongs to (vukem_parent) and its own (vukem_child), which
// the related rows hold. n restricts it to that many parents' keys ("?");
// 0 leaves the restriction to the caller.
func throughLink(d database.Dialect, tm *meta, rel relation, n int) string {
	link := "SELECT " + d.Quote(rel.fk) + " AS " + parentColumn + ", " + d.Quote(tm.pk) + " AS vukem_child FROM " +
		d.Quote(tm.table)

	var conds []string
	if n > 0 {
		conds = append(conds, d.Quote(rel.fk)+" IN ("+marks(n)+")")
	}

	if tm.soft {
		conds = append(conds, d.Quote("deleted_at")+" IS NULL")
	}

	if len(conds) > 0 {
		link += " WHERE " + strings.Join(conds, " AND ")
	}

	return link
}

// throughSource reads the rows of rm reached from n parents.
func throughSource(d database.Dialect, rm, tm *meta, rel relation, n int) eagerSource {
	return linkedSource(d, rm, rel.throughFK, throughLink(d, tm, rel, n), nil)
}
