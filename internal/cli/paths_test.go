package cli

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Every other test in this package builds the context and runs from the same
// place, which left an entire dimension untested: what dcd resolves a path
// against. That gap hid the worst bug found in the project — `-f` forwarded
// relative, so buildx resolved it against the working directory while dcd's
// snapshot resolved it against the context root. The loud outcome is a "no such
// file" error. The silent one, when an unrelated Dockerfile happens to sit in
// the working directory, is buildx building that file while dcd snapshots and
// diagnoses the other: a confident report about a file the build never read,
// which is the one failure mode dcd exists to prevent.
//
// So these tests run from a third directory — cwd, context and store root all
// distinct — and the cwd is deliberately booby-trapped with decoy files. Any
// path dcd resolves against the wrong root either fails or reads the decoy, and
// both are visible here.
//
// The audit behind them, for the record. Everything dcd and buildx both touch,
// and which root each side uses:
//
//   - The context argument: absolutized by cli.series before it reaches either
//     buildctx.Walk or invoke.Build, so both sides agree. This is why `-f` was
//     the only live bug of the class — the context was already absolute, and
//     the Dockerfile was the one thing not joined onto it.
//   - Dockerfile: Join(context, dockerfile) on dcd's side, and now the same on
//     buildx's via invoke.dockerfileArg.
//   - .dockerignore and the per-Dockerfile variant: buildctx.loadIgnore joins
//     onto the context root, which is where BuildKit reads them from.
//   - .containerignore: invoke.ContainerignoreHint joins onto the same root.
//   - Workspace root files (pnpm-workspace.yaml, turbo.json, Cargo.toml,
//     package.json): buildctx.detectWorkspace joins onto the context root.
//   - --metadata-file: dcd's own is an absolute temp path. A user-supplied
//     relative one is written by buildx and read by dcd against the *same*
//     working directory, because invoke never sets cmd.Dir. That is an implicit
//     invariant, so TestARelativeMetadataFileRoundTrips pins it.
//   - Relative paths inside the `--` passthrough (--cache-to
//     type=local,dest=./cache and friends): dcd records the string verbatim and
//     never resolves it, so buildx's cwd interpretation is the only one. dcd
//     must not start resolving these — see TestPassthroughPathsAreNotRewritten.

const decoyDockerfile = "FROM busybox:latest\nRUN echo decoy\nRUN echo decoy2\nRUN echo decoy3\n"

// thirdDirectory sets up cwd, context and store as three distinct directories,
// plants decoys in the cwd, and returns (context, store).
func thirdDirectory(t *testing.T) (ctxRoot, store string) {
	t.Helper()
	base := t.TempDir()

	ctxRoot = filepath.Join(base, "context")
	store = filepath.Join(base, "store")
	cwd := filepath.Join(base, "elsewhere")
	for _, d := range []string{ctxRoot, store, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	write(t, ctxRoot, "Dockerfile", singleStageDockerfile)
	write(t, ctxRoot, ".dockerignore", "ctx-only-ignored/\n")
	write(t, ctxRoot, "keepme.txt", "real")

	// The booby trap: every file dcd might resolve against the wrong root
	// exists in the working directory too, with different content.
	write(t, cwd, "Dockerfile", decoyDockerfile)
	write(t, cwd, ".dockerignore", "keepme.txt\n")
	write(t, cwd, "package.json", `{"workspaces":["packages/*"]}`)
	write(t, cwd, "turbo.json", "{}")

	t.Chdir(cwd)
	return ctxRoot, store
}

// TestBuildFromAThirdDirectoryUsesTheContextsDockerfile is the regression test
// for the -f bug, written so that it fails on the silent outcome rather than
// only on the loud one.
func TestBuildFromAThirdDirectoryUsesTheContextsDockerfile(t *testing.T) {
	ctxRoot, store := thirdDirectory(t)
	proc := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata}

	out := runBuild(t, proc, fakeEngineRunner{}, store, ctxRoot)
	if !strings.Contains(out, "recorded") {
		t.Fatalf("build output = %q", out)
	}

	// 1. What buildx was told to build.
	wantDockerfile := filepath.Join(ctxRoot, "Dockerfile")
	if got := flagValue(t, proc.seenArgs, "-f"); got != wantDockerfile {
		t.Errorf("-f %q, want %q — buildx would resolve a relative path against the "+
			"working directory and build the decoy", got, wantDockerfile)
	}
	if got := proc.seenArgs[len(proc.seenArgs)-1]; got != ctxRoot {
		t.Errorf("context arg = %q, want the absolute context %q", got, ctxRoot)
	}

	// 2. What dcd recorded. The decoy has four instructions and the real
	//    Dockerfile two, so reading the wrong file is unmistakable.
	snap := newestRecordOnDisk(t, store, ctxRoot)
	if n := len(snap.Stages[0].Steps); n != 2 {
		t.Fatalf("recorded %d steps, want 2: the decoy Dockerfile in the working "+
			"directory has 4 and was read instead", n)
	}
	if !strings.Contains(snap.Stages[0].Steps[0].Text, "alpine") {
		t.Errorf("recorded FROM = %q, want the context's alpine base", snap.Stages[0].Steps[0].Text)
	}

	// 3. The two sides agree, which is the property that actually matters:
	//    a report is only trustworthy if it describes the file that was built.
	if got := flagValue(t, proc.seenArgs, "-f"); filepath.Base(got) != "Dockerfile" ||
		!strings.HasPrefix(got, ctxRoot) {
		t.Errorf("the built file %q is not the snapshotted one under %q", got, ctxRoot)
	}
}

// TestARelativeContextArgumentIsResolvedFromTheWorkingDirectory: `dcd build
// ../context` is an ordinary invocation, and the relative form must land on the
// same series as the absolute one — BuildID hashes the absolute path, so a
// resolution difference silently splits one project into two histories with no
// baseline in either.
func TestARelativeContextArgumentIsResolvedFromTheWorkingDirectory(t *testing.T) {
	ctxRoot, store := thirdDirectory(t)
	relative := filepath.Join("..", "context")

	proc := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata}
	runBuild(t, proc, fakeEngineRunner{}, store, relative)
	proc2 := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata}
	runBuild(t, proc2, fakeEngineRunner{}, store, ctxRoot)

	st, buildID := seriesOf(t, store, ctxRoot)
	metas, err := st.List(buildID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 2 {
		t.Errorf("series has %d records, want 2: the relative and absolute forms of "+
			"one context must not be two series", len(metas))
	}
	// And the relative form must still hand buildx an absolute context, or the
	// child resolves it against its own cwd.
	if got := proc.seenArgs[len(proc.seenArgs)-1]; !filepath.IsAbs(got) {
		t.Errorf("context passed to buildx = %q, want an absolute path", got)
	}
}

// TestTheContextsDockerignoreIsUsedNotTheWorkingDirectorys.
//
// The two ignore files disagree in both directions, which is what makes this
// discriminating rather than merely green: the cwd's decoy excludes keepme.txt
// and the context's does not, while the context's excludes ctx-only-ignored/
// and the decoy does not. Reading the wrong file, or no file, changes the
// recorded fileset — and a fileset that does not match what BuildKit sent is a
// diff against a context that never existed.
func TestTheContextsDockerignoreIsUsedNotTheWorkingDirectorys(t *testing.T) {
	ctxRoot, store := thirdDirectory(t)
	// A COPY is required for there to be a fileset to inspect at all.
	write(t, ctxRoot, "Dockerfile", "FROM alpine:3.20\nCOPY . .\nRUN echo hello\n")
	write(t, ctxRoot, "ctx-only-ignored/secret.txt", "excluded by the context's own rule")

	proc := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata}
	runBuild(t, proc, fakeEngineRunner{}, store, ctxRoot)

	sent := map[string]bool{}
	for _, stage := range newestRecordOnDisk(t, store, ctxRoot).Stages {
		for _, step := range stage.Steps {
			if step.Fileset == nil {
				continue
			}
			for _, e := range step.Fileset.Entries {
				sent[e.Path] = true
			}
		}
	}
	if len(sent) == 0 {
		t.Fatal("no fileset recorded for COPY . ., so this test proves nothing")
	}
	if !sent["keepme.txt"] {
		t.Errorf("keepme.txt is missing from the fileset: the working directory's "+
			".dockerignore excludes it and the context's does not, so the wrong file "+
			"was read. Entries: %v", keysOf(sent))
	}
	if sent["ctx-only-ignored/secret.txt"] {
		t.Errorf("ctx-only-ignored/secret.txt was sent, but the context's own "+
			".dockerignore excludes it — so no ignore file was applied at all. Entries: %v",
			keysOf(sent))
	}
}

// TestARelativeMetadataFileRoundTrips pins the implicit invariant that made a
// user-supplied relative --metadata-file safe: invoke never sets cmd.Dir, so
// buildx writes the file against the same working directory dcd reads it from.
//
// Someone later setting cmd.Dir to the context — a reasonable-looking change —
// would break this silently: buildx writes into the context, dcd reads from the
// cwd, finds nothing, and every base digest goes missing, which turns Tier 1
// off and Tier 0's provenance gap on. Nothing would error.
func TestARelativeMetadataFileRoundTrips(t *testing.T) {
	ctxRoot, store := thirdDirectory(t)
	proc := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata}

	runBuild(t, proc, fakeEngineRunner{}, store, ctxRoot, "--", "--metadata-file", "meta.json")

	// The path must reach buildx exactly as typed — dcd does not own this file.
	if got := flagValue(t, proc.seenArgs, "--metadata-file"); got != "meta.json" {
		t.Errorf("--metadata-file %q, want the user's value verbatim", got)
	}
	// A user's file is never deleted, since it is not dcd's.
	if _, err := os.Stat("meta.json"); err != nil {
		t.Errorf("the user's metadata file was removed or written elsewhere: %v", err)
	}
	// And dcd read it: the resolved digest is the only proof it round-tripped.
	snap := newestRecordOnDisk(t, store, ctxRoot)
	if snap.Bases[0].Digest == "" {
		t.Error("no resolved base digest, so the metadata file dcd read is not the one buildx wrote")
	}
}

// TestPassthroughPathsAreNotRewritten. A relative path inside a passthrough
// flag value belongs to buildx's cwd interpretation, and dcd records the string
// verbatim without resolving it. Rewriting one would change the build; leaving
// it alone keeps exactly one interpretation in play.
func TestPassthroughPathsAreNotRewritten(t *testing.T) {
	ctxRoot, store := thirdDirectory(t)
	proc := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata}

	runBuild(t, proc, fakeEngineRunner{}, store, ctxRoot,
		"--", "--cache-from", "type=local,src=./cache")

	if !argvContains(proc.seenArgs, "type=local,src=./cache") {
		t.Errorf("passthrough value was rewritten; argv = %v", proc.seenArgs)
	}
	// It is still recorded, because Tier 0 reads nothing but snapshot.Env.
	snap := newestRecordOnDisk(t, store, ctxRoot)
	if len(snap.Env.CacheFrom) != 1 || snap.Env.CacheFrom[0].Attrs["src"] != "./cache" {
		t.Errorf("Env.CacheFrom = %+v, want the value as written", snap.Env.CacheFrom)
	}
}

// TestRecordFromAThirdDirectory covers the same ground for the no-daemon
// command, which shares the parse and walk but not the invocation.
func TestRecordFromAThirdDirectory(t *testing.T) {
	ctxRoot, store := thirdDirectory(t)

	out := run(t, store, "record", ctxRoot)
	if !strings.Contains(out, "1 stages") {
		t.Fatalf("record output = %q, want 1 stage", out)
	}
	snap := newestRecordOnDisk(t, store, ctxRoot)
	if n := len(snap.Stages[0].Steps); n != 2 {
		t.Errorf("recorded %d steps, want 2: the cwd's 4-instruction decoy was read", n)
	}
}

// --- helpers -------------------------------------------------------------

func flagValue(t *testing.T, args []string, flag string) string {
	t.Helper()
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, flag+"="); ok {
			return v
		}
	}
	t.Fatalf("no %s in argv %v", flag, args)
	return ""
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func argvContains(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
