package orm_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/tenancy"
	"github.com/AlexGalhardo/vukem/ulid"
	"github.com/AlexGalhardo/vukem/uuid"
	"github.com/AlexGalhardo/vukem/web"
)

type countingExec struct {
	database.Executor
	queries atomic.Int32
}

func (c *countingExec) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.queries.Add(1)
	return c.Executor.QueryContext(ctx, query, args...)
}

func (c *countingExec) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.queries.Add(1)
	return c.Executor.QueryRowContext(ctx, query, args...)
}

type mapParams struct {
	ctx    context.Context
	values map[string]string
}

func (m mapParams) Context() context.Context { return m.ctx }
func (m mapParams) Param(name string) string { return m.values[name] }

type bindPost struct {
	orm.Model
	orm.SoftDeletes
	TenantID  string
	Slug      string
	Title     string
	Published bool
	Featured  bool
}

func (bindPost) Table() string { return "bind_posts" }

type bindUUIDItem struct {
	ID   uuid.UUID `db:"id"`
	Name string
}

func (bindUUIDItem) Table() string { return "bind_uuid_items" }

type bindULIDItem struct {
	ID   string `db:"id" orm:"ulid"`
	Name string
}

func (bindULIDItem) Table() string { return "bind_ulid_items" }

type bindPlainULIDItem struct {
	ID   string `db:"id"`
	Name string
}

func (bindPlainULIDItem) Table() string { return "bind_ulid_items" }

type bindComposite struct {
	UserID int64
	ItemID int64
	Code   string
}

func (bindComposite) Table() string         { return "bind_composites" }
func (bindComposite) PrimaryKeys() []string { return []string{"user_id", "item_id"} }

type badULIDTag struct {
	ID int64 `db:"id" orm:"ulid"`
}

func setupBindDB(t *testing.T) (*database.DB, context.Context) {
	t.Helper()

	ctx := t.Context()
	db, err := database.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	for _, stmt := range []string{
		`CREATE TABLE bind_posts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TIMESTAMP,
			updated_at TIMESTAMP,
			deleted_at TIMESTAMP,
			tenant_id TEXT NOT NULL,
			slug TEXT NOT NULL UNIQUE,
			title TEXT NOT NULL,
			published BOOLEAN NOT NULL DEFAULT 0,
			featured BOOLEAN NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE bind_uuid_items (id TEXT PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE bind_ulid_items (id CHAR(26) PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE bind_composites (
			user_id INTEGER NOT NULL,
			item_id INTEGER NOT NULL,
			code TEXT NOT NULL,
			PRIMARY KEY (user_id, item_id)
		)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	return db, ctx
}

func TestFromParamIntAndByColumn(t *testing.T) {
	t.Parallel()

	db, ctx := setupBindDB(t)

	p1 := bindPost{TenantID: "acme", Slug: "hello-go", Title: "Hello Go", Published: true}
	p2 := bindPost{TenantID: "acme", Slug: "draft-post", Title: "Draft", Published: false}

	for _, p := range []*bindPost{&p1, &p2} {
		if err := orm.Create(ctx, db, p); err != nil {
			t.Fatal(err)
		}
	}

	// Primary key lookup.
	p1Params := mapParams{ctx: ctx, values: map[string]string{"post": strconv.FormatInt(p1.ID, 10)}}

	got, err := orm.FromParam[bindPost](p1Params, db, "post")
	if err != nil || got.Title != "Hello Go" {
		t.Fatalf("FromParam(id) = %+v, %v", got, err)
	}

	// Scoped lookup by slug.
	got, err = orm.QueryOf[bindPost](db).Where("published", true).FromParam(
		mapParams{ctx: ctx, values: map[string]string{"slug": "hello-go"}},
		"slug",
		orm.ByColumn("slug"),
	)
	if err != nil || got.ID != p1.ID {
		t.Fatalf("FromParam(slug) = %+v, %v", got, err)
	}

	// Draft post is hidden by the published scope.
	if _, err := orm.QueryOf[bindPost](db).Where("published", true).FromParam(
		mapParams{ctx: ctx, values: map[string]string{"slug": "draft-post"}},
		"slug",
		orm.ByColumn("slug"),
	); !errors.Is(err, orm.ErrNotFound) {
		t.Fatalf("FromParam(unpublished) = %v, want ErrNotFound", err)
	}

	// Soft-deleted row is 404 unless WithTrashed is explicitly applied.
	if err := orm.Delete(ctx, db, &p2); err != nil {
		t.Fatal(err)
	}

	p2Params := mapParams{ctx: ctx, values: map[string]string{"post": strconv.FormatInt(p2.ID, 10)}}
	if _, err := orm.FromParam[bindPost](p2Params, db, "post"); !errors.Is(err, orm.ErrNotFound) {
		t.Fatalf("FromParam(trashed) = %v, want ErrNotFound", err)
	}

	if trashed, err := orm.QueryOf[bindPost](db).WithTrashed().FromParam(
		p2Params, "post",
	); err != nil || trashed.ID != p2.ID {
		t.Fatalf("WithTrashed.FromParam = %+v, %v", trashed, err)
	}

	// Unknown column or "*" is refused with an error (not ErrNotFound).
	for _, col := range []string{"no_such_col", "*"} {
		_, err := orm.FromParam[bindPost](
			mapParams{ctx: ctx, values: map[string]string{"post": "1"}},
			db,
			"post",
			orm.ByColumn(col),
		)
		if err == nil || errors.Is(err, orm.ErrNotFound) {
			t.Errorf("ByColumn(%q) = %v, want non-ErrNotFound error", col, err)
		}
	}

	// Nil ParamReader fails cleanly without panicking.
	if _, err := orm.FromParam[bindPost](nil, db, "post"); err == nil {
		t.Error("FromParam(nil) = nil, want error")
	}
}

func TestFromParamInvalidFormatSkipsDatabase(t *testing.T) {
	t.Parallel()

	db, ctx := setupBindDB(t)
	ce := &countingExec{Executor: db}

	// Invalid integer formats never hit the DB.
	for _, bad := range []string{"", "abc", "12.5", " 1", "99999999999999999999999999999"} {
		_, err := orm.FromParam[bindPost](mapParams{ctx: ctx, values: map[string]string{"id": bad}}, ce, "id")
		if !errors.Is(err, orm.ErrNotFound) {
			t.Errorf("int param %q = %v, want ErrNotFound", bad, err)
		}
	}

	// Invalid UUID formats never hit the DB.
	for _, bad := range []string{"", "not-a-uuid", "123", "550e8400e29b41d4a716446655440000"} {
		_, err := orm.FromParam[bindUUIDItem](mapParams{ctx: ctx, values: map[string]string{"id": bad}}, ce, "id")
		if !errors.Is(err, orm.ErrNotFound) {
			t.Errorf("uuid param %q = %v, want ErrNotFound", bad, err)
		}
	}

	// Invalid ULID formats (struct tag and AsULID option) never hit the DB.
	for _, bad := range []string{"", "short", "01KAB2M4R1R4Q5WJ2B6PM9NZ3I", "ZZZZZZZZZZZZZZZZZZZZZZZZZZ"} {
		_, err := orm.FromParam[bindULIDItem](mapParams{ctx: ctx, values: map[string]string{"id": bad}}, ce, "id")
		if !errors.Is(err, orm.ErrNotFound) {
			t.Errorf("tagged ulid param %q = %v, want ErrNotFound", bad, err)
		}

		_, err = orm.FromParam[bindPlainULIDItem](
			mapParams{ctx: ctx, values: map[string]string{"id": bad}},
			ce,
			"id",
			orm.AsULID(),
		)
		if !errors.Is(err, orm.ErrNotFound) {
			t.Errorf("AsULID param %q = %v, want ErrNotFound", bad, err)
		}
	}

	// Empty slug never hits the DB.
	if _, err := orm.FromParam[bindPost](
		mapParams{ctx: ctx, values: map[string]string{"slug": ""}},
		ce,
		"slug",
		orm.ByColumn("slug"),
	); !errors.Is(err, orm.ErrNotFound) {
		t.Errorf("empty slug = %v, want ErrNotFound", err)
	}

	if got := ce.queries.Load(); got != 0 {
		t.Fatalf("database queries on invalid params = %d, want 0", got)
	}
}

func TestFromParamUUIDAndULIDFound(t *testing.T) {
	t.Parallel()

	db, ctx := setupBindDB(t)

	uid := uuid.NewV7()
	if err := orm.Create(ctx, db, &bindUUIDItem{ID: uid, Name: "u1"}); err != nil {
		t.Fatal(err)
	}

	// Uppercase UUID input normalizes and matches the stored canonical UUID.
	gotU, err := orm.FromParam[bindUUIDItem](
		mapParams{ctx: ctx, values: map[string]string{"id": strings.ToUpper(uid.String())}},
		db,
		"id",
	)
	if err != nil || gotU.Name != "u1" {
		t.Fatalf("FromParam(UUID) = %+v, %v", gotU, err)
	}

	gen := ulid.NewGenerator()
	lid := gen.New()
	if err := orm.Create(ctx, db, &bindULIDItem{ID: lid, Name: "l1"}); err != nil {
		t.Fatal(err)
	}

	gotL, err := orm.FromParam[bindULIDItem](
		mapParams{ctx: ctx, values: map[string]string{"id": lid}},
		db,
		"id",
	)
	if err != nil || gotL.Name != "l1" {
		t.Fatalf("FromParam(ULID tag) = %+v, %v", gotL, err)
	}

	gotL2, err := orm.FromParam[bindPlainULIDItem](
		mapParams{ctx: ctx, values: map[string]string{"id": lid}},
		db,
		"id",
		orm.AsULID(),
	)
	if err != nil || gotL2.Name != "l1" {
		t.Fatalf("FromParam(AsULID) = %+v, %v", gotL2, err)
	}
}

func TestFromParamCompositeKeyRefusedUnlessByColumn(t *testing.T) {
	t.Parallel()

	db, ctx := setupBindDB(t)

	if err := orm.Create(ctx, db, &bindComposite{UserID: 1, ItemID: 2, Code: "r-1-2"}); err != nil {
		t.Fatal(err)
	}

	// Default PK lookup clearly refuses composite-key models.
	_, err := orm.FromParam[bindComposite](mapParams{ctx: ctx, values: map[string]string{"id": "1"}}, db, "id")
	if err == nil || !strings.Contains(err.Error(), "composite") {
		t.Fatalf("FromParam(composite) = %v, want composite key error", err)
	}

	// Explicit single-column lookup still works.
	got, err := orm.FromParam[bindComposite](
		mapParams{ctx: ctx, values: map[string]string{"code": "r-1-2"}},
		db,
		"code",
		orm.ByColumn("code"),
	)
	if err != nil || got.UserID != 1 || got.ItemID != 2 {
		t.Fatalf("FromParam(composite, ByColumn) = %+v, %v", got, err)
	}
}

func TestULIDTagOnNonStringPanics(t *testing.T) {
	t.Parallel()

	defer func() {
		if recover() == nil {
			t.Fatal("orm:\"ulid\" on int64 did not panic")
		}
	}()

	_ = orm.Columns[badULIDTag]()
}

// TestSecurity_A01_FromParamScopedQueryIsolatesTenants verifies that passing a
// tenant-scoped query (including with OrWhere clauses) through *web.Ctx never
// returns another tenant's row and fails closed without a tenant.
func TestSecurity_A01_FromParamScopedQueryIsolatesTenants(t *testing.T) {
	t.Parallel()

	db, ctx := setupBindDB(t)

	acmePost := bindPost{TenantID: "acme", Slug: "acme-doc", Title: "Acme Secret", Published: true}
	globexPost := bindPost{
		TenantID: "globex", Slug: "globex-doc", Title: "Globex Secret", Published: true, Featured: true,
	}

	for _, p := range []*bindPost{&acmePost, &globexPost} {
		if err := orm.Create(ctx, db, p); err != nil {
			t.Fatal(err)
		}
	}

	r := router.New(&web.Services{})
	r.Get("/posts/{post}", func(c *web.Ctx) error {
		post, err := orm.QueryOf[bindPost](db).
			Scope(tenancy.Scope[bindPost](c.Context(), "tenant_id")).
			FromParam(c, "post")
		if err != nil {
			return err
		}

		return c.String(http.StatusOK, post.Title)
	})
	r.Get("/or-posts/{post}", func(c *web.Ctx) error {
		// Verify grouped() keeps OR conditions from bypassing the route param id.
		post, err := orm.QueryOf[bindPost](db).
			Where("tenant_id", "acme").
			OrWhere("slug", "acme-doc").
			FromParam(c, "post")
		if err != nil {
			return err
		}

		return c.String(http.StatusOK, post.Title)
	})

	call := func(path string, tenant tenancy.ID) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, http.NoBody)
		if tenant != "" {
			req = req.WithContext(tenancy.With(req.Context(), tenant))
		}

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		return rec
	}

	// Own row succeeds.
	rec := call("/posts/"+strconv.FormatInt(acmePost.ID, 10), "acme")
	if rec.Code != http.StatusOK || rec.Body.String() != "Acme Secret" {
		t.Fatalf("own tenant = %d %q, want 200 Acme Secret", rec.Code, rec.Body.String())
	}

	// Another tenant's row answers 404 and never leaks body.
	rec = call("/posts/"+strconv.FormatInt(globexPost.ID, 10), "acme")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Globex") {
		t.Fatalf("other tenant = %d %q, want 404 without body", rec.Code, rec.Body.String())
	}

	// Missing tenant in context fails closed with 404.
	rec = call("/posts/"+strconv.FormatInt(acmePost.ID, 10), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no tenant = %d, want 404", rec.Code)
	}

	// Invalid key format answers 404.
	rec = call("/posts/not-an-id", "acme")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bad id = %d, want 404", rec.Code)
	}

	// OR conditions on the query cannot bypass the parameter filter for another tenant's id.
	rec = call("/or-posts/"+strconv.FormatInt(globexPost.ID, 10), "acme")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("or-posts other tenant id = %d %q, want 404", rec.Code, rec.Body.String())
	}
}
