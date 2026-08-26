package buildctx

import (
	"os"
	"path/filepath"
	"testing"
)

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
