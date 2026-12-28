package engine_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/AlexGalhardo/vukem/contrib/engine"
)

func TestFakeRunStreamStdinAndToolBridge(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	fake := engine.NewFake("ffmpeg").
		SetVersion("ffmpeg 7.1").
		SetCPUCount(4).
		OnOnce([]string{"-i", "in.mp4", "out.mp4"}, engine.Result{Stdout: "first", ExitCode: 0}, nil).
		On([]string{"-i", "in.mp4", "out.mp4"}, engine.Result{Stdout: "second", ExitCode: 0}, nil).
		On([]string{"pipe"}, engine.Result{Stdout: "streamed-out", Stderr: "progress=100%"}, nil)

	// Compile-time check: both *Tool and *Fake satisfy Runner.
	var (
		_ engine.Runner = fake
		_ engine.Runner = fake.Tool()
	)

	tool := fake.Tool()
	if tool.Path() != "ffmpeg" || tool.Version() != "ffmpeg 7.1" || tool.CPUCount() != 4 {
		t.Fatalf("Tool metadata = (%q, %q, %d)", tool.Path(), tool.Version(), tool.CPUCount())
	}

	r1, err := tool.Run(ctx, "/tmp/work", "-i", "in.mp4", "out.mp4")
	if err != nil || r1.Stdout != "first" {
		t.Fatalf("first Run = %+v, %v", r1, err)
	}

	r2, err := tool.Run(ctx, "/tmp/work", "-i", "in.mp4", "out.mp4")
	if err != nil || r2.Stdout != "second" {
		t.Fatalf("second Run = %+v, %v", r2, err)
	}

	var outBuf, errBuf bytes.Buffer
	r3, err := tool.RunWith(ctx, engine.RunOptions{
		Dir:    "/tmp/work",
		Stdin:  strings.NewReader("frame-bytes"),
		Stdout: &outBuf,
		Stderr: &errBuf,
	}, "pipe")
	if err != nil {
		t.Fatalf("RunWith = %v", err)
	}

	if outBuf.String() != "streamed-out" || r3.Stdout != "" ||
		errBuf.String() != "progress=100%" || r3.Stderr != "progress=100%" {
		t.Errorf("stream outputs = (out=%q resOut=%q err=%q resErr=%q)",
			outBuf.String(), r3.Stdout, errBuf.String(), r3.Stderr)
	}

	// Unexpected arguments fail with ErrUnexpectedCall.
	if _, err := tool.Run(ctx, "/tmp/work", "-unknown"); !errors.Is(err, engine.ErrUnexpectedCall) {
		t.Fatalf("unexpected Run = %v, want ErrUnexpectedCall", err)
	}

	calls := fake.Calls()
	if len(calls) != 4 {
		t.Fatalf("Calls() = %d, want 4", len(calls))
	}

	if want := []string{"-i", "in.mp4", "out.mp4"}; !slices.Equal(calls[0].Args, want) {
		t.Errorf("calls[0].Args = %v, want %v", calls[0].Args, want)
	}

	if string(calls[2].Stdin) != "frame-bytes" || calls[2].Dir != "/tmp/work" {
		t.Errorf("calls[2] = %+v", calls[2])
	}

	fake.Reset()
	if len(fake.Calls()) != 0 {
		t.Errorf("Calls() after Reset = %d, want 0", len(fake.Calls()))
	}
}

func TestFakeConcurrentAndOnFunc(t *testing.T) {
	t.Parallel()

	fake := engine.NewFake("magick").OnFunc(func(_ context.Context, c engine.Call) (engine.Result, error) {
		return engine.Result{Stdout: strings.Join(c.Args, " ")}, nil
	})

	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			res, err := fake.Run(t.Context(), "/work", "convert", "a.png")
			if err != nil || res.Stdout != "convert a.png" {
				t.Errorf("Run = %+v, %v", res, err)
			}
		})
	}

	wg.Wait()

	if got := len(fake.Calls()); got != 24 {
		t.Errorf("Calls() = %d, want 24", got)
	}
}
