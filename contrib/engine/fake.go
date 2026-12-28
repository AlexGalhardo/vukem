package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
)

// ErrUnexpectedCall is returned by [Fake] when no prepared handler matches
// the invocation.
var ErrUnexpectedCall = errors.New("engine: unexpected call")

// Runner executes an external command. Both [*Tool] and [*Fake] implement it.
type Runner interface {
	Run(ctx context.Context, dir string, args ...string) (Result, error)
	RunWith(ctx context.Context, o RunOptions, args ...string) (Result, error)
	RunStream(ctx context.Context, dir string, w io.Writer, args ...string) (Result, error)
	RunStreams(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) (Result, error)
}

// Call is one invocation recorded by [Fake].
type Call struct {
	Dir   string
	Args  []string
	Stdin []byte
}

type fakeRule struct {
	args []string // nil or empty matches any args
	once bool
	used bool
	fn   func(context.Context, Call) (Result, error)
}

// Fake is an in-memory [Runner] for tests. It records every invocation and
// returns prepared outputs without starting a subprocess; unexpected calls
// fail with [ErrUnexpectedCall]. Use [Fake.Tool] when code under test
// accepts [*Tool] directly. Safe for concurrent use.
type Fake struct {
	mu       sync.Mutex
	name     string
	version  string
	cpuCount int
	rules    []fakeRule
	calls    []Call
}

// NewFake returns a Fake runner for binary name.
func NewFake(name string) *Fake {
	return &Fake{name: name, version: "fake"}
}

// SetVersion sets the version string reported by Version and [Fake.Tool].
func (f *Fake) SetVersion(v string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.version = v

	return f
}

// SetCPUCount sets the CPU budget reported by CPUCount and [Fake.Tool].
func (f *Fake) SetCPUCount(n int) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.cpuCount = n

	return f
}

// Path returns the fake binary name.
func (f *Fake) Path() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.name
}

// Version returns the configured version string (default "fake").
func (f *Fake) Version() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.version
}

// CPUCount returns the configured CPU budget.
func (f *Fake) CPUCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.cpuCount
}

// Tool returns a [*Tool] backed by f, so callers taking [*Tool] directly
// can be tested without spawning a binary.
func (f *Fake) Tool() *Tool {
	f.mu.Lock()
	name, version, cpu := f.name, f.version, f.cpuCount
	f.mu.Unlock()

	return &Tool{
		cfg:     Config{Name: name, CPUCount: cpu},
		path:    name,
		version: version,
		fake:    f,
	}
}

// On prepares (res, err) for calls with exact arguments args (pass nil or
// an empty slice to match any arguments). Rules are checked in registration
// order.
func (f *Fake) On(args []string, res Result, err error) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rules = append(f.rules, fakeRule{
		args: slices.Clone(args),
		fn:   func(context.Context, Call) (Result, error) { return res, err },
	})

	return f
}

// OnOnce is [Fake.On] for a single matching invocation; once matched, the
// rule is consumed.
func (f *Fake) OnOnce(args []string, res Result, err error) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rules = append(f.rules, fakeRule{
		args: slices.Clone(args),
		once: true,
		fn:   func(context.Context, Call) (Result, error) { return res, err },
	})

	return f
}

// OnFunc registers a dynamic handler matching any call (checked in
// registration order alongside [Fake.On] and [Fake.OnOnce]).
func (f *Fake) OnFunc(fn func(context.Context, Call) (Result, error)) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rules = append(f.rules, fakeRule{fn: fn})

	return f
}

// Run implements [Runner].
func (f *Fake) Run(ctx context.Context, dir string, args ...string) (Result, error) {
	return f.RunWith(ctx, RunOptions{Dir: dir}, args...)
}

// RunStream implements [Runner]. Prepared Result.Stdout is written to w and
// cleared from the returned Result, matching [Tool.RunStream].
func (f *Fake) RunStream(ctx context.Context, dir string, w io.Writer, args ...string) (Result, error) {
	if w == nil {
		return Result{}, fmt.Errorf("%w: RunStream needs a writer", ErrRun)
	}

	return f.RunWith(ctx, RunOptions{Dir: dir, Stdout: w}, args...)
}

// RunStreams implements [Runner]. Prepared Result.Stdout and Result.Stderr
// are written to stdout and stderr, keeping Result.Stderr as in
// [Tool.RunStreams].
func (f *Fake) RunStreams(
	ctx context.Context, dir string, stdout, stderr io.Writer, args ...string,
) (Result, error) {
	if stdout == nil || stderr == nil {
		return Result{}, fmt.Errorf("%w: RunStreams needs two writers", ErrRun)
	}

	return f.RunWith(ctx, RunOptions{Dir: dir, Stdout: stdout, Stderr: stderr}, args...)
}

// RunWith implements [Runner].
func (f *Fake) RunWith(ctx context.Context, o RunOptions, args ...string) (Result, error) {
	var stdin []byte

	if o.Stdin != nil {
		var err error

		stdin, err = io.ReadAll(o.Stdin)
		if err != nil {
			return Result{ExitCode: -1}, fmt.Errorf("%w: %w", ErrRun, err)
		}
	}

	call := Call{
		Dir:   o.Dir,
		Args:  slices.Clone(args),
		Stdin: stdin,
	}

	f.mu.Lock()
	f.calls = append(f.calls, Call{
		Dir:   call.Dir,
		Args:  slices.Clone(call.Args),
		Stdin: slices.Clone(call.Stdin),
	})

	var fn func(context.Context, Call) (Result, error)

	for i := range f.rules {
		r := &f.rules[i]
		if r.used {
			continue
		}

		if len(r.args) > 0 && !slices.Equal(r.args, args) {
			continue
		}

		if r.once {
			r.used = true
		}

		fn = r.fn

		break
	}
	f.mu.Unlock()

	if fn == nil {
		return Result{ExitCode: -1}, fmt.Errorf("%w: %s %v", ErrUnexpectedCall, f.name, args)
	}

	res, err := fn(ctx, call)

	if o.Stdout != nil && res.Stdout != "" {
		if _, werr := io.WriteString(o.Stdout, res.Stdout); werr != nil && err == nil {
			err = fmt.Errorf("%w: %w", ErrRun, werr)
		}

		res.Stdout = ""
	}

	if o.Stderr != nil && res.Stderr != "" {
		if _, werr := io.WriteString(o.Stderr, res.Stderr); werr != nil && err == nil {
			err = fmt.Errorf("%w: %w", ErrRun, werr)
		}
	}

	return res, err
}

// Calls returns a copy of all invocations recorded by f in order.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]Call, len(f.calls))
	for i, c := range f.calls {
		out[i] = Call{
			Dir:   c.Dir,
			Args:  slices.Clone(c.Args),
			Stdin: slices.Clone(c.Stdin),
		}
	}

	return out
}

// Reset clears recorded calls while keeping prepared handlers.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = nil
}
