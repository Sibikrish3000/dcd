// Package report renders a model.Report. Terminal, JSON and GitHub Actions.
//
// Renderers format; they do not diagnose. A renderer may group, sort, colour,
// truncate and phrase. It may not sum a duration, decide what is collateral,
// pick a representative root, or classify anything — those are diagnosis, and a
// renderer that does them is a second diagnosis engine that will eventually
// disagree with the first. The --json consumer is the one who notices, because
// theirs is the number nobody eyeballed.
//
// The package's import list is the enforcement: model and nothing else. Without
// dockerfile, rules, buildctx or invoke, there is nothing here to diagnose
// with.
package report

import (
	"fmt"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
)

// Options is the presentation choices a caller owns.
type Options struct {
	// Color enables ANSI styling. The caller decides — a TTY check and NO_COLOR
	// are environment questions, not rendering ones.
	Color bool
	// Verbose shows the step table even when nothing broke.
	Verbose bool
	// Width is the terminal width for column layout; zero means the default.
	Width int
}

const defaultWidth = 80

func (o Options) width() int {
	if o.Width > 0 {
		return o.Width
	}
	return defaultWidth
}

// --- styling -------------------------------------------------------------

type style string

const (
	reset     style = "\x1b[0m"
	bold      style = "\x1b[1m"
	dim       style = "\x1b[2m"
	red       style = "\x1b[31m"
	boldRed   style = "\x1b[1;31m"
	green     style = "\x1b[32m"
	yellow    style = "\x1b[33m"
	cyan      style = "\x1b[36m"
	styleNone style = ""
)

func (o Options) paint(s string, st style) string {
	if !o.Color || st == styleNone {
		return s
	}
	return string(st) + s + string(reset)
}

// --- shared formatting ---------------------------------------------------

// humanMS is dcd's one duration format, so the terminal, the summary and the
// annotation cannot drift apart in how they say the same number.
func humanMS(ms int64) string {
	switch {
	case ms <= 0:
		return "0s"
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 600_000:
		// Seconds well past a minute, matching the spec's "94.2s". A build
		// that took 94 seconds is compared against one that took 78, and
		// "1m34s vs 1m18s" makes that arithmetic harder for no gain.
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		return fmt.Sprintf("%dm%02ds", ms/60_000, (ms%60_000)/1000)
	}
}

// humanAge renders a baseline age. Coarse on purpose: "3 hours ago" is the
// useful precision for deciding whether a cache should still have been warm.
func humanAge(seconds int64) string {
	switch {
	case seconds < 90:
		return "just now"
	case seconds < 90*60:
		return fmt.Sprintf("%d minutes ago", seconds/60)
	case seconds < 36*3600:
		return fmt.Sprintf("%d hours ago", seconds/3600)
	default:
		return fmt.Sprintf("%d days ago", seconds/(24*3600))
	}
}

func shortHash(h string) string {
	h = strings.TrimPrefix(h, "sha256:")
	if len(h) > 8 {
		return h[:8] + "…"
	}
	return h
}

// verdictGlyph is the one-character signal that carries the shape of the report
// before any word is read.
func verdictGlyph(code model.VerdictCode) (string, style) {
	switch code {
	case model.VerdictFullyCached:
		return "✓", green
	case model.VerdictCacheInvalidated:
		return "✗", red
	case model.VerdictCacheMisconfigured, model.VerdictCacheUnavailable:
		return "⚠", yellow
	case model.VerdictNoBaseline:
		return "ℹ", cyan
	case model.VerdictUnexplainedMiss:
		return "?", yellow
	default:
		return "·", styleNone
	}
}

// findingByID resolves Verdict.RootCause, which is a pointer into findings[]
// rather than the answer itself.
func findingByID(rep model.Report, id *string) (model.Finding, bool) {
	if id == nil {
		return model.Finding{}, false
	}
	for _, f := range rep.Findings {
		if f.ID == *id {
			return f, true
		}
	}
	return model.Finding{}, false
}

// advisory splits Tier 4 findings from the diagnosis. The tier is the
// discriminator, not the confidence: rules.Run forces Advisory on every Tier 4
// finding, but a Tier 3 hypothesis is also non-certain and belongs above the
// line.
func advisory(rep model.Report) (diagnosis, advice []model.Finding) {
	for _, f := range rep.Findings {
		if f.Tier >= 4 {
			advice = append(advice, f)
			continue
		}
		diagnosis = append(diagnosis, f)
	}
	return diagnosis, advice
}

// showStepTable decides whether a per-step table belongs in this report.
//
// It is deliberately not "always": for a Tier 0 verdict the spec is explicit
// that there must be no step table, because every step missed for one
// environment reason and a per-step diagnosis would be a lie dressed as detail.
func showStepTable(rep model.Report, o Options) bool {
	if len(rep.Steps) == 0 {
		return false
	}
	switch rep.Verdict.Code {
	case model.VerdictCacheInvalidated, model.VerdictUnexplainedMiss:
		return true
	case model.VerdictCacheMisconfigured, model.VerdictCacheUnavailable:
		// Even --verbose does not draw it: the table would invite exactly the
		// per-step reading the verdict just said is unavailable.
		return false
	default:
		return o.Verbose
	}
}

func pluralize(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
