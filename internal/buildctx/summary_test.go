package buildctx

import (
	"testing"

	"github.com/sibikrish3000/dcd/internal/rules"
)

// nodeEco is the shape the shared detector will produce for a Node project. It
// is written by hand here so this test pins the census, not the detector.
var nodeEco = []rules.Ecosystem{{
	Name:      "node",
	Manifests: []string{"package.json", "package-lock.json"},
	Outputs:   []string{"node_modules/", "dist/", ".next/"},
}}

// TestSummaryAnswersIgnoreQuestionsWithoutAMatcher is the contract that keeps
// static rules free of I/O and free of pattern logic. Every question a rule
// needs to ask — is this already ignored, how many files is this, is this build
// output — must be answerable from the census alone.
func TestSummaryAnswersIgnoreQuestionsWithoutAMatcher(t *testing.T) {
	f := loadFixture(t, "node")
	ctx, err := Walk(Options{Root: f.materialize(t), Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	s := ctx.Summary(nodeEco)

	if !s.HasDockerignore || s.DockerignorePath != ".dockerignore" {
		t.Errorf("HasDockerignore=%v path=%q, want true .dockerignore", s.HasDockerignore, s.DockerignorePath)
	}
	if len(s.DockerignoreLines) == 0 {
		t.Error("DockerignoreLines is empty; the report phrases sentences from it")
	}
	for _, line := range s.DockerignoreLines {
		if line == "" || line[0] == '#' {
			t.Errorf("DockerignoreLines contains %q; comments and blanks must be gone", line)
		}
	}

	// The ignored trees exist and send nothing. This pair is what replaces a
	// matcher inside every rule.
	for _, dir := range []string{"node_modules", "dist", ".git"} {
		d, ok := s.Dirs[dir]
		if !ok {
			t.Errorf("Dirs[%q] missing; an ignored directory must still be visible as present", dir)
			continue
		}
		if d.PresentFiles == 0 {
			t.Errorf("Dirs[%q].PresentFiles = 0, want the files that exist on disk", dir)
		}
		if d.SentFiles != 0 {
			t.Errorf("Dirs[%q].SentFiles = %d, want 0: it is ignored", dir, d.SentFiles)
		}
		if !d.IgnoredWholly {
			t.Errorf("Dirs[%q].IgnoredWholly = false; rules answer \"already covered?\" with this", dir)
		}
	}

	// A directory that is sent must not look ignored, or dockerignore_gap
	// would never fire.
	if src := s.Dirs["src"]; src.SentFiles != 2 || src.IgnoredWholly {
		t.Errorf("Dirs[src] = %+v, want 2 sent files and IgnoredWholly=false", src)
	}

	// Build-output classification comes from the shared detector, not from
	// each rule's own list of directory names.
	if !s.Dirs["dist"].BuildOutput {
		t.Error("Dirs[dist].BuildOutput = false; the ecosystem's Outputs must drive this")
	}
	if s.Dirs["src"].BuildOutput {
		t.Error("Dirs[src].BuildOutput = true; src is not build output")
	}

	// Totals: every file on disk is present, and the sent count excludes the
	// ignored trees. These are the numbers the report prints.
	if s.PresentFiles <= s.SentFiles {
		t.Errorf("PresentFiles=%d SentFiles=%d, want present > sent for this fixture", s.PresentFiles, s.SentFiles)
	}
	// .dockerignore, README.md, keep.log, link, package-lock.json,
	// package.json, scripts/deploy.sh, src/api/client.ts, src/index.ts — nine
	// non-directory entries, counting the symlink, which is the same rule
	// Fileset.Count follows. The golden is the authority: node.full.json has
	// 14 entries, five of which are directories.
	if s.SentFiles != 9 {
		t.Errorf("SentFiles = %d, want 9; compare against testdata/golden/node.full.json", s.SentFiles)
	}

	// The interest list is manifests and ignore files only — never the whole
	// context, or rules would start counting with it.
	for _, want := range []string{"package.json", "package-lock.json", ".dockerignore", "Dockerfile"} {
		if _, ok := s.Files[want]; !ok {
			t.Errorf("Files[%q] missing from the interest list", want)
		}
	}
	if _, ok := s.Files["src/index.ts"]; ok {
		t.Error("Files contains src/index.ts; the interest list must not be the whole context")
	}
	if df := s.Files["Dockerfile"]; df.Sent {
		t.Error("Files[Dockerfile].Sent = true, but this fixture ignores it")
	}
	if link := s.Files["package.json"]; link.Symlink != "" {
		t.Errorf("package.json Symlink = %q, want empty", link.Symlink)
	}
}

// TestSummaryWithNoDockerignoreSendsEverything carries the missing_dockerignore
// rule: absence of a file must not be reported as absence of build output.
func TestSummaryWithNoDockerignoreSendsEverything(t *testing.T) {
	f := loadFixture(t, "plain")
	ctx, err := Walk(Options{Root: f.materialize(t), Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	s := ctx.Summary([]rules.Ecosystem{{Name: "go", Manifests: []string{"go.mod", "go.sum"}, Outputs: []string{"target/"}}})

	if s.HasDockerignore {
		t.Error("HasDockerignore = true for a fixture without one")
	}
	if s.PresentFiles != s.SentFiles {
		t.Errorf("PresentFiles=%d SentFiles=%d, want equal with no .dockerignore", s.PresentFiles, s.SentFiles)
	}
	target := s.Dirs["target"]
	if !target.BuildOutput || target.SentFiles == 0 || target.IgnoredWholly {
		t.Errorf("Dirs[target] = %+v, want build output that is being sent", target)
	}
}

// TestSummaryDepthCutoffKeepsBuildOutput protects the one report line that
// needs a deep path: ".next/cache  3 files".
func TestSummaryDepthCutoffKeepsBuildOutput(t *testing.T) {
	f := loadFixture(t, "python")
	root := f.materialize(t)
	mkdirAll(t, root+"/a/b/c/d/e")
	writeFile(t, root+"/a/b/c/d/e/deep.txt", "deep")
	mkdirAll(t, root+"/x/y/z/w/dist")
	writeFile(t, root+"/x/y/z/w/dist/out.js", "built")

	ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	s := ctx.Summary(nodeEco)

	if _, ok := s.Dirs["a/b/c/d/e"]; ok {
		t.Error("Dirs kept a depth-5 ordinary directory; the census would grow without bound")
	}
	if _, ok := s.Dirs["a/b/c/d"]; !ok {
		t.Error("Dirs dropped a depth-4 directory; the cutoff is off by one")
	}
	if _, ok := s.Dirs["x/y/z/w/dist"]; !ok {
		t.Error("Dirs dropped a deep build-output directory; that is the one the report names")
	}

	// The dropped directory was sending a file, so the enumeration is
	// incomplete and must say so — while the counts, which are attributed to
	// every ancestor regardless of depth, stay exact.
	if !s.DirsTruncated || s.HiddenDirs == 0 {
		t.Errorf("DirsTruncated=%v HiddenDirs=%d, want true and nonzero: a sending directory was hidden",
			s.DirsTruncated, s.HiddenDirs)
	}
	if s.Truncated {
		t.Error("Truncated = true from a depth cutoff; that flag means counts are short, and they are not")
	}
	if got := s.Dirs["a/b/c/d"].SentFiles; got != 1 {
		t.Errorf("Dirs[a/b/c/d].SentFiles = %d, want 1: the hidden file is still counted in its ancestors", got)
	}
	if got := s.Dirs["a"].SentFiles; got != 1 {
		t.Errorf("Dirs[a].SentFiles = %d, want 1: totals must not lose a deep file", got)
	}
}

// TestSummaryDoesNotFlagHiddenDirsThatSendNothing keeps the signal meaningful:
// an ignored tree buried deep is not an incomplete enumeration, because there
// was nothing there to report.
func TestSummaryDoesNotFlagHiddenDirsThatSendNothing(t *testing.T) {
	f := loadFixture(t, "node")
	root := f.materialize(t)
	mkdirAll(t, root+"/node_modules/a/b/c/deep")
	writeFile(t, root+"/node_modules/a/b/c/deep/index.js", "ignored")

	ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	s := ctx.Summary(nodeEco)

	if s.DirsTruncated {
		t.Errorf("DirsTruncated = true for %d hidden directories that send nothing", s.HiddenDirs)
	}
}
