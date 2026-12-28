package openapi_test

import (
	"reflect"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/openapi"
	"github.com/AlexGalhardo/vukem/orm"
)

// TestRelationSchemas: a relation is documented as the value it marshals.
func TestRelationSchemas(t *testing.T) {
	t.Parallel()

	type item struct {
		Name string `json:"name"`
	}

	type doc struct {
		One  orm.HasOneThrough[item, author]  `json:"one"`
		Many orm.HasManyThrough[item, author] `json:"many"`
	}

	schemas := openapi.NewSchemas()
	props := schemas.Object(reflect.TypeFor[doc](), nil)["properties"].(map[string]any)

	want := map[string]any{
		"one": schemas.Object(reflect.TypeFor[struct {
			F orm.HasOne[item] `json:"f"`
		}](), nil)["properties"].(map[string]any)["f"],
		"many": schemas.Object(reflect.TypeFor[struct {
			F orm.HasMany[item] `json:"f"`
		}](), nil)["properties"].(map[string]any)["f"],
	}

	if diff := cmp.Diff(want, props); diff != "" {
		t.Errorf("relation schemas (-want +got):\n%s", diff)
	}
}
