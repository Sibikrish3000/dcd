package report

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sibikrish3000/dcd/internal/model"
)

var update = flag.Bool("update", false, "regenerate golden files")

// Golden files, per the project's discipline for anything rendered. Regenerate
// with `go test ./internal/report -update` and read the diff; never hand-edit
// one, because a hand-edit is a test written to match a bug.

func TestGolden(t *testing.T) {
	for _, fx := range fixtures() {
		t.Run(fx.name, func(t *testing.T) {
			var terminal, jsonOut, annotations, summary bytes.Buffer

			if err := Terminal(&terminal, fx.rep, Options{}); err != nil {
				t.Fatalf("Terminal: %v", err)
			}
			if err := JSON(&jsonOut, fx.rep); err != nil {
				t.Fatalf("JSON: %v", err)
			}
			if err := Annotations(&annotations, fx.rep); err != nil {
				t.Fatalf("Annotations: %v", err)
			}
			if err := Summary(&summary, fx.rep); err != nil {
				t.Fatalf("Summary: %v", err)
			}

			checkGolden(t, fx.name+".txt", terminal.String())
			checkGolden(t, fx.name+".json", jsonOut.String())
			checkGolden(t, fx.name+".annotations", annotations.String())
			checkGolden(t, fx.name+".md", summary.String())
		})
	}
}

// TestVerboseGolden pins the -v view, which differs only where the step table
// would otherwise be suppressed.
func TestVerboseGolden(t *testing.T) {
	for _, name := range []string{"fully_cached", "case_b_modemin"} {
		rep := fixtureByName(t, name)
		var buf bytes.Buffer
		if err := Terminal(&buf, rep, Options{Verbose: true}); err != nil {
			t.Fatalf("Terminal: %v", err)
		}
		checkGolden(t, name+".verbose.txt", buf.String())
	}
}

// TestColorGolden pins the ANSI output for one fixture. The bold-MISS versus
// dim-miss distinction is the thing colour exists to carry, so it is worth a
// byte-exact test rather than trusting it by eye.
func TestColorGolden(t *testing.T) {
	var buf bytes.Buffer
	if err := Terminal(&buf, caseABust(), Options{Color: true}); err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	checkGolden(t, "case_a_bust.color.txt", buf.String())
}

// TestRenderersTrustTheReportRatherThanRecomputing is the mechanical guard on
// the rule that renderers format and do not diagnose.
//
// The Report handed in is deliberately self-inconsistent: WastedMS does not
// match the steps' durations, the root cause is attached to the *last* miss
// rather than the first, and the summary states counts that contradict the step
// list. A renderer that recomputed any of it would produce the internally
// consistent answer — and would then disagree with the --json output, which is
// the one number nobody eyeballs.
func TestRenderersTrustTheReportRatherThanRecomputing(t *testing.T) {
	rep := model.Report{
		Schema: model.SchemaVersion,
		Build: model.Build{
			// Steps below sum to 30000ms of misses. This says otherwise.
			DurationMS: 5, WastedMS: 999999,
		},
		Verdict: model.Verdict{
			Code: model.VerdictCacheInvalidated, Tier: 2, Confidence: model.Certain,
			// Contradicts the step list entirely, on purpose.
			Summary:   "Cache broke at step 999 of 1 steps — 42 later steps rebuilt as a result.",
			RootCause: ptr("f_01"), Roots: 7,
		},
		Findings: []model.Finding{{
			ID: "f_01", Rule: "cache_invalidated", Tier: 2,
			Severity: model.SeverityError, Confidence: model.Certain,
			Title:    "the stated root",
			Detail:   "detail as written",
			Location: &model.Location{File: "Dockerfile", Line: 3, Stage: "s", Step: 3},
			Evidence: model.Evidence{Kind: model.EvInstructionText, Key: "RUN"},
			// Also inconsistent with the steps.
			Impact: model.Impact{Steps: []int{111}, WastedMS: 888888},
		}},
		Steps: []model.Step{
			// The first miss is step 2, but step 3 is the declared root.
			{N: 1, Stage: "s", Instruction: "FROM", Text: "FROM alpine", Status: model.StatusCached},
			{N: 2, Stage: "s", Instruction: "RUN", Text: "RUN first-miss", Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 20000},
			{N: 3, Stage: "s", Instruction: "RUN", Text: "RUN declared-root", Status: model.StatusMiss, Cause: cause(model.CauseRoot), DurationMS: 10000},
		},
	}

	var terminal, summary, jsonOut bytes.Buffer
	if err := Terminal(&terminal, rep, Options{}); err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	if err := Summary(&summary, rep); err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if err := JSON(&jsonOut, rep); err != nil {
		t.Fatalf("JSON: %v", err)
	}

	for _, tc := range []struct {
		what, out string
	}{
		{"terminal", terminal.String()},
		{"summary", summary.String()},
	} {
		// The stated waste, not the sum of the steps.
		if !strings.Contains(tc.out, "16m39s") {
			t.Errorf("%s does not print the stated WastedMS of 999999ms; it recomputed:\n%s",
				tc.what, tc.out)
		}
		if strings.Contains(tc.out, "30.0s") {
			t.Errorf("%s printed the sum of the step durations, so it recomputed waste:\n%s",
				tc.what, tc.out)
		}
		// The stated summary, verbatim.
		if !strings.Contains(tc.out, "step 999 of 1 steps") {
			t.Errorf("%s rewrote Verdict.Summary rather than printing it:\n%s", tc.what, tc.out)
		}
	}

	// The declared root is step 3, not the first miss. A renderer that picked
	// by position would mark step 2.
	rootLine := lineContaining(t, terminal.String(), "declared-root")
	if !strings.Contains(rootLine, "MISS") || !strings.Contains(rootLine, "root cause") {
		t.Errorf("the declared root is not marked as the root: %q", rootLine)
	}
	firstMissLine := lineContaining(t, terminal.String(), "first-miss")
	if strings.Contains(firstMissLine, "MISS") || strings.Contains(firstMissLine, "root cause") {
		t.Errorf("the first miss was marked as the root, so cause was re-derived from "+
			"position: %q", firstMissLine)
	}

	// And JSON is a faithful round-trip of the same contradictions.
	var back model.Report
	if err := json.Unmarshal(jsonOut.Bytes(), &back); err != nil {
		t.Fatalf("JSON output does not decode: %v", err)
	}
	if back.Build.WastedMS != 999999 || back.Verdict.Roots != 7 {
		t.Errorf("JSON altered the report: WastedMS=%d Roots=%d", back.Build.WastedMS, back.Verdict.Roots)
	}
	if back.Verdict.Summary != rep.Verdict.Summary {
		t.Errorf("JSON rewrote the summary: %q", back.Verdict.Summary)
	}
}

// TestJSONAlwaysEmitsArrays. `"findings": null` and `"findings": []` are the
// same to a Go decoder and very much not the same to `jq '.findings | length'`
// or to any consumer that iterates without a nil guard.
func TestJSONAlwaysEmitsArrays(t *testing.T) {
	var buf bytes.Buffer
	if err := JSON(&buf, model.Report{Schema: model.SchemaVersion}); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	out := buf.String()
	for _, key := range []string{`"findings": []`, `"steps": []`, `"bases": []`} {
		if !strings.Contains(out, key) {
			t.Errorf("empty report is missing %s:\n%s", key, out)
		}
	}
	if strings.Contains(out, "null") && !strings.Contains(out, `"root_cause": null`) {
		t.Errorf("unexpected null in the payload:\n%s", out)
	}
}

// TestCollateralStepsGetNoAnnotation is the rule that keeps the integration
// switched on. Annotations cap at 10 per level and appear inline on the diff;
// annotating five downstream misses is the noise that gets a tool disabled, and
// it burns the budget the one useful annotation needed.
func TestCollateralStepsGetNoAnnotation(t *testing.T) {
	var buf bytes.Buffer
	if err := Annotations(&buf, caseABust()); err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	lines := nonEmptyLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("got %d annotations, want 1 (the root cause only):\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "line=11") {
		t.Errorf("annotation does not point at the root's line: %q", lines[0])
	}
	// Every collateral step's line number must be absent.
	for _, collateral := range []string{"line=12", "line=13", "line=16", "line=17"} {
		if strings.Contains(buf.String(), collateral) {
			t.Errorf("a collateral step was annotated (%s):\n%s", collateral, buf.String())
		}
	}
}

// TestAnnotationsAreCapped. dcd caps itself well below the platform limit, so it
// never crowds out annotations from other steps in the same job.
func TestAnnotationsAreCapped(t *testing.T) {
	rep := caseABust()
	for i := 2; i <= 8; i++ {
		f := rep.Findings[0]
		f.ID = "f_0" + string(rune('0'+i))
		rep.Findings = append(rep.Findings, f)
	}
	var buf bytes.Buffer
	if err := Annotations(&buf, rep); err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	if n := len(nonEmptyLines(buf.String())); n > MaxAnnotations {
		t.Errorf("emitted %d annotations, want at most %d", n, MaxAnnotations)
	}
}

// TestInfoSeverityFindingsAreNeverAnnotated is what distinguishes annotatable's
// filter from a bare "Tier < 4" check: severity Info means an observation, not
// a problem — step_model_divergence (Tier 3) is the concrete case, and a mutable
// base tag would be another if it were ever emitted below Tier 4. Annotating an
// observation on the diff reads as a build failure nobody caused.
func TestInfoSeverityFindingsAreNeverAnnotated(t *testing.T) {
	rep := unexplained()
	rep.Findings = append(rep.Findings, model.Finding{
		ID: "f_02", Rule: "step_model_divergence", Tier: 3,
		Severity: model.SeverityInfo, Confidence: model.Likely,
		Title:    "dcd could not match step 5 in stage builder to a build step",
		Location: &model.Location{File: "Dockerfile", Line: 5, Stage: "builder", Step: 5},
		Evidence: model.Evidence{Kind: model.EvStatic, Key: "observation"},
	})

	var buf bytes.Buffer
	if err := Annotations(&buf, rep); err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	if strings.Contains(buf.String(), "step_model_divergence") || strings.Contains(buf.String(), "line=5") {
		t.Errorf("an Info-severity finding was annotated:\n%s", buf.String())
	}
}

// TestAFirstRunIsNeverAnErrorAnnotation. On a new branch there is no baseline
// and no restored cache. An error annotation there reads as a build problem the
// author caused, on the push where they decide whether to keep the tool.
func TestAFirstRunIsNeverAnErrorAnnotation(t *testing.T) {
	for _, name := range []string{"case_c_firstrun", "case_b_modemin"} {
		rep := fixtureByName(t, name)
		if name == "case_b_modemin" {
			rep.Verdict.Code = model.VerdictCacheUnavailable
		}
		var buf bytes.Buffer
		if err := Annotations(&buf, rep); err != nil {
			t.Fatalf("Annotations: %v", err)
		}
		if strings.Contains(buf.String(), "::error") {
			t.Errorf("%s produced an error annotation:\n%s", name, buf.String())
		}
	}
}

// TestAdvisoryFindingsAreNeverAnnotated: Tier 4 must never fail CI, and an
// inline annotation on the diff is how it would start to look like it does.
func TestAdvisoryFindingsAreNeverAnnotated(t *testing.T) {
	var buf bytes.Buffer
	if err := Annotations(&buf, caseCFirstRun()); err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	if strings.TrimSpace(buf.String()) != "" {
		t.Errorf("a first run with only advisory findings produced annotations:\n%s", buf.String())
	}
}

// TestAnnotationMessagesAreEscaped. A newline in a RUN instruction would
// otherwise terminate the workflow command and dump the rest into the raw log.
func TestAnnotationMessagesAreEscaped(t *testing.T) {
	rep := caseABust()
	rep.Findings[0].Detail = "line one\nline two\r100% done"
	rep.Findings[0].Title = "a title with, a comma: and a colon"

	var buf bytes.Buffer
	if err := Annotations(&buf, rep); err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	out := buf.String()
	if strings.Count(out, "\n") != 1 {
		t.Errorf("the annotation spans multiple lines:\n%q", out)
	}
	for _, want := range []string{"%0A", "%0D", "%25", "%2C", "%3A"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing escape %s in:\n%q", want, out)
		}
	}
}

// TestNoStepTableWhenCachingWasImpossible. The spec is explicit: a per-step
// diagnosis after a Tier 0 verdict would be a lie dressed as detail, so the
// table is withheld even under --verbose.
func TestNoStepTableWhenCachingWasImpossible(t *testing.T) {
	for _, o := range []Options{{}, {Verbose: true}} {
		var buf bytes.Buffer
		if err := Terminal(&buf, caseBModeMin(), o); err != nil {
			t.Fatalf("Terminal: %v", err)
		}
		// Structural, not textual. A substring check for "miss" matches the
		// prose ("a step missing says nothing about the Dockerfile") and the
		// fix lines quote the instructions, so only the row *shape* is
		// evidence that a table was drawn.
		if row, found := firstStepRow(buf.String()); found {
			t.Errorf("verbose=%v drew a step table after a Tier 0 verdict: %q\n%s",
				o.Verbose, row, buf.String())
		}
		if !strings.Contains(buf.String(), "advisory only") {
			t.Errorf("verbose=%v: the advice is not fenced off:\n%s", o.Verbose, buf.String())
		}
	}
}

// TestTheStepRowDetectorActuallyDetects. firstStepRow is the discriminator two
// tests rely on, so it needs its own proof: a test whose helper silently matches
// nothing passes for the wrong reason, which is the same failure as a mutation
// that is not a mutation.
func TestTheStepRowDetectorActuallyDetects(t *testing.T) {
	var buf bytes.Buffer
	if err := Terminal(&buf, caseABust(), Options{}); err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	row, found := firstStepRow(buf.String())
	if !found {
		t.Fatalf("firstStepRow found no row in a report that certainly has one:\n%s", buf.String())
	}
	if !strings.Contains(row, "FROM node:20") {
		t.Errorf("first row = %q, want step 1", row)
	}
}

// TestFullyCachedIsQuiet. The tool's whole job on that run is to say "nothing
// wasted" and get out of the way.
func TestFullyCachedIsQuiet(t *testing.T) {
	var buf bytes.Buffer
	if err := Terminal(&buf, fullyCached(), Options{}); err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	if n := len(nonEmptyLines(buf.String())); n > 3 {
		t.Errorf("a fully cached build printed %d lines:\n%s", n, buf.String())
	}
	if strings.Contains(buf.String(), "wasted") {
		t.Errorf("a fully cached build mentions waste:\n%s", buf.String())
	}
}

// TestLongInstructionsDoNotWrapTheTable. A 200-character RUN must not push the
// status column off the line, because the aligned column is what makes the
// table scannable.
func TestLongInstructionsDoNotWrapTheTable(t *testing.T) {
	rep := caseABust()
	rep.Steps[3].Text = "RUN " + strings.Repeat("npm-install-something-long ", 12)

	var buf bytes.Buffer
	if err := Terminal(&buf, rep, Options{Width: 100}); err != nil {
		t.Fatalf("Terminal: %v", err)
	}
	for _, line := range nonEmptyLines(buf.String()) {
		if !strings.Contains(line, "MISS") && !strings.Contains(line, "miss") &&
			!strings.Contains(line, "CACHED") {
			continue
		}
		if n := len([]rune(line)); n > 100 {
			t.Errorf("step line is %d runes wide, want <= 100: %q", n, line)
		}
	}
}

// --- helpers -------------------------------------------------------------

func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("write golden: %v", err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s (run with -update): %v", name, err)
	}
	if got != string(want) {
		t.Errorf("%s does not match the golden.\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func fixtureByName(t *testing.T, name string) model.Report {
	t.Helper()
	for _, fx := range fixtures() {
		if fx.name == name {
			return fx.rep
		}
	}
	t.Fatalf("no fixture named %q", name)
	return model.Report{}
}

// stepRow matches the step table's row shape: indent, step number, two spaces.
// Nothing else the renderer emits starts that way, and matching on shape rather
// than on any word keeps the check independent of the prose.
var stepRow = regexp.MustCompile(`^ {4}\s?\d+ {2}\S`)

func firstStepRow(out string) (string, bool) {
	for _, l := range strings.Split(out, "\n") {
		if stepRow.MatchString(l) {
			return l, true
		}
	}
	return "", false
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func lineContaining(t *testing.T, s, needle string) string {
	t.Helper()
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, needle) {
			return l
		}
	}
	t.Fatalf("no line containing %q in:\n%s", needle, s)
	return ""
}
