package orm_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
)

type morphAuthor struct {
	ID   int64  `db:"id"   json:"id"`
	Name string `db:"name" json:"name"`
}

func (morphAuthor) Table() string { return "m_authors" }

type morphComment struct {
	orm.SoftDeletes

	ID              int64                      `db:"id"               json:"id"`
	CommentableType string                     `db:"commentable_type" json:"commentable_type"`
	CommentableID   int64                      `db:"commentable_id"   json:"commentable_id"`
	AuthorID        int64                      `db:"author_id"        json:"author_id"`
	Body            string                     `db:"body"             json:"body"`
	Score           int                        `db:"score"            json:"score"`
	Author          orm.BelongsTo[morphAuthor] `                      json:"author,omitzero"  orm:"fk:author_id"`
}

func (morphComment) Table() string { return "m_comments" }

type morphImage struct {
	ID        int64  `db:"id"         json:"id"`
	OwnerType string `db:"owner_type" json:"owner_type"`
	OwnerID   int64  `db:"owner_id"   json:"owner_id"`
	URL       string `db:"url"        json:"url"`
}

func (morphImage) Table() string { return "m_images" }

type morphArticle struct {
	ID           int64                       `db:"id"    json:"id"`
	Title        string                      `db:"title" json:"title"`
	Comments     orm.MorphMany[morphComment] `           json:"comments,omitzero" orm:"type:commentable_type,fk:commentable_id"`
	Cover        orm.MorphOne[morphImage]    `           json:"cover,omitzero"    orm:"type:owner_type,fk:owner_id"`
	CommentCount int64                       `           json:"comment_count"     orm:"count:Comments"`
}

func (morphArticle) Table() string     { return "m_articles" }
func (morphArticle) MorphName() string { return "article" }

type morphVideo struct {
	ID           int64                       `db:"id"`
	Title        string                      `db:"title"`
	Comments     orm.MorphMany[morphComment] `           json:"comments,omitzero" orm:"type:commentable_type,fk:commentable_id"`
	Cover        orm.MorphOne[morphImage]    `           json:"cover,omitzero"    orm:"type:owner_type,fk:owner_id"`
	CommentCount int64                       `           json:"comment_count"     orm:"count:Comments"`
}

func (morphVideo) Table() string     { return "m_videos" }
func (morphVideo) MorphName() string { return "video" }

type morphMultiOwner struct {
	ID      int64                     `db:"id"`
	Title   string                    `db:"title"`
	Cover   orm.MorphOne[morphImage]  `           orm:"type:owner_type,fk:owner_id"`
	Gallery orm.MorphMany[morphImage] `           orm:"type:owner_type,fk:owner_id"`
}

func (morphMultiOwner) Table() string     { return "m_articles" }
func (morphMultiOwner) MorphName() string { return "article" }

type morphBareParent struct {
	ID    int64  `db:"id"`
	Title string `db:"title"`
}

func (morphBareParent) Table() string     { return "m_articles" }
func (morphBareParent) MorphName() string { return "article" }

type countExec struct {
	*database.DB
	queries int
}

func (c *countExec) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	c.queries++
	return c.DB.QueryContext(ctx, q, args...)
}

func (c *countExec) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	c.queries++
	return c.DB.QueryRowContext(ctx, q, args...)
}

func openMorphDB(t *testing.T) *database.DB {
	t.Helper()

	db, err := database.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := t.Context()
	stmts := []string{
		`CREATE TABLE m_authors (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`,
		`CREATE TABLE m_articles (id INTEGER PRIMARY KEY, title TEXT NOT NULL)`,
		`CREATE TABLE m_videos (id INTEGER PRIMARY KEY, title TEXT NOT NULL)`,
		`CREATE TABLE m_comments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			commentable_type TEXT NOT NULL,
			commentable_id INTEGER NOT NULL,
			author_id INTEGER NOT NULL,
			body TEXT NOT NULL,
			score INTEGER NOT NULL DEFAULT 0,
			deleted_at TIMESTAMP NULL
		)`,
		`CREATE TABLE m_images (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			owner_type TEXT NOT NULL,
			owner_id INTEGER NOT NULL,
			url TEXT NOT NULL
		)`,
	}

	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	authors := []morphAuthor{{ID: 1, Name: "Ada"}, {ID: 2, Name: "Linus"}}
	for i := range authors {
		if err := orm.Create(ctx, db, &authors[i]); err != nil {
			t.Fatal(err)
		}
	}

	// Same IDs (1 and 2) in both m_articles and m_videos to prove morph_type isolation.
	articles := []morphArticle{{ID: 1, Title: "Go Generics"}, {ID: 2, Title: "Empty Article"}}
	for i := range articles {
		if err := orm.Create(ctx, db, &articles[i]); err != nil {
			t.Fatal(err)
		}
	}

	videos := []morphVideo{{ID: 1, Title: "Intro Video"}, {ID: 2, Title: "Silent Video"}}
	for i := range videos {
		if err := orm.Create(ctx, db, &videos[i]); err != nil {
			t.Fatal(err)
		}
	}

	comments := []morphComment{
		{CommentableType: "article", CommentableID: 1, AuthorID: 1, Body: "a1", Score: 10},
		{CommentableType: "article", CommentableID: 1, AuthorID: 2, Body: "a2", Score: 30},
		{CommentableType: "article", CommentableID: 1, AuthorID: 1, Body: "a3", Score: 20},
		{CommentableType: "article", CommentableID: 1, AuthorID: 1, Body: "deleted", Score: 99},
		{CommentableType: "video", CommentableID: 1, AuthorID: 2, Body: "v1", Score: 50},
		{CommentableType: "video", CommentableID: 2, AuthorID: 1, Body: "v2", Score: 5},
	}
	for i := range comments {
		if err := orm.Create(ctx, db, &comments[i]); err != nil {
			t.Fatal(err)
		}
	}

	if err := orm.Delete(ctx, db, &comments[3]); err != nil {
		t.Fatal(err)
	}

	images := []morphImage{
		{OwnerType: "article", OwnerID: 1, URL: "/img/article-1.png"},
		{OwnerType: "video", OwnerID: 1, URL: "/img/video-1.png"},
	}
	for i := range images {
		if err := orm.Create(ctx, db, &images[i]); err != nil {
			t.Fatal(err)
		}
	}

	return db
}

func TestMorphManyAndMorphOne(t *testing.T) {
	t.Parallel()

	db := openMorphDB(t)
	ctx := t.Context()

	// Unloaded morph relations return ErrNotLoaded and omit from JSON.
	plain, err := orm.QueryOf[morphArticle](db).Find(ctx, int64(1))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := plain.Comments.Get(); !errors.Is(err, orm.ErrNotLoaded) {
		t.Errorf("unloaded MorphMany.Get() = %v, want ErrNotLoaded", err)
	}

	if _, err := plain.Cover.Get(); !errors.Is(err, orm.ErrNotLoaded) {
		t.Errorf("unloaded MorphOne.Get() = %v, want ErrNotLoaded", err)
	}

	raw, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(raw), `"comments"`) || strings.Contains(string(raw), `"cover"`) {
		t.Errorf("unloaded morph fields present in JSON: %s", raw)
	}

	// Eager loading With (nested + MorphOne + WithCount) in 5 queries total:
	// 1 articles + 1 comments + 1 authors + 1 cover + 1 count.
	ce := &countExec{DB: db}

	articles, err := orm.QueryOf[morphArticle](ce).
		OrderBy("id", orm.Asc).
		With("Comments.Author", "Cover").
		WithCount("Comments").
		Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if ce.queries != 5 {
		t.Errorf("query count = %d, want 5", ce.queries)
	}

	if len(articles) != 2 {
		t.Fatalf("len(articles) = %d, want 2", len(articles))
	}

	c1, err := articles[0].Comments.Get()
	if err != nil {
		t.Fatal(err)
	}

	gotBodies := make([]string, len(c1))
	for i, c := range c1 {
		gotBodies[i] = c.Body
	}

	if diff := cmp.Diff([]string{"a1", "a2", "a3"}, gotBodies); diff != "" {
		t.Errorf("article 1 comments (-want +got):\n%s", diff)
	}

	author, err := c1[0].Author.Get()
	if err != nil || author == nil || author.Name != "Ada" {
		t.Errorf("nested author = %+v, %v, want Ada", author, err)
	}

	cover1, err := articles[0].Cover.Get()
	if err != nil || cover1 == nil || cover1.URL != "/img/article-1.png" {
		t.Errorf("article 1 cover = %+v, %v, want /img/article-1.png", cover1, err)
	}

	if articles[0].CommentCount != 3 || articles[1].CommentCount != 0 {
		t.Errorf("counts = (%d, %d), want (3, 0)", articles[0].CommentCount, articles[1].CommentCount)
	}

	// Empty loaded MorphMany marshals as [] and nil MorphOne marshals as null.
	b2, err := json.Marshal(articles[1])
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(b2), `"comments":[]`) || !strings.Contains(string(b2), `"cover":null`) {
		t.Errorf("loaded empty morph JSON = %s, want comments:[] and cover:null", b2)
	}

	// Video 1 has same ID=1 but sees only video rows.
	v1, err := orm.QueryOf[morphVideo](db).With("Comments", "Cover").WithCount("Comments").Find(ctx, int64(1))
	if err != nil {
		t.Fatal(err)
	}

	vc, err := v1.Comments.Get()
	if err != nil || len(vc) != 1 || vc[0].Body != "v1" {
		t.Errorf("video 1 comments = %+v, %v, want [v1]", vc, err)
	}

	vCover, err := v1.Cover.Get()
	if err != nil || vCover == nil || vCover.URL != "/img/video-1.png" {
		t.Errorf("video 1 cover = %+v, %v, want /img/video-1.png", vCover, err)
	}

	if v1.CommentCount != 1 {
		t.Errorf("video 1 CommentCount = %d, want 1", v1.CommentCount)
	}

	// WithWhere + LimitPer on MorphMany.
	top2, err := orm.QueryOf[morphArticle](db).
		OrderBy("id", orm.Asc).
		WithWhere("Comments", func(q orm.Query[morphComment]) orm.Query[morphComment] {
			return q.OrderBy("score", orm.Desc).LimitPer(2)
		}).
		Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	tc, err := top2[0].Comments.Get()
	if err != nil {
		t.Fatal(err)
	}

	gotTop := []string{tc[0].Body, tc[1].Body}
	if diff := cmp.Diff([]string{"a2", "a3"}, gotTop); diff != "" {
		t.Errorf("LimitPer(2) (-want +got):\n%s", diff)
	}

	// WhereHas and WhereDoesntHave isolate morph types even with same IDs.
	hasTitles, err := orm.QueryOf[morphArticle](db).
		OrderBy("id", orm.Asc).
		WhereHas("Comments", func(q orm.Query[morphComment]) orm.Query[morphComment] {
			return q.Where("score", ">=", 20)
		}).
		Pluck[string](ctx, "title")
	if err != nil || !slices.Equal(hasTitles, []string{"Go Generics"}) {
		t.Errorf("WhereHas = %v, %v, want [Go Generics]", hasTitles, err)
	}

	noTitles, err := orm.QueryOf[morphArticle](db).
		OrderBy("id", orm.Asc).
		WhereDoesntHave[morphComment]("Comments", nil).
		Pluck[string](ctx, "title")
	if err != nil || !slices.Equal(noTitles, []string{"Empty Article"}) {
		t.Errorf("WhereDoesntHave = %v, %v, want [Empty Article]", noTitles, err)
	}
}

func TestSecurity_A01_MorphKeepsTypeIsolationUnderOrWhere(t *testing.T) {
	t.Parallel()

	db := openMorphDB(t)
	ctx := t.Context()

	// An OR inside WithWhere must never escape commentable_type = 'article'.
	articles, err := orm.QueryOf[morphArticle](db).
		Where("id", int64(1)).
		WithWhere("Comments", func(q orm.Query[morphComment]) orm.Query[morphComment] {
			return q.Where("body", "a1").OrWhere("body", "v1")
		}).
		Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	cs, err := articles[0].Comments.Get()
	if err != nil {
		t.Fatal(err)
	}

	if len(cs) != 1 || cs[0].Body != "a1" {
		t.Errorf("WithWhere(OrWhere) leaked cross-type rows: %+v, want only [a1]", cs)
	}

	// An OR inside WhereHas must never match video comments (id=2 has video comment v2, no article comments).
	ids, err := orm.QueryOf[morphArticle](db).
		WhereHas("Comments", func(q orm.Query[morphComment]) orm.Query[morphComment] {
			return q.Where("body", "v2").OrWhere("score", 5)
		}).
		Pluck[int64](ctx, "id")
	if err != nil {
		t.Fatal(err)
	}

	if len(ids) != 0 {
		t.Errorf("WhereHas(OrWhere) matched cross-type ids %v, want empty", ids)
	}
}

func TestSecurity_A01_MorphParentFailsClosedOnTypeMismatch(t *testing.T) {
	t.Parallel()

	db := openMorphDB(t)
	ctx := t.Context()

	// Valid parent lookup (both value and pointer child).
	artComment := morphComment{CommentableType: "article", CommentableID: 1}
	art, err := orm.MorphParent[morphArticle](ctx, db, artComment)
	if err != nil || art.ID != 1 || art.Title != "Go Generics" {
		t.Fatalf("MorphParent[morphArticle](value) = %+v, %v, want article 1", art, err)
	}

	artPtr, err := orm.MorphParent[morphArticle](ctx, db, &artComment)
	if err != nil || artPtr.ID != 1 {
		t.Fatalf("MorphParent[morphArticle](ptr) = %+v, %v, want article 1", artPtr, err)
	}

	// Mismatched, empty, or unknown morph types MUST fail with ErrMorphType without querying DB.
	cases := []struct {
		name  string
		child morphComment
	}{
		{"wrong_type", morphComment{CommentableType: "video", CommentableID: 1}},
		{"empty_type", morphComment{CommentableType: "", CommentableID: 1}},
		{"unknown_type", morphComment{CommentableType: "legacy_podcast", CommentableID: 1}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ce := &countExec{DB: db}

			_, err := orm.MorphParent[morphArticle](ctx, ce, tc.child)
			if !errors.Is(err, orm.ErrMorphType) {
				t.Errorf("MorphParent(%s) err = %v, want ErrMorphType", tc.name, err)
			}

			if ce.queries != 0 {
				t.Errorf("MorphParent(%s) ran %d queries, want 0", tc.name, ce.queries)
			}
		})
	}

	// Missing parent row returns ErrNotFound.
	orphan := morphComment{CommentableType: "article", CommentableID: 999}
	if _, err := orm.MorphParent[morphArticle](ctx, db, orphan); !errors.Is(err, orm.ErrNotFound) {
		t.Errorf("MorphParent(orphan) = %v, want ErrNotFound", err)
	}

	// Multiple morph relations to same child require MorphRelation.
	img := morphImage{OwnerType: "article", OwnerID: 1}
	if _, err := orm.MorphParent[morphMultiOwner](ctx, db, img); err == nil {
		t.Error("MorphParent with ambiguous morph relations = nil, want error")
	}

	multi, err := orm.MorphParent[morphMultiOwner](ctx, db, img, orm.MorphRelation("Cover"))
	if err != nil || multi.ID != 1 {
		t.Errorf("MorphParent with MorphRelation = %+v, %v, want id 1", multi, err)
	}

	// Parent without a morph field works with explicit MorphColumns.
	bare, err := orm.MorphParent[morphBareParent](
		ctx, db, artComment, orm.MorphColumns("commentable_type", "commentable_id"),
	)
	if err != nil || bare.ID != 1 {
		t.Errorf("MorphParent with MorphColumns = %+v, %v, want id 1", bare, err)
	}
}

func TestMorphRefusesJoinRelation(t *testing.T) {
	t.Parallel()

	db := openMorphDB(t)
	ctx := t.Context()

	if _, err := orm.QueryOf[morphArticle](db).JoinRelation("Comments").Get(ctx); err == nil {
		t.Error("JoinRelation(MorphMany) = nil, want error")
	}

	if _, err := orm.QueryOf[morphArticle](db).LeftJoinRelation("Cover").Get(ctx); err == nil {
		t.Error("LeftJoinRelation(MorphOne) = nil, want error")
	}
}

type badMorphNoMorpher struct {
	ID       int64                       `db:"id"`
	Comments orm.MorphMany[morphComment] `        orm:"type:commentable_type,fk:commentable_id"`
}

type badMorphEmptyName struct {
	ID       int64                       `db:"id"`
	Comments orm.MorphMany[morphComment] `        orm:"type:commentable_type,fk:commentable_id"`
}

func (badMorphEmptyName) MorphName() string { return "   " }

type badMorphMissingTag struct {
	ID       int64                       `db:"id"`
	Comments orm.MorphMany[morphComment] `        orm:"fk:commentable_id"`
}

func (badMorphMissingTag) MorphName() string { return "bad" }

type badMorphMissingCol struct {
	ID       int64                       `db:"id"`
	Comments orm.MorphMany[morphComment] `        orm:"type:no_such_col,fk:commentable_id"`
}

func (badMorphMissingCol) MorphName() string { return "bad" }

type badMorphCountOne struct {
	ID         int64                    `db:"id"`
	Cover      orm.MorphOne[morphImage] `        orm:"type:owner_type,fk:owner_id"`
	CoverCount int64                    `        orm:"count:Cover"`
}

func (badMorphCountOne) MorphName() string { return "bad" }

func TestMorphModelValidationPanics(t *testing.T) {
	t.Parallel()

	assertPanics := func(t *testing.T, name string, fn func()) {
		t.Helper()

		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic, want panic", name)
			}
		}()

		fn()
	}

	assertPanics(t, "no Morpher", func() { orm.QueryOf[badMorphNoMorpher](nil) })
	assertPanics(t, "empty MorphName", func() { orm.QueryOf[badMorphEmptyName](nil) })
	assertPanics(t, "missing type tag", func() { orm.QueryOf[badMorphMissingTag](nil) })
	assertPanics(t, "missing child column", func() { orm.QueryOf[badMorphMissingCol](nil) })
	assertPanics(t, "count on MorphOne", func() { orm.QueryOf[badMorphCountOne](nil) })
}
