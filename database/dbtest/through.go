package dbtest

import (
	"context"
	"slices"
	"testing"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
	"github.com/AlexGalhardo/vukem/schema"
	"github.com/AlexGalhardo/vukem/uuid"
)

// region has the entries of its members: a has-many-through with UUID keys
// and a soft-deletable model in between.
type region struct {
	ID   uuid.UUID
	Name string

	Entries    orm.HasManyThrough[entry, member] `orm:"fk:region_id,through_fk:member_id"`
	TopEntry   orm.HasOneThrough[entry, member]  `orm:"fk:region_id,through_fk:member_id"`
	EntryCount int64                             `orm:"count:Entries"`
}

// Table implements orm.Tabler.
func (region) Table() string { return "dbt_regions" }

type member struct {
	orm.SoftDeletes

	ID       uuid.UUID
	RegionID uuid.UUID
}

// Table implements orm.Tabler.
func (member) Table() string { return "dbt_members" }

type entry struct {
	orm.SoftDeletes

	ID       int64 `db:"id"`
	MemberID uuid.UUID
	Title    string
	Points   int
}

// Table implements orm.Tabler.
func (entry) Table() string { return "dbt_entries" }

func createThroughTables(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	s := schema.New(ctx, db)
	mustOK(t, "create regions", s.Create("dbt_regions", func(t *schema.Table) {
		t.UUID("id").Primary()
		t.String("name")
	}))
	mustOK(t, "create members", s.Create("dbt_members", func(t *schema.Table) {
		t.UUID("id").Primary()
		t.UUID("region_id")
		t.SoftDeletes()
	}))
	mustOK(t, "create entries", s.Create("dbt_entries", func(t *schema.Table) {
		t.ID()
		t.UUID("member_id")
		t.String("title")
		t.Integer("points")
		t.SoftDeletes()
	}))
}

func testThrough(ctx context.Context, t *testing.T, db *database.DB) {
	t.Helper()

	createThroughTables(ctx, t, db)

	regions := []region{
		{ID: uuid.NewV7(), Name: "north"},
		{ID: uuid.NewV7(), Name: "south"},
		{ID: uuid.NewV7(), Name: "empty"},
	}
	create(ctx, t, db, regions)

	members := []member{
		{ID: uuid.NewV7(), RegionID: regions[0].ID},
		{ID: uuid.NewV7(), RegionID: regions[0].ID},
		{ID: uuid.NewV7(), RegionID: regions[1].ID},
		{ID: uuid.NewV7(), RegionID: regions[1].ID},
	}
	create(ctx, t, db, members)

	entries := []entry{
		{MemberID: members[0].ID, Title: "a", Points: 10},
		{MemberID: members[1].ID, Title: "b", Points: 30},
		{MemberID: members[0].ID, Title: "c", Points: 20},
		{MemberID: members[2].ID, Title: "d", Points: 5},
		{MemberID: members[3].ID, Title: "removed member", Points: 99},
	}
	create(ctx, t, db, entries)
	mustOK(t, "remove member", orm.Delete(ctx, db, &members[3]))

	c := &counter{DB: db}
	byName := orm.QueryOf[region](db).OrderBy("name", orm.Asc)

	got, err := orm.QueryOf[region](c).OrderBy("name", orm.Asc).
		With("Entries", "TopEntry").WithCount("Entries").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Regions, entries, top entry, count.
	if c.n != 4 {
		t.Errorf("queries = %d, want 4", c.n)
	}

	// empty, north, south
	if have := entryTitles(t, got); !slices.Equal(have, []string{"", "abc", "d"}) {
		t.Errorf("entries per region = %q", have)
	}

	counts := []int64{got[0].EntryCount, got[1].EntryCount, got[2].EntryCount}
	if !slices.Equal(counts, []int64{0, 3, 1}) {
		t.Errorf("counts = %v", counts)
	}

	if top, err := got[1].TopEntry.Get(); err != nil || top == nil || top.Title != "a" {
		t.Errorf("top entry = %+v, %v", top, err)
	}

	limited, err := byName.WithWhere("Entries", func(q orm.Query[entry]) orm.Query[entry] {
		return q.Where("points", ">", 0).OrderBy("points", orm.Desc).LimitPer(2)
	}).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if have := entryTitles(t, limited); !slices.Equal(have, []string{"", "bc", "d"}) {
		t.Errorf("two best per region = %q", have)
	}

	popular := func(q orm.Query[entry]) orm.Query[entry] { return q.Where("points", ">=", 30) }

	cases := []struct {
		name string
		q    orm.Query[region]
		want []string
	}{
		{"where has", byName.WhereHas("Entries", popular), []string{"north"}},
		{"doesnt have", byName.WhereDoesntHave[entry]("Entries", nil), []string{"empty"}},
		{"join through", byName.JoinRelation("Entries").Where("dbt_entries.points", "<", 10), []string{"south"}},
	}

	for i := range cases {
		c := &cases[i]

		names, err := c.q.Pluck[string](ctx, "name")
		if err != nil || !slices.Equal(names, c.want) {
			t.Errorf("%s = %v, %v; want %v", c.name, names, err, c.want)
		}
	}
}

func entryTitles(t *testing.T, regions []region) []string {
	t.Helper()

	out := make([]string, len(regions))

	for i := range regions {
		es, err := regions[i].Entries.Get()
		if err != nil {
			t.Fatal(err)
		}

		for _, e := range es {
			out[i] += e.Title
		}
	}

	return out
}
