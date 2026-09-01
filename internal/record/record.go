// Package record assembles a build into a snapshot: a parsed Dockerfile plus a
// walked context in, a snapshot.Snapshot out.
//
// It is deliberately separate from the snapshot package. snapshot is the data
// spine — types, hashes, store — and it is a leaf, so that diff, rules and
// report can depend on it without dragging anything else along. Assembly is a
// different responsibility with a much wider dependency footprint: it needs the
// Dockerfile parser and the context walker. Folding it into snapshot would put
// the BuildKit AST behind every import of a plain struct.
package record

import (
	"fmt"
	"strings"
	"time"

	"github.com/sibikrish3000/dcd/internal/buildctx"
	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Options is everything needed to record one build.
type Options struct {
	// File is the parsed Dockerfile.
	File *dockerfile.File
	// Context is the walked build context. It may be nil for a Dockerfile with
	// no context-reading instruction; a COPY encountered without one is an
	// error rather than a silently empty fileset.
	Context *buildctx.Context

	// Bases maps a stage's identity — its name, or its index as a string for
	// an unnamed stage — to the resolved digest of its base image. Missing
	// entries fall back to the base reference text.
	Bases map[string]snapshot.Base

	Env         snapshot.Env
	BuildID     string
	Run         string
	ToolVersion string
	// Now is injected rather than read from the clock, so a recorded snapshot
	// is reproducible in tests.
	Now time.Time
	// DurationMS is the wall time of the build itself, zero for a dry run.
	DurationMS int64

	// ExitCode is the build's own exit code, zero when no build was invoked.
	// See snapshot.Snapshot.ExitCode for why the polarity matters.
	ExitCode int
	// Degraded and DegradedReason record that observation was incomplete —
	// a --progress mode other than rawjson, or an unparseable stream.
	Degraded       bool
	DegradedReason string
}

// New records a build.
func New(opts Options) (*snapshot.Snapshot, error) {
	if opts.File == nil {
		return nil, fmt.Errorf("record: File is required")
	}

	resolve := func(_ *dockerfile.Stage, ins *dockerfile.Instruction) (*snapshot.Fileset, error) {
		if opts.Context == nil {
			return nil, fmt.Errorf("step %d reads the build context but no context was walked", ins.N)
		}
		return opts.Context.Fileset(buildctx.CopySpec{Sources: ins.Sources, From: ins.From})
	}

	digests := map[string]string{}
	for id, b := range opts.Bases {
		digests[id] = b.Digest
	}
	stages, edges, err := Stages(opts.File, digests, resolve)
	if err != nil {
		return nil, err
	}

	env := opts.Env
	env.BuildArgs = RedactArgs(env.BuildArgs)

	return &snapshot.Snapshot{
		Schema:      snapshot.SchemaVersion,
		ToolVersion: opts.ToolVersion,
		BuildID:     opts.BuildID,
		Run:         opts.Run,
		TS:          opts.Now.UTC(),
		DurationMS:  opts.DurationMS,
		ExitCode:    opts.ExitCode,
		// A reason without the flag is still degraded: normalize here rather
		// than trust every caller to set both, the same reasoning that puts
		// RedactArgs below instead of at each call site.
		Degraded:       opts.Degraded || opts.DegradedReason != "",
		DegradedReason: opts.DegradedReason,
		Env:            env,
		Bases:          basesOf(opts.File, opts.Bases),
		Stages:         stages,
		Edges:          edges,
	}, nil
}

// FilesetResolver returns the context files a step would send, or nil for a
// step that does not read the build context. It is injected so that chain
// construction stays free of filesystem access and testable from literals.
type FilesetResolver func(stage *dockerfile.Stage, ins *dockerfile.Instruction) (*snapshot.Fileset, error)

// Stages projects a parsed Dockerfile into snapshot stages with chains, and
// returns the stage-dependency edges found along the way.
//
// The two cross-stage seams are different on purpose:
//
//   - A stage whose base is another stage (`FROM builder AS runtime`) seeds its
//     chain from that stage's ChainFinal. It inherits those layers wholesale.
//   - A step that consumes another stage (`COPY --from=builder`, or
//     `RUN --mount=type=bind,from=builder`) folds that stage's ChainFinal into
//     that one step, in the slot a fileset hash would occupy — which is what
//     makes attribution land on the COPY line rather than on the consuming
//     stage's FROM.
//
// Both fold in ChainFinal only, never the dependency's chain history. Hashing
// the history would make an early change in the producing stage look different
// downstream even when that stage's final state is identical, and dcd would
// blame a stage whose output never moved.
//
// A third case is not a cross-stage seam at all: `--from=` naming something
// that is not one of this file's stages is BuildKit's own documented fallback
// — a reference resolved from a registry, `COPY --from=alpine:latest /etc/ssl
// ...` being the ordinary example. dcd does not track that image's content (it
// has no digest-resolution path for it the way FROM does through
// --metadata-file), so such a step gets no edge and no cross-stage
// contribution to its chain — the same "neither" case as an instruction that
// touches nothing. What must not happen is hard-failing the whole record over
// it: `stageInput` only reports a `--from=` value, and treating every such
// value as a stage reference regardless of whether one exists made `dcd
// build` unable to record *anything* for the ordinary, sanctioned Dockerfile
// pattern above — found running the tool against a real Dockerfile
// (docker/awesome-compose's nginx-golang-postgres, which copies Docker CLI
// tooling from `gloursdocker/docker`), not by reading the code.
func Stages(f *dockerfile.File, bases map[string]string, resolve FilesetResolver) ([]snapshot.Stage, []snapshot.Edge, error) {
	stages := make([]snapshot.Stage, 0, len(f.Stages))
	edges := []snapshot.Edge{}
	finals := map[string]string{}  // stage identity -> ChainFinal
	stageIDs := stageIdentities(f) // every valid stage identity in the file, name and index alike

	for i := range f.Stages {
		src := &f.Stages[i]
		out := snapshot.Stage{Name: src.Name, Index: src.Index}

		chain := seedFor(src, bases, finals)
		if dep, ok := dependencyStage(src.BaseExpr, finals); ok {
			edges = append(edges, snapshot.Edge{From: dep, To: identity(src), Via: "FROM", Step: firstStepNumber(src)})
		}

		for j := range src.Steps {
			ins := &src.Steps[j]
			step := snapshot.Step{
				N:        ins.N,
				Stage:    src.Name,
				Instr:    ins.Cmd,
				Norm:     ins.Norm,
				Text:     ins.Text,
				Line:     ins.Line,
				EndLine:  ins.EndLine,
				ArgsUsed: ins.ArgsInScope,
				Mounts:   convertMounts(ins.Mounts),
			}

			// What this step reads: another stage, the build context, or
			// neither. Exactly one of these fills the chain's third slot.
			depInput := ""
			if from := stageInput(ins); from != "" && stageIDs[from] {
				final, ok := finals[from]
				if !ok {
					return nil, nil, fmt.Errorf("record: step %d reads stage %q before it is built", ins.N, from)
				}
				depInput = final
				edges = append(edges, snapshot.Edge{From: from, To: identity(src), Via: viaFor(ins), Step: ins.N})
			} else if readsContext(ins) {
				fset, err := resolve(src, ins)
				if err != nil {
					return nil, nil, fmt.Errorf("record: step %d: %w", ins.N, err)
				}
				if fset != nil {
					step.Fileset = fset
					depInput = fset.SetHash
				}
			}

			chain = snapshot.ChainNext(chain, ins.Norm, depInput)
			step.Chain = chain
			out.Steps = append(out.Steps, step)
		}

		out.ChainFinal = chain
		finals[identity(src)] = chain
		if src.Name != "" {
			finals[fmt.Sprint(src.Index)] = chain
		}
		stages = append(stages, out)
	}
	return stages, edges, nil
}

// RedactArgs replaces values whose key looks like a credential. Build-arg
// values are stored because an arg change is a Tier 2 root cause, which makes
// redaction a requirement rather than a nicety: the snapshot is written to disk
// and shipped through CI artifacts by dcd export.
func RedactArgs(args map[string]string) map[string]string {
	if args == nil {
		return nil
	}
	out := make(map[string]string, len(args))
	for k, v := range args {
		if IsSecretKey(k) {
			out[k] = snapshot.RedactedValue
			continue
		}
		out[k] = v
	}
	return out
}

// IsSecretKey reports whether a build-arg name should have its value withheld.
func IsSecretKey(k string) bool {
	u := strings.ToUpper(k)
	for _, suffix := range []string{"_TOKEN", "_SECRET", "_KEY", "_PASSWORD", "_PASSWD", "_CREDENTIALS"} {
		if strings.HasSuffix(u, suffix) {
			return true
		}
	}
	switch u {
	case "TOKEN", "SECRET", "PASSWORD", "PASSWD":
		return true
	}
	return false
}

// --- internals -----------------------------------------------------------

// seedFor picks a stage's first chain link: another stage's ChainFinal when the
// stage is rooted at one, otherwise the resolved base digest.
func seedFor(src *dockerfile.Stage, bases, finals map[string]string) string {
	if dep, ok := dependencyStage(src.BaseExpr, finals); ok {
		return snapshot.ChainSeedStage(finals[dep])
	}
	if digest, ok := bases[identity(src)]; ok && digest != "" {
		return snapshot.ChainSeedBase(digest)
	}
	// No digest available: fall back to the reference text. The chain stays
	// usable; an upstream tag move simply cannot be seen, which Tier 1 reports
	// separately rather than inventing here.
	return snapshot.ChainSeedBase(src.BaseExpr)
}

func dependencyStage(baseExpr string, finals map[string]string) (string, bool) {
	if _, ok := finals[baseExpr]; ok {
		return baseExpr, true
	}
	return "", false
}

// stageInput returns the stage a step reads from, or empty. A bind mount counts
// because it affects the cache key; a cache or secret mount does not.
func stageInput(ins *dockerfile.Instruction) string {
	if ins.From != "" {
		return ins.From
	}
	for _, m := range ins.Mounts {
		if m.From != "" && m.AffectsKey {
			return m.From
		}
	}
	return ""
}

func viaFor(ins *dockerfile.Instruction) string {
	if ins.From != "" {
		return ins.Cmd + " --from"
	}
	return "RUN --mount=type=bind,from"
}

func readsContext(ins *dockerfile.Instruction) bool {
	return ins.Cmd == "COPY" || ins.Cmd == "ADD"
}

// stageIdentities is every valid stage identity in the whole file — name and
// index alike, matching identity's own fallback — computed once up front so a
// `--from=` value can be classified as "one of this file's stages" without
// depending on how far the main loop has gotten. finals only ever holds
// already-processed stages, which is exactly right for detecting a genuine
// forward reference (BuildKit forbids one; that stays a hard error) but wrong
// for telling a forward reference apart from a value that was never a stage
// at all — this set is what makes that distinction possible.
func stageIdentities(f *dockerfile.File) map[string]bool {
	out := make(map[string]bool, len(f.Stages)*2)
	for i := range f.Stages {
		out[identity(&f.Stages[i])] = true
		if f.Stages[i].Name != "" {
			out[fmt.Sprint(f.Stages[i].Index)] = true
		}
	}
	return out
}

func identity(src *dockerfile.Stage) string {
	if src.Name != "" {
		return src.Name
	}
	return fmt.Sprint(src.Index)
}

func firstStepNumber(src *dockerfile.Stage) int {
	if len(src.Steps) == 0 {
		return 0
	}
	return src.Steps[0].N
}

func basesOf(f *dockerfile.File, resolved map[string]snapshot.Base) []snapshot.Base {
	out := make([]snapshot.Base, 0, len(f.Stages))
	for i := range f.Stages {
		src := &f.Stages[i]
		id := identity(src)
		b := snapshot.Base{Stage: src.Name, Ref: src.BaseExpr}
		if got, ok := resolved[id]; ok {
			b.Digest = got.Digest
			b.Pinned = got.Pinned
		}
		if strings.Contains(src.BaseExpr, "@sha256:") {
			b.Pinned = true
		}
		out = append(out, b)
	}
	return out
}

func convertMounts(in []dockerfile.Mount) []snapshot.Mount {
	if len(in) == 0 {
		return nil
	}
	out := make([]snapshot.Mount, 0, len(in))
	for _, m := range in {
		out = append(out, snapshot.Mount{
			Type:       m.Type,
			Target:     m.Target,
			From:       m.From,
			ID:         m.ID,
			AffectsKey: m.AffectsKey,
		})
	}
	return out
}
