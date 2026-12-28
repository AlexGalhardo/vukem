package inertia_test

import (
	"context"
	"os"
	"time"

	"github.com/AlexGalhardo/vukem/inertia"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/vite"
	"github.com/AlexGalhardo/vukem/web"
)

func Example() {
	v, _ := vite.New(vite.Config{FS: os.DirFS("public")})
	in, _ := inertia.New(inertia.Config{Version: v.Version})

	r := router.New(nil)
	r.Use(in.Middleware)
	r.Get("/events/{id}", func(c *web.Ctx) error {
		return inertia.Render(c, "Events/Show", inertia.Props{"id": c.Param("id")})
	})
	// Output:
}

// Live marks a prop to trigger an Inertia v3 partial reload whenever a
// broadcast event arrives on the channel.
func ExampleLive() {
	r := router.New(nil)
	r.Get("/orders/{id}", func(c *web.Ctx) error {
		id := c.Param("id")
		return inertia.Render(c, "Orders/Show", inertia.Props{
			"order": inertia.Live(func(context.Context) (any, error) {
				return map[string]string{"id": id, "status": "processing"}, nil
			}, "private-orders."+id, "order.updated").Throttle(500 * time.Millisecond),
		})
	})
}
