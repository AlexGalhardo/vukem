package inertia_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/broadcast"
	"github.com/AlexGalhardo/vukem/errs"
	"github.com/AlexGalhardo/vukem/inertia"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/web"
)

func TestLiveProps_ChannelTypesAndFormat(t *testing.T) {
	t.Parallel()

	errorsProp := map[string]any{}

	tests := []struct {
		name    string
		props   func() inertia.Props
		headers []string
		want    map[string]any
	}{
		{
			name: "public, private and presence channels with throttle",
			props: func() inertia.Props {
				return inertia.Props{
					"feed": inertia.Live("ok", "posts", "PostPublished"),
					"orders": inertia.Live([]int{1}, "private-orders.1", "OrderUpdated", "OrderShipped").
						Throttle(500 * time.Millisecond),
					"online": inertia.Live(2, "presence-room.7", "MemberChanged"),
				}
			},
			want: map[string]any{
				"props": map[string]any{
					"errors": errorsProp,
					"feed":   "ok",
					"orders": []any{1.0},
					"online": 2.0,
				},
				"liveProps": map[string]any{
					"feed": map[string]any{
						"listeners": []any{
							map[string]any{
								"channel": map[string]any{"name": "posts", "type": "public"},
								"events":  []any{"PostPublished"},
							},
						},
					},
					"orders": map[string]any{
						"listeners": []any{
							map[string]any{
								"channel": map[string]any{"name": "orders.1", "type": "private"},
								"events":  []any{"OrderUpdated", "OrderShipped"},
							},
						},
						"throttle": 500.0,
					},
					"online": map[string]any{
						"listeners": []any{
							map[string]any{
								"channel": map[string]any{"name": "room.7", "type": "presence"},
								"events":  []any{"MemberChanged"},
							},
						},
					},
				},
			},
		},
		{
			name: "multiple listeners and duplicate event deduplication",
			props: func() inertia.Props {
				return inertia.Props{
					"job": inertia.Live("running", "private-jobs.42", ".job.progress", "", ".job.progress").
						Live("private-jobs.42", ".job.done").
						Live("private-user.7", "Refresh").
						Throttle(500 * time.Microsecond),
				}
			},
			want: map[string]any{
				"props": map[string]any{"errors": errorsProp, "job": "running"},
				"liveProps": map[string]any{
					"job": map[string]any{
						"listeners": []any{
							map[string]any{
								"channel": map[string]any{"name": "jobs.42", "type": "private"},
								"events":  []any{".job.progress", ".job.done"},
							},
							map[string]any{
								"channel": map[string]any{"name": "user.7", "type": "private"},
								"events":  []any{"Refresh"},
							},
						},
						"throttle": 1.0,
					},
				},
			},
		},
		{
			name: "invalid empty channel or empty events are omitted from liveProps",
			props: func() inertia.Props {
				return inertia.Props{
					"a": inertia.Live(1, "", "Ev"),
					"b": inertia.Live(2, "private-", "Ev"),
					"c": inertia.Live(3, "presence-", "Ev"),
					"d": inertia.Live(4, "posts"),
					"e": inertia.Live(5, "posts", "Ev").Throttle(-time.Second),
				}
			},
			want: map[string]any{
				"props": map[string]any{"errors": errorsProp, "a": 1.0, "b": 2.0, "c": 3.0, "d": 4.0, "e": 5.0},
				"liveProps": map[string]any{
					"e": map[string]any{
						"listeners": []any{
							map[string]any{
								"channel": map[string]any{"name": "posts", "type": "public"},
								"events":  []any{"Ev"},
							},
						},
					},
				},
			},
		},
		{
			name: "dotted keys record their full prop path",
			props: func() inertia.Props {
				return inertia.Props{
					"job.status": inertia.Live("queued", "private-jobs.9", "job.updated"),
				}
			},
			want: map[string]any{
				"props": map[string]any{
					"errors": errorsProp,
					"job":    map[string]any{"status": "queued"},
				},
				"liveProps": map[string]any{
					"job.status": map[string]any{
						"listeners": []any{
							map[string]any{
								"channel": map[string]any{"name": "jobs.9", "type": "private"},
								"events":  []any{"job.updated"},
							},
						},
					},
				},
			},
		},
		{
			name: "partial reload includes only requested live props",
			props: func() inertia.Props {
				return inertia.Props{
					"orders": inertia.Live("o", "private-orders.1", "order.updated"),
					"stats":  inertia.Live("s", "private-stats.1", "stats.updated"),
				}
			},
			headers: partial("orders"),
			want: map[string]any{
				"props": map[string]any{"errors": errorsProp, "orders": "o"},
				"liveProps": map[string]any{
					"orders": map[string]any{
						"listeners": []any{
							map[string]any{
								"channel": map[string]any{"name": "orders.1", "type": "private"},
								"events":  []any{"order.updated"},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, code := visit(t, tt.props, tt.headers...)
			if code != http.StatusOK {
				t.Fatalf("status = %d, want 200", code)
			}

			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("page mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestLiveProps_OptionalDeferAndOnceSendListenersWithoutEvaluating(t *testing.T) {
	t.Parallel()

	var optCalls, deferCalls, onceCalls atomic.Int32

	props := func() inertia.Props {
		return inertia.Props{
			"report": inertia.Optional(func(context.Context) (any, error) {
				optCalls.Add(1)
				return "ready", nil
			}).Live("private-jobs.1", "job.finished"),
			"stats": inertia.Defer(func(context.Context) (any, error) {
				deferCalls.Add(1)
				return 42, nil
			}).Group("sidebar").Live("private-stats.1", "stats.updated").Throttle(time.Second),
			"reverse": inertia.Live(func(context.Context) (any, error) {
				deferCalls.Add(1)
				return "rev", nil
			}, "posts", "PostCreated").Defer("default"),
			"plans": inertia.Once(func(context.Context) (any, error) {
				onceCalls.Add(1)
				return []string{"pro"}, nil
			}).Live("plans", "PlanUpdated"),
		}
	}

	got, code := visit(t, props, "X-Inertia-Except-Once-Props", "plans")
	if code != http.StatusOK {
		t.Fatalf("full visit status = %d, want 200", code)
	}

	if optCalls.Load() != 0 || deferCalls.Load() != 0 || onceCalls.Load() != 0 {
		t.Fatalf("lazy closures ran on excluded first load: opt=%d defer=%d once=%d",
			optCalls.Load(), deferCalls.Load(), onceCalls.Load())
	}

	wantLive := map[string]any{
		"report": map[string]any{
			"listeners": []any{
				map[string]any{
					"channel": map[string]any{"name": "jobs.1", "type": "private"},
					"events":  []any{"job.finished"},
				},
			},
		},
		"stats": map[string]any{
			"listeners": []any{
				map[string]any{
					"channel": map[string]any{"name": "stats.1", "type": "private"},
					"events":  []any{"stats.updated"},
				},
			},
			"throttle": 1000.0,
		},
		"reverse": map[string]any{
			"listeners": []any{
				map[string]any{
					"channel": map[string]any{"name": "posts", "type": "public"},
					"events":  []any{"PostCreated"},
				},
			},
		},
		"plans": map[string]any{
			"listeners": []any{
				map[string]any{
					"channel": map[string]any{"name": "plans", "type": "public"},
					"events":  []any{"PlanUpdated"},
				},
			},
		},
	}

	if diff := cmp.Diff(wantLive, got["liveProps"]); diff != "" {
		t.Errorf("liveProps on first load mismatch (-want +got):\n%s", diff)
	}

	// Partial reload evaluates only the requested optional prop.
	partialGot, code := visit(t, props, partial("report")...)
	if code != http.StatusOK || optCalls.Load() != 1 || deferCalls.Load() != 0 {
		t.Fatalf("partial status=%d opt=%d defer=%d", code, optCalls.Load(), deferCalls.Load())
	}

	pProps, _ := partialGot["props"].(map[string]any)
	if pProps["report"] != "ready" {
		t.Errorf("props.report = %v, want ready", pProps["report"])
	}
}

type liveUserKey struct{}

func TestSecurity_A01_LivePropsUnauthorizedUserGetsNoRefreshSignal(t *testing.T) {
	t.Parallel()

	b := broadcast.New(broadcast.Config{
		User: func(ctx context.Context) (any, error) {
			if id, ok := ctx.Value(liveUserKey{}).(string); ok && id != "" {
				return id, nil
			}

			return nil, errors.New("unauthenticated")
		},
	})
	t.Cleanup(b.Close)

	const (
		ownerID    = "user-1"
		intruderID = "user-2"
		orderID    = "42"
		channel    = "private-orders." + orderID
		eventName  = "order.updated"
	)

	if err := b.Private("orders.{id}", func(_ context.Context, u any, p map[string]string) (bool, error) {
		return u.(string) == ownerID && p["id"] == orderID, nil
	}); err != nil {
		t.Fatal(err)
	}

	var orderStatus atomic.Value
	orderStatus.Store("processing")

	hs := newHarness(t, baseConfig(), func(r *router.Router) {
		r.Get("/orders/{id}", func(c *web.Ctx) error {
			uid, _ := c.Context().Value(liveUserKey{}).(string)
			if uid != ownerID {
				return errs.New(http.StatusForbidden, "You cannot view this order.")
			}

			return inertia.Render(c, "Orders/Show", inertia.Props{
				"order": inertia.Live(func(context.Context) (any, error) {
					return map[string]any{"id": c.Param("id"), "status": orderStatus.Load()}, nil
				}, "private-orders."+c.Param("id"), eventName).Throttle(250 * time.Millisecond),
			})
		})
		r.Get("/broadcast/sse", b.SSE)
	})

	doAs := func(t *testing.T, userID, target string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if userID != "" {
			req = req.WithContext(context.WithValue(req.Context(), liveUserKey{}, userID))
		}

		for k, v := range headers {
			req.Header.Set(k, v)
		}

		rec := httptest.NewRecorder()
		hs.h.ServeHTTP(rec, req)

		return rec
	}

	// 0. First HTML visit embeds liveProps inside the page script.
	htmlRec := doAs(t, ownerID, "/orders/"+orderID, nil)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("first HTML visit status = %d, want 200", htmlRec.Code)
	}

	if !strings.Contains(htmlRec.Body.String(), `"liveProps":{"order":{`) {
		t.Errorf("first HTML visit body missing liveProps: %s", htmlRec.Body.String())
	}

	// 1. Authorized owner loads the page and receives liveProps metadata.
	rec := doAs(t, ownerID, "/orders/"+orderID, xhr())
	if rec.Code != http.StatusOK {
		t.Fatalf("owner page status = %d, want 200", rec.Code)
	}

	p := page(t, rec)
	wantLive := map[string]any{
		"order": map[string]any{
			"listeners": []any{
				map[string]any{
					"channel": map[string]any{"name": "orders." + orderID, "type": "private"},
					"events":  []any{eventName},
				},
			},
			"throttle": 250.0,
		},
	}

	if diff := cmp.Diff(wantLive, p["liveProps"]); diff != "" {
		t.Fatalf("owner liveProps mismatch (-want +got):\n%s", diff)
	}

	// 2. Unauthorized user and anonymous user are denied channel access and receive no signal.
	for _, uid := range []string{"", intruderID} {
		ctx := t.Context()
		if uid != "" {
			ctx = context.WithValue(ctx, liveUserKey{}, uid)
		}

		if _, err := b.Subscribe(ctx, channel); !errors.Is(err, broadcast.ErrForbidden) {
			t.Errorf("Subscribe(user=%q) = %v, want ErrForbidden", uid, err)
		}

		sseRec := doAs(t, uid, "/broadcast/sse?channels="+channel, nil)
		if sseRec.Code != http.StatusForbidden {
			t.Errorf("SSE(user=%q) status = %d, want 403", uid, sseRec.Code)
		}

		reloadRec := doAs(t, uid, "/orders/"+orderID,
			xhr("X-Inertia-Partial-Component", "Orders/Show", "X-Inertia-Partial-Data", "order"))
		if reloadRec.Code != http.StatusForbidden {
			t.Errorf("partial reload(user=%q) status = %d, want 403", uid, reloadRec.Code)
		}
	}

	// 3. Authorized owner subscribes, receives a payload-free refresh signal, and reloads via the route.
	ownerCtx := context.WithValue(t.Context(), liveUserKey{}, ownerID)
	sub, err := b.Subscribe(ownerCtx, channel)
	if err != nil {
		t.Fatalf("owner Subscribe() = %v", err)
	}
	t.Cleanup(sub.Close)

	orderStatus.Store("shipped")

	if err := b.Publish(t.Context(), channel, eventName, nil); err != nil {
		t.Fatalf("Publish() = %v", err)
	}

	select {
	case msg := <-sub.Messages():
		if msg.Event != eventName || msg.Channel != channel {
			t.Fatalf("signal = %+v, want channel=%q event=%q", msg, channel, eventName)
		}

		if string(msg.Data) != "null" {
			t.Errorf("signal data = %s, want null (no prop payload in broadcast)", msg.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for owner refresh signal")
	}

	reloaded := doAs(t, ownerID, "/orders/"+orderID,
		xhr("X-Inertia-Partial-Component", "Orders/Show", "X-Inertia-Partial-Data", "order"))
	if reloaded.Code != http.StatusOK {
		t.Fatalf("owner partial reload status = %d, want 200", reloaded.Code)
	}

	var decoded struct {
		Props struct {
			Order struct {
				Status string `json:"status"`
			} `json:"order"`
		} `json:"props"`
	}
	if err := json.Unmarshal(reloaded.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode reload: %v", err)
	}

	if decoded.Props.Order.Status != "shipped" {
		t.Errorf("reloaded status = %q, want shipped", decoded.Props.Order.Status)
	}
}
