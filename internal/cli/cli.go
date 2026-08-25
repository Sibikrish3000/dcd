// Package cli wires the dcd commands. It lives here rather than in cmd/dcd so
// that the commands are testable: main() stays three lines, and each command's
// behavior is exercised directly.
package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/sibikrish3000/dcd/internal/buildctx"
	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/record"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Version is the tool version written into snapshots.
const Version = "0.2.0"

// Root builds the command tree.
func Root() *cobra.Command {
	root := &cobra.Command{
		Use:           "dcd",
		Short:         "Explain why a Docker build did not cache",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().String("store", "", "history store root (default ~/.local/state/dcd)")

	root.AddCommand(recordCmd(), exportCmd(), importCmd(), listCmd())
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
				Run:         runID(time.Now()),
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
				fmt.Fprintf(c.OutOrStdout(), "%s  %s  schema %d\n",
					m.TS.UTC().Format(time.RFC3339), m.Run, m.Schema)
			}
			return nil
		},
	}
	addCommonFlags(c, &f)
	return c
}

// --- helpers -------------------------------------------------------------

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

// runID is a sortable, collision-resistant identifier for one run. It is not a
// ULID yet — M3 brings one in with the invoker — but it is monotonic per
// nanosecond and unique enough for a local store.
func runID(now time.Time) string {
	return fmt.Sprintf("%d", now.UTC().UnixNano())
}
