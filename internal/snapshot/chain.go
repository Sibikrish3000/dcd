package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
)

// The chain is the whole trick: chain[i] = H(chain[i-1], norm[i], fileset[i]),
// so the first index where a stage's chain diverges from the baseline is the
// bust origin and everything after it is collateral. dcd does not reproduce
// BuildKit's cache keys — it only needs a fingerprint that changes when an
// input changes and does not change otherwise.
//
// Two seams carry cross-stage attribution, and they are different on purpose:
//
//   - A stage whose base is another stage (`FROM builder AS runtime`) seeds its
//     chain from that stage's ChainFinal. It inherits those layers wholesale.
//   - A step that consumes another stage (`COPY --from=builder`, or
//     `RUN --mount=type=bind,from=builder`) folds that stage's ChainFinal into
//     that one step, in the slot a fileset hash would occupy.
//
// The second form is what makes attribution land on the COPY line rather than
// on the consuming stage's FROM, which is what the report layout shows.
//
// Both fold in ChainFinal only — never the dependency's whole chain history.
// Hashing the history would make an early change in the producing stage look
// different downstream even when the producing stage's final state is
// identical, and dcd would blame a stage whose output never moved.

// ChainSeedBase is the first link of a stage rooted at an image.
func ChainSeedBase(digestOrRef string) string {
	return hashParts("base", digestOrRef)
}

// ChainSeedStage is the first link of a stage rooted at another stage.
// It takes that stage's final chain value and nothing else.
func ChainSeedStage(depChainFinal string) string {
	return hashParts("stage", depChainFinal)
}

// ChainNext extends a chain by one step: H(chain[i-1], norm[i], fileset[i]).
//
// filesetOrDep is the step's fileset hash, or the producing stage's ChainFinal
// for a step that reads another stage, or empty for a step that reads neither.
//
// Build args are deliberately not a fourth input. "An ARG participates in the
// cache key of every step after it is declared" is already modeled, and modeled
// more precisely, by the chain itself: an in-stage ARG declaration is a step,
// its resolved value is in that step's norm, and every later step inherits it
// through chain[i-1]. Hashing the whole in-scope arg map here instead would
// also fold in meta ARGs — which are in scope for FROM lines and nothing else
// — and bust every step of every stage whenever any of them changed.
// Instruction.ArgScope is still recorded per step, for evidence and for naming
// which steps an arg change invalidated.
func ChainNext(prev, norm, filesetOrDep string) string {
	return hashParts("step", prev, norm, filesetOrDep)
}

func hashParts(kind string, parts ...string) string {
	h := sha256.New()
	writeField(h, kind)
	for _, p := range parts {
		writeField(h, p)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
