// Package cli wires the dcd commands. It lives here rather than in cmd/dcd so
// that the commands are testable: main() stays three lines, and each command's
// behavior is exercised directly.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/sibikrish3000/dcd/internal/buildctx"
	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/invoke"
	"github.com/sibikrish3000/dcd/internal/record"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Version is the tool version written into snapshots.
const Version = "0.2.0"

// Root builds the command tree, wired to the real process launcher and the
// real `docker` on PATH.
func Root() *cobra.Command {
	return newRoot(invoke.NewProcess(), invoke.NewRunner())
}

// newRoot is the injectable constructor: tests pass a fake Process and Runner
// so `dcd build` is exercised end to end without a real docker/buildx binary.
func newRoot(proc invoke.Process, runner invoke.Runner) *cobra.Command {
	root := &cobra.Command{
		Use:           "dcd",
		Short:         "Explain why a Docker build did not cache",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().String("store", "", "history store root (default ~/.local/state/dcd)")

	root.AddCommand(recordCmd(), exportCmd(), importCmd(), listCmd(), buildCmd(proc, runner))
	return root
}

// commonFlags are the build-identity flags shared by any command that has to
// name a series. They mirror the buildx flags dcd will pass through in M3, and
// they are what BuildID is computed from.
type commonFlags struct {
	context    string
	dockerfile string
	target     string
	platform   string
}

func addCommonFlags(c *cobra.Command, f *commonFlags) {
	c.Flags().StringVarP(&f.dockerfile, "file", "f", "Dockerfile", "Dockerfile path, relative to the context")
	c.Flags().StringVar(&f.target, "target", "", "target stage")
	c.Flags().StringVar(&f.platform, "platform", "", "target platform, e.g. linux/arm64")
}

// series resolves the flags into an absolute context path and a build id.
func (f *commonFlags) series(args []string) (root, buildID string, err error) {
	ctxArg := "."
	if len(args) > 0 {
		ctxArg = args[0]
	}
	root, err = filepath.Abs(ctxArg)
	if err != nil {
		return "", "", fmt.Errorf("resolve context %q: %w", ctxArg, err)
	}
	return root, snapshot.BuildID(root, filepath.ToSlash(f.dockerfile), f.target, f.platform), nil
}

func openStore(c *cobra.Command) (*snapshot.Store, error) {
	root, _ := c.Flags().GetString("store")
	return snapshot.Open(root)
}

func buildCmd(proc invoke.Process, runner invoke.Runner) *cobra.Command {
	var f commonFlags
	var buildArgs, cacheFrom, cacheTo []string
	var pull, noCache bool

	c := &cobra.Command{
		Use:   "build [context] [-- extra buildx flags]",
		Short: "Run docker buildx build and record what it observed",
		Long: "Invokes docker buildx build with dcd's own --progress and --metadata-file\n" +
			"flags (or the ones you already gave it, honored exactly), streams its\n" +
			"output to your terminal live, and records a snapshot of what happened.\n\n" +
			"Anything after -- is forwarded to buildx verbatim. dcd's exit code is\n" +
			"buildx's own: a failed build still leaves a snapshot for the steps that\n" +
			"did run, but dcd exits nonzero exactly when the build did.",
		// A custom validator, not cobra.MaximumNArgs(1): with `--` passthrough
		// present, cobra hands RunE every token after the dash as part of
		// args too, and MaximumNArgs would count those against the limit.
		// Only what precedes the dash is the context positional.
		Args: func(c *cobra.Command, args []string) error {
			n := len(args)
			if at := c.ArgsLenAtDash(); at >= 0 {
				n = at
			}
			if n > 1 {
				return fmt.Errorf("accepts at most 1 context argument, received %d", n)
			}
			return nil
		},
		RunE: func(c *cobra.Command, args []string) error {
			var contextArgs, extra []string
			if at := c.ArgsLenAtDash(); at >= 0 {
				contextArgs, extra = args[:at], args[at:]
			} else {
				contextArgs = args
			}

			root, buildID, err := f.series(contextArgs)
			if err != nil {
				return err
			}
			store, err := openStore(c)
			if err != nil {
				return err
			}

			engine := invoke.CheckEngine(runner)
			if !engine.OK {
				hint := invoke.ContainerignoreHint(root)
				return fmt.Errorf("dcd requires BuildKit; wrapping podman build or another non-BuildKit builder is unsupported: %s%s",
					engine.Reason, hint)
			}

			parsedArgs, err := parseKeyValues(buildArgs)
			if err != nil {
				return err
			}

			// dcd owns --progress and --metadata-file, but never silently
			// overrides them: if the user already typed one after `--`, pull
			// its value out and forward the rest, rather than emitting a
			// second, conflicting flag.
			var progressMode, metadataFile string
			if v, rest, ok := invoke.ExtractFlag(extra, "progress"); ok {
				progressMode, extra = v, rest
			}
			if v, rest, ok := invoke.ExtractFlag(extra, "metadata-file"); ok {
				metadataFile, extra = v, rest
			}

			start := time.Now()
			result, buildErr := invoke.Build(proc, invoke.BuildOptions{
				Context:      root,
				Dockerfile:   f.dockerfile,
				Target:       f.target,
				Platform:     f.platform,
				BuildArgs:    parsedArgs,
				CacheFrom:    cacheFrom,
				CacheTo:      cacheTo,
				Pull:         pull,
				NoCache:      noCache,
				ProgressMode: progressMode,
				MetadataFile: metadataFile,
				ExtraArgs:    extra,
				Stdout:       c.OutOrStdout(),
				Stderr:       c.ErrOrStderr(),
			})
			var buildFailed *invoke.BuildError
			if buildErr != nil && !errors.As(buildErr, &buildFailed) {
				// Nothing ran far enough to observe: no snapshot to write.
				return buildErr
			}

			snap, err := recordFromResult(root, buildID, f, parsedArgs, result, start, recordEnv{
				engine: engine,
				// Cache flags are recorded from wherever they were typed. They
				// are repeatable, so unlike --progress they are peeked at rather
				// than extracted: buildx must still receive them verbatim.
				cacheFrom: append(cacheFrom, invoke.PeekFlagValues(extra, "cache-from")...),
				cacheTo:   append(cacheTo, invoke.PeekFlagValues(extra, "cache-to")...),
				pull:      pull || hasFlag(extra, "pull"),
				noCache:   noCache || hasFlag(extra, "no-cache"),
			})
			if err != nil {
				// The build produced evidence but dcd could not turn it into a
				// snapshot (e.g. the Dockerfile changed under it mid-build).
				// The build's own outcome still governs the exit code.
				fmt.Fprintln(c.ErrOrStderr(), "dcd: could not record a snapshot:", err)
			} else if err := store.Write(snap); err != nil {
				fmt.Fprintln(c.ErrOrStderr(), "dcd: could not write snapshot:", err)
			} else {
				fmt.Fprintf(c.OutOrStdout(), "dcd: recorded %s  series %s  %d stages",
					snap.Run, buildID[:12], len(snap.Stages))
				if result.Degraded {
					fmt.Fprintf(c.OutOrStdout(), "  (degraded observation: %s)", result.DegradedReason)
				}
				fmt.Fprintln(c.OutOrStdout())
			}

			if buildFailed != nil {
				return &exitCodeError{code: buildFailed.ExitCode}
			}
			return nil
		},
	}
	addCommonFlags(c, &f)
	c.Flags().StringArrayVar(&buildArgs, "build-arg", nil, "build arg, KEY=VALUE (repeatable)")
	c.Flags().StringArrayVar(&cacheFrom, "cache-from", nil, "cache source (repeatable)")
	c.Flags().StringArrayVar(&cacheTo, "cache-to", nil, "cache destination (repeatable)")
	c.Flags().BoolVar(&pull, "pull", false, "always attempt to pull a newer base image")
	c.Flags().BoolVar(&noCache, "no-cache", false, "disable the build cache entirely")
	// --progress and --metadata-file are deliberately not declared as typed
	// flags here: they arrive only through the `--` passthrough and are pulled
	// out of it in RunE with invoke.ExtractFlag, so a user's exact invocation
	// (or its absence) is preserved rather than reinterpreted.
	return c
}

// exitCodeError carries a specific process exit code through cobra's error
// return, without printing a message of its own — the build's own output
// already told the user what happened.
type exitCodeError struct{ code int }

func (e *exitCodeError) Error() string { return fmt.Sprintf("build exited with status %d", e.code) }

// ExitCode extracts the intended process exit code from an error returned by
// a command, defaulting to 1 for any other error.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var ec *exitCodeError
	if errors.As(err, &ec) {
		return ec.code
	}
	return 1
}

// IsBuildExit reports whether err is a propagated buildx exit code rather than
// a dcd-side failure. `dcd build` streamed the build's own output already, so
// a caller printing errors should not print a redundant message for this case
// — the build already explained itself.
func IsBuildExit(err error) bool {
	var ec *exitCodeError
	return errors.As(err, &ec)
}

// recordEnv is the invocation environment that only `dcd build` knows: what
// engine answered, what cache flags were passed, and whether this is CI.
//
// It exists because Tier 0 reads nothing but snapshot.Env. A snapshot missing
// these values does not fail — every field's zero value is the benign "unknown"
// case, which is also what a record written before they were populated decodes
// to — it simply cannot be diagnosed for the most common CI cause there is.
type recordEnv struct {
	engine             invoke.EngineStatus
	cacheFrom, cacheTo []string
	pull, noCache      bool
}

// hasFlag reports a boolean long flag anywhere in a passthrough list. Only
// bare and =true forms count: `--no-cache=false` is the user turning it off.
func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "--"+name || a == "--"+name+"=true" {
			return true
		}
	}
	return false
}

// detectCI names the CI system, which gates Tier 0's "nothing could have been
// restored" reasoning: a developer's machine has a warm local BuildKit cache
// with no --cache-from at all, and telling them they are missing one would be
// wrong. A fresh runner has nothing.
func detectCI() string {
	switch {
	case os.Getenv("GITHUB_ACTIONS") != "":
		return "github_actions"
	case os.Getenv("GITLAB_CI") != "":
		return "gitlab"
	case os.Getenv("CI") != "":
		return "other"
	}
	return ""
}

// recordFromResult builds a snapshot from a completed (possibly failed) build,
// folding in resolved base digests and per-step observations when available.
func recordFromResult(root, buildID string, f commonFlags, buildArgsMap map[string]string, result *invoke.Result, start time.Time, env recordEnv) (*snapshot.Snapshot, error) {
	src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.dockerfile)))
	if err != nil {
		return nil, fmt.Errorf("read Dockerfile: %w", err)
	}
	parsed, err := dockerfile.Parse(src, dockerfile.ParseOptions{Path: f.dockerfile, BuildArgs: buildArgsMap})
	if err != nil {
		return nil, err
	}
	walked, err := buildctx.Walk(buildctx.Options{Root: root, Dockerfile: f.dockerfile})
	if err != nil {
		return nil, err
	}

	bases := map[string]snapshot.Base{}
	if result.Metadata != nil {
		images := result.Metadata.Images()
		for _, st := range parsed.Stages {
			id := st.Name
			if id == "" {
				id = fmt.Sprint(st.Index)
			}
			if img, ok := invoke.MatchImage(images, st.BaseExpr); ok {
				bases[id] = snapshot.Base{Digest: img.Digest}
			}
		}
	}

	snap, err := record.New(record.Options{
		File:        parsed,
		Context:     walked,
		Bases:       bases,
		BuildID:     buildID,
		Run:         record.NewRun(start),
		ToolVersion: Version,
		Now:         start,
		DurationMS:  time.Since(start).Milliseconds(),
		// result.ExitCode is authoritative here: invoke.Build sets it
		// unconditionally from the same variable its *BuildError carries, and
		// RunE has already returned for every error that means "nothing ran".
		ExitCode:       result.ExitCode,
		Degraded:       result.Degraded,
		DegradedReason: result.DegradedReason,
		Env: snapshot.Env{
			BuildxVersion: env.engine.BuildxVersion,
			Driver:        env.engine.Driver,
			CacheFrom:     invoke.ParseCacheRefs(env.cacheFrom),
			CacheTo:       invoke.ParseCacheRefs(env.cacheTo),
			Platform:      f.platform,
			Target:        f.target,
			BuildArgs:     buildArgsMap,
			Pull:          env.pull,
			NoCache:       env.noCache,
			CI:            detectCI(),
		},
	})
	if err != nil {
		return nil, err
	}

	if result.Vertices != nil {
		snap.Stages = invoke.Match(snap.Stages, result.Vertices)
	}
	return snap, nil
}

func recordCmd() *cobra.Command {
	var f commonFlags
	var buildArgs []string

	c := &cobra.Command{
		Use:   "record [context]",
		Short: "Walk a context and record a snapshot, without invoking Docker",
		Long: "Parses the Dockerfile, walks the build context with .dockerignore applied,\n" +
			"computes the chain hashes and writes a snapshot to the history store.\n\n" +
			"No daemon is contacted, so base image digests are unresolved and an\n" +
			"upstream tag move cannot be detected from a snapshot recorded this way.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			root, buildID, err := f.series(args)
			if err != nil {
				return err
			}
			store, err := openStore(c)
			if err != nil {
				return err
			}

			src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.dockerfile)))
			if err != nil {
				return fmt.Errorf("read Dockerfile: %w", err)
			}
			parsedArgs, err := parseKeyValues(buildArgs)
			if err != nil {
				return err
			}
			parsed, err := dockerfile.Parse(src, dockerfile.ParseOptions{Path: f.dockerfile, BuildArgs: parsedArgs})
			if err != nil {
				return err
			}
			walked, err := buildctx.Walk(buildctx.Options{Root: root, Dockerfile: f.dockerfile})
			if err != nil {
				return err
			}

			snap, err := record.New(record.Options{
				File:        parsed,
				Context:     walked,
				BuildID:     buildID,
				Run:         record.NewRun(time.Now()),
				ToolVersion: Version,
				Now:         time.Now(),
				Env: snapshot.Env{
					Platform:  f.platform,
					Target:    f.target,
					BuildArgs: parsedArgs,
				},
			})
			if err != nil {
				return err
			}
			if err := store.Write(snap); err != nil {
				return err
			}

			fmt.Fprintf(c.OutOrStdout(), "recorded %s  series %s  %d stages\n", snap.Run, buildID[:12], len(snap.Stages))
			return nil
		},
	}
	addCommonFlags(c, &f)
	c.Flags().StringArrayVar(&buildArgs, "build-arg", nil, "build arg, KEY=VALUE (repeatable)")
	return c
}

func exportCmd() *cobra.Command {
	var f commonFlags
	var out string

	c := &cobra.Command{
		Use:   "export [context]",
		Short: "Write a series' snapshots to a bundle for CI transport",
		Long: "Emits one JSON bundle for the series identified by the context, Dockerfile,\n" +
			"target and platform. Pair with actions/cache keyed on the same series so a\n" +
			"fresh runner has a baseline to diff against.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			_, buildID, err := f.series(args)
			if err != nil {
				return err
			}
			store, err := openStore(c)
			if err != nil {
				return err
			}

			w, closeOut, err := writer(c, out)
			if err != nil {
				return err
			}
			defer closeOut()
			return store.Export(buildID, w)
		},
	}
	addCommonFlags(c, &f)
	c.Flags().StringVarP(&out, "output", "o", "-", "bundle path, or - for stdout")
	return c
}

func importCmd() *cobra.Command {
	var in string

	c := &cobra.Command{
		Use:   "import",
		Short: "Read a bundle into the history store",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			store, err := openStore(c)
			if err != nil {
				return err
			}
			r, closeIn, err := reader(c, in)
			if err != nil {
				return err
			}
			defer closeIn()

			n, err := store.Import(r)
			if err != nil {
				return err
			}
			fmt.Fprintf(c.OutOrStdout(), "imported %d snapshots\n", n)
			return nil
		},
	}
	c.Flags().StringVarP(&in, "input", "i", "-", "bundle path, or - for stdin")
	return c
}

func listCmd() *cobra.Command {
	var f commonFlags

	c := &cobra.Command{
		Use:   "list [context]",
		Short: "Show the snapshots recorded for a series, newest first",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			_, buildID, err := f.series(args)
			if err != nil {
				return err
			}
			store, err := openStore(c)
			if err != nil {
				return err
			}
			metas, err := store.List(buildID)
			if err != nil {
				return err
			}
			if len(metas) == 0 {
				// Not an error: this is the no_baseline case, and it is the
				// normal state of a first build.
				fmt.Fprintf(c.OutOrStdout(), "no snapshots for series %s\n", buildID[:12])
				return nil
			}
			for _, m := range metas {
				fmt.Fprintf(c.OutOrStdout(), "%s  %s  schema %d  %s\n",
					m.TS.UTC().Format(time.RFC3339), m.Run, m.Schema, baselineNote(m))
			}
			return nil
		},
	}
	addCommonFlags(c, &f)
	return c
}

// --- helpers -------------------------------------------------------------

// baselineNote explains, per listed record, whether it can serve as a
// baseline. Without this the store's selection is invisible: "dcd list shows
// five runs but dcd says no baseline" is otherwise unanswerable.
func baselineNote(m snapshot.Meta) string {
	switch {
	case m.Schema != snapshot.SchemaVersion:
		return "not a baseline (schema " + fmt.Sprint(m.Schema) + ")"
	case m.ExitCode != 0:
		return fmt.Sprintf("not a baseline (build exited %d)", m.ExitCode)
	case m.Degraded:
		return "baseline (degraded observation)"
	default:
		return "baseline"
	}
}

func writer(c *cobra.Command, path string) (io.Writer, func(), error) {
	if path == "" || path == "-" {
		return c.OutOrStdout(), func() {}, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, fmt.Errorf("create %s: %w", path, err)
	}
	return f, func() { f.Close() }, nil
}

func reader(c *cobra.Command, path string) (io.Reader, func(), error) {
	if path == "" || path == "-" {
		return c.InOrStdin(), func() {}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	return f, func() { f.Close() }, nil
}

func parseKeyValues(in []string) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(in))
	for _, kv := range in {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				out[kv[:i]] = kv[i+1:]
				goto next
			}
		}
		// A bare --build-arg KEY inherits from the environment, which is what
		// docker build does; refusing would break a real invocation.
		out[kv] = os.Getenv(kv)
	next:
	}
	return out, nil
}
