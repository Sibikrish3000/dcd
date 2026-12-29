package rules

import (
	"slices"
	"strings"
	"testing"

	"github.com/sibikrish3000/dcd/internal/model"
)

// .git is VCS metadata, not build output: it is flagged with no ecosystem at
// all, in its own finding, and never labelled as a build artifact.
func TestDockerignoreGapFlagsGitWithoutAnEcosystem(t *testing.T) {
	in := Input{Context: ContextSummary{
		Dirs: map[string]DirStat{
			".git":          {PresentFiles: 40, SentFiles: 40},
			"vendor/x/.git": {PresentFiles: 2, SentFiles: 2},
			".github":       {PresentFiles: 3, SentFiles: 3},
		},
		SentFiles: 45,
	}}
	got := (dockerignoreGap{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	f := got[0]
	if f.Fix.Kind != model.FixCreateFile || !slices.Equal(f.Fix.Lines, []string{".git/", "vendor/x/.git/"}) {
		t.Errorf("Fix = %+v, want create_file of .git/ and vendor/x/.git/", f.Fix)
	}
	if f.Evidence.Changed != 42 || f.Evidence.BuildOutputChanged != 0 || f.Evidence.Files[0].BuildOutput {
		t.Errorf("Evidence = %+v, want 42 files, none marked build output", f.Evidence)
	}
}

// With both gaps and no .dockerignore, only one finding may create the file.
func TestDockerignoreGapGitAlongsideBuildOutput(t *testing.T) {
	in := Input{
		Ecosystems: []Ecosystem{byName["node"]},
		Context: ContextSummary{Dirs: map[string]DirStat{
			".git": {PresentFiles: 40, SentFiles: 40},
			"dist": {PresentFiles: 12, SentFiles: 12, BuildOutput: true},
		}},
	}
	got := (dockerignoreGap{}).Check(in)
	if len(got) != 2 {
		t.Fatalf("Check = %d findings, want 2", len(got))
	}
	if got[0].Fix.Kind != model.FixCreateFile || got[1].Fix.Kind != model.FixAppendLines {
		t.Errorf("fix kinds = %s, %s; want create_file then append_lines", got[0].Fix.Kind, got[1].Fix.Kind)
	}
}

// A .git under a directory the build-output fix already ignores is not listed
// again; excluding .git can break a build, so the fix is not safe; and a
// depth-truncated walk must not present the list as complete.
func TestDockerignoreGapGitEdges(t *testing.T) {
	in := Input{
		Ecosystems: []Ecosystem{byName["node"]},
		Context: ContextSummary{
			DirsTruncated: true,
			Dirs: map[string]DirStat{
				".git":                  {PresentFiles: 4, SentFiles: 4},
				"node_modules":          {PresentFiles: 9, SentFiles: 9, BuildOutput: true},
				"node_modules/pkg/.git": {PresentFiles: 2, SentFiles: 2},
			},
		},
	}
	f := (dockerignoreGap{}).Check(in)[1]
	if !slices.Equal(f.Fix.Lines, []string{".git/"}) || f.Fix.Safe {
		t.Errorf("Fix = %+v, want only .git/ and not safe", f.Fix)
	}
	if !strings.Contains(f.Detail, "**/.git") {
		t.Errorf("Detail = %q, want a note that deeper .git directories may be unlisted", f.Detail)
	}
}

func TestDockerignoreGapIgnoredGitProducesNoFinding(t *testing.T) {
	in := Input{Context: ContextSummary{
		HasDockerignore: true,
		Dirs:            map[string]DirStat{".git": {PresentFiles: 40, IgnoredWholly: true}},
	}}
	if got := (dockerignoreGap{}).Check(in); len(got) != 0 {
		t.Errorf("Check = %v, want none: .git is already ignored", got)
	}
}

func TestDockerignoreGapNoFileAtAll(t *testing.T) {
	in := Input{
		Ecosystems: []Ecosystem{byName["node"]},
		Context: ContextSummary{
			Dockerfile:      "Dockerfile",
			HasDockerignore: false,
			Dirs: map[string]DirStat{
				"dist":         {PresentFiles: 12, SentFiles: 12, BuildOutput: true},
				"node_modules": {PresentFiles: 900, SentFiles: 900, BuildOutput: true},
				"src":          {PresentFiles: 4, SentFiles: 4},
			},
			SentFiles: 920,
		},
	}
	got := (dockerignoreGap{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	f := got[0]
	if f.Fix == nil || f.Fix.File != ".dockerignore" {
		t.Fatalf("Fix = %+v, want a create_file targeting .dockerignore", f.Fix)
	}
	wantLines := map[string]bool{"dist/": true, "node_modules/": true}
	if len(f.Fix.Lines) != 2 {
		t.Fatalf("Fix.Lines = %v, want 2 entries", f.Fix.Lines)
	}
	for _, l := range f.Fix.Lines {
		if !wantLines[l] {
			t.Errorf("unexpected fix line %q", l)
		}
	}
	// src is not build output and must not appear.
	for _, l := range f.Fix.Lines {
		if l == "src/" {
			t.Error("src/ appeared in the fix; it is ordinary source, not build output")
		}
	}
}

func TestDockerignoreGapPartialCoverage(t *testing.T) {
	in := Input{
		Ecosystems: []Ecosystem{byName["node"]},
		Context: ContextSummary{
			Dockerfile:        "Dockerfile",
			HasDockerignore:   true,
			DockerignorePath:  ".dockerignore",
			DockerignoreLines: []string{"node_modules"},
			Dirs: map[string]DirStat{
				"dist":         {PresentFiles: 12, SentFiles: 12, BuildOutput: true},
				"node_modules": {PresentFiles: 900, SentFiles: 0, BuildOutput: true, IgnoredWholly: true},
			},
			SentFiles: 12,
		},
	}
	got := (dockerignoreGap{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	f := got[0]
	if len(f.Fix.Lines) != 1 || f.Fix.Lines[0] != "dist/" {
		t.Errorf("Fix.Lines = %v, want exactly [dist/]: node_modules is already ignored", f.Fix.Lines)
	}
}

func TestDockerignoreFullyCoveredProducesNoFinding(t *testing.T) {
	in := Input{
		Ecosystems: []Ecosystem{byName["node"]},
		Context: ContextSummary{
			HasDockerignore: true,
			Dirs: map[string]DirStat{
				"dist":         {PresentFiles: 12, SentFiles: 0, BuildOutput: true, IgnoredWholly: true},
				"node_modules": {PresentFiles: 900, SentFiles: 0, BuildOutput: true, IgnoredWholly: true},
			},
		},
	}
	if got := (dockerignoreGap{}).Check(in); len(got) != 0 {
		t.Errorf("Check = %v, want no findings when everything is already ignored", got)
	}
}

func TestDockerignoreNoEcosystemProducesNoFinding(t *testing.T) {
	in := Input{
		Context: ContextSummary{
			HasDockerignore: false,
			Dirs:            map[string]DirStat{"dist": {PresentFiles: 12, SentFiles: 12}},
		},
	}
	if got := (dockerignoreGap{}).Check(in); len(got) != 0 {
		t.Errorf("Check = %v, want no findings with no detected ecosystem", got)
	}
}

// TestDockerignoreDoesNotFlagANonBuildOutputDir: an ordinary sent directory
// (src/) that happens to be present must never be treated as a gap. This is
// what the shared BuildOutput classification exists to prevent.
func TestDockerignoreDoesNotFlagANonBuildOutputDir(t *testing.T) {
	in := Input{
		Ecosystems: []Ecosystem{byName["node"]},
		Context: ContextSummary{
			HasDockerignore: false,
			Dirs:            map[string]DirStat{"src": {PresentFiles: 4, SentFiles: 4, BuildOutput: false}},
		},
	}
	if got := (dockerignoreGap{}).Check(in); len(got) != 0 {
		t.Errorf("Check = %v, want no findings: src/ is not build output", got)
	}
}

func TestDockerignoreFixIsMarkedSafeByTheRuleItself(t *testing.T) {
	in := Input{
		Ecosystems: []Ecosystem{byName["node"]},
		Context: ContextSummary{
			Dirs: map[string]DirStat{"dist": {PresentFiles: 1, SentFiles: 1, BuildOutput: true}},
		},
	}
	got := (dockerignoreGap{}).Check(in)
	if len(got) != 1 || got[0].Fix == nil {
		t.Fatalf("Check = %+v, want one finding with a Fix", got)
	}
	if !got[0].Fix.Safe {
		t.Error("the rule's own Fix.Safe = false; the spec designates this the one auto-appliable Tier 4 fix, so the rule should set true even though rules.Run currently overrides it")
	}
}
