package httpclient_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/httpclient"
)

func TestFakeRoutesRecordingAndUnexpected(t *testing.T) {
	t.Parallel()

	boom := errors.New("connection refused")
	fake := httpclient.NewFake().
		JSON("GET", "https://api.example.com/users/*", http.StatusOK, map[string]string{"name": "Ada"}).
		Text("POST", "https://api.example.com/echo", http.StatusCreated, "ok").
		Error("DELETE", "https://*.example.com/*", boom)

	client := fake.Client()

	// Matched GET with wildcard.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/users/42", http.NoBody)
	req.Header.Set("Authorization", "Bearer tok")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET = %v", err)
	}

	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" ||
		string(body) != `{"name":"Ada"}` {
		t.Fatalf("GET resp = %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}

	// Matched POST with body recorded and readable by handler.
	var handlerSaw string

	fake2 := httpclient.NewFake().On(
		"POST",
		"https://api.example.com/echo",
		func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			handlerSaw = string(b)

			return httpclient.FakeResponse(http.StatusAccepted, "echo:"+handlerSaw, nil), nil
		},
	)

	postReq, _ := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"https://api.example.com/echo",
		strings.NewReader("hello"),
	)

	resp2, err := fake2.Client().Do(postReq)
	if err != nil {
		t.Fatalf("POST = %v", err)
	}

	b2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()

	if handlerSaw != "hello" || string(b2) != "echo:hello" {
		t.Fatalf("handlerSaw = %q, body = %q", handlerSaw, b2)
	}

	reqs2 := fake2.Requests()
	if len(reqs2) != 1 || string(reqs2[0].Body) != "hello" {
		t.Fatalf("recorded = %+v", reqs2)
	}

	// Matched error route.
	delReq, _ := http.NewRequestWithContext(
		t.Context(),
		http.MethodDelete,
		"https://sub.example.com/items/1",
		http.NoBody,
	)

	resp3, err := client.Do(delReq)
	if resp3 != nil {
		_ = resp3.Body.Close()
	}

	if !errors.Is(err, boom) {
		t.Fatalf("DELETE = %v, want %v", err, boom)
	}

	// Unexpected request fails with ErrUnexpectedRequest and is still recorded.
	unexpReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://other.test/nope", http.NoBody)

	resp4, err := client.Do(unexpReq)
	if resp4 != nil {
		_ = resp4.Body.Close()
	}

	if !errors.Is(err, httpclient.ErrUnexpectedRequest) {
		t.Fatalf("unexpected = %v, want ErrUnexpectedRequest", err)
	}

	got := fake.Requests()
	if len(got) != 3 {
		t.Fatalf("Requests() = %d, want 3", len(got))
	}

	if got[0].Method != http.MethodGet || got[0].Header.Get("Authorization") != "Bearer tok" ||
		got[2].URL != "https://other.test/nope" {
		t.Errorf("recorded requests = %+v", got)
	}

	fake.Reset()
	if len(fake.Requests()) != 0 {
		t.Errorf("Requests() after Reset = %d, want 0", len(fake.Requests()))
	}
}

func TestFakeOnOnceSequence(t *testing.T) {
	t.Parallel()

	fake := httpclient.NewFake().
		OnOnce("GET", "https://api.test/job", func(*http.Request) (*http.Response, error) {
			return httpclient.FakeResponse(http.StatusAccepted, "pending", nil), nil
		}).
		OnOnce("GET", "https://api.test/job", func(*http.Request) (*http.Response, error) {
			return httpclient.FakeResponse(http.StatusOK, "done", nil), nil
		})

	var statuses []int
	for range 2 {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/job", http.NoBody)

		resp, err := fake.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
		statuses = append(statuses, resp.StatusCode)
	}

	if diff := cmp.Diff([]int{202, 200}, statuses); diff != "" {
		t.Errorf("statuses (-want +got):\n%s", diff)
	}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.test/job", http.NoBody)

	resp, err := fake.Client().Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if !errors.Is(err, httpclient.ErrUnexpectedRequest) {
		t.Errorf("third request = %v, want ErrUnexpectedRequest", err)
	}
}

func TestFakeConcurrent(t *testing.T) {
	t.Parallel()

	fake := httpclient.NewFake().Text("", "https://api.test/*", http.StatusOK, "ok")
	client := fake.Client()

	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			req, _ := http.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				"https://api.test/ping",
				strings.NewReader("x"),
			)

			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("Do = %v", err)
				return
			}

			_ = resp.Body.Close()
		})
	}

	wg.Wait()

	if got := len(fake.Requests()); got != 24 {
		t.Errorf("Requests() = %d, want 24", got)
	}
}
