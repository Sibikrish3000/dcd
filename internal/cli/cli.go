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
	"github.com/sibikrish3000/dcd/internal/diff"
	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/invoke"
	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/record"
	"github.com/sibikrish3000/dcd/internal/report"
	"github.com/sibikrish3000/dcd/internal/rules"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Version is the tool version, set via ldflags during release builds.
// Default is "dev" for development builds; release builds set it to the tag.
var Version = "dev"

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

	root.AddCommand(recordCmd(), exportCmd(), importCmd(), listCmd(), buildCmd(proc, runner), versionCmd())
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
	var pull, noCache, jsonOut, verbose, showAdvice bool
	var failOnWaste string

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

			// A malformed --fail-on-waste is a usage error, caught before a
			// real build runs — not a silent no-op discovered only after
			// paying for the build it was meant to gate.
			var wasteThreshold time.Duration
			if failOnWaste != "" {
				var perr error
				wasteThreshold, perr = time.ParseDuration(failOnWaste)
				if perr != nil {
					return fmt.Errorf("--fail-on-waste: %w", perr)
				}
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

			snap, parsedFile, walked, err := recordFromResult(root, buildID, f, parsedArgs, result, start, recordEnv{
				engine: engine,
				// Cache flags are recorded from wherever they were typed. They
				// are repeatable, so unlike --progress they are peeked at rather
				// than extracted: buildx must still receive them verbatim.
				cacheFrom: append(cacheFrom, invoke.PeekFlagValues(extra, "cache-from")...),
				cacheTo:   append(cacheTo, invoke.PeekFlagValues(extra, "cache-to")...),
				pull:      pull || hasFlag(extra, "pull"),
				noCache:   noCache || hasFlag(extra, "no-cache"),
			})
			var wasteExceeded bool
			if err != nil {
				// The build produced evidence but dcd could not turn it into a
				// snapshot (e.g. the Dockerfile changed under it mid-build).
				// The build's own outcome still governs the exit code.
				fmt.Fprintln(c.ErrOrStderr(), "dcd: could not record a snapshot:", err)
			} else {
				// The baseline has to be read before this build's own snapshot
				// is written, or Latest would hand back the record we are
				// about to diagnose against itself.
				base, latestErr := store.Latest(buildID)
				if latestErr != nil {
					fmt.Fprintln(c.ErrOrStderr(), "dcd: could not read baseline:", latestErr)
					base = nil
				}

				if err := store.Write(snap); err != nil {
					fmt.Fprintln(c.ErrOrStderr(), "dcd: could not write snapshot:", err)
				} else {
					fmt.Fprintf(c.OutOrStdout(), "dcd: recorded %s  series %s  %d stages",
						snap.Run, buildID[:12], len(snap.Stages))
					if result.Degraded {
						fmt.Fprintf(c.OutOrStdout(), "  (degraded observation: %s)", result.DegradedReason)
					}
					fmt.Fprintln(c.OutOrStdout())

					rep := diff.Diagnose(diff.Input{
						Base:           base,
						Current:        snap,
						DockerfilePath: f.dockerfile,
						ToolVersion:    Version,
						Advice: &rules.Input{
							Dockerfile: parsedFile,
							Ecosystems: rules.Detect(parsedFile),
							Context:    walked.Summary(rules.Detect(parsedFile)),
							Bases:      ruleBases(parsedFile, snap),
						},
						ForceAdvice: showAdvice,
					})
					if renderErr := renderReport(c, rep, jsonOut, verbose); renderErr != nil {
						fmt.Fprintln(c.ErrOrStderr(), "dcd: could not render report:", renderErr)
					}
					if detectCI() == "github_actions" {
						emitGitHubActionsOutput(c, rep, jsonOut)
					}
					if failOnWaste != "" {
						wasteExceeded = checkWasteGate(c.ErrOrStderr(), rep, wasteThreshold)
					}
				}
			}

			if buildFailed != nil {
				return &exitCodeError{code: buildFailed.ExitCode}
			}
			if wasteExceeded {
				return &wasteGateError{}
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
	c.Flags().BoolVar(&jsonOut, "json", false, "print the diagnosis as JSON instead of a terminal report")
	c.Flags().BoolVarP(&verbose, "verbose", "v", false, "always show the full per-step table")
	c.Flags().BoolVar(&showAdvice, "show-advice", false, "show Tier 4 static findings even when the cache fully hit")
	c.Flags().StringVar(&failOnWaste, "fail-on-waste", "", "exit nonzero when wasted time exceeds this duration, e.g. 30s")
	// --progress and --metadata-file are deliberately not declared as typed
	// flags here: they arrive only through the `--` passthrough and are pulled
	// out of it in RunE with invoke.ExtractFlag, so a user's exact invocation
	// (or its absence) is preserved rather than reinterpreted.
	return c
}

// checkWasteGate is M7's --fail-on-waste, with the safeguard the spec calls
// mandatory: a verdict of no_baseline or cache_unavailable downgrades to a
// warning and never fails the gate, regardless of the threshold. Without it,
// --fail-on-waste would fail every first push to a new branch (no_baseline is
// the ordinary state of a first build) and every run where caching was never
// possible for a reason the build itself controls (mode=min, no --cache-from
// in CI) — exactly the two verdicts a waste number cannot honestly be judged
// against, since neither one means "the cache broke", and failing on them is
// how a tool this new gets removed from CI within a week.
func checkWasteGate(stderr io.Writer, rep model.Report, threshold time.Duration) bool {
	switch rep.Verdict.Code {
	case model.VerdictNoBaseline, model.VerdictCacheUnavailable:
		fmt.Fprintf(stderr, "dcd: --fail-on-waste skipped (%s): nothing to hold a waste threshold to\n",
			rep.Verdict.Code)
		return false
	}
	wasted := time.Duration(rep.Build.WastedMS) * time.Millisecond
	if wasted <= threshold {
		return false
	}
	fmt.Fprintf(stderr, "dcd: --fail-on-waste: %s wasted, exceeds threshold %s\n", wasted, threshold)
	return true
}

// exitCodeError carries a specific process exit code through cobra's error
// return, without printing a message of its own — the build's own output
// already told the user what happened.
type exitCodeError struct{ code int }

func (e *exitCodeError) Error() string { return fmt.Sprintf("build exited with status %d", e.code) }

// wasteGateError is --fail-on-waste firing: the build itself succeeded, but
// wasted more than the configured threshold. It is deliberately a distinct
// type from exitCodeError, not the same type with a different code — a CI
// script (or IsBuildExit) needs to tell "the build broke" apart from "the
// build succeeded and the gate caught excess waste", and one error type
// standing for both facts is exactly the kind of two-sources-for-one-fact
// drift this project does not allow itself elsewhere.
type wasteGateError struct{}

func (*wasteGateError) Error() string { return "wasted time exceeded --fail-on-waste threshold" }

// ExitCode extracts the intended process exit code from an error returned by
// a command, defaulting to 1 for any other error — which also covers
// wasteGateError, a plain CI-gate failure with no propagated process code of
// its own to carry.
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
// a dcd-side failure — which a --fail-on-waste gate failure is, even though
// the build itself succeeded. `dcd build` streamed the build's own output
// already, so a caller printing errors should not print a redundant message
// for this case — the build already explained itself.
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
//
// It also returns the parsed Dockerfile and the walked context, both of which
// the caller needs again to build Tier 4's rules.Input — returning them here
// is what keeps the build to a single parse and a single walk rather than
// doing either twice.
func recordFromResult(root, buildID string, f commonFlags, buildArgsMap map[string]string, result *invoke.Result, start time.Time, env recordEnv) (*snapshot.Snapshot, *dockerfile.File, *buildctx.Context, error) {
	src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.dockerfile)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read Dockerfile: %w", err)
	}
	parsed, err := dockerfile.Parse(src, dockerfile.ParseOptions{Path: f.dockerfile, BuildArgs: buildArgsMap})
	if err != nil {
		return nil, nil, nil, err
	}
	walked, err := buildctx.Walk(buildctx.Options{Root: root, Dockerfile: f.dockerfile})
	if err != nil {
		return nil, nil, nil, err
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
		return nil, nil, nil, err
	}

	if result.Vertices != nil {
		snap.Stages = invoke.Match(snap.Stages, snap.Edges, result.Vertices)
	}
	return snap, parsed, walked, nil
}

// ruleBases projects the snapshot's resolved bases into the keying rules.Input
// expects: stage name, or the stage's index as a string when unnamed.
//
// snap.Bases is written by record.New's basesOf in the same order it walks
// f.Stages, so pairing by position — rather than trying to recover identity
// from snapshot.Base alone — is the same convention diff/tier1.go's
// basesByStage documents and relies on.
func ruleBases(parsed *dockerfile.File, snap *snapshot.Snapshot) map[string]rules.BaseInfo {
	out := make(map[string]rules.BaseInfo, len(snap.Bases))
	n := len(snap.Bases)
	if len(parsed.Stages) < n {
		n = len(parsed.Stages)
	}
	for i := 0; i < n; i++ {
		id := parsed.Stages[i].Name
		if id == "" {
			id = fmt.Sprint(parsed.Stages[i].Index)
		}
		b := snap.Bases[i]
		out[id] = rules.BaseInfo{Ref: b.Ref, Digest: b.Digest, Pinned: b.Pinned}
	}
	return out
}

// renderReport writes the diagnosis to the command's stdout, as JSON or as the
// terminal report depending on what the user asked for. A render error is the
// caller's to report; it must never override the build's own exit code, which
// is why this returns an error rather than exiting the process itself.
func renderReport(c *cobra.Command, rep model.Report, asJSON, verbose bool) error {
	if asJSON {
		return report.JSON(c.OutOrStdout(), rep)
	}
	return report.Terminal(c.OutOrStdout(), rep, report.Options{
		Color:   wantColor(c),
		Verbose: verbose,
	})
}

// emitGitHubActionsOutput writes dcd's two GitHub-specific channels, on top of
// whatever renderReport already printed. They have very different budgets
// (see internal/report/actions.go) and different destinations, so neither
// piggybacks on the other: annotations are workflow commands interleaved into
// stdout, so they are skipped under --json — mixing `::error::` lines into a
// machine-parsed JSON stream would make the output invalid for its one
// consumer. The job summary is a separate file GitHub provides via
// GITHUB_STEP_SUMMARY, so it is written whenever that variable is set,
// --json or not; a missing variable (e.g. a unit test setting GITHUB_ACTIONS
// without the full runner environment) is silently skipped rather than
// treated as an error, since there is nothing dcd's own instructions promise
// on that path.
func emitGitHubActionsOutput(c *cobra.Command, rep model.Report, jsonOut bool) {
	if !jsonOut {
		if err := report.Annotations(c.OutOrStdout(), rep); err != nil {
			fmt.Fprintln(c.ErrOrStderr(), "dcd: could not write annotations:", err)
		}
	}
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(c.ErrOrStderr(), "dcd: could not open GITHUB_STEP_SUMMARY:", err)
		return
	}
	defer f.Close()
	if err := report.Summary(f, rep); err != nil {
		fmt.Fprintln(c.ErrOrStderr(), "dcd: could not write job summary:", err)
	}
}

// wantColor decides whether the terminal report gets ANSI styling.
//
// Only true when stdout is genuinely a terminal and hasn't been redirected —
// NO_COLOR is honored per convention, and a cobra command whose output has
// been swapped out (every test in this package, and any real invocation whose
// stdout is a pipe or a file) must never emit escape codes into what it wrote.
func wantColor(c *cobra.Command) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if c.OutOrStdout() != os.Stdout {
		return false
	}
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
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

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("dcd %s\n", Version)
		},
	}
}
