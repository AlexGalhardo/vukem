export type TabFile = {
  path: string;
  lang: "go" | "html" | "bash" | "tsx" | "json" | "protobuf";
  code: string;
  /** Heading shown above the first file of a set that makes up one example. */
  group?: string;
};

export type Tab = {
  id: string;
  label: string;
  /** Docs pages and example files the code is trimmed from; keep them in sync. */
  source: string;
  files: TabFile[];
};

export const tabs: Tab[] = [
  {
    id: "routing",
    label: "Routing",
    source: "basics/routing.mdx, basics/controllers.mdx",
    files: [
      {
        path: "routes/web.go",
        lang: "go",
        code: `package routes

import (
	"github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/middleware"
	"github.com/AlexGalhardo/vukem/router"

	"blog/app/controllers"
)

func Web(r *router.Router, app *vukem.App) error {
	db, err := app.DB()
	if err != nil {
		return err
	}

	posts := controllers.NewPostController(db)

	r.Get("/", controllers.Home).Name("home")

	// Seven routes from the controller's methods:
	// posts.index, posts.show, posts.store...
	r.Resource("posts", posts)

	// A prefix, a name and middleware shared by a group.
	r.Group("/admin", func(g *router.Group) {
		g.Use(middleware.BodyLimit(1 << 20))

		g.Get("/stats", controllers.Stats).Name("stats")
	}).Name("admin.")

	return nil
}`,
      },
      {
        path: "app/controllers/post_controller.go",
        lang: "go",
        code: `package controllers

import (
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
	"github.com/AlexGalhardo/vukem/web"

	"blog/app/models"
)

type PostController struct{ db *database.DB }

func NewPostController(db *database.DB) *PostController {
	return &PostController{db: db}
}

// Show handles GET /posts/{post}.
func (pc *PostController) Show(c *web.Ctx) error {
	post, err := pc.find(c)
	if err != nil {
		return err
	}

	return c.Render("posts/show", post)
}

// find loads the post in the URL, or fails with 404.
func (pc *PostController) find(c *web.Ctx) (models.Post, error) {
	id, err := c.ParamInt("post")
	if err != nil {
		return models.Post{}, err
	}

	return orm.QueryOf[models.Post](pc.db).Find(c.Context(), id)
}`,
      },
    ],
  },
  {
    id: "validation",
    label: "Validation",
    source: "basics/validation.mdx",
    files: [
      {
        path: "app/requests/comment.go",
        lang: "go",
        code: `package requests

import "github.com/AlexGalhardo/vukem/z"

// StoreComment is the input of the comment form.
type StoreComment struct {
	Author string \`json:"author" form:"author"\`
	Body   string \`json:"body"   form:"body"\`
}

// StoreCommentSchema validates StoreComment.
var StoreCommentSchema = z.Struct[StoreComment](z.Shape{
	"author": z.String().Trim().Min(2).Max(60),
	"body":   z.String().Trim().Min(3).Max(500),
})`,
      },
      {
        path: "app/controllers/comment_controller.go",
        lang: "go",
        code: `func (cc *CommentController) Store(c *web.Ctx) error {
	postID, err := c.ParamInt("post")
	if err != nil {
		return err
	}

	in, err := web.Parse(c, requests.StoreCommentSchema)
	if err != nil {
		// Invalid input: Vukem answers 422 (or redirects back).
		return err
	}

	// in is a requests.StoreComment with trimmed, checked fields.
	comment := models.Comment{
		PostID: postID,
		Author: in.Author,
		Body:   in.Body,
	}
	if err := orm.Create(c.Context(), cc.db, &comment); err != nil {
		return err
	}

	_ = c.Flash("success", "Thanks for your comment.")

	return c.RedirectRoute("posts.show", "post", postID)
}`,
      },
      {
        path: "routes/web.go",
        lang: "go",
        code: `r.Resource("posts.comments", controllers.NewCommentController(db))`,
      },
    ],
  },
  {
    id: "orm",
    label: "DB / ORM",
    source: "database/orm.mdx, database/migrations.mdx",
    files: [
      {
        path: "database/migrations/20261016184615_create_posts_table.go",
        lang: "go",
        code: `package migrations

import "github.com/AlexGalhardo/vukem/schema"

func m20261016184615CreatePostsTable() schema.Migration {
	return schema.Migration{
		ID: "20261016184615_create_posts_table",
		Up: func(s *schema.Schema) error {
			return s.Create("posts", func(t *schema.Table) {
				t.ID()
				t.ForeignID("user_id").Constrained().CascadeOnDelete()
				t.String("title")
				t.String("slug").Unique()
				t.Text("body")
				t.Integer("views").Default(0)
				t.Timestamps()
			})
		},
		Down: func(s *schema.Schema) error {
			return s.DropIfExists("posts")
		},
	}
}`,
      },
      {
        path: "app/models/post.go",
        lang: "go",
        code: `package models

import "github.com/AlexGalhardo/vukem/orm"

// Post is a row of the posts table.
type Post struct {
	orm.Model
	UserID int64  \`json:"user_id"\`
	Title  string \`json:"title"\`
	Slug   string \`json:"slug"\`
	Body   string \`json:"body"\`
	Views  int    \`json:"views"\`
}`,
      },
      {
        path: "app/controllers/post_controller.go",
        lang: "go",
        code: `func (h *PostController) Index(c *web.Ctx) error {
	posts, err := orm.QueryOf[models.Post](h.db).
		Where("views", ">=", 100).
		OrderBy("id", orm.Desc).
		Limit(20).
		Get(c.Context())
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, posts)
}

func (h *PostController) Store(c *web.Ctx) error {
	post := models.Post{UserID: 1, Title: "Hello", Slug: "hello"}
	if err := orm.Create(c.Context(), h.db, &post); err != nil {
		return err
	}

	return c.JSON(http.StatusCreated, post)
}`,
      },
    ],
  },
  {
    id: "views",
    label: "Views",
    source: "frontend/htmx.mdx",
    files: [
      {
        path: "resources/views/posts/index.html",
        lang: "html",
        group: "html/template",
        code: `{{define "content"}}
<input type="search" name="q" value="{{.Search}}"
	hx-get="{{route "posts.index"}}"
	hx-trigger="input changed delay:300ms, search"
	hx-target="#post-list">

{{block "post-list" .}}
<ul id="post-list" class="list">
	{{range .Posts}}
	<li><a href="{{route "posts.show" "post" .ID}}">{{.Title}}</a></li>
	{{else}}
	<li class="empty">No posts yet.</li>
	{{end}}
</ul>
{{end}}
{{end}}`,
      },
      {
        path: "app/controllers/post_controller.go",
        lang: "go",
        code: `func (pc *PostController) Index(c *web.Ctx) error {
	q := orm.QueryOf[models.Post](pc.db).OrderBy("id", orm.Desc)
	if search := c.Query("q"); search != "" {
		q = q.Where("title", "LIKE", "%"+search+"%")
	}

	posts, err := q.Get(c.Context())
	if err != nil {
		return err
	}

	if c.WantsJSON() {
		return c.JSON(http.StatusOK, map[string]any{"data": posts})
	}

	data := map[string]any{"Posts": posts, "Search": c.Query("q")}

	// An htmx request gets only the list, a browser the full page.
	return c.Render("posts/index", data, web.Block("post-list"))
}`,
      },
      {
        path: "routes/web.go",
        lang: "go",
        code: `r.Get("/posts", posts.Index).Name("posts.index")`,
      },
      {
        path: "resources/views/layouts/app.html",
        lang: "html",
        group: "htmx 4",
        code: `<meta property="csp-nonce" nonce="{{cspNonce}}">
{{htmxScript (asset "js/htmx.min.js")}}
{{vite "resources/css/app.css" "resources/js/app.ts"}}`,
      },
      {
        path: "resources/views/partials/post_form.html",
        lang: "html",
        code: `<form hx-post="{{route "posts.store"}}" hx-target="#form-errors">
	<input name="title" required minlength="3">
	<button>Add</button>
</form>
<div id="form-errors" role="alert"></div>

<p id="post-count">{{len .Posts}} posts</p>`,
      },
      {
        path: "app/controllers/post_controller.go",
        lang: "go",
        code: `func (pc *PostController) Store(c *web.Ctx) error {
	in, err := web.Parse(c, requests.PostSchema)
	if err != nil {
		// To htmx this is a 422 fragment, swapped into #form-errors.
		return err
	}

	post := models.Post{Title: in.Title}
	if err := orm.Create(c.Context(), pc.db, &post); err != nil {
		return err
	}

	total, err := orm.QueryOf[models.Post](pc.db).Count(c.Context())
	if err != nil {
		return err
	}

	row := template.HTML(
		"<li>" + template.HTMLEscapeString(post.Title) + "</li>",
	)
	label := template.HTML(fmt.Sprintf("%d posts", total))

	// One response, two updates: the new row and the counter.
	html := htmx.Partial("#post-list", "afterbegin", row) +
		htmx.OOB("post-count", "", label)

	return c.HTML(http.StatusCreated, string(html))
}`,
      },
      {
        path: "routes/web.go",
        lang: "go",
        code: `r.Post("/posts", posts.Store).Name("posts.store")`,
      },
      {
        path: "routes/web.go",
        lang: "go",
        group: "Inertia + React",
        code: `r.Use(app.Inertia.Middleware, shareProps(app))

r.Get("/posts", posts.Index).Name("posts.index")
r.Post("/posts", posts.Store).Name("posts.store")`,
      },
      {
        path: "app/controllers/post_controller.go",
        lang: "go",
        code: `func (pc *PostController) Index(c *web.Ctx) error {
	posts, err := orm.QueryOf[models.Post](pc.db).
		OrderBy("id", orm.Desc).
		Get(c.Context())
	if err != nil {
		return err
	}

	// The first visit gets HTML, later visits get this as JSON.
	return inertia.Render(c, "Posts/Index", inertia.Props{
		"posts": posts,
	})
}

func (pc *PostController) Store(c *web.Ctx) error {
	in, err := web.Parse(c, requests.PostSchema)
	if err != nil {
		// Errors land in props.errors on the redirect back.
		return err
	}

	post := models.Post{Title: in.Title}
	if err := orm.Create(c.Context(), pc.db, &post); err != nil {
		return err
	}

	inertia.Flash(c, "success", "Post created.")

	return c.RedirectRoute("posts.index")
}`,
      },
      {
        path: "resources/js/pages/Posts/Index.tsx",
        lang: "tsx",
        code: `import { Head, Link, useForm } from "@inertiajs/react";
import type { FormEvent } from "react";

import type { Post } from "../../types";

interface Props {
  posts: Post[];
}

export default function Index({ posts }: Props) {
  const form = useForm({ title: "" });

  const submit = (e: FormEvent) => {
    e.preventDefault();
    form.post("/posts", { onSuccess: () => form.reset() });
  };

  return (
    <>
      <Head title="Posts" />
      <form onSubmit={submit}>
        <input
          value={form.data.title}
          onChange={(e) => form.setData("title", e.target.value)}
        />
        {form.errors.title && <p role="alert">{form.errors.title}</p>}
        <button disabled={form.processing}>Add</button>
      </form>
      <ul>
        {posts.map((post) => (
          <li key={post.id}>
            <Link href={\`/posts/\${post.id}\`}>{post.title}</Link>
          </li>
        ))}
      </ul>
    </>
  );
}`,
      },
    ],
  },
  {
    id: "api",
    label: "API",
    source: "rest-apis/overview.mdx, rest-apis/typed-handlers.mdx, rest-apis/graphql.mdx, rest-apis/grpc.mdx, contrib/graphql/example_test.go, contrib/grpc/example_test.go",
    files: [
      {
        path: "routes/api.go",
        lang: "go",
        group: "REST",
        code: `package routes

import (
	"github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/auth"
	"github.com/AlexGalhardo/vukem/middleware"
	"github.com/AlexGalhardo/vukem/router"

	"example.com/tasks/app/accounts"
	"example.com/tasks/app/controllers/apiv1"
)

func API(r *router.Router, app *vukem.App) error {
	acc, err := accounts.New(app)
	if err != nil {
		return err
	}

	db, err := app.DB()
	if err != nil {
		return err
	}

	tasks := apiv1.NewTasks(db)

	r.Group("/api/v1", func(g *router.Group) {
		g.Use(middleware.JSONOnly(), auth.Required(acc.API))

		// index, store, show, update and destroy
		g.APIResource("tasks", tasks)
	}).Name("api.v1.")

	return nil
}`,
      },
      {
        path: "app/requests/task.go",
        lang: "go",
        code: `package requests

// StoreTask is the body of POST /api/v1/tasks.
type StoreTask struct {
	Title  string \`json:"title"  validate:"required,min=3,max=120"\`
	Status string \`json:"status" validate:"oneof=todo doing done"\`
}`,
      },
      {
        path: "app/controllers/apiv1/tasks.go",
        lang: "go",
        code: `func (t *Tasks) Show(c *web.Ctx) error {
	id, err := c.ParamInt("task")
	if err != nil {
		return err
	}

	task, err := orm.QueryOf[models.Task](t.db).Find(c.Context(), id)
	if err != nil {
		// orm.ErrNotFound becomes a 404 problem+json.
		return err
	}

	return c.JSON(http.StatusOK, resources.Task(task))
}

func (t *Tasks) Store(c *web.Ctx) error {
	in, err := web.Bind[requests.StoreTask](c)
	if err != nil {
		// Validation failures become a 422 with field errors.
		return err
	}

	task := models.Task{Title: in.Title, Status: "todo"}
	if err := orm.Create(c.Context(), t.db, &task); err != nil {
		return err
	}

	location, err := c.URL("api.v1.tasks.show", "task", task.ID)
	if err != nil {
		return err
	}

	return c.Created(location, resources.Task(task))
}`,
      },
      {
        path: "422 response to a title of two letters",
        lang: "json",
        code: `{
  "type": "about:blank",
  "title": "Validation failed",
  "status": 422,
  "detail": "1 field(s) are invalid.",
  "instance": "/api/v1/tasks",
  "errors": {
    "title": ["The title field must be at least 3 characters."]
  }
}`,
      },
      {
        path: "app/graph/schema.go",
        lang: "go",
        group: "GraphQL",
        code: `package graph

import (
	"context"
	"net/http"

	"github.com/AlexGalhardo/vukem/contrib/graphql"
	"github.com/AlexGalhardo/vukem/errs"
)

const sdl = \`
type Query {
  products: [Product!]!
  product(id: ID!): Product
}

type Product {
  id: ID!
  name: String!
  priceCents: Int!
}
\`

type Product struct {
	ID         int64  \`json:"id"\`
	Name       string \`json:"name"\`
	PriceCents int    \`json:"price_cents"\`
}

// ID values arrive as strings, so ",string" turns "1" into 1.
type ProductArgs struct {
	ID int64 \`json:"id,string"\`
}

var catalog = []Product{
	{ID: 1, Name: "Lamp", PriceCents: 1999},
	{ID: 2, Name: "Mug", PriceCents: 899},
}

func New() (*graphql.Schema, error) {
	return graphql.New(sdl,
		graphql.Query("products", listProducts),
		graphql.Query("product", findProduct),
	)
}

func listProducts(
	_ context.Context, _ graphql.NoArgs,
) ([]Product, error) {
	return catalog, nil
}

func findProduct(
	_ context.Context, a ProductArgs,
) (*Product, error) {
	for _, p := range catalog {
		if p.ID == a.ID {
			return &p, nil
		}
	}

	return nil, errs.New(http.StatusNotFound, "Product not found.")
}`,
      },
      {
        path: "routes/api.go",
        lang: "go",
        code: `func API(r *router.Router, app *vukem.App) error {
	schema, err := graph.New()
	if err != nil {
		// A schema that does not match its resolvers fails at boot.
		return err
	}

	graphql.Serve(app, r, "/graphql", schema, graphql.Config{})

	return nil
}`,
      },
      {
        path: "terminal",
        lang: "bash",
        code: `curl -s localhost:3000/graphql \\
  -H 'Content-Type: application/json' \\
  -d '{"query":"{ product(id: \\"1\\") { name priceCents } }"}'

# {"data":{"product":{"name":"Lamp","priceCents":1999}}}`,
      },
      {
        path: "proto/task/v1/task.proto",
        lang: "protobuf",
        group: "gRPC",
        code: `syntax = "proto3";

package task.v1;

option go_package = "example.com/tasks/gen/task/v1;taskv1";

service TaskService {
  rpc GetTask(GetTaskRequest) returns (GetTaskResponse) {}
}

message GetTaskRequest {
  int64 id = 1;
}

message GetTaskResponse {
  int64 id = 1;
  string name = 2;
}`,
      },
      {
        path: "app/rpc/tasks.go",
        lang: "go",
        code: `package rpc

import (
	"context"

	"connectrpc.com/connect"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"

	taskv1 "example.com/tasks/gen/task/v1"
	"example.com/tasks/gen/task/v1/taskv1connect"
	"example.com/tasks/app/models"
)

type Tasks struct {
	taskv1connect.UnimplementedTaskServiceHandler

	DB *database.DB
}

func (t *Tasks) GetTask(
	ctx context.Context,
	req *connect.Request[taskv1.GetTaskRequest],
) (*connect.Response[taskv1.GetTaskResponse], error) {
	task, err := orm.QueryOf[models.Task](t.DB).
		Find(ctx, req.Msg.GetId())
	if err != nil {
		// orm.ErrNotFound reaches the client as NotFound.
		return nil, err
	}

	return connect.NewResponse(&taskv1.GetTaskResponse{
		Id:   task.ID,
		Name: task.Title,
	}), nil
}`,
      },
      {
        path: "routes/rpc.go",
        lang: "go",
        code: `func RPC(r *router.Router, app *vukem.App) error {
	db, err := app.DB()
	if err != nil {
		return err
	}

	opts := grpc.HandlerOptions(grpc.Options{})
	path, h := taskv1connect.NewTaskServiceHandler(
		&rpc.Tasks{DB: db}, opts...,
	)
	grpc.Mount(r, path, h)

	return nil
}`,
      },
      {
        path: "terminal",
        lang: "bash",
        code: `curl -s localhost:3000/task.v1.TaskService/GetTask \\
  -H 'Content-Type: application/json' -d '{"id": 1}'

# {"id":"1","name":"Buy milk"}`,
      },
    ],
  },
  {
    id: "auth",
    label: "Auth",
    source: "examples/blog/routes/auth.go, examples/blog/app/policies/post_policy.go, security/authorization.mdx",
    files: [
      {
        path: "routes/auth.go",
        lang: "go",
        code: `package routes

import (
	"github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/auth"
	"github.com/AlexGalhardo/vukem/router"

	"blog/app/accounts"
	"blog/app/controllers/account"
)

// Written by vukem install:auth; yours to change.
func Auth(r *router.Router, app *vukem.App) error {
	acc, err := accounts.New(app)
	if err != nil {
		return err
	}

	h := account.New(acc)
	guest := auth.Guest(acc.Web)
	required := auth.Required(acc.Web)
	verified := auth.Verified(acc.Web)

	r.Get("/login", h.ShowLogin).Name("login").Use(guest)
	r.Post("/login", h.Login).Use(guest)
	r.Post("/logout", h.Logout).Name("logout").Use(required)
	r.Get("/dashboard", h.Dashboard).
		Name("dashboard").
		Use(required, verified)

	return nil
}`,
      },
      {
        path: "app/policies/post_policy.go",
        lang: "go",
        code: `package policies

import (
	"context"

	"github.com/AlexGalhardo/vukem/authz"

	"blog/app/models"
)

// PostPolicy lets only the author change a post.
type PostPolicy struct{}

func (PostPolicy) Update(
	_ context.Context, u *models.User, p *models.Post,
) authz.Result {
	if p.UserID == u.ID {
		return authz.Allow()
	}

	return authz.Deny("Only the author can change this post.")
}`,
      },
      {
        path: "app/controllers/post_controller.go",
        lang: "go",
        code: `func (pc *PostController) Update(c *web.Ctx) error {
	post, err := pc.find(c)
	if err != nil {
		return err
	}

	// 403 for other users, 401 when nobody is signed in.
	if err := c.Authorize("update", &post); err != nil {
		return err
	}

	// ... validate and save the post.
	return c.RedirectRoute("posts.show", "post", post.ID)
}`,
      },
    ],
  },
  {
    id: "queue",
    label: "Jobs",
    source: "digging-deeper/queue.mdx",
    files: [
      {
        path: "app/jobs/send_invoice.go",
        lang: "go",
        code: `package jobs

import (
	"context"

	vukem "github.com/AlexGalhardo/vukem"
)

// SendInvoice emails the invoice of one order. Its fields are
// stored as JSON, so keep them small and serializable.
type SendInvoice struct {
	OrderID int64 \`json:"order_id"\`
}

// Kind names the job's handler; keep it stable across deploys.
func (SendInvoice) Kind() string { return "send_invoice" }

// HandleSendInvoice builds the handler from the app. Returning an
// error retries the job with backoff.
func HandleSendInvoice(
	app *vukem.App,
) func(ctx context.Context, j SendInvoice) error {
	return func(ctx context.Context, j SendInvoice) error {
		db, err := app.DB()
		if err != nil {
			return err
		}

		_, err = db.ExecContext(ctx,
			"UPDATE orders SET invoiced_at = ? WHERE id = ?",
			app.Now(), j.OrderID,
		)
		return err
	}
}`,
      },
      {
        path: "app/jobs/registry.go",
        lang: "go",
        code: `package jobs

import (
	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/queue"
)

// All lists the job handlers; vukem make:job appends here.
func All(app *vukem.App) []queue.Registration {
	return []queue.Registration{
		queue.Handle(HandleSendInvoice(app)),
	}
}`,
      },
      {
        path: "app/controllers/order_controller.go",
        lang: "go",
        code: `func (oc *OrderController) Store(c *web.Ctx) error {
	// ... insert the order, get its id ...

	q, err := oc.app.Queue()
	if err != nil {
		return err
	}

	err = q.Dispatch(c.Context(), jobs.SendInvoice{OrderID: id},
		queue.OnQueue("billing"),
		queue.Delay(5*time.Minute),
	)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusCreated, web.Map{"id": id})
}`,
      },
    ],
  },
  {
    id: "scheduler",
    label: "Scheduler",
    source: "digging-deeper/scheduler.mdx",
    files: [
      {
        path: "routes/schedule.go",
        lang: "go",
        code: `package routes

import (
	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/schedule"

	"example.com/shop/app/jobs"
	"example.com/shop/app/tasks"
)

// Schedule declares the scheduled tasks.
func Schedule(s *schedule.Schedule, app *vukem.App) {
	db, err := app.DB()
	if err != nil {
		app.Log.Error("schedule: database", "err", err)
		return
	}

	s.Func("carts:prune", tasks.PruneCarts(db, app.Now)).
		DailyAt("03:00").
		WithoutOverlapping()

	s.Job(jobs.ChargeSubscriptions{}).
		DailyAt("06:00").
		OnOneServer()

	s.Command("reports:send", "--daily").DailyAt("08:00")
}`,
      },
      {
        path: "app/tasks/prune_carts.go",
        lang: "go",
        code: `package tasks

import (
	"context"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// PruneCarts deletes carts untouched for seven days.
func PruneCarts(
	db *database.DB,
	now func() time.Time,
) func(context.Context) error {
	return func(ctx context.Context) error {
		cutoff := now().AddDate(0, 0, -7)

		// Passing ctx lets shutdown cancel the query.
		_, err := db.ExecContext(ctx,
			"DELETE FROM carts WHERE updated_at < ?",
			cutoff,
		)
		return err
	}
}`,
      },
    ],
  },
  {
    id: "events",
    label: "Events",
    source: "digging-deeper/events.mdx",
    files: [
      {
        path: "app/events/order_shipped.go",
        lang: "go",
        code: `package events

// OrderShipped is dispatched once an order leaves the warehouse.
type OrderShipped struct {
	OrderID int64  \`json:"order_id"\`
	Email   string \`json:"email"\`
}`,
      },
      {
        path: "app/listeners/registry.go",
        lang: "go",
        code: `package listeners

import "github.com/AlexGalhardo/vukem/events"

// All lists the event listeners; vukem make:listener appends here.
func All() []events.Registration {
	return []events.Registration{
		events.OnAsync(NotifyCustomer),
		events.OnQueued("update_stock", UpdateStock),
	}
}`,
      },
      {
        path: "app/controllers/order_controller.go",
        lang: "go",
        code: `func (oc *OrderController) Ship(c *web.Ctx) error {
	id, err := c.ParamInt("id")
	if err != nil {
		return err
	}

	// ... update the order row ...

	err = oc.app.Events.Dispatch(c.Context(), events.OrderShipped{
		OrderID: id,
		Email:   "user@example.com",
	})
	if err != nil {
		return err
	}

	return c.NoContent()
}`,
      },
    ],
  },
  {
    id: "mail",
    label: "Mail",
    source: "digging-deeper/mail.mdx",
    files: [
      {
        path: "app/mail/order_shipped.go",
        lang: "go",
        code: `package mail

import (
	"github.com/AlexGalhardo/vukem/mail"

	"shop/app/models"
)

// OrderShipped tells a customer their parcel is on its way.
type OrderShipped struct {
	Order models.Order
	// TrackingURL is shown as a button in the email.
	TrackingURL string
}

// Envelope implements mail.Mailable.
func (m OrderShipped) Envelope() mail.Envelope {
	return mail.Envelope{
		To:      []string{m.Order.CustomerEmail},
		Subject: "Your order has shipped",
		Tags:    map[string]string{"category": "orders"},
	}
}

// Content implements mail.Mailable.
func (m OrderShipped) Content() mail.Content {
	return mail.View("mail/order_shipped", m)
}`,
      },
      {
        path: "app/controllers/orders.go",
        lang: "go",
        code: `func (o *OrderController) Ship(c *web.Ctx) error {
	order, err := o.find(c)
	if err != nil {
		return err
	}

	// app.Mailer() builds the mailer from MAIL_* on first use.
	mailer, err := o.app.Mailer()
	if err != nil {
		return err
	}

	err = mailer.Send(c.Context(), shopmail.OrderShipped{
		Order:       order,
		TrackingURL: "https://example.com/track/" + order.Number,
	})
	if err != nil {
		return err
	}

	return c.Redirect("/orders")
}`,
      },
    ],
  },
  {
    id: "cache",
    label: "Cache",
    source: "digging-deeper/cache.mdx",
    files: [
      {
        path: "app/controllers/post_controller.go",
        lang: "go",
        code: `package controllers

import (
	"context"
	"net/http"
	"time"

	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/orm"
	"github.com/AlexGalhardo/vukem/web"

	"blog/app/models"
)

type PostController struct {
	db    *database.DB
	cache *cache.Cache
}

// NewPostController gets the database and the cache once, at boot.
func NewPostController(app *vukem.App) (*PostController, error) {
	db, err := app.DB()
	if err != nil {
		return nil, err
	}

	c, err := app.Cache()
	if err != nil {
		return nil, err
	}

	return &PostController{db: db, cache: c}, nil
}

// Popular lists the ten most viewed posts, cached for ten minutes.
func (pc *PostController) Popular(c *web.Ctx) error {
	posts, err := cache.Remember(
		c.Context(), pc.cache, "posts:popular", 10*time.Minute,
		func(ctx context.Context) ([]models.Post, error) {
			return orm.QueryOf[models.Post](pc.db).
				OrderBy("views", orm.Desc).
				Limit(10).
				Get(ctx)
		},
	)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, posts)
}`,
      },
      {
        path: "routes/web.go",
        lang: "go",
        code: `posts, err := controllers.NewPostController(app)
if err != nil {
	return err
}

r.Get("/posts/popular", posts.Popular).Name("posts.popular")`,
      },
    ],
  },
  {
    id: "storage",
    label: "Storage",
    source: "digging-deeper/storage.mdx",
    files: [
      {
        path: "app/files/disks.go",
        lang: "go",
        code: `package files

import (
	"context"

	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/signed"
	"github.com/AlexGalhardo/vukem/storage"
)

type Disks struct {
	Public  storage.Disk
	Private storage.Disk
	Signer  *signed.Signer
}

func New(app *vukem.App) (*Disks, error) {
	public, err := storage.NewLocal("storage/app/public", "/storage")
	if err != nil {
		return nil, err
	}
	app.OnShutdown(func(context.Context) error { return public.Close() })

	// An empty base URL makes the disk private: URL returns "".
	private, err := storage.NewLocal("storage/app/private", "")
	if err != nil {
		return nil, err
	}
	app.OnShutdown(func(context.Context) error { return private.Close() })

	key, err := app.DeriveKey("signed.urls", 32)
	if err != nil {
		return nil, err
	}

	return &Disks{
		Public:  public,
		Private: private,
		Signer:  signed.New(key),
	}, nil
}`,
      },
      {
        path: "app/controllers/avatar_controller.go",
        lang: "go",
        code: `// Store saves the author's avatar and returns its public URL.
func (ac *AvatarController) Store(c *web.Ctx) error {
	_, fh, err := c.FormFile("avatar")
	if err != nil {
		return err
	}

	p, err := storage.PutUploaded(
		c.Context(), ac.disks.Public, fh, "avatars", storage.Images(2<<20),
	)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusCreated, map[string]string{
		"path": p,
		"url":  ac.disks.Public.URL(p),
	})
}`,
      },
      {
        path: "app/controllers/attachment_controller.go",
        lang: "go",
        code: `// Download sends the reader to a link that works for 15 minutes.
func (ac *AttachmentController) Download(c *web.Ctx) error {
	link, err := storage.TemporaryURL(
		ac.disks.Signer, "/files", "attachments/42.pdf", 15*time.Minute,
	)
	if err != nil {
		return err
	}

	return c.Redirect(link)
}`,
      },
    ],
  },
  {
    id: "realtime",
    label: "Realtime",
    source: "digging-deeper/sse.mdx",
    files: [
      {
        path: "routes/web.go",
        lang: "go",
        code: `r.Get("/orders/{number}/events", orders.Events).
	Name("orders.events")`,
      },
      {
        path: "app/controllers/order_controller.go",
        lang: "go",
        code: `func (oc *OrderController) Events(c *web.Ctx) error {
	return c.SSE(func(s *sse.Stream) error {
		t := time.NewTicker(time.Second)
		defer t.Stop()

		for {
			select {
			case <-s.Context().Done():
				// The browser left or the server is stopping.
				return nil
			case now := <-t.C:
				err := s.SendJSON("order", map[string]any{
					"number": c.Param("number"),
					"status": "shipped",
					"at":     now.Format(time.TimeOnly),
				})
				if err != nil {
					return err
				}
			}
		}
	})
}

// In the browser, standard EventSource, no library:
//
//	const source = new EventSource("/orders/1042/events");
//	source.addEventListener("order", (e) => show(e.data));`,
      },
    ],
  },
  {
    id: "billing",
    label: "Billing",
    source: "digging-deeper/billing.mdx",
    files: [
      {
        path: "terminal",
        lang: "bash",
        code: `vukem install:auth
vukem install:billing
vukem migrate`,
      },
      {
        path: "config/billing.go",
        lang: "go",
        code: `func plans() []Plan {
	return []Plan{
		{Name: "basic", Label: "Basic"},
		{Name: "pro", Label: "Pro"},
		// Needs STRIPE_PRICE_TEAM=price_...
		{Name: "team", Label: "Team"},
	}
}`,
      },
      {
        path: "routes/web.go",
        lang: "go",
        code: `b, err := billing.New(app)
if err != nil {
	return err
}

r.Get("/documents", documents).
	Use(auth.Required(acc.Web), b.Subscribed())
r.Get("/documents/{id}/pdf", exportPDF).
	Use(auth.Required(acc.Web), b.OnPlan("pro"))`,
      },
    ],
  },
  {
    id: "admin",
    label: "Admin",
    source: "digging-deeper/admin.mdx",
    files: [
      {
        path: "app/admin/post.go",
        lang: "go",
        code: `// Post is the admin resource for models.Post at /admin/posts.
func Post() *vadmin.Resource[models.Post] {
	return vadmin.NewResource[models.Post](requests.PostSchema).
		Search("title", "body").
		Filter("status", "draft", "published").
		List("id", "title", "status", "created_at")
}`,
      },
      {
        path: "app/requests/post.go",
        lang: "go",
        code: `type PostInput struct {
	Title  string \`form:"title"\`
	Body   string \`form:"body"\`
	Status string \`form:"status"\`
}

// The same schema validates your forms and the panel's.
var PostSchema = z.Struct[PostInput](z.Shape{
	"title":  z.String().Trim().Min(3).Max(120),
	"body":   z.String().Max(5000).Optional(),
	"status": z.Enum("draft", "published"),
})`,
      },
      {
        path: "routes/admin.go",
        lang: "go",
        code: `package routes

import (
	"context"

	"github.com/AlexGalhardo/vukem"
	vadmin "github.com/AlexGalhardo/vukem/admin"
	"github.com/AlexGalhardo/vukem/auth"
	"github.com/AlexGalhardo/vukem/authz"
	"github.com/AlexGalhardo/vukem/router"

	"blog/app/accounts"
	"blog/app/admin"
	"blog/app/models"
)

func Admin(r *router.Router, app *vukem.App) error {
	acc, err := accounts.New(app)
	if err != nil {
		return err
	}

	admins := admin.NewAdmins(app.Source.Get("ADMIN_EMAILS"))

	// The panel has its own gate, so its policies never mix
	// with the app's.
	gate := authz.New(func(ctx context.Context) (*models.User, error) {
		u, err := auth.UserFrom[models.User](ctx, acc.Web.Name())
		return &u, err
	})
	isAdmin := func(_ context.Context, u *models.User) bool {
		return admins.Has(u)
	}
	gate.Define(vadmin.AbilityAdmin, isAdmin)

	panel, err := vadmin.New(vadmin.Config{
		DB:         acc.DB,
		Guard:      acc.Web,
		Authorizer: gate,
		Title:      app.Config.Name + " admin",
	})
	if err != nil {
		return err
	}

	if err := panel.Register(admin.Post()); err != nil {
		return err
	}

	return panel.Mount(r)
}`,
      },
    ],
  },
  {
    id: "testing",
    label: "Testing",
    source: "testing/overview.mdx",
    files: [
      {
        path: "tests/post_test.go",
        lang: "go",
        code: `package tests

import (
	"net/url"
	"testing"

	"github.com/AlexGalhardo/vukem/vukemtest"

	"blog/bootstrap"
)

func TestCreatePost(t *testing.T) {
	t.Parallel()

	// Your real app, with a private in-memory database.
	app := vukemtest.New(t, bootstrap.New)
	c := app.Client(t)

	form := url.Values{
		"title": {"Hello Vukem"},
		"body":  {"First post."},
	}

	c.PostForm("/posts", form).
		AssertRedirectRoute("posts.show", "post", 1).
		AssertFlash("success", "Post created.")

	c.Get("/posts/1").
		AssertOK().
		AssertSee("Hello Vukem").
		AssertSee("Post created.")

	vukemtest.AssertDatabaseHas(t, app, "posts", map[string]any{
		"title": "Hello Vukem",
	})
}`,
      },
    ],
  },
  {
    id: "docker",
    label: "Docker",
    source: "cli/reference-new.mdx, internal/cli/prebuilt/README.md.tmpl",
    files: [
      {
        path: "terminal",
        lang: "bash",
        code: `# No Go toolchain, no source: a folder with compose.yaml,
# .env (with a fresh APP_KEY) and README.md
vukem new demo --example finance --prebuilt
cd demo

# Runs the published image with PostgreSQL and a mail catcher
docker compose up
# app:  http://localhost:3000
# mail: http://localhost:8025

# Seed the demo admin and workspace, then read the password
docker compose exec app /app/app db:seed FinanceAdminSeeder FinanceDemoSeeder
docker compose exec app sh -c "cat storage/finance-admin-*.txt"

# Stop the stack and delete its data
docker compose down -v`,
      },
    ],
  },
];

export const commands = [
  "go install github.com/AlexGalhardo/vukem/cmd/vukem@latest",
  "vukem new myapp",
  "vukem new shop --example finance --seed",
  "vukem install:auth",
  "vukem install:admin",
  "vukem make:model Post -m -f",
  "vukem migrate",
  "vukem serve",
];

/** Plain text of a tab file for the copy button, with a comment naming each file. */
export function copyText(files: TabFile[]): string {
  if (files.length === 1) return files[0].code;
  return files
    .map((f) => {
      const header = f.lang === "html" ? `<!-- ${f.path} -->` : f.lang === "bash" ? `# ${f.path}` : `// ${f.path}`;
      return `${header}\n${f.code}`;
    })
    .join("\n\n");
}
