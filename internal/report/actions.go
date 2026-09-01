package report

import (
	"fmt"
	"io"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
)

// GitHub Actions gets two channels with very different budgets, and using them
// interchangeably is what gets a tool switched off.
//
// Annotations cap at 10 per level per step, truncate hard, and appear inline on
// the diff — so they are for the root cause only. **Collateral steps get no
// annotation at all**: annotating seven downstream misses is precisely the noise
// that makes someone disable the integration, and it also burns the budget that
// the one useful annotation needed. The job summary has a 1MB budget and renders
// markdown, so the full report goes there.

// MaxAnnotations is the ceiling dcd imposes on itself, well under the platform's
// 10. Three annotations is already the most a reader will absorb inline, and
// leaving headroom means dcd never crowds out annotations from other steps.
const MaxAnnotations = 3

// Annotations writes GitHub Actions workflow commands for the root causes only.
func Annotations(w io.Writer, rep model.Report) error {
	roots := annotatable(rep)
	for i, f := range roots {
		if i >= MaxAnnotations {
			break
		}
		if _, err := fmt.Fprintln(w, annotationLine(f, rep)); err != nil {
			return err
		}
	}
	return nil
}

// annotatable selects the findings worth an inline annotation: the root causes,
// representative first, plus Tier 0-3 findings severe enough to act on.
//
// Severity Info is excluded (a mutable-base-tag-style observation, not a
// problem), but Warning is included alongside Error — which matters
// specifically for Tier 3. unexplained_miss is Warning, not Error, because it
// is a hypothesis rather than a certainty; excluding it here would mean the one
// case where a human most needs to go look — dcd found nothing wrong and the
// cache still missed — produces zero signal in CI, silently.
//
// Advisory findings (Tier 4) are excluded even when they are the only
// findings. On a first run dcd has nothing but static advice, and the
// temptation is to annotate it — but advisory output must never look like a
// build problem on the diff, and a first push is exactly when someone decides
// whether to keep the tool.
func annotatable(rep model.Report) []model.Finding {
	var out []model.Finding
	if root, ok := findingByID(rep, rep.Verdict.RootCause); ok && root.Tier < 4 {
		out = append(out, root)
	}
	for _, f := range rep.Findings {
		if f.Tier >= 4 || f.Severity == model.SeverityInfo {
			continue
		}
		if len(out) > 0 && f.ID == out[0].ID {
			continue
		}
		out = append(out, f)
	}
	return out
}

func annotationLine(f model.Finding, rep model.Report) string {
	level := "error"
	if f.Severity != model.SeverityError || f.Confidence == model.Advisory {
		level = "warning"
	}
	// no_baseline and cache_unavailable must never read as a build failure:
	// on a fresh branch there is no cache to have missed. Same reasoning as the
	// --fail-on-waste safeguard, applied to the annotation level.
	switch rep.Verdict.Code {
	case model.VerdictNoBaseline, model.VerdictCacheUnavailable:
		level = "notice"
	}

	var props []string
	if f.Location != nil && f.Location.File != "" {
		props = append(props, "file="+f.Location.File)
		if f.Location.Line > 0 {
			props = append(props, fmt.Sprintf("line=%d", f.Location.Line))
		}
	}
	props = append(props, "title=dcd: "+sanitizeProp(f.Title))

	message := f.Detail
	if f.Impact.WastedMS > 0 {
		message += fmt.Sprintf(" (%s wasted)", humanMS(f.Impact.WastedMS))
	}
	return fmt.Sprintf("::%s %s::%s", level, strings.Join(props, ","), sanitizeMessage(message))
}

// sanitizeMessage escapes the characters that terminate a workflow command.
// An unescaped newline in a RUN instruction would truncate the annotation at
// that point and leave the rest as raw log output.
func sanitizeMessage(s string) string {
	s = strings.ReplaceAll(s, "%", "%25")
	s = strings.ReplaceAll(s, "\r", "%0D")
	s = strings.ReplaceAll(s, "\n", "%0A")
	return s
}

// sanitizeProp additionally escapes the property delimiters.
func sanitizeProp(s string) string {
	s = sanitizeMessage(s)
	s = strings.ReplaceAll(s, ":", "%3A")
	s = strings.ReplaceAll(s, ",", "%2C")
	return s
}

// Summary writes the markdown job summary — the primary channel, since it
// renders tables and is not truncated.
func Summary(w io.Writer, rep model.Report) error {
	s := &md{w: w}

	s.printf("### %s %s\n\n", summaryGlyph(rep), summaryHeadline(rep))
	s.printf("%s\n\n", rep.Verdict.Summary)

	if root, ok := findingByID(rep, rep.Verdict.RootCause); ok {
		s.printf("**Root cause:** %s\n\n", root.Title)
		s.printf("%s\n\n", root.Detail)
		s.evidence(root)
		s.fix(root)
	}

	diagnosis, advice := advisory(rep)
	if len(diagnosis) > 1 {
		s.printf("### Findings\n\n")
		s.printf("| tier | severity | step | finding |\n|---|---|---|---|\n")
		for _, f := range diagnosis {
			s.printf("| %d | %s | %s | %s |\n", f.Tier, f.Severity, stepCell(f), f.Title)
		}
		s.printf("\n")
	}
	if len(rep.Steps) > 0 && showStepTable(rep, Options{}) {
		s.stepTable(rep)
	}
	if len(advice) > 0 {
		s.printf("<details><summary>%s</summary>\n\n",
			pluralize(len(advice), "static finding", "static findings"))
		for _, f := range advice {
			s.printf("- **%s** — %s\n", f.Title, f.Detail)
		}
		s.printf("\n</details>\n")
	}
	return s.err
}

func summaryGlyph(rep model.Report) string {
	switch rep.Verdict.Code {
	case model.VerdictFullyCached:
		return "✅"
	case model.VerdictCacheInvalidated:
		return "⏱"
	case model.VerdictCacheMisconfigured, model.VerdictCacheUnavailable:
		return "⚠️"
	case model.VerdictNoBaseline:
		return "ℹ️"
	default:
		return "❓"
	}
}

// summaryHeadline leads with the number, because the summary is skimmed from a
// collapsed list of job steps and the wasted time is what makes someone open it.
func summaryHeadline(rep model.Report) string {
	if rep.Build.WastedMS > 0 {
		return fmt.Sprintf("%s wasted", humanMS(rep.Build.WastedMS))
	}
	switch rep.Verdict.Code {
	case model.VerdictFullyCached:
		return "Cache fully hit"
	case model.VerdictNoBaseline:
		return "First build recorded"
	default:
		return "dcd cache report"
	}
}

func stepCell(f model.Finding) string {
	if f.Location == nil || f.Location.Step == 0 {
		return "—"
	}
	return fmt.Sprint(f.Location.Step)
}

type md struct {
	w   io.Writer
	err error
}

func (m *md) printf(format string, args ...any) {
	if m.err != nil {
		return
	}
	_, m.err = fmt.Fprintf(m.w, format, args...)
}

func (m *md) evidence(f model.Finding) {
	switch f.Evidence.Kind {
	case model.EvBuildArg:
		m.printf("| build arg | before | after |\n|---|---|---|\n| `%s` | `%s` | `%s` |\n\n",
			f.Evidence.Key, orUnset(f.Evidence.Before), orUnset(f.Evidence.After))
	case model.EvBaseDigest:
		m.printf("| ref | was | now |\n|---|---|---|\n| `%s` | `%s` | `%s` |\n\n",
			f.Evidence.Key, orUnset(f.Evidence.Before), orUnset(f.Evidence.After))
	case model.EvFileset:
		if len(f.Evidence.Files) == 0 {
			return
		}
		m.printf("| path | change | |\n|---|---|---|\n")
		for _, fc := range f.Evidence.Files {
			marker := ""
			if fc.BuildOutput {
				marker = "build output"
			}
			m.printf("| `%s` | %s | %s |\n", fc.Path, changeCell(fc), marker)
		}
		m.printf("\n")
	}
}

func changeCell(fc model.FileChange) string {
	if fc.Count > 1 {
		return pluralize(fc.Count, "file", "files")
	}
	return string(fc.Kind)
}

func (m *md) fix(f model.Finding) {
	if f.Fix == nil || len(f.Fix.Lines) == 0 {
		return
	}
	label := "Fix"
	if !f.Fix.Safe {
		label = "Suggested fix (review before applying)"
	}
	m.printf("**%s**\n\n```\n%s\n```\n\n", label, strings.Join(f.Fix.Lines, "\n"))
}

func (m *md) stepTable(rep model.Report) {
	m.printf("<details><summary>Step detail</summary>\n\n")
	m.printf("| # | stage | instruction | status | time |\n|---|---|---|---|---|\n")
	for _, s := range rep.Steps {
		status := string(s.Status)
		if s.Cause != nil && *s.Cause == model.CauseRoot {
			status = "**MISS (root)**"
		} else if s.Status == model.StatusMiss {
			status = "miss"
		}
		m.printf("| %d | %s | `%s` | %s | %s |\n",
			s.N, stageLabel(s.Stage), s.Text, status, humanMS(s.DurationMS))
	}
	m.printf("\n</details>\n\n")
}
