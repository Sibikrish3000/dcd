package record

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sibikrish3000/dcd/internal/buildctx"
	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// This file drives the full M1+M2 path — real context walk, real .dockerignore,
// real filesets, real chains — because the cross-stage seam can be correct in
// isolation and still be miswired.
//
// It lives in an external test package because it imports buildctx, which
// imports snapshot; internal tests here would be an import cycle.

const multiStageDockerfile = `FROM node:20 AS builder
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY src ./src
RUN npm run build

FROM alpine AS runtime
COPY --from=builder /app/dist ./dist
RUN echo done
`

// TestUnreadFileDoesNotMoveAnyChain is the scenario a user hits constantly: a
// file changes in the repository that no COPY in the build reads. Nothing about
// the build changed, and dcd must say so — a chain that moves here produces a
// confident root cause pointing at a file the build never saw.
func TestUnreadFileDoesNotMoveAnyChain(t *testing.T) {
	root := multiStageContext(t)
	before := chainsOf(t, root)

	// README.md is in the context and is sent, but no COPY in this Dockerfile
	// selects it: the manifests are copied by name and src/ by directory.
	write(t, root, "README.md", "# rewritten documentation\n")
	after := chainsOf(t, root)

	if before["builder"] != after["builder"] {
		t.Errorf("builder chain moved after editing a file no COPY reads:\n  %s\n  %s",
			before["builder"], after["builder"])
	}
	if before["runtime"] != after["runtime"] {
		t.Errorf("runtime chain moved after editing a file no COPY reads:\n  %s\n  %s\n"+
			"this is the wrong-but-plausible attribution the seam exists to prevent",
			before["runtime"], after["runtime"])
	}
}

// TestIgnoredFileDoesNotMoveAnyChain is the same claim for a file that is
// present but filtered: dcd must not blame what BuildKit never received.
func TestIgnoredFileDoesNotMoveAnyChain(t *testing.T) {
	root := multiStageContext(t)
	before := chainsOf(t, root)

	write(t, root, "dist/bundle.js", "console.log('rebuilt')\n")
	after := chainsOf(t, root)

	if before["builder"] != after["builder"] || before["runtime"] != after["runtime"] {
		t.Error("a chain moved after editing a .dockerignore'd file")
	}
}

// TestChangedSourceFileMovesOnlyFromThatStepOnward pins the property that makes
// root-cause vs collateral meaningful: the first divergent step is the origin,
// the steps above it are untouched, and the consuming stage follows.
func TestChangedSourceFileMovesOnlyFromThatStepOnward(t *testing.T) {
	root := multiStageContext(t)
	before := stepChains(t, root)

	write(t, root, "src/index.ts", "export const x = 2\n")
	after := stepChains(t, root)

	// Steps 1-4 are FROM, WORKDIR, COPY manifests, RUN npm ci — all above the
	// COPY src line, so all must be identical. This is what lets dcd say
	// "nothing wrong with these" rather than listing them as problems.
	for n := 1; n <= 4; n++ {
		if before[n] != after[n] {
			t.Errorf("step %d moved, but it is above the changed COPY; dependency install would be blamed for a source edit", n)
		}
	}
	if before[5] == after[5] {
		t.Error("step 5 (COPY src ./src) did not move after src/index.ts changed")
	}
	if before[6] == after[6] {
		t.Error("step 6 (RUN npm run build) did not inherit the change; collateral attribution needs it")
	}
	if before[8] == after[8] {
		t.Error("step 8 (COPY --from=builder) did not move; the cross-stage edge is not carrying the bust")
	}
}

// TestManifestChangeIsIsolatedFromSourceSteps is the inverse split: editing the
// lockfile must move the dependency install, and it must do so at step 3 rather
// than somewhere later.
func TestManifestChangeIsIsolatedFromSourceSteps(t *testing.T) {
	root := multiStageContext(t)
	before := stepChains(t, root)

	write(t, root, "package-lock.json", `{"lockfileVersion":3,"packages":{}}`+"\n")
	after := stepChains(t, root)

	if before[2] != after[2] {
		t.Error("step 2 (WORKDIR) moved after a lockfile edit")
	}
	if before[3] == after[3] {
		t.Error("step 3 (COPY package.json package-lock.json) did not move after the lockfile changed")
	}
	if before[4] == after[4] {
		t.Error("step 4 (RUN npm ci) did not move; this is the case the tool exists to explain")
	}
}

// --- fixture -------------------------------------------------------------

func multiStageContext(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "ctx")

	write(t, root, "Dockerfile", multiStageDockerfile)
	write(t, root, ".dockerignore", "node_modules\ndist\n")
	write(t, root, "package.json", `{"name":"app","version":"1.0.0"}`+"\n")
	write(t, root, "package-lock.json", `{"lockfileVersion":3}`+"\n")
	write(t, root, "src/index.ts", "export const x = 1\n")
	write(t, root, "src/api/client.ts", "export async function get() {}\n")
	write(t, root, "README.md", "# app\n")
	write(t, root, "dist/bundle.js", "console.log('built')\n")
	return root
}

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", rel, err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// build walks the context, parses the Dockerfile and returns the stages with
// their chains — the same path a real `dcd build` takes, minus the daemon.
func build(t *testing.T, root string) []snapshot.Stage {
	t.Helper()

	src, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	f, err := dockerfile.Parse(src, dockerfile.ParseOptions{Path: "Dockerfile"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ctx, err := buildctx.Walk(buildctx.Options{Root: root, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	resolve := func(_ *dockerfile.Stage, ins *dockerfile.Instruction) (*snapshot.Fileset, error) {
		return ctx.Fileset(buildctx.CopySpec{Sources: ins.Sources, From: ins.From})
	}
	// Digests are pinned so the base image is not a variable in these tests;
	// Tier 1 covers a moved base separately.
	bases := map[string]string{"builder": "sha256:node20", "runtime": "sha256:alpine"}

	stages, _, err := Stages(f, bases, resolve)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	return stages
}

func chainsOf(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, s := range build(t, root) {
		out[s.Name] = s.ChainFinal
	}
	return out
}

func stepChains(t *testing.T, root string) map[int]string {
	t.Helper()
	out := map[int]string{}
	for _, s := range build(t, root) {
		for _, st := range s.Steps {
			out[st.N] = st.Chain
		}
	}
	return out
}
