package rules

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
)

func init() { Register(dockerignoreGap{}) }

// dockerignoreGap is rule 2: no .dockerignore at all, or one that omits the
// build-output directories for the detected ecosystem. It reads only
// ContextSummary — the Present/Sent pair on each build-output DirStat is
// exactly "is this already ignored", so there is nothing to match here, only
// numbers to read.
type dockerignoreGap struct{}

func (dockerignoreGap) Name() string { return "dockerignore_gap" }

func (dockerignoreGap) Check(in Input) []model.Finding {
	if len(in.Ecosystems) == 0 {
		return nil
	}
	gaps := sentBuildOutputDirs(in)
	if len(gaps) == 0 {
		return nil
	}

	if !in.Context.HasDockerignore {
		return []model.Finding{noDockerignoreFinding(in, gaps)}
	}
	return []model.Finding{dockerignoreGapFinding(in, gaps)}
}

// sentBuildOutputDirs returns every build-output directory the ecosystem
// detector knows about that is present and still being sent, sorted by path
// so output is deterministic.
func sentBuildOutputDirs(in Input) []string {
	outputs := map[string]bool{}
	for _, eco := range in.Ecosystems {
		for _, o := range eco.Outputs {
			outputs[strings.Trim(o, "/")] = true
		}
	}

	var gaps []string
	for path, d := range in.Context.Dirs {
		if outputs[lastElement(path)] && d.SentFiles > 0 {
			gaps = append(gaps, path)
		}
	}
	sort.Strings(gaps)
	return gaps
}

func lastElement(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func noDockerignoreFinding(in Input, gaps []string) model.Finding {
	total := 0
	var files []model.FileChange
	for _, dir := range gaps {
		d := in.Context.Dirs[dir]
		total += d.SentFiles
		files = append(files, model.FileChange{Path: dir + "/", Kind: model.ChangeAdded, Count: d.SentFiles, BuildOutput: true})
	}

	// Safe: true is the rule's own intent — appending ignore patterns cannot
	// break a build, unlike every other Tier 4 fix here. rules.Run currently
	// forces every Fix.Safe to false regardless, so this has no effect yet;
	// it is set anyway so the one deliberate exception in the spec is not
	// lost if that blanket override is ever narrowed.
	fix := &model.Fix{Kind: model.FixCreateFile, File: dockerignorePath(in), Lines: append([]string{}, gaps...), Safe: true}
	for i := range fix.Lines {
		fix.Lines[i] += "/"
	}

	return model.Finding{
		Rule:     "dockerignore_gap",
		Tier:     4,
		Severity: model.SeverityWarning,
		Title:    fmt.Sprintf("No .dockerignore — %d build-output files are being sent", total),
		Detail: fmt.Sprintf(
			"This context has no .dockerignore. %s %s being sent to the daemon on every build, "+
				"which is both slow and a guaranteed cache bust the moment any of it changes.",
			strings.Join(gaps, ", "), plural(len(gaps), "is", "are")),
		Location: &model.Location{File: in.Context.Dockerfile},
		Evidence: model.Evidence{Kind: model.EvFileset, Files: files, Changed: total, Total: in.Context.SentFiles},
		Fix:      fix,
	}
}

func dockerignoreGapFinding(in Input, gaps []string) model.Finding {
	total := 0
	var files []model.FileChange
	for _, dir := range gaps {
		d := in.Context.Dirs[dir]
		total += d.SentFiles
		files = append(files, model.FileChange{Path: dir + "/", Kind: model.ChangeAdded, Count: d.SentFiles, BuildOutput: true})
	}

	// See noDockerignoreFinding: Safe: true is the rule's intent even though
	// rules.Run currently overrides it uniformly.
	fix := &model.Fix{Kind: model.FixAppendLines, File: dockerignorePath(in), Lines: append([]string{}, gaps...), Safe: true}
	for i := range fix.Lines {
		fix.Lines[i] += "/"
	}

	covers := "it"
	if len(in.Context.DockerignoreLines) > 0 {
		covers = fmt.Sprintf("it covers %s", strings.Join(in.Context.DockerignoreLines[:min(3, len(in.Context.DockerignoreLines))], ", "))
	}

	return model.Finding{
		Rule:     "dockerignore_gap",
		Tier:     4,
		Severity: model.SeverityWarning,
		Title:    fmt.Sprintf("%s misses %d build-output dir%s", in.Context.DockerignorePath, len(gaps), plural(len(gaps), "", "s")),
		Detail: fmt.Sprintf(
			"You have a .dockerignore (%s), but %s but not %s. %d files are being sent that shouldn't be.",
			in.Context.DockerignorePath, covers, strings.Join(gaps, ", "), total),
		Location: &model.Location{File: in.Context.Dockerfile},
		Evidence: model.Evidence{Kind: model.EvFileset, Files: files, Changed: total, Total: in.Context.SentFiles},
		Fix:      fix,
	}
}

func dockerignorePath(in Input) string {
	if in.Context.DockerignorePath != "" {
		return in.Context.DockerignorePath
	}
	return ".dockerignore"
}

func plural(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
