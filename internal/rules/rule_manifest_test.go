package rules

import (
	"strings"
	"testing"

	"github.com/sibikrish3000/dcd/internal/model"
)

func TestManifestCopiedWithSource(t *testing.T) {
	cases := []struct {
		name      string
		src       string
		workspace bool
		wantFind  bool
		wantTitle string
	}{
		{
			name: "broad copy before install, no narrow copy — the anti-pattern",
			src: `FROM node:20
COPY . .
RUN npm ci
`,
			wantFind:  true,
			wantTitle: "Manifest copied together with source",
		},
		{
			name: "narrow manifest copy first, then broad — the correct pattern",
			src: `FROM node:20
COPY package.json package-lock.json ./
RUN npm ci
COPY . .
`,
			wantFind: false,
		},
		{
			name: "narrow glob copy first is also correct",
			src: `FROM node:20
COPY package*.json ./
RUN npm ci
COPY . .
`,
			wantFind: false,
		},
		{
			name: "no ecosystem detected — nothing to check",
			src: `FROM alpine
COPY . .
RUN echo hi
`,
			wantFind: false,
		},
		{
			name: "no install command at all — a broad copy alone is not a finding",
			src: `FROM node:20
COPY . .
RUN echo hi
`,
			wantFind: false,
		},
		{
			name: "install with no preceding copy at all — nothing to reorder",
			src: `FROM node:20
RUN npm ci
`,
			wantFind: false,
		},
		{
			name: "workspace detected — the honest, lower-severity version",
			src: `FROM node:20
COPY . .
RUN npm ci
`,
			workspace: true,
			wantFind:  true,
			wantTitle: "Manifest copied together with source (workspace detected)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{
				Dockerfile: parseForTest(t, tc.src),
				Ecosystems: []Ecosystem{byName["node"]},
				Context:    ContextSummary{Workspace: tc.workspace, WorkspaceHint: "pnpm-workspace.yaml"},
			}
			got := manifestCopiedWithSource{}.Check(in)
			if tc.wantFind && len(got) != 1 {
				t.Fatalf("Check = %d findings, want 1", len(got))
			}
			if !tc.wantFind {
				if len(got) != 0 {
					t.Fatalf("Check = %d findings, want 0: %+v", len(got), got)
				}
				return
			}
			if got[0].Title != tc.wantTitle {
				t.Errorf("Title = %q, want %q", got[0].Title, tc.wantTitle)
			}
		})
	}
}

// TestWorkspaceFindingHasNoMechanicalFixAndLowerSeverity is the specific
// shape the workspace case must take: not just different wording, but a
// finding that does not pretend a three-line reorder solves an arbitrary
// monorepo layout.
func TestWorkspaceFindingHasNoMechanicalFixAndLowerSeverity(t *testing.T) {
	in := Input{
		Dockerfile: parseForTest(t, "FROM node:20\nCOPY . .\nRUN npm ci\n"),
		Ecosystems: []Ecosystem{byName["node"]},
		Context:    ContextSummary{Workspace: true, WorkspaceHint: "pnpm-workspace.yaml"},
	}
	got := manifestCopiedWithSource{}.Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	f := got[0]
	if f.Fix != nil {
		t.Errorf("Fix = %+v, want nil: there is no single mechanical patch for an arbitrary workspace layout", f.Fix)
	}
	if f.Severity != model.SeverityInfo {
		t.Errorf("Severity = %q, want info", f.Severity)
	}
	if !strings.Contains(f.Detail, "pnpm-workspace.yaml") {
		t.Errorf("Detail = %q, does not name the workspace signal that fired", f.Detail)
	}
}

// TestPlainFindingHasAReorderFix is the counterpart: outside a workspace, the
// finding still proposes the mechanical fix (Safe is a separate axis, forced
// elsewhere by rules.Run — this rule's own Check output is what's asserted
// here).
func TestPlainFindingHasAReorderFix(t *testing.T) {
	in := Input{
		Dockerfile: parseForTest(t, "FROM node:20\nCOPY . .\nRUN npm ci\n"),
		Ecosystems: []Ecosystem{byName["node"]},
	}
	got := manifestCopiedWithSource{}.Check(in)
	if len(got) != 1 || got[0].Fix == nil {
		t.Fatalf("Check = %+v, want one finding with a Fix", got)
	}
	if got[0].Fix.Kind != model.FixReorder {
		t.Errorf("Fix.Kind = %q, want reorder", got[0].Fix.Kind)
	}
}

// TestOnlyTheOffendingStageIsFlagged: a multi-stage Dockerfile where one
// stage does it right and another does it wrong must flag only the wrong one.
func TestOnlyTheOffendingStageIsFlagged(t *testing.T) {
	src := `FROM node:20 AS good
COPY package.json ./
RUN npm ci
COPY . .

FROM node:20 AS bad
COPY . .
RUN npm ci
`
	in := Input{Dockerfile: parseForTest(t, src), Ecosystems: []Ecosystem{byName["node"]}}
	got := manifestCopiedWithSource{}.Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	if got[0].Location == nil || got[0].Location.Stage != "bad" {
		t.Errorf("finding attributed to stage %v, want bad", got[0].Location)
	}
}

// TestCopyIsBroadClassification pins the corrected, narrower definition of
// "broad": a copy that touches no manifest at all — COPY src ./src — is
// unrelated to this rule's concern and must not be flagged just because it
// names a directory. Only a whole-context copy, or one instruction that mixes
// a manifest source with a non-manifest one, actually glues the two together
// the way COPY . . does.
func TestCopyIsBroadClassification(t *testing.T) {
	node := byName["node"]
	cases := []struct {
		sources []string
		want    bool
		why     string
	}{
		{[]string{"."}, true, "whole-context copy"},
		{[]string{"./"}, true, "whole-context copy, trailing slash form"},
		{[]string{"src"}, false, "touches no manifest; unrelated to this rule"},
		{[]string{"src/api"}, false, "same — an ordinary source subdirectory"},
		{[]string{"package.json"}, false, "manifest alone; handled as manifest-only elsewhere"},
		{[]string{"package.json", "package-lock.json"}, false, "both manifests, still manifest-only"},
		{[]string{"package.json", "src"}, true, "mixes a manifest with source in one copy — glues them like COPY . ."},
	}
	for _, tc := range cases {
		if got := copyIsBroad(node, tc.sources); got != tc.want {
			t.Errorf("copyIsBroad(node, %v) = %v, want %v (%s)", tc.sources, got, tc.want, tc.why)
		}
	}
}
