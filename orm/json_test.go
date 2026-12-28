package orm

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
)

type jsonJob struct {
	ID      int64
	Name    string
	Options JSON[map[string]any]
}

func (jsonJob) Table() string { return "json_jobs" }

type jsonSecret struct {
	ID     int64
	Secret Encrypted[string]
}

func jsonSetup(t *testing.T) (*database.DB, context.Context) {
	t.Helper()

	db, ctx := setup(t)

	for _, stmt := range []string{
		`CREATE TABLE json_jobs (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, options TEXT)`,
		`CREATE INDEX json_jobs_language ON json_jobs (json_extract(options, '$."language"'))`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	return db, ctx
}

// TestWhereJSONSQL pins the statement of every dialect; database/dbtest runs
// them against real databases.
func TestWhereJSONSQL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		dialect database.Dialect
		build   func(q Query[jsonJob]) Query[jsonJob]
		want    string
		args    []any
	}{
		{
			name:    "sqlite equals a string",
			dialect: database.SQLite,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSON("options", "language", "=", "pt") },
			want:    `(json_type("options", '$."language"') = 'text' AND json_extract("options", '$."language"') = ?)`,
			args:    []any{"pt"},
		},
		{
			name:    "sqlite two arguments mean equals",
			dialect: database.SQLite,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSON("options", "a.b", 3) },
			want: `(json_type("options", '$."a"."b"') IN ('integer', 'real') ` +
				`AND json_extract("options", '$."a"."b"') = ?)`,
			args: []any{int64(3)},
		},
		{
			name:    "sqlite contains",
			dialect: database.SQLite,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSONContains("options", "tags", "audio") },
			want: `(json_type("options", '$."tags"') = 'array' AND EXISTS (SELECT 1 FROM ` +
				`json_each("json_jobs"."options", '$."tags"') WHERE type = 'text' AND value = ?))`,
			args: []any{"audio"},
		},
		{
			name:    "postgres equals a string",
			dialect: database.Postgres,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSON("options", "language", "pt") },
			want:    `(jsonb_extract_path("options"::jsonb, 'language') = $1::jsonb)`,
			args:    []any{`"pt"`},
		},
		{
			name:    "postgres greater than a string",
			dialect: database.Postgres,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSON("options", "a.b", ">", "x") },
			want: `(jsonb_typeof(jsonb_extract_path("options"::jsonb, 'a', 'b')) = 'string' AND ` +
				`jsonb_extract_path_text("options"::jsonb, 'a', 'b') COLLATE "C" > $1)`,
			args: []any{"x"},
		},
		{
			name:    "postgres contains",
			dialect: database.Postgres,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSONContains("options", "tags", "<audio>") },
			want: `(jsonb_typeof(jsonb_extract_path("options"::jsonb, 'tags')) = 'array' AND ` +
				`jsonb_extract_path("options"::jsonb, 'tags') @> $1::jsonb)`,
			args: []any{`["<audio>"]`},
		},
		{
			name:    "postgres root of the document",
			dialect: database.Postgres,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSON("options", "", nil) },
			want:    `(COALESCE(jsonb_typeof("options"::jsonb), 'null') = 'null')`,
		},
		{
			name:    "mysql equals a string",
			dialect: database.MySQL,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSON("options", "language", "pt") },
			want: "(JSON_TYPE(JSON_EXTRACT(`options`, '$.\"language\"')) = 'STRING' AND " +
				"JSON_UNQUOTE(JSON_EXTRACT(`options`, '$.\"language\"')) = ? AND " +
				"CAST(JSON_UNQUOTE(JSON_EXTRACT(`options`, '$.\"language\"')) AS BINARY) = ?)",
			args: []any{"pt", "pt"},
		},
		{
			name:    "mysql not equals a number",
			dialect: database.MySQL,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSON("options", "n", "!=", 2.5) },
			want: "(JSON_TYPE(JSON_EXTRACT(`options`, '$.\"n\"')) <> 'NULL' AND NOT " +
				"(JSON_TYPE(JSON_EXTRACT(`options`, '$.\"n\"')) IN ('INTEGER', 'UNSIGNED INTEGER', 'DOUBLE', 'DECIMAL') " +
				"AND JSON_EXTRACT(`options`, '$.\"n\"') = ?))",
			args: []any{2.5},
		},
		{
			name:    "mysql contains",
			dialect: database.MySQL,
			build:   func(q Query[jsonJob]) Query[jsonJob] { return q.WhereJSONContains("options", "tags", true) },
			want: "(JSON_TYPE(JSON_EXTRACT(`options`, '$.\"tags\"')) = 'ARRAY' AND " +
				"JSON_CONTAINS(JSON_EXTRACT(`options`, '$.\"tags\"'), ?))",
			args: []any{"true"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ex := database.FromSQL(nil, tt.dialect)

			got, args, err := tt.build(QueryOf[jsonJob](ex)).SQL()
			if err != nil {
				t.Fatal(err)
			}

			_, where, _ := strings.Cut(got, " WHERE ")
			if diff := cmp.Diff(tt.want, where); diff != "" {
				t.Errorf("WHERE (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(tt.args, args); diff != "" {
				t.Errorf("args (-want +got):\n%s", diff)
			}
		})
	}
}

func TestWhereJSONErrors(t *testing.T) {
	t.Parallel()

	db, _ := jsonSetup(t)
	base := QueryOf[jsonJob](db)

	tests := []struct {
		name string
		q    Query[jsonJob]
		want string
	}{
		{"unknown column", base.WhereJSON("nope", "a", 1), "unknown column"},
		{"no value", base.WhereJSON("options", "a"), "needs 1 or 2 arguments"},
		{"LIKE", base.WhereJSON("options", "a", "LIKE", "x%"), "invalid operator"},
		{"operator not a string", base.WhereJSON("options", "a", 1, 2), "invalid operator"},
		{"ordering a boolean", base.WhereJSON("options", "a", ">", true), "orders numbers and strings"},
		{"ordering null", base.WhereJSON("options", "a", "<", nil), "orders numbers and strings"},
		{"a slice", base.WhereJSON("options", "a", []string{"x"}), "scalar"},
		{"a time", base.WhereJSON("options", "a", time.Now()), "scalar"},
		{"a map in contains", base.WhereJSONContains("options", "a", map[string]any{}), "scalar"},
		{"NaN", base.WhereJSON("options", "a", math.NaN()), "not a JSON number"},
		{"invalid UTF-8", base.WhereJSONContains("options", "a", "\xff"), "UTF-8"},
		{"no executor", Query[jsonJob]{m: metaOf[jsonJob](), limit: -1}.WhereJSON("options", "a", 1), "executor"},
	}

	for _, tt := range tests {
		if tt.q.err == nil || !strings.Contains(tt.q.err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, tt.q.err, tt.want)
		}
	}

	secret := QueryOf[jsonSecret](db).WhereJSON("secret", "a", 1)
	if secret.err == nil || !strings.Contains(secret.err.Error(), "encrypted") {
		t.Errorf("encrypted column: err = %v", secret.err)
	}
}

// TestWhereJSONUsesExpressionIndex checks that the index the docs show for
// SQLite is the one the planner picks for the statement the ORM emits.
func TestWhereJSONUsesExpressionIndex(t *testing.T) {
	t.Parallel()

	db, ctx := jsonSetup(t)

	query, args, err := QueryOf[jsonJob](db).WhereJSON("options", "language", "pt").SQL()
	if err != nil {
		t.Fatal(err)
	}

	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var plan []string

	for rows.Next() {
		var (
			id, parent, unused int
			detail             string
		)
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}

		plan = append(plan, detail)
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(plan, "; "); !strings.Contains(got, "json_jobs_language") {
		t.Errorf("plan = %q, want the index json_jobs_language", got)
	}
}

// TestWhereJSONInsideOtherClauses: the fragment keeps its own parentheses
// next to OR, a join and an eager-load restriction.
func TestWhereJSONInsideOtherClauses(t *testing.T) {
	t.Parallel()

	db, ctx := jsonSetup(t)

	for _, j := range []jsonJob{
		{Name: "a", Options: JSON[map[string]any]{V: map[string]any{"tags": []any{"x"}}}},
		{Name: "b", Options: JSON[map[string]any]{V: map[string]any{"tags": []any{"y"}}}},
	} {
		if err := Create(ctx, db, &j); err != nil {
			t.Fatal(err)
		}
	}

	got, err := QueryOf[jsonJob](db).
		Where("name", "a").
		OrWhereJSONContains("options", "tags", "y").
		OrderBy("id", Asc).
		Pluck[string](ctx, "name")
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"a", "b"}, got); diff != "" {
		t.Errorf("names (-want +got):\n%s", diff)
	}

	n, err := QueryOf[jsonJob](db).
		LeftJoin[Category]("cats.code", "=", "json_jobs.name").
		WhereJSONContains("options", "tags", "x").
		Count(ctx)
	if err != nil || n != 1 {
		t.Errorf("Count with a join = %d, %v, want 1", n, err)
	}
}

func TestSecurity_A03_WhereJSONRejectsHostilePaths(t *testing.T) {
	t.Parallel()

	db, ctx := jsonSetup(t)

	hostile := []string{
		`a') OR 1=1 --`,
		`a" OR "1"="1`,
		`a'; DROP TABLE json_jobs; --`,
		`a\`,
		"a?",
		"a$1",
		"a[0]",
		"a[#-1]",
		"0",
		"a.",
		".a",
		"a..b",
		"$.a",
		"*",
		"a b",
		"a\x00",
		"a\x01options\x02",
		"ção",
	}

	for _, path := range hostile {
		for name, q := range map[string]Query[jsonJob]{
			"WhereJSON":         QueryOf[jsonJob](db).WhereJSON("options", path, "x"),
			"OrWhereJSON":       QueryOf[jsonJob](db).OrWhereJSON("options", path, "x"),
			"WhereJSONContains": QueryOf[jsonJob](db).WhereJSONContains("options", path, "x"),
		} {
			if _, err := q.Get(ctx); err == nil || !strings.Contains(err.Error(), "invalid JSON path") {
				t.Errorf("%s(%q) err = %v, want an invalid JSON path", name, path, err)
			}
		}
	}

	for _, col := range []string{`options') --`, "options; DROP TABLE json_jobs", "other.options"} {
		if _, err := QueryOf[jsonJob](db).WhereJSON(col, "a", 1).Get(ctx); err == nil {
			t.Errorf("column %q was accepted", col)
		}
	}

	if _, err := QueryOf[jsonJob](db).WhereJSON("options", "a", "= 1 OR 1 =", 1).Get(ctx); err == nil {
		t.Error("a hostile operator was accepted")
	}
}

func TestSecurity_A03_WhereJSONBindsValues(t *testing.T) {
	t.Parallel()

	db, ctx := jsonSetup(t)

	job := jsonJob{Name: "a", Options: JSON[map[string]any]{V: map[string]any{"k": "v", "tags": []any{"v"}}}}
	if err := Create(ctx, db, &job); err != nil {
		t.Fatal(err)
	}

	for _, d := range []database.Dialect{database.SQLite, database.Postgres, database.MySQL} {
		ex := database.FromSQL(nil, d)

		for _, value := range []string{`x' OR '1'='1`, `"; DROP TABLE json_jobs; --`, `?`, `$1`, `\`} {
			for _, q := range []Query[jsonJob]{
				QueryOf[jsonJob](ex).WhereJSON("options", "k", value),
				QueryOf[jsonJob](ex).WhereJSON("options", "k", "!=", value),
				QueryOf[jsonJob](ex).WhereJSON("options", "k", ">", value),
				QueryOf[jsonJob](ex).WhereJSONContains("options", "tags", value),
			} {
				query, args, err := q.SQL()
				if err != nil {
					t.Fatal(err)
				}

				if len(value) > 2 && strings.Contains(query, value) {
					t.Errorf("%s: value %q reached the SQL: %s", d.Name(), value, query)
				}

				if len(args) == 0 {
					t.Errorf("%s: value %q was not bound", d.Name(), value)
				}
			}
		}
	}

	n, err := QueryOf[jsonJob](db).WhereJSON("options", "k", `v' OR '1'='1`).Count(ctx)
	if err != nil || n != 0 {
		t.Errorf("Count = %d, %v, want 0 rows", n, err)
	}
}

// TestSecurity_A01_WhereJSONKeepsScope: an OR over JSON predicates cannot
// escape the soft delete or a tenant condition added by a scope.
func TestSecurity_A01_WhereJSONKeepsScope(t *testing.T) {
	t.Parallel()

	db, ctx := jsonSetup(t)

	for _, j := range []jsonJob{
		{Name: "mine", Options: JSON[map[string]any]{V: map[string]any{"k": "v"}}},
		{Name: "theirs", Options: JSON[map[string]any]{V: map[string]any{"k": "v"}}},
	} {
		if err := Create(ctx, db, &j); err != nil {
			t.Fatal(err)
		}
	}

	tenant := func(q Query[jsonJob]) Query[jsonJob] { return q.Where("name", "mine") }

	got, err := QueryOf[jsonJob](db).
		Scope(tenant).
		WhereGroup(func(g Query[jsonJob]) Query[jsonJob] {
			return g.WhereJSON("options", "k", "nope").OrWhereJSON("options", "k", "v")
		}).
		Pluck[string](ctx, "name")
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"mine"}, got); diff != "" {
		t.Errorf("scoped names (-want +got):\n%s", diff)
	}
}

func TestJSONValueDoesNotEscapeHTML(t *testing.T) {
	t.Parallel()

	val, err := JSON[[]string]{V: []string{"<a&b>"}}.Value()
	if err != nil {
		t.Fatalf("Value() = %v", err)
	}

	if got, want := val, `["<a&b>"]`; got != want {
		t.Errorf("Value() = %q, want %q", got, want)
	}
}
