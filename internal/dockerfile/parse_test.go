package dockerfile

import (
	"strings"
	"testing"
)

// These tests exist because of one claim dcd makes constantly: "Dockerfile:12".
// If a line number is off by one, every finding built on it is a lie, and the
// user's trust is gone on the first one they check. So the parse layer is
// pinned on exact lines, not on shapes.

func TestLineNumbersSurviveContinuationsAndComments(t *testing.T) {
	src := `# syntax=docker/dockerfile:1
# a comment
FROM node:20

# another comment
RUN apt-get update \
 && apt-get install -y curl \
 && rm -rf /var/lib/apt/lists/*

COPY package*.json ./
`
	f := mustParse(t, src, nil)

	steps := f.Stages[0].Steps
	want := []struct {
		cmd     string
		line    int
		endLine int
	}{
		{"FROM", 3, 3},
		{"RUN", 6, 8},
		{"COPY", 10, 10},
	}
	if len(steps) != len(want) {
		t.Fatalf("got %d steps, want %d: %s", len(steps), len(want), summarize(steps))
	}
	for i, w := range want {
		if steps[i].Cmd != w.cmd || steps[i].Line != w.line || steps[i].EndLine != w.endLine {
			t.Errorf("step %d = %s at %d-%d, want %s at %d-%d",
				i+1, steps[i].Cmd, steps[i].Line, steps[i].EndLine, w.cmd, w.line, w.endLine)
		}
	}
	if f.SyntaxDirective != "docker/dockerfile:1" {
		t.Errorf("SyntaxDirective = %q, want docker/dockerfile:1", f.SyntaxDirective)
	}
}

func TestEscapeDirectiveIsHonored(t *testing.T) {
	// With a backtick escape, a trailing backslash is a literal, so the RUN is
	// one line and the COPY is a separate instruction. A regex-based reader
	// gets this exactly backwards.
	src := "# escape=`\nFROM alpine\nRUN echo one `\n && echo two\nCOPY . .\n"
	f := mustParse(t, src, nil)

	if f.EscapeChar != '`' {
		t.Errorf("EscapeChar = %q, want backtick", f.EscapeChar)
	}
	steps := f.Stages[0].Steps
	if len(steps) != 3 {
		t.Fatalf("got %d steps, want 3 (FROM, RUN, COPY): %s", len(steps), summarize(steps))
	}
	if steps[1].Line != 3 || steps[1].EndLine != 4 {
		t.Errorf("RUN spans %d-%d, want 3-4", steps[1].Line, steps[1].EndLine)
	}
	if steps[2].Cmd != "COPY" || steps[2].Line != 5 {
		t.Errorf("step 3 = %s at %d, want COPY at 5", steps[2].Cmd, steps[2].Line)
	}
}

func TestHeredocBodyIsPartOfTheInstruction(t *testing.T) {
	src := `FROM alpine
RUN <<EOF
echo one
echo two
EOF
`
	f := mustParse(t, src, nil)
	run := f.Stages[0].Steps[1]

	if len(run.Heredocs) != 1 {
		t.Fatalf("got %d heredocs, want 1", len(run.Heredocs))
	}
	if !strings.Contains(run.Heredocs[0], "echo two") {
		t.Errorf("heredoc body = %q, want it to contain the script", run.Heredocs[0])
	}
	if !strings.Contains(run.Norm, "echo two") {
		t.Errorf("Norm = %q, want the heredoc folded in: editing the body must bust the step", run.Norm)
	}
}

// TestArgScopeFollowsDockerfileRules is the trap behind the report line "ARG
// participates in the cache key of every step after it is declared".
func TestArgScopeFollowsDockerfileRules(t *testing.T) {
	src := `ARG NODE_VERSION=20
FROM node:${NODE_VERSION} AS builder
RUN echo before
ARG NPM_FLAGS
RUN npm ci $NPM_FLAGS
FROM alpine AS runtime
RUN echo other
`
	f := mustParse(t, src, map[string]string{"NPM_FLAGS": "--legacy-peer-deps"})

	if got := f.Stages[0].BaseExpr; got != "node:20" {
		t.Errorf("BaseExpr = %q, want node:20 (a meta ARG is in scope for FROM)", got)
	}

	// Steps in `builder`: 1 FROM, 2 RUN echo before, 3 ARG NPM_FLAGS,
	// 4 RUN npm ci. The declaration itself is step 3, so step 2 must not see
	// the arg and step 4 must.
	builder := f.Stages[0].Steps
	if got := builder[1].ArgsInScope; contains(got, "NPM_FLAGS") {
		t.Errorf("step %d has NPM_FLAGS in scope at %v, but it is declared below", builder[1].N, got)
	}
	if got := builder[3].ArgsInScope; !contains(got, "NPM_FLAGS") {
		t.Errorf("step %d scope = %v, want NPM_FLAGS: it is declared above", builder[3].N, got)
	}
	if got := builder[3].ArgScope["NPM_FLAGS"]; got != "--legacy-peer-deps" {
		t.Errorf("NPM_FLAGS resolved to %q, want the --build-arg override", got)
	}
	if !strings.Contains(builder[3].Norm, "--legacy-peer-deps") {
		t.Errorf("Norm = %q, want the expanded value", builder[3].Norm)
	}

	// A second stage does not inherit the first stage's ARG declarations.
	runtime := f.Stages[1].Steps
	if got := runtime[1].ArgsInScope; contains(got, "NPM_FLAGS") {
		t.Errorf("runtime step scope = %v, want no NPM_FLAGS: stage ARGs do not cross stages", got)
	}
}

func TestBuildArgOverrideBeatsDefault(t *testing.T) {
	src := "FROM alpine\nARG MODE=debug\nRUN build --mode=$MODE\n"

	def := mustParse(t, src, nil)
	if got := def.Stages[0].Steps[2].Norm; !strings.Contains(got, "debug") {
		t.Errorf("Norm = %q, want the ARG default", got)
	}

	over := mustParse(t, src, map[string]string{"MODE": "release"})
	if got := over.Stages[0].Steps[2].Norm; !strings.Contains(got, "release") {
		t.Errorf("Norm = %q, want the override", got)
	}
	if def.Stages[0].Steps[2].Norm == over.Stages[0].Steps[2].Norm {
		t.Error("norms are identical across a changed build arg; the chain hash would miss the bust")
	}
}

// TestStageEdges covers the multi-stage root-cause walk: without these edges a
// bust in `builder` is reported as a problem in `runtime`.
func TestStageEdges(t *testing.T) {
	src := `FROM node:20 AS deps
RUN npm ci

FROM deps AS builder
RUN npm run build

FROM alpine AS runtime
COPY --from=builder /app/dist ./dist
RUN --mount=type=bind,from=deps,target=/deps ls /deps
RUN --mount=type=cache,target=/root/.npm npm ci --omit=dev
`
	f := mustParse(t, src, nil)

	if got := f.Stages[1].DependsOn; !contains(got, "deps") {
		t.Errorf("builder depends on %v, want deps (FROM another stage is an edge)", got)
	}
	rt := f.Stages[2]
	if !contains(rt.DependsOn, "builder") {
		t.Errorf("runtime depends on %v, want builder (COPY --from)", rt.DependsOn)
	}
	if !contains(rt.DependsOn, "deps") {
		t.Errorf("runtime depends on %v, want deps (RUN --mount=type=bind,from)", rt.DependsOn)
	}

	// Mount key semantics: bind counts, cache does not. Users believe the
	// opposite, and this is where dcd has to be right.
	bindStep := rt.Steps[2]
	if len(bindStep.Mounts) != 1 || !bindStep.Mounts[0].AffectsKey {
		t.Errorf("bind mount AffectsKey = %v, want true", bindStep.Mounts)
	}
	cacheStep := rt.Steps[3]
	if len(cacheStep.Mounts) != 1 || cacheStep.Mounts[0].AffectsKey {
		t.Errorf("cache mount AffectsKey = %v, want false", cacheStep.Mounts)
	}
	if f.StageByName("builder") == nil || f.StageByName("1") == nil {
		t.Error("StageByName must resolve both a name and an index")
	}
}

func TestCopyNormIsCanonicalAcrossForms(t *testing.T) {
	shellForm := mustParse(t, "FROM alpine\nCOPY package.json ./\n", nil)
	jsonForm := mustParse(t, "FROM alpine\nCOPY [\"package.json\", \"./\"]\n", nil)

	a := shellForm.Stages[0].Steps[1].Norm
	b := jsonForm.Stages[0].Steps[1].Norm
	if a != b {
		t.Errorf("the same COPY written two ways normalizes differently:\n  %s\n  %s", a, b)
	}
	if !strings.Contains(a, `"package.json"`) {
		t.Errorf("Norm = %q, want a canonical quoted form", a)
	}
}

func TestStepNumbersAreBuildWide(t *testing.T) {
	// The report prints "step 4 of 11" across the whole build, not per stage,
	// so numbering must not restart at a stage boundary.
	src := "FROM alpine AS a\nRUN one\nFROM alpine AS b\nRUN two\n"
	f := mustParse(t, src, nil)

	var got []int
	for _, st := range f.Stages {
		for _, s := range st.Steps {
			got = append(got, s.N)
		}
	}
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("step numbers = %v, want 1..%d contiguous", got, len(got))
		}
	}
}

// --- helpers -------------------------------------------------------------

func mustParse(t *testing.T, src string, args map[string]string) *File {
	t.Helper()
	f, err := Parse([]byte(src), ParseOptions{Path: "Dockerfile", BuildArgs: args})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return f
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func summarize(steps []Instruction) string {
	var b strings.Builder
	for _, s := range steps {
		b.WriteString("\n  ")
		b.WriteString(s.Cmd)
		b.WriteString(" @")
		b.WriteString(itoa(s.Line))
		b.WriteString("-")
		b.WriteString(itoa(s.EndLine))
	}
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
