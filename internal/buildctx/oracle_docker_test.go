//go:build docker

package buildctx

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// This file is the only place in dcd that asks Docker a question, and it asks
// exactly one: for this COPY, against this context, which paths do you send?
//
// It answers by building `FROM scratch` plus the COPY under test and exporting
// the result with `--output type=local`, so BuildKit materializes its own
// answer as a directory tree. No output parsing, no RUN, no shell: the export
// is the answer, including modes and symlinks.
//
// Run:      go test -tags docker ./internal/buildctx -run Oracle
// Refresh:  go test -tags docker ./internal/buildctx -run Oracle -update

var update = flag.Bool("update", false, "rewrite the checked-in goldens from what BuildKit exports")

func TestOracleGoldensAreCurrent(t *testing.T) {
	builder := ensureBuilder(t)

	for _, f := range allFixtures(t) {
		for _, c := range f.Cases {
			t.Run(f.Name+"/"+c.Name, func(t *testing.T) {
				root := f.materialize(t)
				out := exportCopy(t, builder, root, c)

				got := golden{
					Fixture: f.Name,
					Case:    c.Name,
					Key:     c.Key,
					Source:  "buildkit local export: FROM scratch + COPY " + strings.Join(c.Sources, " ") + " " + c.Dest,
					Entries: projectTree(t, out, c.Key),
				}

				if *update {
					writeGolden(t, got)
					t.Logf("wrote golden with %d entries", len(got.Entries))
					return
				}

				want := readGolden(t, f.Name, c.Name)
				if d := diffEntries(want.Entries, got.Entries); d != "" {
					t.Errorf("checked-in golden no longer matches what BuildKit sends\n"+
						"this means context semantics moved under us; read the diff before regenerating\n%s", d)
				}
			})
		}
	}
}

// exportCopy builds the one-instruction Dockerfile and returns the export root.
func exportCopy(t *testing.T, builder, ctxRoot string, c fixtureCase) string {
	t.Helper()

	work := t.TempDir()
	dockerfile := filepath.Join(work, "Dockerfile.oracle")
	// Deliberately outside the context and not named plain "Dockerfile":
	// BuildKit prefers "<dockerfile>.dockerignore" when it exists, and there is
	// none here, so it falls back to <context>/.dockerignore — which is the
	// path a real build takes and therefore the one under test.
	body := fmt.Sprintf("FROM scratch\nCOPY %s %s\n", strings.Join(c.Sources, " "), c.Dest)
	if err := os.WriteFile(dockerfile, []byte(body), 0o644); err != nil {
		t.Fatalf("write oracle dockerfile: %v", err)
	}

	out := filepath.Join(work, "export")
	args := []string{"buildx", "build"}
	if builder != "" {
		args = append(args, "--builder", builder)
	}
	args = append(args,
		"--progress=plain",
		"--output", "type=local,dest="+out,
		"-f", dockerfile,
		ctxRoot,
	)

	cmd := exec.Command("docker", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker buildx build failed: %v\nargs: %v\n%s", err, args, tail(stderr.String(), 20))
	}
	return out
}

// ensureBuilder returns a builder that can export to a local directory. The
// default `docker` driver cannot, so a container-driver builder is created once
// and reused; it is left in place, since creating it per test is slow and
// deleting a builder a developer may also use is rude.
func ensureBuilder(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not on PATH: %v", err)
	}
	if out, err := exec.Command("docker", "buildx", "version").CombinedOutput(); err != nil {
		t.Skipf("docker buildx unavailable: %v\n%s", err, tail(string(out), 5))
	}
	if out, err := exec.Command("docker", "info").CombinedOutput(); err != nil {
		t.Skipf("docker daemon unreachable: %v\n%s", err, tail(string(out), 5))
	}

	// A buildx builder is bound to the endpoint of the docker context that was
	// active when it was created. Overriding the name is how the same goldens
	// get verified against a different daemon — a podman socket locally, a real
	// dockerd in CI — without editing this file:
	//
	//   DCD_ORACLE_BUILDER=dcd-oracle-dockerd go test -tags docker ./internal/buildctx -run Oracle
	name := os.Getenv("DCD_ORACLE_BUILDER")
	if name == "" {
		name = "dcd-oracle"
	}
	if out, err := exec.Command("docker", "buildx", "inspect", name).CombinedOutput(); err == nil {
		if bytes.Contains(out, []byte("docker-container")) {
			return name
		}
	}
	out, err := exec.Command("docker", "buildx", "create",
		"--name", name, "--driver", "docker-container", "--bootstrap").CombinedOutput()
	if err != nil {
		t.Fatalf("create %s builder: %v\n%s", name, err, tail(string(out), 20))
	}
	return name
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
