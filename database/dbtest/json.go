package dbtest

import (
	"context"
	"slices"
	"testing"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
	"github.com/AlexGalhardo/vukem/schema"
)

// document holds the JSON columns the JSON predicates are checked against.
type document struct {
	orm.Model

	Name    string
	Options *orm.JSON[map[string]any]
	Labels  *orm.JSON[[]string]
}

// Table implements orm.Tabler.
func (document) Table() string { return "dbt_documents" }

type object = map[string]any

func testJSON(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	mustOK(t, "create documents", schema.New(ctx, db).Create("dbt_documents", func(t *schema.Table) {
		t.ID()
		t.String("name")
		t.JSON("options").Nullable()
		t.JSON("labels").Nullable()
		t.Timestamps()
	}))

	docs := []struct {
		name    string
		options object
		labels  []string
	}{
		{"pt", object{
			"language": "pt", "speed": 1, "draft": true, "tags": []any{"audio", "video"},
			"meta": object{"region-code": "br"},
		}, []string{"a", "b"}},
		{"en", object{"language": "en", "speed": 2.5, "draft": false, "tags": []any{"video"}}, []string{"b"}},
		{"str", object{"language": "PT", "speed": "1", "draft": "true", "tags": "audio"}, []string{}},
		{"empty", object{}, nil},
		{"nocolumn", nil, nil},
		{"nulls", object{"language": nil, "tags": []any{1, true, nil, "1", "<a&b>"}}, nil},
		{"space", object{"language": "pt "}, nil},
	}

	for _, d := range docs {
		row := document{Name: d.name}
		if d.options != nil {
			row.Options = &orm.JSON[map[string]any]{V: d.options}
		}

		if d.labels != nil {
			row.Labels = &orm.JSON[[]string]{V: d.labels}
		}

		mustOK(t, "create "+d.name, orm.Create(ctx, db, &row))
	}

	base := orm.QueryOf[document](db)
	where := func(path string, args ...any) orm.Query[document] { return base.WhereJSON("options", path, args...) }
	contains := func(path string, v any) orm.Query[document] { return base.WhereJSONContains("options", path, v) }

	cases := []struct {
		name string
		q    orm.Query[document]
		want []string
	}{
		{"equal string", where("language", "pt"), []string{"pt"}},
		{"case counts", where("language", "PT"), []string{"str"}},
		{"not equal string", where("language", "!=", "pt"), []string{"en", "str", "space"}},
		{"missing or null", where("language", nil), []string{"empty", "nocolumn", "nulls"}},
		{"present", where("language", "!=", nil), []string{"pt", "en", "str", "space"}},
		{"greater string is byte order", where("language", ">", "en"), []string{"pt", "space"}},
		{"equal integer", where("speed", 1), []string{"pt"}},
		{"integer equals float", where("speed", 1.0), []string{"pt"}},
		{"equal float", where("speed", 2.5), []string{"en"}},
		{"number as string", where("speed", "1"), []string{"str"}},
		{"greater number", where("speed", ">", 1), []string{"en"}},
		{"greater or equal", where("speed", ">=", 1), []string{"pt", "en"}},
		{"less than", where("speed", "<", 2), []string{"pt"}},
		{"less or equal", where("speed", "<=", 2.5), []string{"pt", "en"}},
		{"not equal number", where("speed", "<>", 1), []string{"en", "str"}},
		{"true", where("draft", true), []string{"pt"}},
		{"false", where("draft", false), []string{"en"}},
		{"boolean as string", where("draft", "true"), []string{"str"}},
		{"not true", where("draft", "!=", true), []string{"en", "str"}},
		{"nested key with a dash", where("meta.region-code", "br"), []string{"pt"}},
		{"contains string", contains("tags", "audio"), []string{"pt"}},
		{"contains in two", contains("tags", "video"), []string{"pt", "en"}},
		{"contains number", contains("tags", 1), []string{"nulls"}},
		{"contains numeric string", contains("tags", "1"), []string{"nulls"}},
		{"contains boolean", contains("tags", true), []string{"nulls"}},
		{"contains null", contains("tags", nil), []string{"nulls"}},
		{"contains markup", contains("tags", "<a&b>"), []string{"nulls"}},
		{"no partial element", contains("tags", "aud"), nil},
		{"root array", base.WhereJSONContains("labels", "", "a"), []string{"pt"}},
		{"or", where("language", "en").OrWhereJSONContains("options", "tags", "audio"), []string{"pt", "en"}},
	}

	for _, c := range cases {
		got, err := c.q.OrderBy("id", orm.Asc).Pluck[string](ctx, "name")
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}

		if !slices.Equal(got, c.want) && len(got)+len(c.want) > 0 {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}

	n, err := where("language", "en").Update(ctx, orm.Set{"name": "en2"})
	if err != nil || n != 1 {
		t.Errorf("Update with a JSON predicate = %d, %v, want 1", n, err)
	}
}
