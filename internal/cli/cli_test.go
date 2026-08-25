package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The M2 acceptance test: record a build, ship the series to another machine,
// and have a baseline there. Everything below runs the real commands through
// the real store — the only thing faked is the store root, which is a temp dir
// so the developer's own history is untouched.

func TestRecordExportImportRoundTrip(t *testing.T) {
	ctx := fixtureContext(t)
	origin := t.TempDir()

	out := run(t, origin, "record", ctx)
	if !strings.Contains(out, "recorded") || !strings.Contains(out, "2 stages") {
		t.Fatalf("record said %q, want a confirmation naming 2 stages", out)
	}

	listed := run(t, origin, "list", ctx)
	if strings.Contains(listed, "no snapshots") {
		t.Fatalf("list found nothing after record: %q", listed)
	}

	bundle := run(t, origin, "export", ctx)
	if !strings.Contains(bundle, `"snapshots"`) || !strings.Contains(bundle, `"chain"`) {
		t.Fatalf("bundle does not look like a snapshot export: %.200s", bundle)
	}

	// A different machine: empty store, same context path.
	fresh := t.TempDir()
	if got := run(t, fresh, "list", ctx); !strings.Contains(got, "no snapshots") {
		t.Fatalf("fresh store already has snapshots: %q", got)
	}

	imported := runStdin(t, fresh, bundle, "import")
	if !strings.Contains(imported, "imported 1 snapshots") {
		t.Fatalf("import said %q", imported)
	}
	if got := run(t, fresh, "list", ctx); strings.Contains(got, "no snapshots") {
		t.Fatal("imported bundle did not restore a baseline; dcd would stay in first-run mode in CI")
	}
}

// TestSeriesIdentitySeparatesIncomparableBuilds: a --target dev snapshot must
// not be offered as the baseline for a --target prod build.
func TestSeriesIdentitySeparatesIncomparableBuilds(t *testing.T) {
	ctx := fixtureContext(t)
	store := t.TempDir()

	run(t, store, "record", ctx, "--target", "builder")

	if got := run(t, store, "list", ctx, "--target", "builder"); strings.Contains(got, "no snapshots") {
		t.Fatal("recorded series is not findable under its own target")
	}
	if got := run(t, store, "list", ctx, "--target", "runtime"); !strings.Contains(got, "no snapshots") {
		t.Error("a different --target found the other target's snapshot; the series key is too loose")
	}
	if got := run(t, store, "list", ctx, "--platform", "linux/amd64"); !strings.Contains(got, "no snapshots") {
		t.Error("a different --platform found the other platform's snapshot")
	}
}

// TestListOnAnUnknownSeriesExitsZero: a first build must not fail a CI step.
func TestListOnAnUnknownSeriesExitsZero(t *testing.T) {
	ctx := fixtureContext(t)
	out := run(t, t.TempDir(), "list", ctx)
	if !strings.Contains(out, "no snapshots") {
		t.Errorf("list said %q", out)
	}
}

func TestRecordRedactsSecretBuildArgs(t *testing.T) {
	ctx := fixtureContext(t)
	store := t.TempDir()

	run(t, store, "record", ctx, "--build-arg", "NPM_TOKEN=npm_live_secret", "--build-arg", "NODE_ENV=production")
	bundle := run(t, store, "export", ctx)

	if strings.Contains(bundle, "npm_live_secret") {
		t.Error("the exported bundle carries a token value; export is what gets uploaded as a CI artifact")
	}
	if !strings.Contains(bundle, "production") {
		t.Error("a non-secret build arg was redacted; its value is the evidence a finding prints")
	}
}

func TestExportOfAnUnrecordedSeriesFails(t *testing.T) {
	ctx := fixtureContext(t)
	_, err := tryRun(t, t.TempDir(), "export", ctx)
	if err == nil {
		t.Error("export succeeded with nothing recorded; CI would cache an empty bundle and never notice")
	}
}

func TestRecordReportsAMissingDockerfile(t *testing.T) {
	dir := t.TempDir()
	_, err := tryRun(t, t.TempDir(), "record", dir)
	if err == nil {
		t.Fatal("record succeeded without a Dockerfile")
	}
	if !strings.Contains(err.Error(), "Dockerfile") {
		t.Errorf("error %q does not name the missing file", err)
	}
}

// --- helpers -------------------------------------------------------------

func fixtureContext(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	write(t, root, "Dockerfile", `FROM node:20 AS builder
WORKDIR /app
COPY package.json ./
RUN npm ci
COPY src ./src

FROM alpine AS runtime
COPY --from=builder /app/dist ./dist
`)
	write(t, root, ".dockerignore", "node_modules\ndist\n")
	write(t, root, "package.json", `{"name":"app"}`+"\n")
	write(t, root, "src/index.ts", "export const x = 1\n")
	write(t, root, "dist/bundle.js", "built\n")
	return root
}

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func run(t *testing.T, store string, args ...string) string {
	t.Helper()
	out, err := tryRun(t, store, args...)
	if err != nil {
		t.Fatalf("dcd %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func tryRun(t *testing.T, store string, args ...string) (string, error) {
	t.Helper()
	return runStdinErr(t, store, "", args...)
}

func runStdin(t *testing.T, store, stdin string, args ...string) string {
	t.Helper()
	out, err := runStdinErr(t, store, stdin, args...)
	if err != nil {
		t.Fatalf("dcd %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func runStdinErr(t *testing.T, store, stdin string, args ...string) (string, error) {
	t.Helper()
	root := Root()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(append([]string{"--store", store}, args...))
	err := root.Execute()
	return buf.String(), err
}
