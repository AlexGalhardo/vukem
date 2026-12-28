package httpclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// ErrUnexpectedRequest is returned by [Fake.RoundTrip] when no registered
// route matches the request.
var ErrUnexpectedRequest = errors.New("httpclient: unexpected request")

// RecordedRequest is a snapshot of an outbound HTTP request handled by [Fake].
type RecordedRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   []byte
}

type fakeRoute struct {
	method  string
	pattern string
	once    bool
	used    bool
	fn      func(*http.Request) (*http.Response, error)
}

// Fake is an in-memory [http.RoundTripper] for tests. Register expected
// routes with [Fake.On], [Fake.OnOnce], [Fake.JSON], [Fake.Text] or
// [Fake.Error]; any request matching no route fails with
// [ErrUnexpectedRequest]. Safe for concurrent use.
type Fake struct {
	mu       sync.Mutex
	routes   []fakeRoute
	recorded []RecordedRequest
}

// NewFake returns an empty fake transport.
func NewFake() *Fake { return &Fake{} }

// Client returns an [*http.Client] whose Transport is f.
func (f *Fake) Client() *http.Client { return &http.Client{Transport: f} }

// FakeResponse builds an [*http.Response] with status, body and optional
// headers (cloned). It is useful inside [Fake.On] and [Fake.OnOnce] handlers.
func FakeResponse(status int, body string, header http.Header) *http.Response {
	h := http.Header{}
	if header != nil {
		h = header.Clone()
	}

	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// On registers fn for requests matching method (empty matches any method)
// and URL pattern (exact match, or "*" wildcards such as
// "https://api.example.com/*"). Routes are checked in registration order.
func (f *Fake) On(method, pattern string, fn func(*http.Request) (*http.Response, error)) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.routes = append(f.routes, fakeRoute{method: method, pattern: pattern, fn: fn})

	return f
}

// OnOnce is [Fake.On] for a single matching request; once matched, the
// route is consumed so a sequence of responses can be registered for the
// same URL.
func (f *Fake) OnOnce(method, pattern string, fn func(*http.Request) (*http.Response, error)) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.routes = append(f.routes, fakeRoute{method: method, pattern: pattern, once: true, fn: fn})

	return f
}

// JSON registers a route returning status and v encoded as JSON. It panics
// if v cannot be marshaled.
func (f *Fake) JSON(method, pattern string, status int, v any) *Fake {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("httpclient: Fake.JSON marshal %T: %v", v, err))
	}

	body := string(data)

	return f.On(method, pattern, func(*http.Request) (*http.Response, error) {
		return FakeResponse(status, body, http.Header{"Content-Type": {"application/json"}}), nil
	})
}

// Text registers a route returning status and plain-text body.
func (f *Fake) Text(method, pattern string, status int, body string) *Fake {
	return f.On(method, pattern, func(*http.Request) (*http.Response, error) {
		return FakeResponse(status, body, http.Header{"Content-Type": {"text/plain; charset=utf-8"}}), nil
	})
}

// Error registers a route that returns err (simulating transport errors).
func (f *Fake) Error(method, pattern string, err error) *Fake {
	return f.On(method, pattern, func(*http.Request) (*http.Response, error) {
		return nil, err
	})
}

// RoundTrip implements [http.RoundTripper]. Every request is recorded
// (including a copy of its body, which is restored for the handler).
// Requests that match no registered route fail with [ErrUnexpectedRequest].
func (f *Fake) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte

	if req.Body != nil {
		var err error

		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()

		if err != nil {
			return nil, err
		}

		req.Body = io.NopCloser(bytes.NewReader(body))
	}

	rawURL := req.URL.String()

	rec := RecordedRequest{
		Method: req.Method,
		URL:    rawURL,
		Header: req.Header.Clone(),
		Body:   bytes.Clone(body),
	}

	f.mu.Lock()
	f.recorded = append(f.recorded, rec)

	var handler func(*http.Request) (*http.Response, error)

	for i := range f.routes {
		r := &f.routes[i]
		if r.used {
			continue
		}

		if r.method != "" && !strings.EqualFold(r.method, req.Method) {
			continue
		}

		if !matchGlob(r.pattern, rawURL) {
			continue
		}

		if r.once {
			r.used = true
		}

		handler = r.fn

		break
	}
	f.mu.Unlock()

	if handler == nil {
		return nil, fmt.Errorf("%w: %s %s", ErrUnexpectedRequest, req.Method, rawURL)
	}

	resp, err := handler(req)
	if err != nil {
		return nil, err
	}

	if resp != nil {
		if resp.Request == nil {
			resp.Request = req
		}

		if resp.Body == nil {
			resp.Body = http.NoBody
		}
	}

	return resp, nil
}

// Requests returns a copy of all requests seen by f in order.
func (f *Fake) Requests() []RecordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]RecordedRequest, len(f.recorded))
	for i, r := range f.recorded {
		out[i] = RecordedRequest{
			Method: r.Method,
			URL:    r.URL,
			Header: r.Header.Clone(),
			Body:   slices.Clone(r.Body),
		}
	}

	return out
}

// Reset clears recorded requests while keeping registered routes.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.recorded = nil
}

// matchGlob matches s against pattern where "*" matches any sequence of bytes.
func matchGlob(pattern, s string) bool {
	if pattern == "*" {
		return true
	}

	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}

	if !strings.HasPrefix(s, parts[0]) {
		return false
	}

	s = s[len(parts[0]):]

	last := parts[len(parts)-1]
	if !strings.HasSuffix(s, last) {
		return false
	}

	s = s[:len(s)-len(last)]

	for _, p := range parts[1 : len(parts)-1] {
		idx := strings.Index(s, p)
		if idx < 0 {
			return false
		}

		s = s[idx+len(p):]
	}

	return true
}
