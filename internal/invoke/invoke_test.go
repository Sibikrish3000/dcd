package invoke

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// The fixtures in testdata are real buildx output, captured from a build of a
// two-stage Dockerfile through BuildKit 0.32 — not hand-written. rawjson has no
// versioned schema, so the only trustworthy sample is one buildx produced.

func TestParseProgressFoldsDeltasIntoSteps(t *testing.T) {
	vs := parseFixture(t, "multistage.rawjson")

	byName := map[string]Vertex{}
	for _, v := range vs {
		byName[v.Name] = v
	}

	// Stage, position and instruction text must survive the split. The
	// position is within the stage, not build-wide.
	copySrc, ok := byName["[builder 3/4] COPY src ./src"]
	if !ok {
		t.Fatalf("COPY vertex missing; parsed %d vertices", len(vs))
	}
	if copySrc.Stage != "builder" || copySrc.Index != 3 || copySrc.Total != 4 {
		t.Errorf("parsed as stage=%q %d/%d, want builder 3/4", copySrc.Stage, copySrc.Index, copySrc.Total)
	}
	if copySrc.Text != "COPY src ./src" {
		t.Errorf("Text = %q, want the instruction without the prefix", copySrc.Text)
	}
	if copySrc.Internal {
		t.Error("a COPY was classified as internal")
	}

	// Deltas: a vertex is reported first with a start and later with a
	// completion. The folded result must carry both.
	run, ok := byName["[runtime 3/3] RUN cat out.txt"]
	if !ok {
		t.Fatal("RUN vertex missing")
	}
	if run.Started.IsZero() || run.Completed.IsZero() {
		t.Errorf("timings not folded: started=%v completed=%v", run.Started, run.Completed)
	}
	if run.DurationMS < 0 {
		t.Errorf("DurationMS = %d", run.DurationMS)
	}

	// BuildKit's own bookkeeping must never be mistaken for a build step; a
	// finding pointing at "[internal] load build context" has no Dockerfile
	// line to blame.
	internal, ok := byName["[internal] load build context"]
	if !ok {
		t.Fatal("internal vertex missing")
	}
	if !internal.Internal || internal.Index != 0 {
		t.Errorf("internal vertex parsed as %+v", internal)
	}
}

// TestParseProgressReadsTheCachedFlag is what the whole diagnosis rests on: the
// observed status of each step.
func TestParseProgressReadsTheCachedFlag(t *testing.T) {
	vs := parseFixture(t, "single-cached.rawjson")

	var cached, total int
	for _, v := range vs {
		if v.Internal {
			continue
		}
		total++
		if v.Cached {
			cached++
		}
	}
	if total == 0 {
		t.Fatal("no build steps parsed")
	}
	if cached == 0 {
		t.Error("no step reported as cached in a fixture captured from a repeat build")
	}
}

// TestCachedIsStickyAcrossDeltas guards a real shape in the stream: BuildKit
// states cached once, then sends further deltas carrying only timings. Letting a
// later delta overwrite it would turn every cached step into a miss and produce
// a confident diagnosis of a build that was fully cached.
func TestCachedIsStickyAcrossDeltas(t *testing.T) {
	stream := strings.Join([]string{
		`{"vertexes":[{"digest":"sha256:a","name":"[2/2] RUN echo hi","cached":true,"started":"2026-08-25T04:56:19.400676277Z"}]}`,
		`{"vertexes":[{"digest":"sha256:a","name":"[2/2] RUN echo hi","started":"2026-08-25T04:56:19.400676277Z","completed":"2026-08-25T04:56:19.44706954Z"}]}`,
	}, "\n")

	vs, err := ParseProgress(strings.NewReader(stream))
	if err != nil {
		t.Fatalf("ParseProgress: %v", err)
	}
	if len(vs) != 1 {
		t.Fatalf("got %d vertices, want 1: deltas for one digest must fold", len(vs))
	}
	if !vs[0].Cached {
		t.Error("cached was cleared by a later delta that did not mention it")
	}
	if vs[0].Completed.IsZero() {
		t.Error("completion time was lost")
	}
}

// TestParseProgressSurvivesGarbage: buildx writes plain diagnostics to the same
// stream, and the rawjson schema may gain fields. Losing one line must cost a
// duration, not the whole build's evidence.
func TestParseProgressSurvivesGarbage(t *testing.T) {
	stream := strings.Join([]string{
		`#1 [internal] load build definition`,
		`{"vertexes":[{"digest":"sha256:a","name":"[1/1] RUN ok","cached":true}]}`,
		`{"vertexes":[{"digest":"sha256:b","name":"[1/1] RUN new","unknownField":{"x":1}}]}`,
		`{not json at all`,
		`ERROR: failed to solve: something`,
	}, "\n")

	vs, err := ParseProgress(strings.NewReader(stream))
	if err != nil {
		t.Fatalf("ParseProgress returned an error on a stream with noise: %v", err)
	}
	if len(vs) != 2 {
		t.Errorf("got %d vertices, want 2 (the two well-formed lines)", len(vs))
	}
}

func TestVertexNameParsing(t *testing.T) {
	cases := []struct {
		name  string
		stage string
		idx   int
		total int
		text  string
		intl  bool
	}{
		{"[builder 3/7] COPY src ./src", "builder", 3, 7, "COPY src ./src", false},
		{"[2/2] RUN echo hi", "", 2, 2, "RUN echo hi", false},
		{"[internal] load build context", "", 0, 0, "load build context", true},
		{"[linux/arm64 builder 1/4] FROM alpine", "linux/arm64 builder", 1, 4, "FROM alpine", false},
		{"[stage-1 1/1] FROM alpine", "stage-1", 1, 1, "FROM alpine", false},
		{"no brackets at all", "", 0, 0, "no brackets at all", false},
	}
	for _, tc := range cases {
		stage, idx, total, text, intl := parseVertexName(tc.name)
		if stage != tc.stage || idx != tc.idx || total != tc.total || text != tc.text || intl != tc.intl {
			t.Errorf("parseVertexName(%q) = (%q, %d, %d, %q, %v), want (%q, %d, %d, %q, %v)",
				tc.name, stage, idx, total, text, intl, tc.stage, tc.idx, tc.total, tc.text, tc.intl)
		}
	}
}

// TestMetadataYieldsResolvedDigests is Tier 1's only input. Without it, "the
// tag moved upstream, nothing you did" cannot be said at all.
func TestMetadataYieldsResolvedDigests(t *testing.T) {
	m, err := ReadMetadata(filepath.Join("testdata", "multistage.metadata.json"))
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	images := m.Images()
	if len(images) == 0 {
		t.Fatal("no resolved images in a metadata file that has provenance materials")
	}

	img, ok := MatchImage(images, "alpine:3.20")
	if !ok {
		t.Fatalf("alpine:3.20 not matched; images = %+v", images)
	}
	if !strings.HasPrefix(img.Digest, "sha256:") || len(img.Digest) != len("sha256:")+64 {
		t.Errorf("Digest = %q, want a full sha256 digest", img.Digest)
	}
	if img.Platform != "linux/arm64" {
		t.Errorf("Platform = %q, want linux/arm64 decoded from the percent-encoded query", img.Platform)
	}
}

func TestMatchImageNormalizesButDoesNotGuess(t *testing.T) {
	images := map[string]ResolvedImage{
		"alpine:3.20": {Ref: "alpine:3.20", Digest: "sha256:aaa"},
		"node":        {Ref: "node", Digest: "sha256:bbb"},
	}

	if _, ok := MatchImage(images, "docker.io/library/alpine:3.20"); !ok {
		t.Error("a registry-qualified reference did not match its short form")
	}
	if _, ok := MatchImage(images, "node:latest"); !ok {
		t.Error("an implicit :latest did not match")
	}
	// The wrong digest attributed to a stage is a confident Tier 1 finding
	// about an image that never moved, so a miss must stay a miss.
	if _, ok := MatchImage(images, "alpine:3.19"); ok {
		t.Error("a different tag matched")
	}
	if _, ok := MatchImage(images, "ghcr.io/acme/alpine:3.20"); ok {
		t.Error("a different registry matched; only Docker Hub's implicit prefixes are equivalent")
	}
}

func TestParseCacheRefs(t *testing.T) {
	cases := []struct {
		raw      string
		wantType string
		wantMode string
	}{
		{"type=gha,mode=max", "gha", "max"},
		{"type=gha", "gha", ""},
		{"type=registry,ref=acme/app:cache,mode=min", "registry", "min"},
		{"myimage:cache", "registry", ""},
		{"type=local,dest=/tmp/cache", "local", ""},
	}
	for _, tc := range cases {
		got := ParseCacheRefs([]string{tc.raw})
		if len(got) != 1 {
			t.Fatalf("ParseCacheRefs(%q) returned %d refs", tc.raw, len(got))
		}
		if got[0].Type != tc.wantType || got[0].Mode != tc.wantMode {
			t.Errorf("ParseCacheRefs(%q) = type %q mode %q, want %q / %q",
				tc.raw, got[0].Type, got[0].Mode, tc.wantType, tc.wantMode)
		}
		if got[0].Raw != tc.raw {
			t.Errorf("Raw = %q, want the value as written for the report to quote", got[0].Raw)
		}
	}
}

// TestAbsentModeReadsAsMin is the Tier 0 rule people get backwards, and the one
// dcd will fire most often in CI.
func TestAbsentModeReadsAsMin(t *testing.T) {
	cases := []struct {
		raw       string
		exportsAl bool
	}{
		{"type=gha,mode=max", true},
		{"type=gha,mode=min", false},
		{"type=gha", false}, // min is the default; omitting it is asking for it
		{"type=inline", false},
		{"type=gha,mode=future-mode", true}, // never invent a misconfiguration
	}
	for _, tc := range cases {
		ref := ParseCacheRefs([]string{tc.raw})[0]
		if got := ExportsIntermediateLayers(ref); got != tc.exportsAl {
			t.Errorf("ExportsIntermediateLayers(%q) = %v, want %v", tc.raw, got, tc.exportsAl)
		}
	}

	ok, offending := CacheWritesAreRestorable(ParseCacheRefs([]string{"type=gha"}))
	if ok || offending == nil {
		t.Error("a lone mode-less cache-to was reported as restorable")
	}
	// Mixed configurations: one usable export is enough.
	if ok, _ := CacheWritesAreRestorable(ParseCacheRefs([]string{"type=gha", "type=registry,ref=x,mode=max"})); !ok {
		t.Error("a max export alongside a min one was reported as unrestorable")
	}
	// Nothing exported at all is a different finding — "writing nowhere" —
	// and must not be reported as a mode misconfiguration.
	if ok, _ := CacheWritesAreRestorable(nil); !ok {
		t.Error("an absent cache-to was reported as a mode problem")
	}
}

func TestCacheRefKeepsUnknownAttributes(t *testing.T) {
	ref := ParseCacheRefs([]string{"type=s3,region=eu-west-1,bucket=cache,mode=max"})[0]
	if ref.Attrs["region"] != "eu-west-1" || ref.Attrs["bucket"] != "cache" {
		t.Errorf("Attrs = %v, want the backend-specific fields preserved", ref.Attrs)
	}
	if ref.Type != "s3" || ref.Mode != "max" {
		t.Errorf("type/mode = %q/%q", ref.Type, ref.Mode)
	}
	var _ snapshot.CacheRef = ref
}

// --- helpers -------------------------------------------------------------

func parseFixture(t *testing.T, name string) []Vertex {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()

	vs, err := ParseProgress(f)
	if err != nil {
		t.Fatalf("ParseProgress(%s): %v", name, err)
	}
	if len(vs) == 0 {
		t.Fatalf("%s parsed to zero vertices", name)
	}
	return vs
}
