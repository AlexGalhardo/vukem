// Package engine runs an external binary the way a server has to: with
// an environment it built rather than inherited, a working directory the
// tool cannot reach out of, bounded output, resource limits, and a
// cancellation that takes the whole process tree with it.
//
// It exists because an application that shells out to ffmpeg, yt-dlp,
// Ghostscript or ImageMagick needs every one of those, and six of them
// are traps rather than preferences.
//
// # 1. The child must not inherit the server's environment
//
// os.Environ() holds the database URL, the bucket credentials and the
// application key. A tool that is handed them can leak them through its
// own diagnostics, its crash reports, or a format string an attacker
// controls. [Tool.Run] builds the environment from nothing: PATH (so the
// tool can find its own helpers), the platform's own minimum
// (SystemRoot and windir on Windows, without which most binaries refuse
// to start), LANG and LC_ALL when the host has them, HOME and the temp
// variables below. Anything else is [Config.Env], so adding one is a
// visible decision in the application's code.
//
// # 2. Stripping the environment is not enough: pin the temp directory
//
// A tool's sandbox has to include where it scratches, so TMPDIR, TEMP and
// TMP are set to the run's own directory alongside HOME.
//
// This one was found by a test written to fail, and measured here rather
// than taken on trust. The same hostile PostScript document, the same
// -dSAFER, one file written by the document to an absolute /tmp path:
//
//	Ghostscript 10.05.1, TMPDIR=/tmp (the default)
//	  wrote /tmp/escaped.txt and reported success
//	Ghostscript 10.05.1, TMPDIR pinned to the run's directory
//	  refused: "Last OS error: Permission denied", exit 1
//	Ghostscript 10.08.0, either way
//	  refused
//
// So -dSAFER is not inert: on 10.05.1 it permits writes under whatever
// TMPDIR names, and TMPDIR defaults to /tmp, which made the whole tree
// writable by a document. 10.08.0 fixed that, and pinning TMPDIR is what
// made the difference on the version that did not.
//
// Do not read this as a Ghostscript workaround that expired. The pinning
// is worth having whatever the tool and whatever its version: ffmpeg's
// muxers, yt-dlp's fragments and ImageMagick's scratch files all land in
// the temp directory, so pinning it keeps a run's temporary files inside
// the directory the caller is about to delete, keeps two concurrent runs
// from colliding on a shared name in /tmp, and means a tool that writes
// where it should not is contained by default rather than by a flag the
// next release might reinterpret.
//
// # 3. Resource limits have to be applied to the child, natively
//
// syscall.Setrlimit applies to the *caller*, and Go exposes no hook
// between fork and exec, so a limit set in the parent would bound the
// server instead of the tool. On Linux the route is prlimit(1) from
// util-linux, which applies the limits and then execs; [Find] resolves it
// when [Config.Limits] is set. On Windows the route is a Job Object that
// every run is assigned to (see [Limits] for what each field becomes).
// [Find] **refuses** where it cannot apply a limit: silently unlimited
// execution is the outcome worth refusing. That is macOS (no equivalent
// that bounds a child: RLIMIT_AS is not enforced there and there is no
// prlimit), Linux without prlimit, and a FileSize on Windows (a Job Object
// has no per-process file size limit). Everything else in this package
// applies everywhere, so an unlimited Tool works on every platform.
//
// # 4. Cancellation must kill the process group
//
// ffmpeg and yt-dlp spawn children. Killing the parent leaves them
// running, holding the working directory open — which on Windows also
// blocks the directory's removal, so a test's t.TempDir cleanup fails
// after the test passed. Every run starts its own process group and
// cancellation kills the group. On Windows the group is the run's Job
// Object (created with kill-on-close), which also ends processes that
// outlive a run that exited normally.
//
// # 5. The shape for that is Cmd.Cancel and Cmd.WaitDelay
//
// Not a watcher goroutine. exec.CommandContext with Cmd.Cancel killing the
// group and Cmd.WaitDelay bounding the wait for the pipes is the whole
// mechanism, and it is what keeps the context on the call rather than in a
// goroutine that outlives it.
//
// # 6. Captured output must be bounded
//
// A tool that prints a progress line every 200 ms for a 40-minute
// transcode produces megabytes on stderr. [Tool.Run] keeps a tail
// ([Config.MaxOutput], default [DefaultMaxOutput]) rather than everything,
// so a long run cannot exhaust the worker holding its own log. When the
// tool's *output* is the product — a video on stdout — use
// [Tool.RunStream], which never buffers it. A tool that reads its input from
// a pipe (ffmpeg with -i pipe:0) is fed by [Tool.RunWith] with a reader of
// your own for that run.
//
// # Threads are the caller's to place
//
// [Tool.CPUCount] reports the CPU budget a run may use, and this package
// never puts it in the arguments. It cannot: -threads is positional in
// ffmpeg (before an input it bounds that input's decoder, after the inputs
// it bounds the encoder, and the wrong one gives "at least one of its
// streams received no packets" with no cause named), and SVT-AV1 ignores
// -threads entirely and needs -svtav1-params lp= instead. A package that
// injected -threads would be wrong for both tools.
//
// Set [Config.CPUCount] from vukem/cpu's Count, which reads the container's
// cgroup quota. Do not use runtime.GOMAXPROCS for it: it rounds the quota
// up and never drops below 2, so on a 0.5-CPU quota it is four times the
// limit.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultMaxOutput is the tail of stdout and stderr [Tool.Run] keeps when
// [Config.MaxOutput] is zero.
const DefaultMaxOutput = 64 << 10

// DefaultTimeout bounds a run when [Config.Timeout] is zero and the
// caller's context has no deadline. A subprocess with neither is a hung
// worker nobody notices.
const DefaultTimeout = 5 * time.Minute

// Errors a caller distinguishes. ErrNotFound and ErrLimitsUnsupported are
// boot-time problems; the rest belong to a run.
var (
	// ErrNotFound reports a binary that could not be resolved.
	ErrNotFound = errors.New("engine: binary not found")
	// ErrLimitsUnsupported reports that Limits were asked for where they
	// cannot be applied: macOS or another platform, a Linux host without
	// prlimit(1) from util-linux, or a FileSize on Windows. Refused rather
	// than ignored, because the alternative is unlimited execution that
	// looks limited.
	ErrLimitsUnsupported = errors.New(
		"engine: resource limits need prlimit(1) from util-linux on Linux or a Job Object on Windows",
	)
	// ErrRun reports a tool that exited non-zero, was killed, or could not
	// be started. The Result returned alongside holds the captured output.
	ErrRun = errors.New("engine: run failed")
	// ErrMemoryLimit reports a run terminated because it passed
	// Limits.AddressSpace. On Windows the job is killed when the process
	// memory limit is signalled, so a child that grows in small steps does
	// not sit at the ceiling until some other deadline.
	ErrMemoryLimit = errors.New("engine: memory limit exceeded")
	// ErrDir reports a working directory that is missing or not a
	// directory. Every run needs one: it is the tool's HOME, its temp
	// directory and the only place it should be writing.
	ErrDir = errors.New("engine: working directory unusable")
)

// Limits bound one run; a zero field is not limited by this package. On
// Linux they are applied by prlimit(1); on Windows by a Job Object the run
// is assigned to; macOS refuses them with [ErrLimitsUnsupported] because it
// has no mechanism that bounds a child instead of the server. See trap 3 in
// the package comment for why they cannot be set from Go.
//
// The Windows column is not the Linux one with another name. The child is
// created suspended, assigned to its job, and only then resumed, so the
// limits hold from the tool's first instruction, a grandchild can never
// start outside the job, and the first output byte can arrive later than
// on other systems. Do not assume the child has written anything after a
// fixed delay.
type Limits struct {
	// CPUTime is RLIMIT_CPU on Linux, rounded up to whole seconds; the
	// kernel sends SIGKILL when it is exceeded, so it is the backstop for a
	// tool that ignores its own timeout. On Windows it is the job's
	// PerProcessUserTimeLimit: user-mode time of each process, which
	// terminates the process (kernel time is not counted).
	CPUTime time.Duration
	// AddressSpace is RLIMIT_AS in bytes on Linux: the ceiling on a decoder
	// handed a file that claims enormous dimensions. On Windows it is the
	// job's ProcessMemoryLimit. Crossing it fails the allocation and the job
	// is terminated, so the caller gets [ErrMemoryLimit] instead of a process
	// that sits at the ceiling.
	AddressSpace int64
	// FileSize is RLIMIT_FSIZE in bytes on Linux: the ceiling on what one
	// run can write, whatever the tool thinks it is producing. Windows has
	// no equivalent in a Job Object, so it is refused there.
	FileSize int64
	// Processes is RLIMIT_NPROC on Linux: the ceiling on threads and
	// children. Note that it counts per real user, not per process tree, so
	// a server running several tools shares the budget. On Windows it is the
	// job's ActiveProcessLimit, per run and counting the tool itself, so 1
	// forbids any child.
	Processes int
}

// zero reports whether no limit is set.
func (l Limits) zero() bool {
	return l.CPUTime <= 0 && l.AddressSpace <= 0 && l.FileSize <= 0 && l.Processes <= 0
}

// For returns the limits that apply on goos. Windows has no file-size limit
// in a Job Object, so FileSize is zero there and the other fields are kept.
// [Find] still refuses a positive FileSize on Windows: pass the value this
// returns when one Limits must run on Linux and Windows. Refusing an
// unsupported field stays the default.
func (l Limits) For(goos string) Limits {
	if goos == "windows" {
		l.FileSize = 0
	}

	return l
}

// args are the prlimit(1) options for these limits.
func (l Limits) args() []string {
	var out []string

	if l.CPUTime > 0 {
		// Rounded up: a sub-second limit would be zero, which prlimit
		// reads as "no CPU time at all".
		secs := int64((l.CPUTime + time.Second - 1) / time.Second)
		out = append(out, "--cpu="+strconv.FormatInt(secs, 10))
	}

	if l.AddressSpace > 0 {
		out = append(out, "--as="+strconv.FormatInt(l.AddressSpace, 10))
	}

	if l.FileSize > 0 {
		out = append(out, "--fsize="+strconv.FormatInt(l.FileSize, 10))
	}

	if l.Processes > 0 {
		out = append(out, "--nproc="+strconv.Itoa(l.Processes))
	}

	return out
}

// Config describes an external binary and how runs of it are bounded.
type Config struct {
	// Name is the binary to resolve on PATH ("ffmpeg"). Required unless
	// Path is set.
	Name string
	// Path is an absolute path from configuration, used instead of the
	// PATH lookup.
	Path string
	// VersionArgs reads the tool's version at Find time (default
	// "-version"); nil skips it. The probe reads **stderr as well as
	// stdout** and takes the first non-blank line, because poppler's
	// pdftotext and pdftoppm answer -v on stderr with exit 0 and a
	// stdout-only probe logs their version as "unknown" while they work
	// perfectly.
	VersionArgs []string
	// Env are extra variables for every run, on top of the minimal set
	// the package builds. Each one is a deliberate widening of what the
	// child can see (trap 1).
	Env map[string]string
	// Limits bound every run: prlimit(1) on Linux, a Job Object on Windows,
	// [ErrLimitsUnsupported] on macOS (see [Limits]).
	Limits Limits
	// CPUCount is the CPU budget a run may use, reported by
	// Tool.CPUCount and never placed in the arguments by this package.
	// Set it from vukem/cpu's Count.
	CPUCount int
	// Timeout bounds a run whose context has no deadline
	// (DefaultTimeout when zero).
	Timeout time.Duration
	// MaxOutput is the tail of stdout and stderr Run keeps
	// (DefaultMaxOutput when zero).
	MaxOutput int
	// Prepare, when set, receives every run's finished *exec.Cmd just
	// before it starts, so a caller can add what this package does not
	// provide: SysProcAttr fields, or a macOS limit. (The Windows Job Object
	// is built in: see [Limits].) It sees the command with the
	// isolation already applied (Dir, Env, process group); changing those
	// removes the guarantees documented on this package. The version probe
	// does not call it. Prepare must not start or wait for the command.
	Prepare func(cmd *exec.Cmd)
	// ProbeDir is the directory under which Find makes a private, empty
	// working directory (also HOME and the temp directory) for the version
	// probe, and removes it afterwards. The system temp directory when empty.
	ProbeDir string
	// Log receives the resolved path and version at Find time, so a boot
	// log records which build of the tool is in the image.
	Log *slog.Logger
}

// Tool is a resolved external binary, safe to share between goroutines:
// every run builds its own command, environment and limits.
type Tool struct {
	cfg     Config
	path    string
	prlimit string
	version string
	fake    *Fake
}

// Find resolves the binary, applies the defaults, reads the version and
// logs it. It is a boot call: a missing tool, or limits that cannot be
// applied here, should stop the process rather than surface on the first
// request.
func Find(ctx context.Context, cfg Config) (*Tool, error) {
	if cfg.Name == "" && cfg.Path == "" {
		return nil, fmt.Errorf("%w: Config needs Name or Path", ErrNotFound)
	}

	if cfg.MaxOutput <= 0 {
		cfg.MaxOutput = DefaultMaxOutput
	}

	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}

	if cfg.VersionArgs == nil {
		cfg.VersionArgs = []string{"-version"}
	}

	path, err := resolve(cfg)
	if err != nil {
		return nil, err
	}

	t := &Tool{cfg: cfg, path: path}

	if !cfg.Limits.zero() {
		if t.prlimit, err = limitsBackend(cfg.Limits); err != nil {
			return nil, err
		}
	}

	t.version = t.probeVersion(ctx)

	if cfg.Log != nil {
		cfg.Log.InfoContext(ctx, "external tool resolved",
			"tool", cfg.Name, "path", path, "version", t.version, "limits", !cfg.Limits.zero())
	}

	return t, nil
}

// resolve finds the binary: an explicit Path as given, otherwise a PATH
// lookup of Name.
func resolve(cfg Config) (string, error) {
	if cfg.Path != "" {
		info, err := os.Stat(cfg.Path)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrNotFound, cfg.Path, err)
		}

		if info.IsDir() {
			return "", fmt.Errorf("%w: %s is a directory", ErrNotFound, cfg.Path)
		}

		return cfg.Path, nil
	}

	path, err := exec.LookPath(cfg.Name)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %w", ErrNotFound, cfg.Name, err)
	}

	return path, nil
}

// Path is where the binary was resolved.
func (t *Tool) Path() string { return t.path }

// Version is the first non-blank line the version probe printed, on
// either stream, or "unknown".
func (t *Tool) Version() string { return t.version }

// CPUCount is the CPU budget a run may use, from Config.CPUCount. Place
// it in the arguments yourself: see the package comment for why this
// package will not.
func (t *Tool) CPUCount() int { return t.cfg.CPUCount }

// Result is what one run produced.
type Result struct {
	// Stdout and Stderr are the **tail** of each stream, up to
	// Config.MaxOutput. Stdout is empty for RunStream.
	Stdout, Stderr string
	// StdoutTruncated and StderrTruncated report that the stream passed
	// Config.MaxOutput and its beginning was dropped (the text then starts
	// with a marker line). Check StdoutTruncated before parsing Stdout as
	// JSON, or use RunStream with a writer of your own for a large output.
	StdoutTruncated, StderrTruncated bool
	// ExitCode is the process's exit code (-1 when it never ran or was
	// killed by a signal).
	ExitCode int
	// Duration is how long the run took.
	Duration time.Duration
}

// Run executes the tool in dir and captures the tail of both streams.
// dir is the run's working directory, HOME and temp directory, so give
// each run its own and delete it afterwards.
//
// On Windows the child is created suspended, assigned to its job, and only
// then resumed, so the first output byte can arrive later than on other
// systems. Do not assume the child has written anything after a fixed delay.
//
// A non-zero exit is an error wrapping [ErrRun]; the Result is returned
// either way, so a caller can log the tail of stderr on failure. A run
// killed for [Limits.AddressSpace] wraps [ErrMemoryLimit] instead.
func (t *Tool) Run(ctx context.Context, dir string, args ...string) (Result, error) {
	return t.RunWith(ctx, RunOptions{Dir: dir}, args...)
}

// RunOptions are the per-run inputs and outputs of [Tool.RunWith].
type RunOptions struct {
	// Dir is the run's working directory, HOME and temp directory, as for
	// [Tool.Run].
	Dir string
	// Stdin, when set, is the tool's standard input. A [*os.File] is handed to
	// the child directly (os/exec does not copy it). Any other reader is
	// copied, and the tool sees end of file when Stdin returns [io.EOF]. A
	// copy's error other than io.EOF ends the run and kills the process
	// tree, so a tool never takes a truncated stream for a complete one; the
	// error wraps [ErrRun] and the reader's error. A reader that blocks in
	// Read must return once ctx is done: the copy cannot interrupt a Read it
	// is blocked in. When nil the tool's standard input is empty.
	Stdin io.Reader
	// Stdout, when set, receives the tool's standard output as it arrives
	// and [Result].Stdout stays empty (as in [Tool.RunStream]). A [*os.File]
	// is handed to the child directly, with no copy in this process. When
	// nil the tail is captured in Result.Stdout (as in [Tool.Run]).
	Stdout io.Writer
	// Stderr, when set, also receives the standard error as it arrives (as in
	// [Tool.RunStreams]); the tail in [Result].Stderr is kept either way.
	Stderr io.Writer
}

// RunWith is [Tool.Run], [Tool.RunStream] and [Tool.RunStreams] with a
// per-run standard input: a tool that reads its input from a pipe (ffmpeg
// with "-i pipe:0") is fed by the caller's reader instead of a file on
// disk. The limits, the Windows Job Object, the timeout and the process
// group kill of the other methods apply unchanged; on Windows the process
// starts suspended and is resumed only after it joins the job, and the input
// is delivered after that.
//
// The returned Result is filled as for Run, and a non-zero exit is an error
// wrapping [ErrRun].
func (t *Tool) RunWith(ctx context.Context, o RunOptions, args ...string) (Result, error) {
	if t.fake != nil {
		return t.fake.RunWith(ctx, o, args...)
	}

	if o.Stdout != nil {
		return t.run(ctx, o.Dir, o.Stdout, o.Stderr, o.Stdin, args)
	}

	out := &tailWriter{max: t.cfg.MaxOutput}

	res, err := t.run(ctx, o.Dir, out, o.Stderr, o.Stdin, args)
	res.Stdout = out.String()
	res.StdoutTruncated = out.over

	return res, err
}

// passThroughFile reports v when it is an *os.File, which os/exec hands to
// the child with no copy goroutine. A nil file is not a file.
func passThroughFile(v any) *os.File {
	f, ok := v.(*os.File)
	if !ok || f == nil {
		return nil
	}

	return f
}

// applyDirectStdio sets the child's stdout and stdin. An *os.File is stored
// on the command so os/exec passes the handle through. A copied stdin replaces
// that file; a nil stdin leaves the command's stdin empty.
func applyDirectStdio(cmd *exec.Cmd, stdout io.Writer, directIn *os.File, copied io.Reader) {
	cmd.Stdout = stdout
	if f := passThroughFile(stdout); f != nil {
		cmd.Stdout = f
	}

	switch {
	case copied != nil:
		cmd.Stdin = copied
	case directIn != nil:
		cmd.Stdin = directIn
	default:
		cmd.Stdin = nil
	}
}

// stdinReader reports a failure of the caller's reader to the run, which
// cancels itself: otherwise the copy to the child would end at the error,
// close the pipe, and the tool would see a clean end of file.
type stdinReader struct {
	r    io.Reader
	done <-chan struct{}
	fail func(error)

	mu  sync.Mutex
	err error
}

func (s *stdinReader) Read(p []byte) (int, error) {
	select {
	case <-s.done:
		return 0, context.Canceled
	default:
	}

	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.mu.Lock()
		if s.err == nil {
			s.err = err
		}
		s.mu.Unlock()

		s.fail(err)
	}

	return n, err
}

func (s *stdinReader) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.err
}

// RunStream executes the tool in dir and copies its standard output to w
// as it arrives, so a tool whose product is its stdout — a video, an
// archive — never fills the worker's memory. Stderr is still captured as
// a tail, because that is where these tools explain themselves; use
// [Tool.RunStreams] to also see it while the tool runs.
//
// Like [Tool.Run], a run whose ctx has no deadline is bounded by
// [Config.Timeout] ([DefaultTimeout], 5 minutes, when zero), which is shorter
// than a long transcode or ingest: pass a ctx with the deadline you want.
func (t *Tool) RunStream(ctx context.Context, dir string, w io.Writer, args ...string) (Result, error) {
	if t.fake != nil {
		return t.fake.RunStream(ctx, dir, w, args...)
	}

	if w == nil {
		return Result{}, fmt.Errorf("%w: RunStream needs a writer", ErrRun)
	}

	return t.run(ctx, dir, w, nil, nil, args)
}

// RunStreams is [Tool.RunStream] that also copies the standard error to
// stderr as it arrives, for progress a tool prints there (whisper.cpp writes
// "progress = N%"). The tail in [Result].Stderr is kept as well. The writer is
// called from the goroutine that copies the pipe, one write per chunk, not per
// line, and a write error ends the run. The timeout of RunStream applies.
func (t *Tool) RunStreams(
	ctx context.Context, dir string, stdout, stderr io.Writer, args ...string,
) (Result, error) {
	if t.fake != nil {
		return t.fake.RunStreams(ctx, dir, stdout, stderr, args...)
	}

	if stdout == nil || stderr == nil {
		return Result{}, fmt.Errorf("%w: RunStreams needs two writers", ErrRun)
	}

	return t.run(ctx, dir, stdout, stderr, nil, args)
}

func (t *Tool) run(
	ctx context.Context, dir string, stdout, liveStderr io.Writer, stdin io.Reader, args []string,
) (Result, error) {
	if err := checkDir(dir); err != nil {
		return Result{}, err
	}

	// A *os.File is the child's handle. Any other reader is copied, and a
	// read error cancels the run so the tool never sees a short stream as EOF.
	directIn := passThroughFile(stdin)
	var in *stdinReader

	if stdin != nil && directIn == nil {
		var cancelCause context.CancelCauseFunc

		ctx, cancelCause = context.WithCancelCause(ctx)
		defer cancelCause(nil)

		in = &stdinReader{r: stdin, done: ctx.Done(), fail: cancelCause}
	}

	// Only when the caller has not bounded the run itself, so a caller's
	// shorter deadline is never widened.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, t.cfg.Timeout)
		defer cancel()
	}

	name, full := t.path, args
	if t.prlimit != "" {
		// prlimit applies the limits and then execs the tool, which is
		// the only point at which they bound the tool and not the server.
		name = t.prlimit
		full = append(append(t.cfg.Limits.args(), "--", t.path), args...)
	}

	stderr := &tailWriter{max: t.cfg.MaxOutput}

	cmd := exec.CommandContext(ctx, name, full...)
	cmd.Dir = dir
	cmd.Env = t.environ(dir)
	cmd.Stderr = stderr

	if liveStderr != nil {
		cmd.Stderr = io.MultiWriter(stderr, liveStderr)
	}

	var copied io.Reader
	if in != nil {
		copied = in
	}

	applyDirectStdio(cmd, stdout, directIn, copied)

	setProcessGroup(cmd)

	if t.cfg.Prepare != nil {
		t.cfg.Prepare(cmd)
	}

	// WaitDelay bounds the wait for the pipes after that, so a child holding stderr
	// open cannot keep Wait from returning.
	cmd.WaitDelay = 5 * time.Second

	job, err := newRunJob(t.cfg.Limits)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrRun, err)
	}

	defer job.close()

	// Cancel kills the group, not just the parent: ffmpeg and yt-dlp
	// spawn children that keep the working directory open. On Windows the
	// group is the job.
	cmd.Cancel = func() error { return job.kill(cmd) }

	// After Prepare, so the suspended flag is merged with whatever it set.
	job.prepare(cmd)

	// os/exec closes the stdin pipe as soon as Read returns. Kill the child
	// before that close, or a fast tool reads it as EOF and reports the short
	// stream as a successful run.
	if in != nil {
		cause := in.fail

		in.fail = func(err error) {
			cause(err)
			_ = job.kill(cmd)
		}
	}

	start := time.Now()
	err = startAndWait(cmd, job)
	res := Result{
		Stderr:          stderr.String(),
		StderrTruncated: stderr.over,
		ExitCode:        cmd.ProcessState.ExitCode(),
		Duration:        time.Since(start),
	}

	if in != nil {
		if rerr := in.failure(); rerr != nil {
			return res, fmt.Errorf("%w: %s stdin reader failed after %s: %w",
				ErrRun, t.cfg.Name, res.Duration.Round(time.Millisecond), rerr)
		}
	}

	if job.hitMemoryLimit() {
		return res, fmt.Errorf("%w: %s exceeded AddressSpace after %s",
			ErrMemoryLimit, t.cfg.Name, res.Duration.Round(time.Millisecond))
	}

	if err == nil {
		return res, nil
	}

	// The tail of stderr is what explains the failure; the exit code
	// alone rarely does.
	return res, fmt.Errorf("%w: %s exited %d after %s: %w",
		ErrRun, t.cfg.Name, res.ExitCode, res.Duration.Round(time.Millisecond), err)
}

// startAndWait runs cmd like Run, with the process joining job before it
// runs its first instruction (it starts suspended on Windows). A process that
// cannot join a limited job is killed: it never ran any code.
func startAndWait(cmd *exec.Cmd, job *runJob) error {
	if err := cmd.Start(); err != nil {
		return err
	}

	if err := job.assign(cmd); err != nil {
		_ = job.kill(cmd)
		_ = cmd.Wait()

		return err
	}

	return cmd.Wait()
}

// limitsBackend checks that l can be applied here and returns the prlimit
// path Linux runs go through ("" elsewhere).
func limitsBackend(l Limits) (string, error) {
	switch runtime.GOOS {
	case "linux":
		path, err := exec.LookPath("prlimit")
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrLimitsUnsupported, err)
		}

		return path, nil
	case "windows":
		if l.FileSize > 0 {
			return "", fmt.Errorf("%w (a Job Object on %s has no file size limit)", ErrLimitsUnsupported, runtime.GOOS)
		}

		return "", nil
	default:
		return "", fmt.Errorf("%w (this is %s)", ErrLimitsUnsupported, runtime.GOOS)
	}
}

// checkDir refuses a working directory that is missing or is a file: the
// tool would start, fail obscurely, and write wherever it happened to be.
func checkDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("%w: a run needs its own directory", ErrDir)
	}

	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDir, err)
	}

	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrDir, dir)
	}

	return nil
}

// inherited are the only host variables a run sees. PATH lets the tool
// find its own helpers (yt-dlp calls ffmpeg); SystemRoot and windir exist
// only on Windows, where most binaries refuse to start without them; LANG
// and LC_ALL keep a tool's number formatting predictable. None of them
// carries an application secret.
var inherited = []string{"PATH", "SystemRoot", "windir", "LANG", "LC_ALL"} //nolint:gochecknoglobals // read-only

// environ builds the child's environment from nothing. See traps 1 and 2.
func (t *Tool) environ(dir string) []string {
	env := make([]string, 0, len(inherited)+4+len(t.cfg.Env))

	for _, k := range inherited {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}

	// HOME and the temp triple all point at the run's own directory: a
	// tool that scratches, caches or writes a config lands inside the
	// directory the caller is about to delete, and -dSAFER's permitted
	// temp writes go there instead of /tmp.
	env = append(env,
		"HOME="+dir,
		"TMPDIR="+dir,
		"TEMP="+dir,
		"TMP="+dir,
	)

	for k, v := range t.cfg.Env {
		env = append(env, k+"="+v)
	}

	return env
}

// probeVersion runs the version arguments and returns the first non-blank
// line of either stream. A probe that fails is not fatal: the tool may
// not answer the flag, and the version is for the log.
func (t *Tool) probeVersion(ctx context.Context) string {
	if len(t.cfg.VersionArgs) == 0 {
		return "unknown"
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var out, errOut strings.Builder

	// G204 is reported here and not on the identical launch in run(),
	// where the same t.path and a caller's args reach exec through two
	// locals: the rule is matching the spelling, not a flow. Both
	// launches take the binary this package resolved and arguments the
	// application wrote in its own source, which is this package's
	// entire contract; no request data reaches either, and a
	// client-supplied file name becomes a bounded path through
	// Sanitized rather than an argument.
	// The probe gets its own directory, like a run, so even a tool that
	// scratches on start-up stays out of the shared system temp directory.
	dir, err := os.MkdirTemp(t.cfg.ProbeDir, "engine-probe-*")
	if err != nil {
		return "unknown"
	}

	defer func() { _ = os.RemoveAll(dir) }()

	cmd := exec.CommandContext(ctx, t.path, t.cfg.VersionArgs...) //nolint:gosec // G204: see above
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.Dir = dir
	cmd.Env = t.environ(dir)
	setProcessGroup(cmd)

	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = time.Second

	_ = cmd.Run() // a tool that refuses the flag still has a version

	// Both streams, stdout first: poppler answers -v on stderr with exit
	// 0, so a stdout-only probe records "unknown" for a working tool.
	if v := firstLine(out.String()); v != "" {
		return v
	}

	if v := firstLine(errOut.String()); v != "" {
		return v
	}

	return "unknown"
}

// firstLine is the first line with anything on it, trimmed.
func firstLine(s string) string {
	for line := range strings.Lines(s) {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}

	return ""
}

// tailWriter keeps the last max bytes written to it. A tool that prints a
// progress line every 200 ms for forty minutes would otherwise hold
// megabytes per run in the worker (trap 6).
type tailWriter struct {
	max  int
	buf  []byte
	over bool
}

func (w *tailWriter) Write(p []byte) (int, error) {
	n := len(p)

	if len(p) >= w.max {
		w.buf = append(w.buf[:0], p[len(p)-w.max:]...)
		w.over = true

		return n, nil
	}

	if len(w.buf)+len(p) > w.max {
		drop := len(w.buf) + len(p) - w.max
		w.buf = w.buf[drop:]
		w.over = true
	}

	w.buf = append(w.buf, p...)

	return n, nil
}

// String is the tail, with a marker when anything was dropped so a reader
// is never shown a truncated log as if it were whole.
func (w *tailWriter) String() string {
	if !w.over {
		return string(w.buf)
	}

	return "[earlier output dropped]\n" + string(w.buf)
}

// Sanitized is dir joined with name, refusing anything that leaves dir.
// A tool is told the names of its own input and output files, and those
// names often come from a client: this keeps one from naming a path
// outside the run.
func Sanitized(dir, name string) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", fmt.Errorf("%w: %q is not a plain file name", ErrDir, name)
	}

	return filepath.Join(dir, name), nil
}
