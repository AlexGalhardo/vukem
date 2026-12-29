package ratelimit_test

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/ratelimit"
	"github.com/AlexGalhardo/vukem/web"
)

type trackingBody struct {
	io.Reader

	closed bool
}

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

func jsonRequest(t *testing.T, ip, contentType, body string) *http.Request {
	t.Helper()

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/tokens", strings.NewReader(body))
	r.RemoteAddr = ip + ":1234"
	r.Header.Set("Accept", "application/json")

	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}

	return r.WithContext(web.WithServices(r.Context(), &web.Services{Log: slog.New(slog.DiscardHandler)}))
}

func TestByJSONFieldSharesBucketAcrossIPs(t *testing.T) {
	t.Parallel()

	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	key := ratelimit.ByJSONField("email", 4096, normalize)

	var gotBodies []string

	h := ratelimit.Middleware(ratelimit.NewMemory(2, time.Minute), key)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("downstream ReadAll(r.Body) = %v", err)
			}

			gotBodies = append(gotBodies, string(b))
			w.WriteHeader(http.StatusNoContent)
		}),
	)

	send := func(ip, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, jsonRequest(t, ip, "application/json; charset=utf-8", body))

		return rec
	}

	first := `{"email":"Alice@Example.com","password":"secret"}`
	second := `{"email":"  alice@example.com  ","password":"wrong"}`
	third := `{"email":"ALICE@example.com","password":"guess"}`

	if rec := send("198.51.100.1", first); rec.Code != http.StatusNoContent {
		t.Fatalf("first request status = %d, want 204", rec.Code)
	}

	if rec := send("198.51.100.2", second); rec.Code != http.StatusNoContent {
		t.Fatalf("second request status = %d, want 204", rec.Code)
	}

	// Distinct IP, same normalized email: shares the bucket and hits 429.
	if rec := send("198.51.100.3", third); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request status = %d, want 429", rec.Code)
	}

	// A different email from the same IP has its own bucket.
	other := `{"email":"bob@example.com","password":"secret"}`
	if rec := send("198.51.100.3", other); rec.Code != http.StatusNoContent {
		t.Fatalf("other email status = %d, want 204", rec.Code)
	}

	wantBodies := []string{first, second, other}
	if len(gotBodies) != len(wantBodies) {
		t.Fatalf("handler saw %d bodies, want %d", len(gotBodies), len(wantBodies))
	}

	for i := range wantBodies {
		if gotBodies[i] != wantBodies[i] {
			t.Errorf("downstream body[%d] = %q, want %q", i, gotBodies[i], wantBodies[i])
		}
	}
}

func TestByJSONFieldPreservesBodyOverMaxPeekAndClose(t *testing.T) {
	t.Parallel()

	const maxPeek = 32

	largeBody := `{"email":"alice@example.com","padding":"` + strings.Repeat("x", 256) + `"}`
	tb := &trackingBody{Reader: strings.NewReader(largeBody)}

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/tokens", tb)
	r.RemoteAddr = "203.0.113.10:1234"
	r.Header.Set("Content-Type", "application/json")

	key := ratelimit.ByJSONField("email", maxPeek, nil)

	// Truncated at maxPeek -> cannot decode complete JSON -> falls back to IP.
	if got, want := key(r), ratelimit.ByIP(r); got != want {
		t.Errorf("ByJSONField(body > maxPeek) = %q, want IP fallback %q", got, want)
	}

	// Downstream still reads the entire unmodified body and Close reaches original body.
	gotBody, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("ReadAll(r.Body) = %v", err)
	}

	if string(gotBody) != largeBody {
		t.Errorf("downstream body len = %d, want %d (unmodified)", len(gotBody), len(largeBody))
	}

	if err := r.Body.Close(); err != nil {
		t.Errorf("r.Body.Close() = %v", err)
	}

	if !tb.closed {
		t.Error("original r.Body.Close was not called")
	}
}

func TestByJSONFieldPreservesMaxBytesReader(t *testing.T) {
	t.Parallel()

	body := `{"email":"alice@example.com","padding":"` + strings.Repeat("a", 128) + `"}`
	r := jsonRequest(t, "203.0.113.20", "application/json", body)

	rec := httptest.NewRecorder()
	r.Body = http.MaxBytesReader(rec, r.Body, 64)

	key := ratelimit.ByJSONField("email", 4096, nil)
	if got, want := key(r), ratelimit.ByIP(r); got != want {
		t.Errorf("ByJSONField(over MaxBytesReader) = %q, want IP fallback %q", got, want)
	}

	_, err := io.ReadAll(r.Body)
	if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
		t.Errorf("downstream ReadAll error = %v, want *http.MaxBytesError", err)
	}
}

func TestByJSONFieldFallbacks(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		field       string
		maxPeek     int64
		contentType string
		body        string
		nilBody     bool
		noBody      bool
		normalize   func(string) string
		wantKey     string // empty means want ByIP(r)
	}{
		"valid with default maxPeek": {
			field:       "email",
			maxPeek:     0,
			contentType: "application/json",
			body:        `{"email":"a@b.c"}`,
			wantKey:     "json:email:a@b.c",
		},
		"plus-json media type": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/vnd.api+json",
			body:        `{"email":"a@b.c"}`,
			wantKey:     "json:email:a@b.c",
		},
		"empty field name": {
			field:       "",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"email":"a@b.c"}`,
		},
		"non-json content type": {
			field:       "email",
			maxPeek:     1024,
			contentType: "text/plain",
			body:        `{"email":"a@b.c"}`,
		},
		"missing content type": {
			field:       "email",
			maxPeek:     1024,
			contentType: "",
			body:        `{"email":"a@b.c"}`,
		},
		"nil body": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			nilBody:     true,
		},
		"http.NoBody": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			noBody:      true,
		},
		"empty body": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        "",
		},
		"malformed json": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"email":`,
		},
		"json array": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `["a@b.c"]`,
		},
		"missing field": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"other":"a@b.c"}`,
		},
		"wrong case field": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"EMAIL":"a@b.c"}`,
		},
		"null field": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"email":null}`,
		},
		"number field": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"email":42}`,
		},
		"object field": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"email":{"nested":"a@b.c"}}`,
		},
		"empty string field": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"email":""}`,
		},
		"normalized to empty": {
			field:       "email",
			maxPeek:     1024,
			contentType: "application/json",
			body:        `{"email":"   "}`,
			normalize:   strings.TrimSpace,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := jsonRequest(t, "192.0.2.5", tc.contentType, tc.body)
			if tc.nilBody {
				r.Body = nil
			} else if tc.noBody {
				r.Body = http.NoBody
			}

			key := ratelimit.ByJSONField(tc.field, tc.maxPeek, tc.normalize)
			got := key(r)

			want := tc.wantKey
			if want == "" {
				want = ratelimit.ByIP(r)
			}

			if got != want {
				t.Errorf("ByJSONField(%q) = %q, want %q", tc.field, got, want)
			}

			// Verify body stays readable when non-nil.
			if !tc.nilBody && !tc.noBody {
				restored, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("ReadAll(r.Body) = %v", err)
				}

				if string(restored) != tc.body {
					t.Errorf("restored body = %q, want %q", string(restored), tc.body)
				}
			}
		})
	}

	t.Run("null field does not invoke normalize", func(t *testing.T) {
		t.Parallel()

		called := false
		r := jsonRequest(t, "192.0.2.5", "application/json", `{"email":null}`)
		key := ratelimit.ByJSONField("email", 1024, func(s string) string {
			called = true
			return s
		})

		if got, want := key(r), ratelimit.ByIP(r); got != want {
			t.Errorf("ByJSONField(null) = %q, want %q", got, want)
		}

		if called {
			t.Error("normalize was called on a JSON null field")
		}
	})
}
