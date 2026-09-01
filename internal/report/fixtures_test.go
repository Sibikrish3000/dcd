package report

import (
	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Fixture reports, hand-written rather than produced by the diff engine.
//
// That is deliberate and it is the same reasoning that keeps the diff engine
// free of I/O: a renderer test that ran the engine would fail for two unrelated
// reasons and could not tell them apart, and it could not construct the cases
// that matter most here — a Report whose fields contradict each other, which is
// how "renderers do not recompute" is actually proved.

func ptr(s string) *string { return &s }

func cause(c model.Cause) *model.Cause { return &c }

func i64(v int64) *int64 { return &v }

// caseABust is the spec's Case A: a build arg moved, one root, seven steps of
// collateral, across two stages.
func caseABust() model.Report {
	return model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: "0.2.0",
		Build: model.Build{
			ID: "series-abc123", Run: "01JQBASELINE0002",
			Target: "runtime", Platform: "linux/arm64",
			DurationMS: 94200, WastedMS: 78100,
			BaselineRun: ptr("01JQBASELINE0001"), BaselineAgeS: i64(3 * 3600),
		},
		Verdict: model.Verdict{
			Code: model.VerdictCacheInvalidated, Tier: 2, Confidence: model.Certain,
			Summary:   "Cache broke at step 4 of 9 steps — 5 later steps rebuilt as a result.",
			RootCause: ptr("f_01"), Roots: 1,
		},
		Findings: []model.Finding{{
			ID: "f_01", Rule: "cache_invalidated", Tier: 2,
			Severity: model.SeverityError, Confidence: model.Certain,
			Title:  "build arg NPM_FLAGS changed",
			Detail: "Build arg NPM_FLAGS changed, and step 4 is in its scope. The instruction text is identical — it is the expanded value that moved, so this step and everything after it in stage builder rebuilt.",
			Location: &model.Location{
				File: "Dockerfile", Line: 11, EndLine: 11, Stage: "builder", Step: 4,
			},
			Evidence: model.Evidence{
				Kind: model.EvBuildArg, Key: "NPM_FLAGS",
				Before: ptr(""), After: ptr("--legacy-peer-deps"),
			},
			Impact: model.Impact{Steps: []int{4, 5, 6, 8, 9}, WastedMS: 78100},
		}},
		Steps: []model.Step{
			{N: 1, Stage: "builder", Instruction: "FROM", Text: "FROM node:20", Line: 1, Status: model.StatusCached},
			{N: 2, Stage: "builder", Instruction: "WORKDIR", Text: "WORKDIR /app", Line: 3, Status: model.StatusCached},
			{N: 3, Stage: "builder", Instruction: "COPY", Text: "COPY package*.json ./", Line: 5, Status: model.StatusCached},
			{N: 4, Stage: "builder", Instruction: "RUN", Text: "RUN npm ci", Line: 11, Status: model.StatusMiss, Cause: cause(model.CauseRoot), DurationMS: 41300},
			{N: 5, Stage: "builder", Instruction: "COPY", Text: "COPY . .", Line: 12, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 400},
			{N: 6, Stage: "builder", Instruction: "RUN", Text: "RUN npm run build", Line: 13, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 28900},
			{N: 7, Stage: "runtime", Instruction: "FROM", Text: "FROM node:20-alpine", Line: 15, Status: model.StatusCached},
			{N: 8, Stage: "runtime", Instruction: "COPY", Text: "COPY --from=builder /app/dist ./dist", Line: 16, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 200},
			{N: 9, Stage: "runtime", Instruction: "RUN", Text: "RUN npm ci --omit=dev", Line: 17, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 7300},
		},
		Env: model.Env{
			BuildxVersion: "v0.36.1", Driver: "docker-container",
			CacheFrom: []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}},
			CacheTo:   []snapshot.CacheRef{{Type: "gha", Mode: "max", Raw: "type=gha,mode=max"}},
			Bases: []model.BaseView{
				{Stage: "builder", Ref: "node:20", Digest: "sha256:c7e9f4a2aa11"},
			},
		},
	}
}

// caseAFileset is the spec's highest-value layout: COPY . . busted by build
// output, where the rollup and the classification are what make it fixable.
func caseAFileset() model.Report {
	return model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: "0.2.0",
		Build: model.Build{
			ID: "series-def456", Run: "01JQRUN0002",
			Platform: "linux/amd64", DurationMS: 61000, WastedMS: 44500,
			BaselineRun: ptr("01JQRUN0001"), BaselineAgeS: i64(25 * 60),
		},
		Verdict: model.Verdict{
			Code: model.VerdictCacheInvalidated, Tier: 2, Confidence: model.Certain,
			Summary:   "Cache broke at step 3 of 5 steps — 2 later steps rebuilt as a result.",
			RootCause: ptr("f_01"), Roots: 1,
		},
		Findings: []model.Finding{{
			ID: "f_01", Rule: "cache_invalidated", Tier: 2,
			Severity: model.SeverityError, Confidence: model.Certain,
			Title:  "step 3's build context changed",
			Detail: "The files step 3 sends changed, so it rebuilt and so did every step after it in stage 0. 311 of the 313 changed paths are build artifacts that do not belong in the image at all; excluding them would have kept this step cached.",
			Location: &model.Location{
				File: "Dockerfile", Line: 7, EndLine: 7, Step: 3,
			},
			Evidence: model.Evidence{
				Kind: model.EvFileset, Key: "COPY",
				Changed: 313, Total: 1847, BuildOutputChanged: 311,
				Files: []model.FileChange{
					{Path: "dist/", Kind: model.ChangeContent, Count: 308, BuildOutput: true},
					{Path: ".next/cache/", Kind: model.ChangeContent, Count: 3, BuildOutput: true},
					{Path: "README.md", Kind: model.ChangeContent, Before: "8f3a1c9e", After: "b72e0411"},
					{Path: "src/api/client.ts", Kind: model.ChangeContent, Before: "11aa22bb", After: "33cc44dd"},
				},
			},
			Impact: model.Impact{Steps: []int{3, 4, 5}, WastedMS: 44500},
			Fix: &model.Fix{
				Kind: model.FixAppendLines, File: ".dockerignore",
				Lines: []string{"dist/", ".next/"}, Safe: true,
			},
		}},
		Steps: []model.Step{
			{N: 1, Instruction: "FROM", Text: "FROM node:20", Line: 1, Status: model.StatusCached},
			{N: 2, Instruction: "WORKDIR", Text: "WORKDIR /app", Line: 3, Status: model.StatusCached},
			{N: 3, Instruction: "COPY", Text: "COPY . .", Line: 7, Status: model.StatusMiss, Cause: cause(model.CauseRoot), DurationMS: 1200},
			{N: 4, Instruction: "RUN", Text: "RUN npm ci", Line: 8, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 39000},
			{N: 5, Instruction: "RUN", Text: "RUN npm run build", Line: 9, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 4300},
		},
	}
}

// caseBModeMin is the spec's Case B: caching was never possible, so there is no
// step table and the advice is fenced off.
func caseBModeMin() model.Report {
	return model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: "0.2.0",
		Build: model.Build{
			ID: "series-ci", Run: "01JQCI0002",
			Target: "runtime", Platform: "linux/amd64", DurationMS: 112700, WastedMS: 98000,
			BaselineRun: ptr("01JQCI0001"), BaselineAgeS: i64(9 * 24 * 3600),
		},
		Verdict: model.Verdict{
			Code: model.VerdictCacheMisconfigured, Tier: 0, Confidence: model.Certain,
			Summary:   "--cache-to mode=min (the default, because mode= was omitted) exports only the final layer.",
			RootCause: ptr("f_01"), Roots: 1,
		},
		Findings: []model.Finding{
			{
				ID: "f_01", Rule: "cache_not_possible", Tier: 0,
				Severity: model.SeverityError, Confidence: model.Certain,
				Title:  "--cache-to mode=min (the default, because mode= was omitted) exports only the final layer",
				Detail: "mode=min exports the final image layer and nothing else, so no intermediate step can ever be restored from this cache — and min is the default, which means omitting mode= entirely has the same effect as asking for it. Until this is mode=max, a step missing says nothing about the Dockerfile.",
				Evidence: model.Evidence{
					Kind: model.EvCacheConfig, Key: "cache_to",
					Before:    ptr("type=gha"),
					After:     ptr("type=gha,mode=max"),
					CacheTo:   []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}},
					CacheFrom: []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}},
				},
				Impact: model.Impact{Steps: []int{1, 2, 3}, WastedMS: 98000},
				Fix: &model.Fix{
					Kind: model.FixReplaceFlag, Lines: []string{"--cache-to type=gha,mode=max"},
				},
			},
			{
				ID: "f_02", Rule: "manifest_copied_with_source", Tier: 4,
				Severity: model.SeverityWarning, Confidence: model.Advisory,
				Title:    "COPY . . precedes RUN pip install -r requirements.txt",
				Detail:   "Copy requirements.txt alone first, install, then copy source.",
				Location: &model.Location{File: "Dockerfile", Line: 12},
				Evidence: model.Evidence{Kind: model.EvStatic, Key: "python"},
				Fix: &model.Fix{
					Kind:  model.FixReorder,
					Lines: []string{"COPY requirements.txt ./", "RUN pip install -r requirements.txt", "COPY . ."},
				},
			},
			{
				ID: "f_03", Rule: "unpinned_package_install", Tier: 4,
				Severity: model.SeverityInfo, Confidence: model.Advisory,
				Title:    "apt-get install -y curl (unpinned)",
				Detail:   "Contents change silently upstream.",
				Location: &model.Location{File: "Dockerfile", Line: 8},
				Evidence: model.Evidence{Kind: model.EvStatic, Key: "apt"},
			},
		},
		Steps: []model.Step{
			{N: 1, Instruction: "FROM", Text: "FROM python:3.12", Line: 1, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 4000},
			{N: 2, Instruction: "COPY", Text: "COPY . .", Line: 12, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 900},
			{N: 3, Instruction: "RUN", Text: "RUN pip install -r requirements.txt", Line: 13, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 93100},
		},
		Env: model.Env{
			BuildxVersion: "v0.36.1", Driver: "docker-container",
			CacheFrom: []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}},
			CacheTo:   []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}},
		},
	}
}

// caseCFirstRun is the spec's Case C: it must not feel empty.
func caseCFirstRun() model.Report {
	return model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: "0.2.0",
		Build: model.Build{
			ID: "series-new", Run: "01JQFIRST0001",
			Target: "runtime", Platform: "linux/arm64", DurationMS: 94200,
		},
		Verdict: model.Verdict{
			Code: model.VerdictNoBaseline, Tier: 0, Confidence: model.Certain,
			Summary: "No baseline for this series yet, so there is nothing to compare against. This build's snapshot becomes the baseline for the next one.",
		},
		Findings: []model.Finding{
			{
				ID: "f_01", Rule: "manifest_copied_with_source", Tier: 4,
				Severity: model.SeverityWarning, Confidence: model.Advisory,
				Title:    "COPY . . precedes RUN npm ci",
				Detail:   "Any source edit will reinstall all dependencies.",
				Location: &model.Location{File: "Dockerfile", Line: 14},
				Evidence: model.Evidence{Kind: model.EvStatic, Key: "node"},
				Fix: &model.Fix{
					Kind:  model.FixReorder,
					Lines: []string{"COPY package*.json ./", "RUN npm ci", "COPY . ."},
				},
			},
			{
				ID: "f_02", Rule: "mutable_base_tag", Tier: 4,
				Severity: model.SeverityInfo, Confidence: model.Advisory,
				Title:    "FROM node:20 uses a mutable tag",
				Detail:   "Currently resolves to sha256:c7e9f4a2. When this tag moves upstream, every layer in the stage rebuilds. dcd will flag it.",
				Location: &model.Location{File: "Dockerfile", Line: 9, Stage: "builder"},
				Evidence: model.Evidence{Kind: model.EvBaseDigest, Key: "node:20", Before: ptr("sha256:c7e9f4a2")},
			},
			{
				ID: "f_03", Rule: "missing_dockerignore", Tier: 4,
				Severity: model.SeverityWarning, Confidence: model.Advisory,
				Title:    "no .dockerignore — dist/ (308 files) is being sent",
				Detail:   "Build output in the context invalidates every COPY that includes it.",
				Evidence: model.Evidence{Kind: model.EvStatic, Key: "dockerignore"},
				Fix: &model.Fix{
					Kind: model.FixCreateFile, File: ".dockerignore",
					Lines: []string{"dist/", "node_modules/"},
				},
			},
		},
		Steps: []model.Step{
			{N: 1, Stage: "builder", Instruction: "FROM", Text: "FROM node:20", Line: 9, Status: model.StatusMiss, DurationMS: 3000},
			{N: 2, Stage: "builder", Instruction: "RUN", Text: "RUN npm ci", Line: 15, Status: model.StatusMiss, DurationMS: 41000},
		},
	}
}

// baseMoved is Tier 1: short, and the most satisfying thing the tool prints.
func baseMoved() model.Report {
	return model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: "0.2.0",
		Build: model.Build{
			ID: "series-base", Run: "01JQBASE0002",
			Platform: "linux/arm64", DurationMS: 71000, WastedMS: 64000,
			BaselineRun: ptr("01JQBASE0001"), BaselineAgeS: i64(3 * 24 * 3600),
		},
		Verdict: model.Verdict{
			Code: model.VerdictCacheInvalidated, Tier: 1, Confidence: model.Certain,
			Summary:   "Cache broke at step 1 of 6 steps — 4 later steps rebuilt as a result.",
			RootCause: ptr("f_01"), Roots: 1,
		},
		Findings: []model.Finding{{
			ID: "f_01", Rule: "base_image_moved", Tier: 1,
			Severity: model.SeverityWarning, Confidence: model.Certain,
			Title:  "base image node:20 moved upstream",
			Detail: "node:20 was republished upstream: the tag is unchanged but it now resolves to a different image. Stage builder rebuilds from its FROM onward, and nothing in your Dockerfile caused it. This is the expected cost of tracking a mutable tag; pinning by digest trades it against picking up security updates automatically.",
			Location: &model.Location{
				File: "Dockerfile", Line: 1, EndLine: 1, Stage: "builder", Step: 1,
			},
			Evidence: model.Evidence{
				Kind: model.EvBaseDigest, Key: "node:20",
				Before: ptr("sha256:c7e9f4a2b1d3"), After: ptr("sha256:91b3de085faa"),
			},
			Impact: model.Impact{Steps: []int{2, 3, 4, 5}, WastedMS: 64000},
		}},
		Steps: []model.Step{
			{N: 1, Stage: "builder", Instruction: "FROM", Text: "FROM node:20", Line: 1, Status: model.StatusMiss, Cause: cause(model.CauseRoot), DurationMS: 6000},
			{N: 2, Stage: "builder", Instruction: "WORKDIR", Text: "WORKDIR /app", Line: 2, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 100},
			{N: 3, Stage: "builder", Instruction: "COPY", Text: "COPY package*.json ./", Line: 3, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 200},
			{N: 4, Stage: "builder", Instruction: "RUN", Text: "RUN npm ci", Line: 4, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 41000},
			{N: 5, Stage: "builder", Instruction: "RUN", Text: "RUN npm run build", Line: 5, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 22700},
			{N: 6, Stage: "builder", Instruction: "CMD", Text: `CMD ["node","dist/main.js"]`, Line: 6, Status: model.StatusCached},
		},
		Env: model.Env{
			Bases: []model.BaseView{
				{Stage: "builder", Ref: "node:20", Digest: "sha256:91b3de085faa", DigestChanged: true},
			},
		},
	}
}

// unexplained is Tier 3: a hypothesis, visibly.
func unexplained() model.Report {
	return model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: "0.2.0",
		Build: model.Build{
			ID: "series-evict", Run: "01JQEV0002",
			Platform: "linux/amd64", DurationMS: 88000, WastedMS: 61000,
			BaselineRun: ptr("01JQEV0001"), BaselineAgeS: i64(9 * 24 * 3600),
		},
		Verdict: model.Verdict{
			Code: model.VerdictUnexplainedMiss, Tier: 3, Confidence: model.Likely,
			Summary:   "3 steps rebuilt with no input change dcd can find. dcd does not reproduce BuildKit's cache key and will not invent a reason; the evidence is below.",
			RootCause: nil,
		},
		Findings: []model.Finding{{
			ID: "f_01", Rule: "unexplained_miss", Tier: 3,
			Severity: model.SeverityWarning, Confidence: model.Likely,
			Title:  "3 steps in stage builder missed with no input change",
			Detail: "Every input dcd tracks for steps 2, 3 and 4 is byte-identical to the baseline — instruction text, build args in scope, context files, and the stages it reads — yet BuildKit rebuilt them. dcd computes its own chain hash and deliberately does not reproduce BuildKit's cache key, so it will not invent a Dockerfile reason for this.",
			Location: &model.Location{
				File: "Dockerfile", Line: 2, EndLine: 2, Stage: "builder", Step: 2,
			},
			Evidence: model.Evidence{
				Kind: model.EvStatic, Key: "chain_identical",
				Before: ptr("9f2a11cc83de"), After: ptr("9f2a11cc83de"),
				Note: "chain hash unchanged at 9f2a11cc83de; observed cached=false with a fully observed baseline",
			},
			Impact: model.Impact{Steps: []int{2, 3, 4}, WastedMS: 61000},
		}},
		Steps: []model.Step{
			{N: 1, Stage: "builder", Instruction: "FROM", Text: "FROM golang:1.23", Line: 1, Status: model.StatusCached},
			{N: 2, Stage: "builder", Instruction: "COPY", Text: "COPY go.mod go.sum ./", Line: 2, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 300},
			{N: 3, Stage: "builder", Instruction: "RUN", Text: "RUN go mod download", Line: 3, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 38000},
			{N: 4, Stage: "builder", Instruction: "RUN", Text: "RUN go build ./...", Line: 4, Status: model.StatusMiss, Cause: cause(model.CauseCollateral), DurationMS: 22700},
		},
		Env: model.Env{
			CacheFrom: []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}},
		},
	}
}

// fullyCached is the run where the tool's whole job is to say "nothing wasted"
// and then get out of the way.
func fullyCached() model.Report {
	return model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: "0.2.0",
		Build: model.Build{
			ID: "series-hit", Run: "01JQHIT0002",
			Target: "runtime", Platform: "linux/arm64", DurationMS: 2100,
			BaselineRun: ptr("01JQHIT0001"), BaselineAgeS: i64(140),
		},
		Verdict: model.Verdict{
			Code: model.VerdictFullyCached, Tier: 0, Confidence: model.Certain,
			Summary: "Nothing changed and nothing rebuilt: every step was restored from cache.",
		},
		Steps: []model.Step{
			{N: 1, Stage: "builder", Instruction: "FROM", Text: "FROM node:20", Line: 1, Status: model.StatusCached},
			{N: 2, Stage: "builder", Instruction: "RUN", Text: "RUN npm ci", Line: 2, Status: model.StatusCached},
			{N: 3, Stage: "runtime", Instruction: "FROM", Text: "FROM node:20-alpine", Line: 4, Status: model.StatusSkipped},
		},
	}
}

// fixtures is the golden corpus, in a fixed order so goldens are stable.
func fixtures() []struct {
	name string
	rep  model.Report
} {
	return []struct {
		name string
		rep  model.Report
	}{
		{"case_a_bust", caseABust()},
		{"case_a_fileset", caseAFileset()},
		{"case_b_modemin", caseBModeMin()},
		{"case_c_firstrun", caseCFirstRun()},
		{"base_moved", baseMoved()},
		{"unexplained", unexplained()},
		{"fully_cached", fullyCached()},
	}
}
