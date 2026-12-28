package orm

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
)

// queryLogEx records the queries run through it.
type queryLogEx struct {
	database.Executor

	queries []string
}

func (r *queryLogEx) QueryContext(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	r.queries = append(r.queries, q)
	return r.Executor.QueryContext(ctx, q, a...)
}

// lpSetup adds enough children per parent to have something to cut.
func lpSetup(t *testing.T) (*database.DB, context.Context) {
	t.Helper()

	db, ctx := qaSetup(t)

	for _, stmt := range []string{
		`INSERT INTO qa_reviews VALUES (5, 1, 1, 'tie'), (6, 1, 1, 'tie')`,
		`INSERT INTO qa_tags VALUES (3, 'c')`,
		`INSERT INTO qa_book_tag VALUES (1, 3), (2, 3)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	return db, ctx
}

func reviewIDs(t *testing.T, books []qaBook) [][]int64 {
	t.Helper()

	out := make([][]int64, len(books))

	for i := range books {
		revs, err := books[i].Reviews.Get()
		if err != nil {
			t.Fatal(err)
		}

		for _, r := range revs {
			out[i] = append(out[i], r.ID)
		}
	}

	return out
}

func tagLabels(t *testing.T, books []qaBook) []string {
	t.Helper()

	out := make([]string, len(books))

	for i := range books {
		tags, err := books[i].Tags.Get()
		if err != nil {
			t.Fatal(err)
		}

		for _, tag := range tags {
			out[i] += tag.Label
		}
	}

	return out
}

func TestLimitPer(t *testing.T) {
	t.Parallel()

	db, ctx := lpSetup(t)
	rec := &queryLogEx{Executor: db}

	books, err := QueryOf[qaBook](rec).
		WithWhere[qaReview]("Reviews", func(q Query[qaReview]) Query[qaReview] {
		return q.OrderBy("body", Desc).LimitPer(3)
	}).
		OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Book 1: tie, tie (by id), great; "good" is the fourth.
	if diff := cmp.Diff([][]int64{{5, 6, 2}, {4}, {3}}, reviewIDs(t, books)); diff != "" {
		t.Errorf("reviews (-want +got):\n%s", diff)
	}

	if len(rec.queries) != 2 {
		t.Fatalf("queries = %d, want the books and one for the reviews", len(rec.queries))
	}

	// The filter applies before the ranking, so n rows of the filtered set
	// come back.
	books, err = QueryOf[qaBook](db).
		WithWhere[qaReview]("Reviews", func(q Query[qaReview]) Query[qaReview] {
		return q.Where("body", "!=", "tie").OrderBy("id", Desc).LimitPer(1)
	}).
		OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([][]int64{{2}, {4}, {3}}, reviewIDs(t, books)); diff != "" {
		t.Errorf("filtered reviews (-want +got):\n%s", diff)
	}
}

func TestLimitPerManyToMany(t *testing.T) {
	t.Parallel()

	db, ctx := lpSetup(t)
	rec := &queryLogEx{Executor: db}

	books, err := QueryOf[qaBook](rec).
		WithWhere[qaTag]("Tags", func(q Query[qaTag]) Query[qaTag] {
		return q.Where("label", "!=", "zz").OrderBy("label", Desc).LimitPer(2)
	}).
		OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"cb", "cb", ""}, tagLabels(t, books)); diff != "" {
		t.Errorf("tags (-want +got):\n%s", diff)
	}

	if len(rec.queries) != 2 {
		t.Errorf("queries = %d, want one statement for the relation", len(rec.queries))
	}
}

func TestLimitPerNested(t *testing.T) {
	t.Parallel()

	db, ctx := lpSetup(t)

	authors, err := QueryOf[qaAuthor](db).
		WithWhere[qaBook]("Books", func(q Query[qaBook]) Query[qaBook] {
		return q.OrderBy("views", Desc).LimitPer(1)
	}).
		With("Books.Reviews.Reviewer").
		Where("id", 1).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	books, err := authors[0].Books.Get()
	if err != nil {
		t.Fatal(err)
	}

	// Go has the most views of the live books; its four reviews all load.
	if diff := cmp.Diff([][]int64{{1, 2, 5, 6}}, reviewIDs(t, books)); diff != "" {
		t.Errorf("nested reviews (-want +got):\n%s", diff)
	}
}

// TestLimitPerSQL pins the statement of every dialect.
func TestLimitPerSQL(t *testing.T) {
	t.Parallel()

	spec := &withSpec{limitPer: 3, orders: []string{`"body" DESC`}, where: `"body" != ?`, args: []any{""}}
	mySpec := &withSpec{limitPer: 3, orders: []string{"`body` DESC"}}

	tests := []struct {
		name    string
		dialect database.Dialect
		source  eagerSource
		spec    *withSpec
		want    string
	}{
		{
			name:    "sqlite has many",
			dialect: database.SQLite,
			source:  keyedSource(database.SQLite, metaOf[qaReview](), "book_id", 2),
			spec:    spec,
			want: `SELECT "id", "book_id", "reviewer_id", "body" FROM (SELECT "id", "book_id", "reviewer_id", "body", ` +
				`ROW_NUMBER() OVER (PARTITION BY "book_id" ORDER BY "body" DESC, "id") AS vukem_row ` +
				`FROM "qa_reviews" WHERE "book_id" IN (?, ?) AND ("body" != ?)) AS vukem_ranked ` +
				`WHERE vukem_row <= 3 ORDER BY vukem_row`,
		},
		{
			name:    "mysql many to many",
			dialect: database.MySQL,
			source:  pivotSource(database.MySQL, metaOf[qaTag](), metaOf[qaBook]().relations["Tags"], 1),
			spec:    mySpec,
			want: "SELECT `id`, `label`, vukem_parent FROM (SELECT `id`, `label`, vukem_parent, " +
				"ROW_NUMBER() OVER (PARTITION BY vukem_parent ORDER BY `body` DESC, `id`) AS vukem_row " +
				"FROM `qa_tags` INNER JOIN (SELECT `book_id` AS vukem_parent, `tag_id` AS vukem_child " +
				"FROM `qa_book_tag` WHERE `book_id` IN (?)) AS vukem_link " +
				"ON vukem_link.vukem_child = `qa_tags`.`id`) AS vukem_ranked " +
				"WHERE vukem_row <= 3 ORDER BY vukem_row",
		},
	}

	for _, tt := range tests {
		got, _ := eagerSQL(tt.dialect, metaOfType(tt.source.model), tt.source, tt.spec)
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("%s (-want +got):\n%s", tt.name, diff)
		}
	}
}

// noWindows is a dialect of an old server: no window functions.
type noWindows struct{ database.Dialect }

func (noWindows) Capabilities() database.Capabilities {
	c := database.MustCapabilities(database.SQLite)
	c.WindowFunctions = false

	return c
}

func TestLimitPerErrors(t *testing.T) {
	t.Parallel()

	db, ctx := qaSetup(t)

	ordered := func(q Query[qaReview]) Query[qaReview] { return q.OrderBy("id", Asc).LimitPer(1) }
	old := database.FromSQL(db.SQL(), noWindows{database.SQLite})

	tests := []struct {
		name string
		err  error
		want string
	}{
		{"without an order", QueryOf[qaBook](db).WithWhere[qaReview]("Reviews",
			func(q Query[qaReview]) Query[qaReview] { return q.LimitPer(1) }).err, "needs OrderBy"},
		{"zero", QueryOf[qaBook](db).WithWhere[qaReview]("Reviews",
			func(q Query[qaReview]) Query[qaReview] { return q.OrderBy("id", Asc).LimitPer(0) }).err, "at least 1"},
		{"belongs to", QueryOf[qaBook](db).WithWhere[qaAuthor]("Author",
			func(q Query[qaAuthor]) Query[qaAuthor] { return q.OrderBy("id", Asc).LimitPer(1) }).err, "to-many"},
		{"on a plain query", QueryOf[qaReview](db).OrderBy("id", Asc).LimitPer(1).err, "inside WithWhere"},
		{"in WhereHas", QueryOf[qaBook](db).WhereHas[qaReview]("Reviews", ordered).err, "inside WithWhere"},
		{"in a group", QueryOf[qaReview](db).WhereGroup(ordered).err, "inside WithWhere"},
		{"no window functions", QueryOf[qaBook](old).WithWhere[qaReview]("Reviews", ordered).err, "window functions"},
	}

	for _, tt := range tests {
		if tt.err == nil || !strings.Contains(tt.err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, tt.err, tt.want)
		}
	}

	// A failed query runs nothing, writes included.
	if _, err := QueryOf[qaReview](db).Where("id", 1).LimitPer(1).Delete(ctx); err == nil {
		t.Error("Delete with LimitPer ran")
	}
}

// TestSecurity_A01_LimitPerKeepsRestrictions: the filter of the relation and
// its soft delete apply before the ranking, so the limit never brings in a
// row the eager load would not have returned.
func TestSecurity_A01_LimitPerKeepsRestrictions(t *testing.T) {
	t.Parallel()

	db, ctx := qaSetup(t)

	authors, err := QueryOf[qaAuthor](db).
		WithWhere[qaBook]("Books", func(q Query[qaBook]) Query[qaBook] {
		return q.Where("title", "Zig").OrWhere("title", "Old").OrderBy("views", Desc).LimitPer(5)
	}).
		OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var got []string

	for _, a := range authors {
		books, err := a.Books.Get()
		if err != nil {
			t.Fatal(err)
		}

		got = append(got, titles(books)...)
	}

	// "Old" is Bob's too and has more views, but it is in the trash.
	if !slices.Equal(got, []string{"Zig"}) {
		t.Errorf("titles = %v, want [Zig]", got)
	}
}
