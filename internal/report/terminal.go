package report

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
)

// Terminal writes the human report.
//
// The three shapes in the spec are deliberately not one template with fields
// blanked out. A build that broke gets a step table and a "why"; a build where
// caching was never possible gets neither, because a per-step diagnosis would be
// a lie; a first build gets static advice and a line telling the reader what
// happens next. Making them look alike would hide the distinction that matters
// most — whether the reader should go and read their Dockerfile at all.
func Terminal(w io.Writer, rep model.Report, o Options) error {
	t := &term{w: w, o: o}
	t.header(rep)

	switch rep.Verdict.Code {
	case model.VerdictCacheMisconfigured, model.VerdictCacheUnavailable:
		t.cacheImpossible(rep)
	case model.VerdictNoBaseline:
		t.firstRun(rep)
	default:
		t.diagnosis(rep)
	}
	return t.err
}

type term struct {
	w   io.Writer
	o   Options
	err error
}

func (t *term) printf(format string, args ...any) {
	if t.err != nil {
		return
	}
	_, t.err = fmt.Fprintf(t.w, format, args...)
}

func (t *term) line(s string) { t.printf("%s\n", s) }
func (t *term) blank()        { t.printf("\n") }

// header leads with cost, because "78.1s wasted" is what earns the next twenty
// lines of attention.
func (t *term) header(rep model.Report) {
	parts := []string{t.o.paint("dcd", bold)}
	if target := rep.Build.Target; target != "" {
		parts = append(parts, target)
	}
	if rep.Build.Platform != "" {
		parts = append(parts, rep.Build.Platform)
	}
	timing := humanMS(rep.Build.DurationMS)
	if rep.Build.WastedMS > 0 {
		timing += fmt.Sprintf(" (%s wasted)", t.o.paint(humanMS(rep.Build.WastedMS), boldRed))
	}
	parts = append(parts, "·", timing)
	t.line(strings.Join(parts, "  "))
	t.blank()
}

// verdictLine is the sentence the whole report exists to deliver, so it wraps
// with a hanging indent rather than running off the terminal.
func (t *term) verdictLine(rep model.Report) {
	glyph, st := verdictGlyph(rep.Verdict.Code)
	lines := wrap(rep.Verdict.Summary, t.o.width()-4)
	for i, l := range lines {
		if i == 0 {
			t.printf("  %s %s\n", t.o.paint(glyph, st), l)
			continue
		}
		t.printf("    %s\n", l)
	}
}

// --- case A: something broke ---------------------------------------------

func (t *term) diagnosis(rep model.Report) {
	t.verdictLine(rep)
	t.blank()

	if showStepTable(rep, t.o) {
		t.stepTable(rep)
		t.blank()
	}
	// The representative when there is one, and otherwise every diagnosis
	// finding. Tier 3 deliberately names no root — that is the point of the
	// tier — so keying the evidence block off RootCause alone would print an
	// unexplained miss with no evidence at all, which is the one thing dcd must
	// not do when it cannot explain something.
	if root, ok := findingByID(rep, rep.Verdict.RootCause); ok {
		t.why(root)
	} else {
		diagnosis, _ := advisory(rep)
		for _, f := range diagnosis {
			t.why(f)
		}
	}
	t.adviceBlock(rep, false)
	t.baselineFooter(rep)
}

// stepTable prints the per-step status, grouped by stage.
//
// The bold-MISS-versus-dim-miss distinction is the whole point of the table: it
// says "one problem, not seven" before a word is read. It is driven entirely by
// Step.Cause, which the diff engine computed — never re-derived from position
// here, because a root is not necessarily the first miss in its stage.
func (t *term) stepTable(rep model.Report) {
	textWidth := t.textWidth(rep)
	// A single unnamed stage gets no header: "(unnamed stage)" above every step
	// in a one-stage Dockerfile is a label with no information in it.
	labelStages := len(distinctStages(rep)) > 1 || rep.Steps[0].Stage != ""

	stage, started := "", false
	for _, s := range rep.Steps {
		if labelStages && (!started || s.Stage != stage) {
			stage, started = s.Stage, true
			t.printf("  %s\n", t.o.paint(stageLabel(stage), bold))
		}
		text := truncate(s.Text, textWidth)
		status, timing := t.statusCell(s)
		t.printf("    %2d  %-*s  %s%s\n", s.N, textWidth, text, status, timing)
	}
}

// statusCell renders one step's outcome plus its trailing time and marker.
func (t *term) statusCell(s model.Step) (status, timing string) {
	switch s.Status {
	case model.StatusCached:
		return t.o.paint("CACHED", dim), ""
	case model.StatusSkipped:
		return t.o.paint("  —   ", dim), ""
	}

	// A miss. Root causes shout; collateral whispers.
	label, st := "miss  ", dim
	marker := ""
	if s.Cause != nil && *s.Cause == model.CauseRoot {
		label, st = "MISS  ", boldRed
		marker = t.o.paint("   ← root cause", boldRed)
	}
	timing = fmt.Sprintf(" %7s", humanMS(s.DurationMS))
	if s.DurationMS == 0 {
		timing = fmt.Sprintf(" %7s", "")
	}
	return t.o.paint(label, st), timing + marker
}

// stepLineReserve is everything on a step line except the instruction text:
//
//	4 indent + 2 number + 2 gap + 2 gap + 6 status + 8 timing + 15 marker
//
// The marker is reserved on every line even though only a root carries one,
// because the alternative is a table whose columns move when the root moves.
const stepLineReserve = 39

// minTextWidth keeps the column readable on a narrow terminal rather than
// truncating instructions to nothing.
const minTextWidth = 20

// textWidth sizes the instruction column to the longest instruction that fits,
// so the status column lines up without a hard-coded guess at Dockerfile width.
func (t *term) textWidth(rep model.Report) int {
	longest := 0
	for _, s := range rep.Steps {
		if n := len([]rune(s.Text)); n > longest {
			longest = n
		}
	}
	budget := max(t.o.width()-stepLineReserve, minTextWidth)
	return min(max(longest, minTextWidth), budget)
}

func stageLabel(stage string) string {
	if stage == "" {
		return "(unnamed stage)"
	}
	return stage
}

func distinctStages(rep model.Report) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range rep.Steps {
		if !seen[s.Stage] {
			seen[s.Stage] = true
			out = append(out, s.Stage)
		}
	}
	return out
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}

// --- the "why" block -----------------------------------------------------

// why explains the one root the verdict points at, switching on the evidence
// kind. Each kind has its own shape because each answers a different question:
// a build arg wants before/after, a fileset wants the paths, a base digest
// wants "the tag is identical".
func (t *term) why(f model.Finding) {
	t.printf("  %s\n", t.o.paint(whyHeading(f), bold))

	// Whether the structured block already carries prose decides whether Detail
	// is printed after it. Printing both where the block explains itself is how
	// the same sentence ends up on screen twice.
	blockHasProse := false
	switch f.Evidence.Kind {
	case model.EvBuildArg:
		t.line("    instruction text is identical")
		t.printf("    build arg %s changed:  %s  →  %s\n",
			t.o.paint(f.Evidence.Key, bold), orUnset(f.Evidence.Before), orUnset(f.Evidence.After))
		t.blank()
		t.line("    An ARG participates in the cache key of every step after it is declared.")
		blockHasProse = true
	case model.EvFileset:
		t.filesetWhy(f)
		blockHasProse = f.Evidence.BuildOutputChanged > 0
	case model.EvBaseDigest:
		t.baseDigestWhy(f)
	case model.EvInstructionText:
		t.printf("    %s\n", f.Evidence.Key)
		if f.Evidence.Before != nil {
			t.printf("      was  %s\n", *f.Evidence.Before)
		}
		if f.Evidence.After != nil {
			t.printf("      now  %s\n", *f.Evidence.After)
		}
	case model.EvStatic:
		// Note is short technical evidence (a chain hash, an observation
		// value); Detail is the explanation. Both belong — the fallback below
		// prints Detail after a single blank line separates them.
		if f.Evidence.Note != "" {
			t.printf("    %s\n", f.Evidence.Note)
		}
	case model.EvCacheConfig:
		// No structured shape, so the prose *is* the evidence.
		t.wrapped(f.Detail, "    ")
		blockHasProse = true
	}

	if !blockHasProse {
		t.blank()
		t.wrapped(f.Detail, "    ")
	}
	if f.Fix != nil {
		t.fix(*f.Fix)
	}
	t.blank()
}

// whyHeading names the question this block answers. Tier 3's unexplained_miss
// gets its own wording: "why step 2 changed" asserts something dcd just said it
// cannot find, and a heading that quietly claims what the finding disputes is
// the kind of small dishonesty that erodes the bigger ones.
func whyHeading(f model.Finding) string {
	if f.Rule == "unexplained_miss" || f.Rule == "step_model_divergence" {
		if f.Location != nil && f.Location.Step > 0 {
			return fmt.Sprintf("Step %d", f.Location.Step)
		}
		return "Evidence"
	}
	if f.Location != nil && f.Location.Step > 0 {
		return fmt.Sprintf("Why step %d changed", f.Location.Step)
	}
	return "Why"
}

func (t *term) filesetWhy(f model.Finding) {
	ev := f.Evidence
	head := fmt.Sprintf("    %s", ev.Key)
	if ev.Changed > 0 && ev.Total > 0 {
		head += fmt.Sprintf("  —  %s of %s files changed", comma(ev.Changed), comma(ev.Total))
	} else if ev.Total > 0 {
		head += fmt.Sprintf("  —  %s files sent", comma(ev.Total))
	}
	t.line(head)
	t.blank()

	for _, fc := range ev.Files {
		t.line("      " + t.fileChangeLine(fc))
	}
	if ev.BuildOutputChanged > 0 {
		t.blank()
		t.printf("      %s of these are build artifacts that do not belong in the image.\n",
			t.o.paint(comma(ev.BuildOutputChanged), bold))
	}
}

// fileChangeLine right-aligns the count column, because scanning "308" against
// "3" is the whole point of the rollup and a ragged column defeats it.
func (t *term) fileChangeLine(fc model.FileChange) string {
	if fc.Count > 1 {
		line := fmt.Sprintf("%-26s %5s files", fc.Path, comma(fc.Count))
		if fc.BuildOutput {
			line += t.o.paint("    ← build output", yellow)
		}
		return line
	}

	detail := ""
	switch {
	case fc.Kind == model.ChangeAdded:
		detail = "added"
	case fc.Kind == model.ChangeRemoved:
		detail = "removed"
	case fc.Kind == model.ChangeMode:
		detail = fmt.Sprintf("mode %s → %s", fc.Before, fc.After)
	case fc.Before != "" || fc.After != "":
		detail = fmt.Sprintf("%s → %s", shortHash(fc.Before), shortHash(fc.After))
	}
	line := fmt.Sprintf("%-26s %5s file   %s", fc.Path, "1", detail)
	if fc.BuildOutput {
		line += t.o.paint("  ← build output", yellow)
	}
	return strings.TrimRight(line, " ")
}

func (t *term) baseDigestWhy(f model.Finding) {
	t.printf("    FROM %s\n", f.Evidence.Key)
	if f.Evidence.Before != nil {
		t.printf("      was  %s\n", shortHash(*f.Evidence.Before))
	}
	if f.Evidence.After != nil {
		t.printf("      now  %s\n", shortHash(*f.Evidence.After))
	}
}

// fix prints a structured patch. The label distinguishes the one designated
// auto-appliable case from everything else: appending lines to .dockerignore
// cannot break a build, and reordering instructions can, because you cannot know
// statically what a RUN reads.
func (t *term) fix(fx model.Fix) {
	t.blank()
	label := "Fix:"
	if !fx.Safe {
		label = "Suggested — review before applying:"
	}
	if fx.File != "" {
		label = fmt.Sprintf("%s  %s %s", strings.TrimSuffix(label, ":"), fixVerb(fx.Kind), fx.File)
	}
	t.printf("    %s\n", t.o.paint(label, bold))
	for _, l := range fx.Lines {
		t.printf("      %s\n", l)
	}
}

func fixVerb(k model.FixKind) string {
	switch k {
	case model.FixAppendLines:
		return "append to"
	case model.FixCreateFile:
		return "create"
	default:
		return "in"
	}
}

// --- case B: caching was never possible ----------------------------------

func (t *term) cacheImpossible(rep model.Report) {
	t.verdictLine(rep)
	t.blank()

	diagnosis, _ := advisory(rep)
	for _, f := range diagnosis {
		if f.Evidence.Before != nil && f.Evidence.Kind == model.EvCacheConfig {
			t.printf("    %s\n", t.o.paint(*f.Evidence.Before, bold))
			t.blank()
		}
		t.wrapped(f.Detail, "    ")
		if f.Fix != nil {
			t.fix(*f.Fix)
		}
		t.blank()
	}

	t.adviceBlock(rep, true)
	t.baselineFooter(rep)
}

// --- case C: first run ---------------------------------------------------

func (t *term) firstRun(rep model.Report) {
	t.verdictLine(rep)
	t.blank()
	t.adviceBlock(rep, false)
	t.line("  Run again to see what actually changed.")
}

// --- advice --------------------------------------------------------------

// adviceBlock prints the Tier 4 findings. After a Tier 0 verdict it is fenced
// off explicitly: confidently diagnosing instructions when the cache backend was
// misconfigured is the specific way this tool loses trust, so the fence says so
// rather than relying on the reader to infer it.
func (t *term) adviceBlock(rep model.Report, fenced bool) {
	_, advice := advisory(rep)
	if len(advice) == 0 {
		return
	}
	if fenced {
		t.line("  Everything below this line is advisory only; re-run after fixing the above")
		t.line("  for a real diagnosis.")
		t.blank()
		t.printf("  %s\n", t.o.paint(strings.Repeat("─", min(t.o.width()-4, 65)), dim))
	}
	t.printf("  %s\n", t.o.paint(pluralize(len(advice), "static finding", "static findings"), bold))
	t.blank()

	sorted := append([]model.Finding(nil), advice...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, f := range sorted {
		t.printf("    %-15s %s\n", adviceAnchor(f), f.Title)
		t.wrapped(f.Detail, "                    ")
		if f.Fix != nil && len(f.Fix.Lines) > 0 {
			for _, l := range f.Fix.Lines {
				t.printf("                    → %s\n", l)
			}
		}
		t.blank()
	}
}

func adviceAnchor(f model.Finding) string {
	if f.Location == nil || f.Location.File == "" {
		return "context"
	}
	if f.Location.Line > 0 {
		return fmt.Sprintf("%s:%d", f.Location.File, f.Location.Line)
	}
	return f.Location.File
}

// --- footer --------------------------------------------------------------

func (t *term) baselineFooter(rep model.Report) {
	if rep.Build.BaselineRun == nil {
		return
	}
	age := ""
	if rep.Build.BaselineAgeS != nil {
		age = " " + humanAge(*rep.Build.BaselineAgeS)
	}
	t.printf("  %s\n", t.o.paint(fmt.Sprintf("Compared against build%s (%s)",
		age, shortRun(*rep.Build.BaselineRun)), dim))
}

// The run id is printed whole. A ULID has no meaningful short form — its
// prefix is a timestamp and its suffix is random — and it is the identifier
// `dcd list` prints, so truncating it would break the one thing a reader wants
// to do next: find that record.
func shortRun(run string) string { return run }

// --- text wrapping -------------------------------------------------------

// wrapped prints prose at a fixed indent, wrapped to the terminal width. Detail
// text is written as one long sentence by the diff engine precisely so the
// renderer owns the line breaks.
func (t *term) wrapped(s, indent string) {
	for _, l := range wrap(s, t.o.width()-len([]rune(indent))) {
		t.printf("%s%s\n", indent, l)
	}
}

// wrap breaks a string into lines no wider than limit, splitting only on word
// boundaries. Shared between the verdict line (which prints its own first-line
// prefix) and wrapped (which prints every line at a fixed indent).
func wrap(s string, limit int) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	if limit < 20 {
		limit = 20
	}
	var lines []string
	line := ""
	for _, word := range strings.Fields(s) {
		switch {
		case line == "":
			line = word
		case len(line)+1+len(word) <= limit:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// comma renders an int with thousands separators, since the layouts that
// matter most here quote counts in the thousands ("313 of 1,847 files").
func comma(n int) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return string(out)
}

func orUnset(s *string) string {
	if s == nil || *s == "" {
		return "(unset)"
	}
	return *s
}
