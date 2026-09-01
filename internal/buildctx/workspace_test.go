package buildctx

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// TestTheWalkReadsOnlyTheContextRootNotTheWorkingDirectory.
//
// Every other test here creates the context and runs from the same place, which
// is the gap that hid the -f bug: an entire dimension — what a path is resolved
// against — went untested rather than under-tested. Walk joins everything onto
// opts.Root, so this runs from a decoy directory containing every root-level
// file the walk inspects, and asserts none of them leak in.
//
// The consequence if one did: workspace detection reads file *content* to
// decide whether COPY . . before an install is the pragmatic right answer, so a
// stray package.json in whatever directory someone ran dcd from would suppress
// or invent a Tier 4 finding about a repository it is not looking at.
func TestTheWalkReadsOnlyTheContextRootNotTheWorkingDirectory(t *testing.T) {
	base := t.TempDir()
	ctxRoot := filepath.Join(base, "context")
	decoy := filepath.Join(base, "elsewhere")
	for _, d := range []string{ctxRoot, decoy} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	// The context is an ordinary single-package project.
	writeUnder(t, ctxRoot, "Dockerfile", "FROM node:20\nCOPY . .\n")
	writeUnder(t, ctxRoot, "package.json", `{"name":"app","version":"1.0.0"}`)
	writeUnder(t, ctxRoot, "src/index.ts", "export const x = 1")

	// The working directory looks like a monorepo, has an ignore file that
	// would exclude the context's source, and carries every other root marker
	// the walk knows how to read.
	writeUnder(t, decoy, "package.json", `{"name":"root","workspaces":["packages/*"]}`)
	writeUnder(t, decoy, "pnpm-workspace.yaml", "packages:\n  - 'packages/*'\n")
	writeUnder(t, decoy, "turbo.json", "{}")
	writeUnder(t, decoy, "Cargo.toml", "[workspace]\nmembers = []\n")
	writeUnder(t, decoy, ".dockerignore", "src\npackage.json\n")
	t.Chdir(decoy)

	c, err := Walk(Options{Root: ctxRoot, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}

	summary := c.Summary(nil)
	if summary.Workspace {
		t.Errorf("Workspace = true (hint %q): the monorepo markers are in the working "+
			"directory, not in the context", summary.WorkspaceHint)
	}
	if summary.HasDockerignore {
		t.Errorf("HasDockerignore = true: the only .dockerignore is the decoy in the " +
			"working directory")
	}
	fs, err := c.Fileset(CopySpec{Sources: []string{"."}})
	if err != nil {
		t.Fatalf("Fileset: %v", err)
	}
	var paths []string
	for _, e := range fs.Entries {
		paths = append(paths, e.Path)
	}
	for _, want := range []string{"package.json", "src/index.ts"} {
		if !hasPath(fs.Entries, want) {
			t.Errorf("%s missing from the fileset: the decoy .dockerignore excludes it, "+
				"so the wrong ignore file was applied. Entries: %v", want, paths)
		}
	}
	for _, unwanted := range []string{"pnpm-workspace.yaml", "turbo.json", "Cargo.toml"} {
		if hasPath(fs.Entries, unwanted) {
			t.Errorf("%s is in the fileset, but it only exists in the working directory", unwanted)
		}
	}
}

func hasPath(entries []snapshot.Entry, path string) bool {
	for _, e := range entries {
		if e.Path == path {
			return true
		}
	}
	return false
}

// writeUnder writes into a root, creating parents. fixture_test.go's writeFile
// takes a full path; this one takes (root, relative) so a test that deals in
// two roots cannot accidentally use one path against the other.
func writeUnder(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestWorkspaceDetection(t *testing.T) {
	cases := []struct {
		name     string
		files    map[string]string
		want     bool
		wantHint string
	}{
		{
			name:     "npm/yarn workspaces array",
			files:    map[string]string{"package.json": `{"name":"root","workspaces":["packages/*"]}`},
			want:     true,
			wantHint: "workspaces in package.json",
		},
		{
			name:     "yarn nohoist object form",
			files:    map[string]string{"package.json": `{"name":"root","workspaces":{"packages":["packages/*"],"nohoist":["**"]}}`},
			want:     true,
			wantHint: "workspaces in package.json",
		},
		{
			name:  "ordinary package.json, no workspaces key",
			files: map[string]string{"package.json": `{"name":"app","version":"1.0.0"}`},
			want:  false,
		},
		{
			name:  "empty workspaces array is not a real signal",
			files: map[string]string{"package.json": `{"name":"root","workspaces":[]}`},
			want:  false,
		},
		{
			name:     "pnpm-workspace.yaml present",
			files:    map[string]string{"pnpm-workspace.yaml": "packages:\n  - 'packages/*'\n", "package.json": `{"name":"root"}`},
			want:     true,
			wantHint: "pnpm-workspace.yaml",
		},
		{
			name:     "turbo.json present",
			files:    map[string]string{"turbo.json": `{"pipeline":{}}`, "package.json": `{"name":"root"}`},
			want:     true,
			wantHint: "turbo.json",
		},
		{
			name:     "Cargo.toml with a [workspace] table",
			files:    map[string]string{"Cargo.toml": "[workspace]\nmembers = [\"crates/*\"]\n"},
			want:     true,
			wantHint: "[workspace] in Cargo.toml",
		},
		{
			name:  "ordinary Cargo.toml, no workspace table",
			files: map[string]string{"Cargo.toml": "[package]\nname = \"app\"\nversion = \"0.1.0\"\n"},
			want:  false,
		},
		{
			name: "workspace key in a NESTED package.json must not count",
			files: map[string]string{
				"package.json":              `{"name":"root"}`,
				"packages/app/package.json": `{"name":"app","workspaces":["nested/*"]}`,
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, body := range tc.files {
				p := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
					t.Fatalf("write %s: %v", rel, err)
				}
			}
			ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
			if err != nil {
				t.Fatalf("Walk: %v", err)
			}
			s := ctx.Summary(nil)
			if s.Workspace != tc.want {
				t.Errorf("Workspace = %v, want %v (hint=%q)", s.Workspace, tc.want, s.WorkspaceHint)
			}
			if tc.want && tc.wantHint != "" && s.WorkspaceHint != tc.wantHint {
				t.Errorf("WorkspaceHint = %q, want %q", s.WorkspaceHint, tc.wantHint)
			}
		})
	}
}

// TestWorkspaceDetectionIgnoresAnIgnoredManifest: a package.json excluded by
// .dockerignore must not be read for a workspace signal — BuildKit never sees
// it either, so a signal from it would be a claim about a file that was never
// sent.
func TestWorkspaceDetectionIgnoresAnIgnoredManifest(t *testing.T) {
	root := t.TempDir()
	mkdirAll(t, root)
	writeFile(t, filepath.Join(root, "package.json"), `{"name":"root","workspaces":["packages/*"]}`)
	writeFile(t, filepath.Join(root, ".dockerignore"), "package.json\n")

	ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	s := ctx.Summary(nil)
	if s.Workspace {
		t.Error("Workspace = true from a package.json excluded by .dockerignore")
	}
}
