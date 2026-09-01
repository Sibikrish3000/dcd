package invoke

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Build runs `docker buildx build` for real. dcd's whole value proposition
// depends on being a transparent wrapper: a CI step that silently changes the
// build's exit code, or that buffers output until the build is finished, is
// the kind of thing that gets a tool removed within a week of adoption.

// Process is the seam for launching the build itself. Unlike Runner (used for
// the one-shot `buildx version` / `buildx inspect` calls in engine.go), it has
// to support live, unbuffered streaming to the caller's own stdout/stderr
// while the process runs, and it has to preserve the real exit code — a
// captured-output Runner cannot give either.
type Process interface {
	// Start launches name with args, writing its stdout and stderr to the
	// given writers as the process produces them — not buffered until it
	// exits — and returns a handle to wait on.
	Start(name string, args []string, stdout, stderr io.Writer) (ProcessHandle, error)
}

// ProcessHandle waits for a launched process to finish.
type ProcessHandle interface {
	// Wait blocks until the process exits. err is non-nil only when the
	// process could not be waited on at all (e.g. killed by a signal with no
	// recoverable status) — a plain nonzero exit is reported through
	// exitCode, not err, because that is expected, common, and not a failure
	// of invocation.
	Wait() (exitCode int, err error)
}

// NewProcess returns the real implementation, via os/exec.
func NewProcess() Process { return execProcess{} }

type execProcess struct{}

func (execProcess) Start(name string, args []string, stdout, stderr io.Writer) (ProcessHandle, error) {
	cmd := exec.Command(name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return execHandle{cmd}, nil
}

type execHandle struct{ cmd *exec.Cmd }

func (h execHandle) Wait() (int, error) {
	err := h.cmd.Wait()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	// The process never produced an exit code at all — could not start
	// running, killed by a signal dcd cannot recover a status from. There is
	// no code to propagate and no evidence to record.
	return -1, err
}

// BuildOptions describes one buildx invocation.
//
// ProgressMode and MetadataFile are empty by default, meaning dcd chooses
// rawjson and owns a temp metadata file. A caller sets either one only when
// the user explicitly asked for that flag on the dcd command line — silently
// rewriting a flag someone typed is a support burden, not a convenience.
type BuildOptions struct {
	Context    string
	Dockerfile string
	Target     string
	Platform   string
	BuildArgs  map[string]string
	CacheFrom  []string
	CacheTo    []string
	Pull       bool
	NoCache    bool

	// ProgressMode, when set, is passed through verbatim as --progress and
	// changes how the build is observed: anything other than "rawjson" means
	// dcd cannot read per-step cached/duration data from this stream, and the
	// resulting Result is marked Degraded rather than silently short.
	ProgressMode string

	// MetadataFile, when set, is a path the user already asked buildx to
	// write to. dcd reads that exact file rather than creating a second one,
	// and never deletes it — it belongs to the user's invocation, not dcd's.
	MetadataFile string

	// ExtraArgs is forwarded to buildx verbatim, after every typed field
	// above and before the context path. It must not contain --progress or
	// --metadata-file: those are owned by the typed fields so Build never
	// emits either flag twice. ExtractFlag pulls them out of a raw argument
	// list for exactly this reason.
	ExtraArgs []string

	// Stdout and Stderr receive the build's output live, as it is produced.
	// Both default to io.Discard when nil, which is only useful in tests —
	// a real invocation must supply the user's actual terminal streams, since
	// swallowing build output is the specific failure that gets a wrapper
	// uninstalled.
	Stdout io.Writer
	Stderr io.Writer
}

// Result is what a build invocation observed, regardless of whether the build
// itself succeeded.
type Result struct {
	ExitCode int
	// Vertices is nil unless ProgressMode resolved to "rawjson".
	Vertices []Vertex
	// Metadata is nil when the metadata file could not be read — an
	// unavailable driver, provenance turned off, or (for a user-supplied
	// path) simply not written by whatever the user's other flags asked for.
	// A nil Metadata is not an error: Tier 1 just has nothing to compare.
	Metadata *Metadata
	// ProgressMode is what was actually used, after defaulting.
	ProgressMode string
	// Degraded is true when this Result cannot support full observation —
	// wrong progress mode, or a rawjson stream that did not parse or did not
	// look like BuildKit. DegradedReason explains why, worded to surface
	// directly rather than have a caller re-derive it.
	Degraded       bool
	DegradedReason string
}

// BuildError reports that the build ran to completion and exited nonzero.
//
// It is deliberately not a reason to discard the Result: the common failure
// is "step 9 failed after steps 1-8 rebuilt unnecessarily", and that is
// exactly the situation where the wasted rebuild is the thing worth
// explaining. A caller receiving *BuildError still has a Result to record; a
// caller receiving any other error does not, because nothing ran far enough
// to observe.
type BuildError struct{ ExitCode int }

func (e *BuildError) Error() string {
	return fmt.Sprintf("invoke: build exited with status %d", e.ExitCode)
}

// Build runs the invocation and returns what it observed.
//
// Exit code and output are propagated exactly: stdout and stderr are forwarded
// to the caller's writers as the process runs, not buffered until it exits,
// and the returned ExitCode is buildx's own. Progress (which arrives on
// stderr) is teed rather than consumed — the same bytes reach the caller's
// writer and dcd's parser, so passing --progress=rawjson through a wrapper
// does not cost the user the ability to see their own build.
func Build(p Process, opts BuildOptions) (*Result, error) {
	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	userStderr := opts.Stderr
	if userStderr == nil {
		userStderr = io.Discard
	}

	progressMode := opts.ProgressMode
	if progressMode == "" {
		progressMode = "rawjson"
	}

	metadataPath := opts.MetadataFile
	ownsMetadata := metadataPath == ""
	if ownsMetadata {
		f, err := os.CreateTemp("", "dcd-metadata-*.json")
		if err != nil {
			return nil, fmt.Errorf("invoke: create metadata file: %w", err)
		}
		metadataPath = f.Name()
		f.Close()
		defer os.Remove(metadataPath)
	}

	args := buildArgs(opts, progressMode, metadataPath)

	var vertices []Vertex
	var parseErr error
	pr, pw := io.Pipe()
	teeStderr := io.MultiWriter(userStderr, pw)

	parseDone := make(chan struct{})
	go func() {
		defer close(parseDone)
		if progressMode == "rawjson" {
			vertices, parseErr = ParseProgress(pr)
		}
		// Drain whatever ParseProgress left unread, unconditionally. A
		// scanner error (an oversized single line, say) can return before the
		// stream reaches EOF; without this, the write side of the pipe — the
		// live process, mid-build — blocks forever on a reader nobody is
		// servicing anymore, and the "wrapper" never returns control at all.
		// That is a strictly worse failure than a wrong diagnosis: the build
		// silently never finishes. On the already-drained path (the common
		// case, and the plain-progress path, which never reads at all) this
		// is a no-op that returns as soon as the writer closes.
		io.Copy(io.Discard, pr)
	}()

	handle, err := p.Start("docker", args, stdout, teeStderr)
	if err != nil {
		pw.Close()
		<-parseDone
		return nil, fmt.Errorf("invoke: start build: %w", err)
	}
	exitCode, waitErr := handle.Wait()
	pw.Close()
	<-parseDone

	if waitErr != nil {
		return nil, fmt.Errorf("invoke: run build: %w", waitErr)
	}

	result := &Result{ExitCode: exitCode, ProgressMode: progressMode}
	switch {
	case progressMode != "rawjson":
		result.Degraded = true
		result.DegradedReason = fmt.Sprintf(
			"--progress=%s does not carry reliable per-step cache status or timing; observation and wasted-time reporting are unavailable for this run",
			progressMode)
	case parseErr != nil:
		result.Degraded = true
		result.DegradedReason = "rawjson progress could not be parsed: " + parseErr.Error()
	default:
		result.Vertices = vertices
		if !ProgressLooksLikeBuildKit(vertices) {
			result.Degraded = true
			result.DegradedReason = "no BuildKit solver activity observed in the progress stream"
		}
	}

	if meta, err := ReadMetadata(metadataPath); err == nil {
		result.Metadata = meta
	}

	if exitCode != 0 {
		return result, &BuildError{ExitCode: exitCode}
	}
	return result, nil
}

// dockerfileArg resolves the Dockerfile path the way dcd's own snapshot does:
// relative to the build context, not to the process's working directory.
//
// The docker CLI resolves -f against the working directory. dcd's record and
// buildctx both join the Dockerfile onto the context root. Forwarding the
// relative path untouched makes the two disagree for every invocation whose cwd
// is not the context — and the dangerous outcome is not the "no such file"
// error. If an unrelated Dockerfile happens to exist in the working directory,
// buildx builds that one while dcd snapshots and diagnoses the other, producing
// a confident report about a file the build never read.
//
// Only a local directory context can be joined onto: "-" is stdin and anything
// with a scheme is a remote context, so both are left for buildx to interpret.
func dockerfileArg(opts BuildOptions) string {
	if opts.Dockerfile == "" || filepath.IsAbs(opts.Dockerfile) {
		return opts.Dockerfile
	}
	if opts.Context == "" || opts.Context == "-" || strings.Contains(opts.Context, "://") {
		return opts.Dockerfile
	}
	return filepath.Join(opts.Context, filepath.FromSlash(opts.Dockerfile))
}

func buildArgs(opts BuildOptions, progressMode, metadataPath string) []string {
	args := []string{"buildx", "build", "--progress=" + progressMode, "--metadata-file", metadataPath}

	if df := dockerfileArg(opts); df != "" {
		args = append(args, "-f", df)
	}
	if opts.Target != "" {
		args = append(args, "--target", opts.Target)
	}
	if opts.Platform != "" {
		args = append(args, "--platform", opts.Platform)
	}
	if opts.Pull {
		args = append(args, "--pull")
	}
	if opts.NoCache {
		args = append(args, "--no-cache")
	}

	// Sorted so the argv is reproducible run to run: dcd computes no hash
	// from this, but a nondeterministic command line is still worth avoiding
	// on general principle, and it is what makes a test assertion possible.
	for _, k := range sortedKeys(opts.BuildArgs) {
		args = append(args, "--build-arg", k+"="+opts.BuildArgs[k])
	}
	for _, ref := range opts.CacheFrom {
		args = append(args, "--cache-from", ref)
	}
	for _, ref := range opts.CacheTo {
		args = append(args, "--cache-to", ref)
	}

	args = append(args, opts.ExtraArgs...)
	args = append(args, opts.Context)
	return args
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ExtractFlag pulls a long flag out of a raw argument list, in either
// "--flag value" or "--flag=value" form, and returns the arguments with it
// removed.
//
// This is how a caller honors a user-typed --progress or --metadata-file
// instead of letting BuildOptions add a second, conflicting one: scan the
// passthrough args the user gave dcd, pull the flag's value into the typed
// field, and forward what remains. A flag dcd does not recognize is left
// exactly where it was.
func ExtractFlag(args []string, flag string) (value string, remaining []string, found bool) {
	prefix := "--" + flag
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == prefix && i+1 < len(args) && !found:
			value = args[i+1]
			found = true
			i++ // consume the value too
		case len(a) > len(prefix)+1 && a[:len(prefix)+1] == prefix+"=" && !found:
			value = a[len(prefix)+1:]
			found = true
		default:
			out = append(out, a)
		}
	}
	return value, out, found
}

// PeekFlagValues collects every value of a repeatable long flag without
// removing it from the argument list.
//
// It exists for the flags dcd must *know about* but must not take over.
// --cache-from and --cache-to are repeatable, so pulling them out with
// ExtractFlag would silently drop all but the first, and forwarding them
// untouched is the whole point of the `--` passthrough. But Tier 0's diagnosis
// reads nothing except the recorded cache configuration: a user who passes
// `-- --cache-from type=gha` and nothing to dcd's own flag would otherwise get
// "no --cache-from in CI" reported against a build that had one. Recording what
// was actually passed, wherever it was typed, is what keeps that from being a
// confident false accusation.
func PeekFlagValues(args []string, flag string) []string {
	prefix := "--" + flag
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == prefix && i+1 < len(args):
			out = append(out, args[i+1])
			i++
		case strings.HasPrefix(a, prefix+"="):
			out = append(out, a[len(prefix)+1:])
		}
	}
	return out
}
