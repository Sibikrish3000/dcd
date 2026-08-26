package rules

import (
	"fmt"
	"strings"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/model"
)

func init() { Register(unpinnedPackageInstall{}) }

// unpinnedPackageInstall is rule 4: apt-get install / apk add / pip install
// without a version constraint, an apt-get update split into its own RUN from
// the install (the classic stale-index bug), and a missing
// --no-install-recommends.
//
// Matching is deliberately conservative: every check here is a substring or
// simple-token heuristic over one RUN's normalized text, not a shell parser,
// and it is built to under-fire rather than over-fire. The one exclusion that
// matters most is `pip install -r requirements.txt`, which delegates pinning
// to the requirements file — a legitimate, encouraged pattern — and must
// never be flagged as an unpinned install itself.
type unpinnedPackageInstall struct{}

func (unpinnedPackageInstall) Name() string { return "unpinned_package_install" }

func (unpinnedPackageInstall) Check(in Input) []model.Finding {
	if in.Dockerfile == nil {
		return nil
	}
	var out []model.Finding
	for _, st := range in.Dockerfile.Stages {
		var lastUpdate *dockerfile.Instruction
		for i := range st.Steps {
			ins := &st.Steps[i]
			if ins.Cmd != "RUN" {
				continue
			}
			for _, sub := range splitCommands(ins.Text) {
				sub = strings.TrimSpace(sub)
				switch {
				case isAptUpdateOnly(sub):
					lastUpdate = ins
				case isAptInstall(sub):
					out = append(out, aptFindings(in, st.Name, ins, sub, lastUpdate)...)
				case isApkAdd(sub):
					if f := apkFinding(in, st.Name, ins, sub); f != nil {
						out = append(out, *f)
					}
				case isPipInstall(sub):
					if f := pipFinding(in, st.Name, ins, sub); f != nil {
						out = append(out, *f)
					}
				}
			}
		}
	}
	return out
}

// splitCommands breaks a RUN's shell text on && and ; at the top level.
//
// It takes ins.Text (the instruction as written) rather than ins.Norm: Norm is
// JSON-quoted for hashing — `RUN "apt-get update && apt-get install curl"` —
// and stripping that quoting back off reliably (distinguishing the literal
// leading `RUN "` from a real shell token) is exactly the kind of fragile
// text surgery this heuristic is trying to avoid elsewhere. Text has no such
// wrapping. The cost is that ARG substitutions are invisible here — a
// package name hidden behind $PKG will not be seen — which is an acceptable
// false negative for an advisory rule, never a false accusation.
//
// This is not a real shell parser either: a quoted separator inside a string
// argument would still confuse it. Under-splitting only means two commands
// get checked together, never a false accusation, so that miss is accepted
// too.
func splitCommands(text string) []string {
	body := strings.TrimPrefix(text, "RUN ")
	replaced := strings.ReplaceAll(body, ";", "&&")
	return strings.Split(replaced, "&&")
}

func isAptUpdateOnly(cmd string) bool {
	fields := strings.Fields(cmd)
	return len(fields) >= 2 && fields[0] == "apt-get" && fields[1] == "update" && !strings.Contains(cmd, "install")
}

func isAptInstall(cmd string) bool {
	return strings.Contains(cmd, "apt-get install") || strings.Contains(cmd, "apt install")
}

func isApkAdd(cmd string) bool {
	fields := strings.Fields(cmd)
	return len(fields) >= 2 && fields[0] == "apk" && fields[1] == "add"
}

func isPipInstall(cmd string) bool {
	fields := strings.Fields(cmd)
	return len(fields) >= 2 && (fields[0] == "pip" || fields[0] == "pip3") && fields[1] == "install"
}

func aptFindings(in Input, stage string, ins *dockerfile.Instruction, cmd string, lastUpdate *dockerfile.Instruction) []model.Finding {
	var out []model.Finding
	pkgs := packageArgs(cmd, "install")
	if len(pkgs) > 0 && !anyPinned(pkgs, "=") {
		out = append(out, versionFinding(in, stage, ins, "apt-get", pkgs))
	}
	if !strings.Contains(cmd, "--no-install-recommends") {
		out = append(out, model.Finding{
			Rule:     "unpinned_package_install",
			Tier:     4,
			Severity: model.SeverityInfo,
			Title:    "apt-get install without --no-install-recommends",
			Detail: "Without --no-install-recommends, apt pulls in recommended packages too, which " +
				"grows the layer and widens what can change between builds.",
			Location: &model.Location{File: in.Context.Dockerfile, Stage: stage, Line: ins.Line, EndLine: ins.EndLine, Step: ins.N},
			Evidence: model.Evidence{Kind: model.EvStatic, Key: "no-install-recommends"},
		})
	}
	if lastUpdate != nil && lastUpdate.N != ins.N {
		out = append(out, model.Finding{
			Rule:     "unpinned_package_install",
			Tier:     4,
			Severity: model.SeverityWarning,
			Title:    "apt-get update is in a separate RUN from the install it feeds",
			Detail: fmt.Sprintf(
				"apt-get update at step %d runs in its own layer, which BuildKit can cache "+
					"independently of the apt-get install at step %d. If the update layer hits cache while "+
					"the package list has moved upstream, the install can silently pull stale or "+
					"missing packages. Combine them in one RUN: apt-get update && apt-get install ...",
				lastUpdate.N, ins.N),
			Location: &model.Location{File: in.Context.Dockerfile, Stage: stage, Line: lastUpdate.Line, EndLine: lastUpdate.EndLine, Step: lastUpdate.N},
			Evidence: model.Evidence{Kind: model.EvStatic, Key: "stale-index"},
			Impact:   model.Impact{Steps: []int{lastUpdate.N, ins.N}},
		})
	}
	return out
}

func apkFinding(in Input, stage string, ins *dockerfile.Instruction, cmd string) *model.Finding {
	pkgs := packageArgs(cmd, "add")
	if len(pkgs) == 0 || anyPinned(pkgs, "=") {
		return nil
	}
	f := versionFinding(in, stage, ins, "apk", pkgs)
	return &f
}

func pipFinding(in Input, stage string, ins *dockerfile.Instruction, cmd string) *model.Finding {
	pkgs := packageArgs(cmd, "install")
	// -r/--requirement delegates pinning to a requirements file, and -e is an
	// editable/local install — neither is "an unpinned package" in the sense
	// this rule cares about.
	var bare []string
	skipNext := false
	for _, p := range pkgs {
		if skipNext {
			skipNext = false
			continue
		}
		switch {
		case p == "-r" || p == "--requirement" || p == "-c" || p == "--constraint":
			skipNext = true
		case strings.HasPrefix(p, "-"):
			// any other flag, including -e/--editable
		case p == "." || p == ".." || strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/"):
			// a local path install (pip install . / pip install -e .): the
			// target is a directory, not a registry package, and version
			// pinning does not apply to it.
		default:
			bare = append(bare, p)
		}
	}
	if len(bare) == 0 || anyPinned(bare, "==") {
		return nil
	}
	f := versionFinding(in, stage, ins, "pip", bare)
	return &f
}

// packageArgs returns the tokens after the install verb, stopping at the end
// of the command (splitCommands has already isolated one sub-command).
func packageArgs(cmd, verb string) []string {
	idx := strings.Index(cmd, verb)
	if idx < 0 {
		return nil
	}
	rest := cmd[idx+len(verb):]
	return strings.Fields(rest)
}

// anyPinned reports whether every non-flag package token carries a version
// separator. A single unpinned package among several is enough to flag —
// apt-get install curl git=1:2.30 is still an unpinned curl.
func anyPinned(pkgs []string, sep string) bool {
	pinnedCount := 0
	total := 0
	for _, p := range pkgs {
		if strings.HasPrefix(p, "-") {
			continue
		}
		total++
		if strings.Contains(p, sep) {
			pinnedCount++
		}
	}
	return total > 0 && pinnedCount == total
}

func versionFinding(in Input, stage string, ins *dockerfile.Instruction, tool string, pkgs []string) model.Finding {
	return model.Finding{
		Rule:     "unpinned_package_install",
		Tier:     4,
		Severity: model.SeverityWarning,
		Title:    fmt.Sprintf("%s install without a version pin", tool),
		Detail: fmt.Sprintf(
			"%s (%s) installs without pinning a version, so the same instruction text can resolve "+
				"to different content on different days — the layer caches, and then silently doesn't "+
				"once the registry's latest version moves.",
			ins.Text, strings.Join(pkgs, " ")),
		Location: &model.Location{File: in.Context.Dockerfile, Stage: stage, Line: ins.Line, EndLine: ins.EndLine, Step: ins.N},
		Evidence: model.Evidence{Kind: model.EvStatic, Key: tool, Note: strings.Join(pkgs, " ")},
	}
}
