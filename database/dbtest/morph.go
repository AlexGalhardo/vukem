package dbtest

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
	"github.com/AlexGalhardo/vukem/schema"
)

type morphPost struct {
	ID        int64                    `db:"id"`
	Title     string                   `db:"title"`
	Notes     orm.MorphMany[morphNote] `orm:"type:noteable_type,fk:noteable_id"`
	Cover     orm.MorphOne[morphCover] `orm:"type:owner_type,fk:owner_id"`
	NoteCount int64                    `orm:"count:Notes"`
}

// Table implements orm.Tabler.
func (morphPost) Table() string { return "dbt_morph_posts" }

// MorphName implements orm.Morpher.
func (morphPost) MorphName() string { return "post" }

type morphClip struct {
	ID        int64                    `db:"id"`
	Title     string                   `db:"title"`
	Notes     orm.MorphMany[morphNote] `orm:"type:noteable_type,fk:noteable_id"`
	Cover     orm.MorphOne[morphCover] `orm:"type:owner_type,fk:owner_id"`
	NoteCount int64                    `orm:"count:Notes"`
}

// Table implements orm.Tabler.
func (morphClip) Table() string { return "dbt_morph_clips" }

// MorphName implements orm.Morpher.
func (morphClip) MorphName() string { return "clip" }

type morphNote struct {
	orm.SoftDeletes

	ID           int64  `db:"id"`
	NoteableType string `db:"noteable_type"`
	NoteableID   int64  `db:"noteable_id"`
	Body         string `db:"body"`
	Priority     int    `db:"priority"`
}

// Table implements orm.Tabler.
func (morphNote) Table() string { return "dbt_morph_notes" }

type morphCover struct {
	ID        int64  `db:"id"`
	OwnerType string `db:"owner_type"`
	OwnerID   int64  `db:"owner_id"`
	Path      string `db:"path"`
}

// Table implements orm.Tabler.
func (morphCover) Table() string { return "dbt_morph_covers" }

func createMorphTables(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	s := schema.New(ctx, db)
	mustOK(t, "create morph posts", s.Create("dbt_morph_posts", func(t *schema.Table) {
		t.ID()
		t.String("title")
	}))
	mustOK(t, "create morph clips", s.Create("dbt_morph_clips", func(t *schema.Table) {
		t.ID()
		t.String("title")
	}))
	mustOK(t, "create morph notes", s.Create("dbt_morph_notes", func(t *schema.Table) {
		t.ID()
		t.String("noteable_type")
		t.BigInteger("noteable_id")
		t.String("body")
		t.Integer("priority")
		t.SoftDeletes()
		t.Index("noteable_type", "noteable_id")
	}))
	mustOK(t, "create morph covers", s.Create("dbt_morph_covers", func(t *schema.Table) {
		t.ID()
		t.String("owner_type")
		t.BigInteger("owner_id")
		t.String("path")
		t.Index("owner_type", "owner_id")
	}))
}

func testMorph(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	createMorphTables(ctx, t, db)

	posts := []morphPost{{Title: "alpha"}, {Title: "beta"}}
	create(ctx, t, db, posts)

	clips := []morphClip{{Title: "intro"}}
	create(ctx, t, db, clips)

	notes := []morphNote{
		{NoteableType: "post", NoteableID: posts[0].ID, Body: "p1", Priority: 10},
		{NoteableType: "post", NoteableID: posts[0].ID, Body: "p2", Priority: 30},
		{NoteableType: "post", NoteableID: posts[0].ID, Body: "p3", Priority: 20},
		{NoteableType: "post", NoteableID: posts[0].ID, Body: "trashed", Priority: 99},
		{NoteableType: "clip", NoteableID: clips[0].ID, Body: "c1", Priority: 50},
	}
	create(ctx, t, db, notes)
	mustOK(t, "delete note", orm.Delete(ctx, db, &notes[3]))

	covers := []morphCover{
		{OwnerType: "post", OwnerID: posts[0].ID, Path: "/post.png"},
		{OwnerType: "clip", OwnerID: clips[0].ID, Path: "/clip.png"},
	}
	create(ctx, t, db, covers)

	c := &counter{DB: db}

	got, err := orm.QueryOf[morphPost](c).
		OrderBy("title", orm.Asc).
		With("Notes", "Cover").
		WithCount("Notes").
		Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Posts, notes, cover, count.
	if c.n != 4 {
		t.Errorf("queries = %d, want 4", c.n)
	}

	if got[0].NoteCount != 3 || got[1].NoteCount != 0 {
		t.Errorf("counts = (%d, %d), want (3, 0)", got[0].NoteCount, got[1].NoteCount)
	}

	pNotes, err := got[0].Notes.Get()
	if err != nil || len(pNotes) != 3 {
		t.Fatalf("post notes = %+v, %v, want 3 notes", pNotes, err)
	}

	pCover, err := got[0].Cover.Get()
	if err != nil || pCover == nil || pCover.Path != "/post.png" {
		t.Errorf("post cover = %+v, %v, want /post.png", pCover, err)
	}

	// WithWhere + LimitPer on MorphMany across all dialects.
	limited, err := orm.QueryOf[morphPost](db).
		OrderBy("title", orm.Asc).
		WithWhere("Notes", func(q orm.Query[morphNote]) orm.Query[morphNote] {
			return q.OrderBy("priority", orm.Desc).LimitPer(2)
		}).
		Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	topNotes, err := limited[0].Notes.Get()
	if err != nil || len(topNotes) != 2 || topNotes[0].Body != "p2" || topNotes[1].Body != "p3" {
		t.Errorf("LimitPer(2) = %+v, %v, want [p2 p3]", topNotes, err)
	}

	// WhereHas and WhereDoesntHave.
	hasTitles, err := orm.QueryOf[morphPost](db).
		OrderBy("title", orm.Asc).
		WhereHas("Notes", func(q orm.Query[morphNote]) orm.Query[morphNote] {
			return q.Where("priority", ">=", 30)
		}).
		Pluck[string](ctx, "title")
	if err != nil || !slices.Equal(hasTitles, []string{"alpha"}) {
		t.Errorf("WhereHas = %v, %v, want [alpha]", hasTitles, err)
	}

	emptyTitles, err := orm.QueryOf[morphPost](db).
		OrderBy("title", orm.Asc).
		WhereDoesntHave[morphNote]("Notes", nil).
		Pluck[string](ctx, "title")
	if err != nil || !slices.Equal(emptyTitles, []string{"beta"}) {
		t.Errorf("WhereDoesntHave = %v, %v, want [beta]", emptyTitles, err)
	}

	// JoinRelation is refused for polymorphic relations.
	if _, err := orm.QueryOf[morphPost](db).JoinRelation("Notes").Get(ctx); err == nil {
		t.Error("JoinRelation(Notes) = nil, want error")
	}

	// Typed inverse MorphParent[P] succeeds on matching type and fails closed on mismatch.
	parent, err := orm.MorphParent[morphPost](ctx, db, notes[0])
	if err != nil || parent.ID != posts[0].ID {
		t.Errorf("MorphParent[morphPost] = %+v, %v, want id %d", parent, err, posts[0].ID)
	}

	if _, err := orm.MorphParent[morphPost](ctx, db, notes[4]); !errors.Is(err, orm.ErrMorphType) {
		t.Errorf("MorphParent(wrong type) = %v, want ErrMorphType", err)
	}
}
