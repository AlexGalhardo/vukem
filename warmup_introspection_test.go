package vukem_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	vukem "github.com/AlexGalhardo/vukem"
	"github.com/AlexGalhardo/vukem/api"
	"github.com/AlexGalhardo/vukem/config"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/web"
)

func TestWarmupIntrospectionCommandsSkipKeyAndRuntimeValidators(t *testing.T) {
	t.Parallel()

	type itemOut struct {
		ID string `json:"id"`
	}

	build := func(extra ...vukem.Option) (*vukem.App, error) {
		opts := []vukem.Option{
			// No APP_KEY and default production APP_ENV.
			vukem.WithSource(config.MapSource(map[string]string{})),
			vukem.WithValidate(func(_ *vukem.App) error {
				return errors.New("runtime production guard must not block introspection")
			}),
			vukem.WithRoutes(func(r *router.Router, _ *vukem.App) error {
				api.Register(r, "GET /api/v1/items", api.Op{
					Name:    "items.index",
					Summary: "List items",
				}, func(_ *web.Ctx, _ struct{}) (itemOut, error) {
					return itemOut{ID: "1"}, nil
				})

				return nil
			}),
		}

		return vukem.New(append(opts, extra...)...)
	}

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"openapi:export", []string{"app", "openapi:export", "-prefix", "/api"}, `"items.index"`},
		{"codegen:client", []string{"app", "codegen:client", "-lang", "ts", "-prefix", "/api", "-o", "-"}, "itemsIndex"},
		{"codegen:types", []string{"app", "codegen:types", "-prefix", "/api", "-o", "-"}, "ItemOut"},
		{"codegen:routes", []string{"app", "codegen:routes", "-o", "-"}, "/api/v1/items"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer
			getenv := func(string) (string, bool) { return "", false }
			err := vukem.RunMain(
				t.Context(),
				tc.args,
				getenv,
				build,
				vukem.WithStdout(&stdout),
				vukem.WithStderr(&stderr),
			)
			if err != nil {
				t.Fatalf("RunMain(%v) = %v (stderr=%q)", tc.args, err, stderr.String())
			}

			if !strings.Contains(stdout.String(), tc.want) {
				t.Errorf("RunMain(%v) stdout missing %q:\n%s", tc.args, tc.want, stdout.String())
			}
		})
	}
}
