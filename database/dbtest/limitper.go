package dbtest

import (
	"context"
	"slices"
	"testing"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
)

// testLimitPer checks the limit per parent of an eager load: one statement
// per relation, ties broken by the primary key.
func testLimitPer(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	authors := []author{{Name: "LP A"}, {Name: "LP B"}, {Name: "LP C"}}
	create(ctx, t, db, authors)

	books := []book{
		{AuthorID: authors[0].ID, Title: "lp1", Pages: 10},
		{AuthorID: authors[0].ID, Title: "lp2", Pages: 30},
		{AuthorID: authors[0].ID, Title: "lp3", Pages: 30},
		{AuthorID: authors[0].ID, Title: "lp4", Pages: 20},
		{AuthorID: authors[1].ID, Title: "lp5", Pages: 5},
	}
	create(ctx, t, db, books)

	tags := []tag{{Name: "lp-x"}, {Name: "lp-y"}, {Name: "lp-z"}}
	create(ctx, t, db, tags)

	mustOK(t, "attach lp1", orm.Attach(ctx, db, &books[0], "Tags", tags[0].ID, tags[1].ID, tags[2].ID))
	mustOK(t, "attach lp2", orm.Attach(ctx, db, &books[1], "Tags", tags[2].ID))

	c := &counter{DB: db}

	got, err := orm.QueryOf[author](c).
		WhereIn("id", authors[0].ID, authors[1].ID, authors[2].ID).
		WithWhere("Books", func(q orm.Query[book]) orm.Query[book] {
			return q.Where("title", "!=", "lp4").OrderBy("pages", orm.Desc).LimitPer(2)
		}).
		WithWhere("Books.Tags", func(q orm.Query[tag]) orm.Query[tag] {
			return q.OrderBy("name", orm.Desc).LimitPer(2)
		}).
		OrderBy("id", orm.Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Authors, their books, the books' tags.
	if c.n != 3 {
		t.Errorf("queries = %d, want 3", c.n)
	}

	var have [][]string

	for i := range got {
		bs, err := got[i].Books.Get()
		if err != nil {
			t.Fatal(err)
		}

		have = append(have, titles(bs))
	}

	want := [][]string{{"lp2", "lp3"}, {"lp5"}, {}}
	if !slices.EqualFunc(have, want, slices.Equal[[]string]) {
		t.Errorf("books per author = %v, want %v", have, want)
	}

	first, err := got[0].Books.Get()
	if err != nil || len(first) == 0 {
		t.Fatalf("books of the first author = %v, %v", first, err)
	}

	lp2, err := first[0].Tags.Get()
	if err != nil || len(lp2) != 1 || lp2[0].Name != "lp-z" {
		t.Errorf("tags of lp2 = %v, %v; want lp-z", lp2, err)
	}

	withTags, err := orm.QueryOf[book](db).
		WhereIn("id", books[0].ID, books[1].ID, books[4].ID).
		WithWhere("Tags", func(q orm.Query[tag]) orm.Query[tag] {
			return q.OrderBy("name", orm.Desc).LimitPer(2)
		}).
		OrderBy("id", orm.Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var names [][]string

	for i := range withTags {
		ts, err := withTags[i].Tags.Get()
		if err != nil {
			t.Fatal(err)
		}

		row := []string{}
		for _, tg := range ts {
			row = append(row, tg.Name)
		}

		names = append(names, row)
	}

	wantTags := [][]string{{"lp-z", "lp-y"}, {"lp-z"}, {}}
	if !slices.EqualFunc(names, wantTags, slices.Equal[[]string]) {
		t.Errorf("tags per book = %v, want %v", names, wantTags)
	}
}
