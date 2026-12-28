package vukem_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/internal/testutil"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/web"
)

func seedReplicaDB(t *testing.T, path, label string) string {
	t.Helper()

	rawURL := "file:" + path

	db, err := database.Open(t.Context(), rawURL)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	if _, err := db.ExecContext(ctx,
		`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO items (name) VALUES (?)`, label); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	return rawURL
}

func TestAppReadReplicasMiddlewareAndSeed(t *testing.T) {
	t.Parallel()

	dir := testutil.TempDir(t)
	primaryURL := seedReplicaDB(t, filepath.Join(dir, "primary.db"), "primary")
	replicaURL := seedReplicaDB(t, filepath.Join(dir, "replica.db"), "replica")

	var seededLabel string

	app, err := vukem.New(
		vukem.WithEnv(nil, func(k string) (string, bool) {
			m := map[string]string{
				"APP_ENV":      "test",
				"DATABASE_URL": primaryURL,
				"DB_READ_URLS": replicaURL,
				"CACHE_STORE":  "database",
			}
			v, ok := m[k]

			return v, ok
		}),
		vukem.WithSeeders(vukem.SeederFunc(func(ctx context.Context, db *database.DB) error {
			return db.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 1`).Scan(&seededLabel)
		})),
		vukem.WithRoutes(func(r *router.Router, a *vukem.App) error {
			r.Get("/read", func(c *web.Ctx) error {
				db, err := a.DB()
				if err != nil {
					return err
				}

				var name string
				err = db.QueryRowContext(c.Context(), `SELECT name FROM items WHERE id = 1`).Scan(&name)
				if err != nil {
					return err
				}

				return c.String(http.StatusOK, name)
			})
			r.Get("/cache-then-read", func(c *web.Ctx) error {
				ca, err := a.Cache()
				if err != nil {
					return err
				}

				if err := ca.Put(c.Context(), "k", "v", time.Minute); err != nil {
					return err
				}

				db, err := a.DB()
				if err != nil {
					return err
				}

				var name string
				err = db.QueryRowContext(c.Context(), `SELECT name FROM items WHERE id = 1`).Scan(&name)
				if err != nil {
					return err
				}

				return c.String(http.StatusOK, name)
			})
			r.Post("/write-then-read", func(c *web.Ctx) error {
				db, err := a.DB()
				if err != nil {
					return err
				}

				if _, err := db.ExecContext(c.Context(), `UPDATE items SET name = 'primary' WHERE id = 1`); err != nil {
					return err
				}

				var name string
				err = db.QueryRowContext(c.Context(), `SELECT name FROM items WHERE id = 1`).Scan(&name)
				if err != nil {
					return err
				}

				return c.String(http.StatusOK, name)
			})

			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Shutdown(context.WithoutCancel(t.Context())) })

	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}

	// Plain GET reads from replica.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/read", nil))

	if got := rec.Body.String(); got != "replica" {
		t.Errorf("GET /read = %q, want %q", got, "replica")
	}

	// A framework database cache write does NOT pin the request to primary.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/cache-then-read", nil))

	if got := rec.Body.String(); got != "replica" {
		t.Errorf("GET /cache-then-read = %q, want %q", got, "replica")
	}

	// An app write pins subsequent reads in the same request to primary.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/write-then-read", nil))

	if got := rec.Body.String(); got != "primary" {
		t.Errorf("POST /write-then-read = %q, want %q", got, "primary")
	}

	// db:seed / App.Seed reads from primary.
	if err := app.Seed(t.Context()); err != nil {
		t.Fatal(err)
	}

	if seededLabel != "primary" {
		t.Errorf("seeder read = %q, want %q", seededLabel, "primary")
	}
}
