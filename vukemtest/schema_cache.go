package vukemtest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/config"
)

// SchemaCache migrates a SQLite template database once per test suite and
// lets each test copy the migrated file instead of re-running migrations from
// scratch. Create one with [NewSchemaCache] (for example in TestMain or a
// suite helper) and pass it via [Options.SchemaCache]. Call [SchemaCache.Close]
// when the suite finishes to remove the template directory.
type SchemaCache struct {
	build vukem.BuildFunc

	once sync.Once
	dir  string
	path string
	err  error
}

// NewSchemaCache returns a cache that runs build's migrations once on a
// template SQLite file on first use.
func NewSchemaCache(build vukem.BuildFunc) *SchemaCache {
	return &SchemaCache{build: build}
}

// Close removes the template directory created by the cache.
func (c *SchemaCache) Close() error {
	if c == nil || c.dir == "" {
		return nil
	}

	return os.RemoveAll(c.dir)
}

func (c *SchemaCache) templatePath(ctx context.Context, baseOpts []vukem.Option) (string, error) {
	c.once.Do(func() {
		c.path, c.dir, c.err = buildSQLiteTemplate(ctx, c.build, baseOpts)
	})

	return c.path, c.err
}

func buildSQLiteTemplate(
	ctx context.Context,
	build vukem.BuildFunc,
	baseOpts []vukem.Option,
) (dbPath, dir string, err error) {
	if build == nil {
		return "", "", errors.New("vukemtest: SchemaCache requires a non-nil BuildFunc")
	}

	dir, err = os.MkdirTemp("", "vukemtest-schema-")
	if err != nil {
		return "", "", fmt.Errorf("vukemtest: create schema template dir: %w", err)
	}

	dbPath = filepath.Join(dir, "template.db")
	env := map[string]string{
		"APP_ENV":      "test",
		"APP_KEY":      config.GenerateKey(),
		"DATABASE_URL": "file:" + filepath.ToSlash(dbPath),
		"MAIL_MAILER":  "array",
		"STORAGE_DIR":  filepath.Join(dir, "storage"),
		"UPLOADS_DIR":  filepath.Join(dir, "uploads"),
	}

	src := config.MapSource(env)
	src.SetDefaults(map[string]string{"SESSION_DRIVER": "cookie"})

	appOpts := []vukem.Option{
		vukem.WithSource(src),
		vukem.WithKind(vukem.KindTest),
		vukem.WithoutHTTP(),
		vukem.WithLogOutput(io.Discard),
		vukem.WithStdout(io.Discard),
	}

	app, err := build(append(appOpts, baseOpts...)...)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("vukemtest: build schema template app: %w", err)
	}

	defer func() {
		if shutErr := app.Shutdown(context.Background()); shutErr != nil && err == nil {
			err = shutErr
		}
	}()

	if err = app.Boot(ctx); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("vukemtest: boot schema template: %w", err)
	}

	m, err := app.Migrator()
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("vukemtest: open schema template db: %w", err)
	}

	if _, err = m.Up(ctx); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("vukemtest: migrate schema template: %w", err)
	}

	// Flush WAL frames into the main database file so copying template.db
	// alone produces a complete, self-contained database.
	if db, dbErr := app.DB(); dbErr == nil {
		_, _ = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}

	return dbPath, dir, nil
}

func (c *SchemaCache) cloneInto(ctx context.Context, dstDir string, baseOpts []vukem.Option) (string, error) {
	srcPath, err := c.templatePath(ctx, baseOpts)
	if err != nil {
		return "", err
	}

	dstPath := filepath.Join(dstDir, "test_"+rand.Text()[:8]+".db")
	if err := copyFile(srcPath, dstPath); err != nil {
		return "", fmt.Errorf("vukemtest: clone schema template: %w", err)
	}

	return "file:" + filepath.ToSlash(dstPath), nil
}

func copyFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}

	defer func() {
		if cerr := out.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	_, err = io.Copy(out, in)

	return err
}
