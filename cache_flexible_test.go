package vukem

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/AlexGalhardo/vukem/cache"
)

// A refresh of cache.Flexible is finished before the hooks close what it
// uses, and its failures reach the app log.
func TestShutdownDrainsCacheRefreshes(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer

		rec := &recorder{}

		app, err := New(WithSource(testSource(nil)), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
		if err != nil {
			t.Fatal(err)
		}

		// Registered before the cache exists, as a database hook would be.
		app.OnShutdown(func(context.Context) error { rec.add("closed"); return nil })

		c, err := app.Cache()
		if err != nil {
			t.Fatal(err)
		}

		calls := 0
		count := func(context.Context) (int, error) {
			calls++
			if calls > 1 {
				time.Sleep(time.Second)
				rec.add("refreshed")

				return 0, errors.New("database is down")
			}

			return calls, nil
		}

		for range 2 {
			if _, err := cache.Flexible(t.Context(), c, "n", 0, time.Hour, count); err != nil {
				t.Fatal(err)
			}
		}

		if err := app.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}

		if want, got := []string{"refreshed", "closed"}, rec.get(); !slices.Equal(got, want) {
			t.Errorf("order = %v, want %v", got, want)
		}

		if !strings.Contains(logs.String(), "database is down") {
			t.Errorf("the app log does not have the failure:\n%s", logs.String())
		}
	})
}
