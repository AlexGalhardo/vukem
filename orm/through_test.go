package orm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/uuid"
)

type thCountry struct {
	ID   int64  `json:"ID"`
	Name string `json:"Name"`

	Posts     HasManyThrough[thPost, thUser] `json:"posts,omitzero"    orm:"fk:country_id,through_fk:user_id"`
	TopPost   HasOneThrough[thPost, thUser]  `json:"top_post,omitzero" orm:"fk:country_id,through_fk:user_id"`
	PostCount int64                          `json:"post_count"        orm:"count:Posts"`
}

func (thCountry) Table() string { return "th_countries" }

type thUser struct {
	SoftDeletes

	ID        int64 `db:"id"`
	CountryID int64
	Name      string
}

func (thUser) Table() string { return "th_users" }

type thPost struct {
	SoftDeletes

	ID     int64 `db:"id"`
	UserID int64
	Title  string
	Views  int64

	User BelongsTo[thUser] `orm:"fk:user_id"`
}

func (thPost) Table() string { return "th_posts" }

// thSupplier takes the default column names: th_account.th_supplier_id and
// th_history.th_account_id.
type thSupplier struct {
	ID int64 `db:"id"`

	History HasOneThrough[thHistory, thAccount]
}

type thAccount struct {
	ID           int64 `db:"id"`
	ThSupplierID int64
}

type thHistory struct {
	ID          int64 `db:"id"`
	ThAccountID int64
	Note        string
}

// thNode walks the same table twice.
type thNode struct {
	ID       int64 `db:"id"`
	ParentID *int64
	Name     string

	Grandchildren HasManyThrough[thNode, thNode] `orm:"fk:parent_id,through_fk:parent_id"`
}

func (thNode) Table() string { return "th_nodes" }

type thOrg struct {
	ID uuid.UUID `db:"id"`

	Docs     HasManyThrough[thDoc, thTeam] `orm:"fk:org_id,through_fk:team_id"`
	DocCount int64                         `orm:"count:Docs"`
}

type thTeam struct {
	ID    uuid.UUID `db:"id"`
	OrgID uuid.UUID
}

type thDoc struct {
	ID     int64 `db:"id"`
	TeamID uuid.UUID
	Title  string
}

const thDDL = `
CREATE TABLE th_countries (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE th_users (id INTEGER PRIMARY KEY, deleted_at TIMESTAMP, country_id INTEGER NOT NULL, name TEXT NOT NULL);
CREATE TABLE th_posts (id INTEGER PRIMARY KEY, deleted_at TIMESTAMP, user_id INTEGER NOT NULL, title TEXT NOT NULL, views INTEGER NOT NULL);
INSERT INTO th_countries VALUES (1, 'br'), (2, 'pt'), (3, 'jp');
INSERT INTO th_users VALUES (1, NULL, 1, 'ana'), (2, NULL, 1, 'bia'), (3, NULL, 2, 'caio'), (4, '2026-01-01 00:00:00', 2, 'gone');
INSERT INTO th_posts VALUES (1, NULL, 1, 'a', 10), (2, NULL, 2, 'b', 30), (3, NULL, 1, 'c', 20),
	(4, NULL, 3, 'd', 5), (5, NULL, 4, 'by a trashed user', 99), (6, '2026-01-01 00:00:00', 1, 'trashed', 99);
CREATE TABLE th_suppliers (id INTEGER PRIMARY KEY);
CREATE TABLE th_accounts (id INTEGER PRIMARY KEY, th_supplier_id INTEGER NOT NULL);
CREATE TABLE th_histories (id INTEGER PRIMARY KEY, th_account_id INTEGER NOT NULL, note TEXT NOT NULL);
INSERT INTO th_suppliers VALUES (1), (2);
INSERT INTO th_accounts VALUES (7, 1);
INSERT INTO th_histories VALUES (9, 7, 'first');
CREATE TABLE th_nodes (id INTEGER PRIMARY KEY, parent_id INTEGER, name TEXT NOT NULL);
INSERT INTO th_nodes VALUES (1, NULL, 'root'), (2, 1, 'child'), (3, 2, 'grandchild'), (4, 3, 'great');
CREATE TABLE th_orgs (id TEXT PRIMARY KEY);
CREATE TABLE th_teams (id TEXT PRIMARY KEY, org_id TEXT NOT NULL);
CREATE TABLE th_docs (id INTEGER PRIMARY KEY, team_id TEXT NOT NULL, title TEXT NOT NULL);
`

func thSetup(t *testing.T) (*database.DB, context.Context) {
	t.Helper()

	db, ctx := setup(t)

	for stmt := range strings.SplitSeq(thDDL, ";\n") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}

		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	return db, ctx
}

func postTitles(t *testing.T, countries []thCountry) []string {
	t.Helper()

	out := make([]string, len(countries))

	for i := range countries {
		posts, err := countries[i].Posts.Get()
		if err != nil {
			t.Fatal(err)
		}

		titles := make([]string, len(posts))
		for j := range posts {
			titles[j] = posts[j].Title
		}

		out[i] = strings.Join(titles, ",")
	}

	return out
}

func countryNames(ctx context.Context, t *testing.T, q Query[thCountry]) []string {
	t.Helper()

	names, err := q.OrderBy("id", Asc).Pluck[string](ctx, "name")
	if err != nil {
		t.Fatal(err)
	}

	return names
}

func TestHasManyThrough(t *testing.T) {
	t.Parallel()

	db, ctx := thSetup(t)
	rec := &queryLogEx{Executor: db}

	got, err := QueryOf[thCountry](rec).With("Posts", "TopPost", "Posts.User").WithCount("Posts").
		OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Countries, posts, top post, the posts' users, the count.
	if len(rec.queries) != 5 {
		t.Errorf("queries = %d, want 5", len(rec.queries))
	}

	// A trashed user's post and a trashed post are not reached.
	if diff := cmp.Diff([]string{"a,b,c", "d", ""}, postTitles(t, got)); diff != "" {
		t.Errorf("posts (-want +got):\n%s", diff)
	}

	counts := []int64{got[0].PostCount, got[1].PostCount, got[2].PostCount}
	if diff := cmp.Diff([]int64{3, 1, 0}, counts); diff != "" {
		t.Errorf("counts (-want +got):\n%s", diff)
	}

	top, err := got[0].TopPost.Get()
	if err != nil || top == nil || top.Title != "a" {
		t.Errorf("top post = %+v, %v; want the first by key", top, err)
	}

	if none, err := got[2].TopPost.Get(); err != nil || none != nil {
		t.Errorf("top post of a country without posts = %+v, %v", none, err)
	}

	posts, err := got[0].Posts.Get()
	if err != nil {
		t.Fatal(err)
	}

	if u, err := posts[1].User.Get(); err != nil || u == nil || u.Name != "bia" {
		t.Errorf("nested user = %+v, %v", u, err)
	}
}

func TestHasManyThroughRestricted(t *testing.T) {
	t.Parallel()

	db, ctx := thSetup(t)

	byViews := func(q Query[thPost]) Query[thPost] {
		return q.Where("views", ">", 10).OrderBy("views", Desc)
	}

	got, err := QueryOf[thCountry](db).WithWhere("Posts", byViews).OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"b,c", "", ""}, postTitles(t, got)); diff != "" {
		t.Errorf("restricted (-want +got):\n%s", diff)
	}

	// WithTrashed reaches trashed posts, never a trashed user's.
	got, err = QueryOf[thCountry](db).
		WithWhere("Posts", func(q Query[thPost]) Query[thPost] {
			return q.WithTrashed().OrderBy("views", Desc).LimitPer(2)
		}).
		OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"trashed,b", "d", ""}, postTitles(t, got)); diff != "" {
		t.Errorf("limit per country (-want +got):\n%s", diff)
	}

	err = QueryOf[thCountry](db).WithWhere("TopPost", func(q Query[thPost]) Query[thPost] {
		return q.OrderBy("id", Asc).LimitPer(1)
	}).err
	if err == nil {
		t.Error("LimitPer on a has-one-through was accepted")
	}
}

func TestHasManyThroughFilters(t *testing.T) {
	t.Parallel()

	db, ctx := thSetup(t)
	base := QueryOf[thCountry](db)
	popular := func(q Query[thPost]) Query[thPost] { return q.Where("views", ">=", 30) }

	// The only post with 99 views belongs to a trashed user or is trashed.
	tests := []struct {
		name string
		q    Query[thCountry]
		want []string
	}{
		{"has", base.WhereHas("Posts", popular), []string{"br"}},
		{"has any", base.WhereHas[thPost]("Posts", nil), []string{"br", "pt"}},
		{"does not have", base.WhereDoesntHave[thPost]("Posts", nil), []string{"jp"}},
		{"has one", base.WhereHas("TopPost", popular), []string{"br"}},
		{"join", base.JoinRelation("Posts").Where("th_posts.views", "<", 10), []string{"pt"}},
		{"join reaches the middle", base.JoinRelation("Posts").Where("th_users.name", "bia"), []string{"br"}},
	}

	for _, tt := range tests {
		if diff := cmp.Diff(tt.want, countryNames(ctx, t, tt.q)); diff != "" {
			t.Errorf("%s (-want +got):\n%s", tt.name, diff)
		}
	}

	query, _, err := base.WhereHas[thPost]("Posts", nil).SQL()
	if err != nil {
		t.Fatal(err)
	}

	want := `SELECT "id", "name" FROM "th_countries" WHERE EXISTS (SELECT 1 FROM "th_posts" ` +
		`INNER JOIN (SELECT "country_id" AS vukem_parent, "id" AS vukem_child FROM "th_users" ` +
		`WHERE "deleted_at" IS NULL) AS vukem_link ON vukem_link.vukem_child = "th_posts"."user_id" ` +
		`WHERE "th_posts"."deleted_at" IS NULL AND vukem_link.vukem_parent = "th_countries"."id")`
	if diff := cmp.Diff(want, query); diff != "" {
		t.Errorf("WhereHas SQL (-want +got):\n%s", diff)
	}
}

func TestHasThroughDefaultsAndSelf(t *testing.T) {
	t.Parallel()

	db, ctx := thSetup(t)

	suppliers, err := QueryOf[thSupplier](db).With("History").OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if h, err := suppliers[0].History.Get(); err != nil || h == nil || h.Note != "first" {
		t.Errorf("history = %+v, %v", h, err)
	}

	nodes, err := QueryOf[thNode](db).With("Grandchildren").OrderBy("id", Asc).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var got []string

	for _, n := range nodes {
		kids, err := n.Grandchildren.Get()
		if err != nil {
			t.Fatal(err)
		}

		for _, k := range kids {
			got = append(got, n.Name+":"+k.Name)
		}
	}

	if diff := cmp.Diff([]string{"root:grandchild", "child:great"}, got); diff != "" {
		t.Errorf("grandchildren (-want +got):\n%s", diff)
	}
}

func TestHasManyThroughUUIDKeys(t *testing.T) {
	t.Parallel()

	db, ctx := thSetup(t)

	org := thOrg{ID: uuid.NewV7()}
	team := thTeam{ID: uuid.NewV7(), OrgID: org.ID}

	if err := Create(ctx, db, &org); err != nil {
		t.Fatal(err)
	}

	if err := Create(ctx, db, &team); err != nil {
		t.Fatal(err)
	}

	doc := thDoc{TeamID: team.ID, Title: "plan"}
	if err := Create(ctx, db, &doc); err != nil {
		t.Fatal(err)
	}

	got, err := QueryOf[thOrg](db).With("Docs").WithCount("Docs").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	docs, err := got[0].Docs.Get()
	if err != nil || len(docs) != 1 || docs[0].Title != "plan" || got[0].DocCount != 1 {
		t.Errorf("docs = %+v (count %d), %v", docs, got[0].DocCount, err)
	}
}

func TestHasThroughJSONAndWrites(t *testing.T) {
	t.Parallel()

	db, ctx := thSetup(t)

	var c thCountry
	if _, err := c.Posts.Get(); !errors.Is(err, ErrNotLoaded) || c.Posts.Loaded() || c.TopPost.Loaded() {
		t.Errorf("unloaded relation = %v", err)
	}

	got, err := QueryOf[thCountry](db).With("Posts", "TopPost").Find(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}

	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"ID":3,"Name":"jp","posts":[],"top_post":null,"post_count":0}`
	if string(b) != want {
		t.Errorf("JSON = %s, want %s", b, want)
	}

	if err := Attach(ctx, db, &got, "Posts", 1); err == nil {
		t.Error("Attach on a has-many-through was accepted")
	}
}

// Invalid declarations: each model must panic when it is first checked.
type thNoFK struct {
	ID    int64                          `db:"id"`
	Posts HasManyThrough[thPost, thUser] `        orm:"fk:nope,through_fk:user_id"`
}

type thNoThroughFK struct {
	ID    int64                          `db:"id"`
	Posts HasManyThrough[thPost, thUser] `        orm:"fk:country_id,through_fk:nope"`
}

type thPivotTag struct {
	ID    int64                          `db:"id"`
	Posts HasManyThrough[thPost, thUser] `        orm:"fk:country_id,through_fk:user_id,pivot:x"`
}

type thPair struct {
	A, B  int64
	OwnID int64
}

func (thPair) PrimaryKeys() []string { return []string{"a", "b"} }

type thCompositeThrough struct {
	ID    int64                          `db:"id"`
	Posts HasManyThrough[thPost, thPair] `        orm:"fk:own_id,through_fk:user_id"`
}

type thThroughOnOther struct {
	ID    int64           `db:"id"`
	Posts HasMany[thPost] `        orm:"through_fk:user_id"`
}

type thCompositeOwner struct {
	A, B  int64
	Posts HasManyThrough[thPost, thUser] `orm:"fk:country_id,through_fk:user_id"`
}

func (thCompositeOwner) PrimaryKeys() []string { return []string{"a", "b"} }

func TestHasThroughMistakes(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		check func()
		want  string
	}{
		"fk not on the through model":    {func() { metaOf[thNoFK]() }, `"nope"`},
		"through_fk not on the related":  {func() { metaOf[thNoThroughFK]() }, `"nope"`},
		"a pivot":                        {func() { metaOf[thPivotTag]() }, "pivot"},
		"composite through model":        {func() { metaOf[thCompositeThrough]() }, "composite"},
		"through_fk on another relation": {func() { metaOf[thThroughOnOther]() }, "through_fk"},
	} {
		func() {
			defer func() {
				p, _ := recover().(string)
				if !strings.Contains(p, tt.want) {
					t.Errorf("%s: panic = %q, want it to mention %q", name, p, tt.want)
				}
			}()

			tt.check()
		}()
	}

	db, ctx := thSetup(t)

	if _, err := db.ExecContext(ctx, `CREATE TABLE th_composite_owners (a INTEGER, b INTEGER)`); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO th_composite_owners VALUES (1, 1)`); err != nil {
		t.Fatal(err)
	}

	_, err := QueryOf[thCompositeOwner](db).With("Posts").Get(ctx)
	if err == nil || !strings.Contains(err.Error(), "composite") {
		t.Errorf("composite owner: err = %v", err)
	}
}

// TestSecurity_A01_HasThroughKeepsScope: a scope on the parents survives an
// OR inside the relation filter, and a trashed intermediate row (a removed
// member, say) grants nothing anywhere.
func TestSecurity_A01_HasThroughKeepsScope(t *testing.T) {
	t.Parallel()

	db, ctx := thSetup(t)

	scope := func(q Query[thCountry]) Query[thCountry] { return q.Where("name", "pt") }

	got := countryNames(ctx, t, QueryOf[thCountry](db).Scope(scope).
		WhereHas("Posts", func(q Query[thPost]) Query[thPost] {
			return q.Where("views", ">", 0).OrWhere("views", "<", 1000)
		}))
	if diff := cmp.Diff([]string{"pt"}, got); diff != "" {
		t.Errorf("scoped (-want +got):\n%s", diff)
	}

	countries, err := QueryOf[thCountry](db).Scope(scope).
		WithWhere("Posts", func(q Query[thPost]) Query[thPost] {
			return q.Where("views", ">", 0).OrWhere("views", "<", 1000)
		}).
		WithCount("Posts").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{"d"}, postTitles(t, countries)); diff != "" {
		t.Errorf("posts of the scoped country (-want +got):\n%s", diff)
	}

	if countries[0].PostCount != 1 {
		t.Errorf("count = %d, want 1", countries[0].PostCount)
	}

	if _, err := QueryOf[thCountry](db).WhereHas[thPost](`Posts" OR 1=1 --`, nil).Get(ctx); err == nil {
		t.Error("a hostile relation name was accepted")
	}
}
