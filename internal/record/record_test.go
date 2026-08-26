package record

import (
	"testing"
	"time"

	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// TestRedactionCoversTheKeysThatLeak. Build-arg values are stored because an
// arg change is a Tier 2 root cause — which means the snapshot on disk, and
// every bundle `dcd export` hands to a CI artifact, would otherwise carry
// whatever someone passed as --build-arg NPM_TOKEN.
func TestRedactionCoversTheKeysThatLeak(t *testing.T) {
	in := map[string]string{
		"NODE_ENV":     "production",
		"NPM_TOKEN":    "npm_livevalue",
		"aws_secret":   "shhh",
		"API_KEY":      "k-123",
		"DB_PASSWORD":  "hunter2",
		"GH_TOKEN":     "ghp_xxx",
		"CACHE_BUSTER": "3",
		"TOKEN":        "bare",
	}
	out := RedactArgs(in)

	for _, k := range []string{"NPM_TOKEN", "aws_secret", "API_KEY", "DB_PASSWORD", "GH_TOKEN", "TOKEN"} {
		if out[k] != snapshot.RedactedValue {
			t.Errorf("%s = %q, want it redacted", k, out[k])
		}
	}
	// Over-redaction is its own failure: the value is the evidence a finding
	// prints, so anything not credential-shaped must survive intact.
	if out["NODE_ENV"] != "production" {
		t.Errorf("NODE_ENV = %q, want the real value", out["NODE_ENV"])
	}
	if out["CACHE_BUSTER"] != "3" {
		t.Errorf("CACHE_BUSTER = %q, want the real value", out["CACHE_BUSTER"])
	}
	if len(out) != len(in) {
		t.Errorf("redaction changed the key set: %d keys, want %d", len(out), len(in))
	}
}

// TestNewRedactsBeforeItReturns closes the path that matters: no caller should
// have to remember to redact, because the one that forgets writes the secret to
// disk.
func TestNewRedactsBeforeItReturns(t *testing.T) {
	f := parse(t, "FROM alpine\nRUN echo hi\n")
	snap, err := New(Options{
		File:    f,
		BuildID: "b1",
		Run:     "r1",
		Now:     time.Now(),
		Env: snapshot.Env{
			BuildArgs: map[string]string{"NPM_TOKEN": "npm_live", "NODE_ENV": "production"},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := snap.Env.BuildArgs["NPM_TOKEN"]; got != snapshot.RedactedValue {
		t.Errorf("recorded NPM_TOKEN = %q; a secret reached the snapshot", got)
	}
	if got := snap.Env.BuildArgs["NODE_ENV"]; got != "production" {
		t.Errorf("recorded NODE_ENV = %q, want production", got)
	}
}

func TestNewRecordsIdentityAndSchema(t *testing.T) {
	f := parse(t, "FROM alpine\nRUN echo hi\n")
	at := time.Date(2026, 8, 25, 10, 30, 0, 0, time.FixedZone("IST", 5*3600+1800))

	snap, err := New(Options{File: f, BuildID: "b1", Run: "r1", ToolVersion: "0.2.0", Now: at, DurationMS: 4200})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if snap.Schema != snapshot.SchemaVersion {
		t.Errorf("Schema = %d, want %d", snap.Schema, snapshot.SchemaVersion)
	}
	if snap.BuildID != "b1" || snap.Run != "r1" || snap.ToolVersion != "0.2.0" {
		t.Errorf("identity not recorded: %+v", snap)
	}
	if snap.DurationMS != 4200 {
		t.Errorf("DurationMS = %d, want 4200", snap.DurationMS)
	}
	// Stored in UTC so two runners in different zones produce comparable,
	// sortable records.
	if snap.TS.Location() != time.UTC {
		t.Errorf("TS location = %v, want UTC", snap.TS.Location())
	}
	if !snap.TS.Equal(at) {
		t.Errorf("TS = %v, want the same instant as %v", snap.TS, at)
	}
}

// TestNewCarriesTheBuildOutcome: baseline selection reads these off the
// record, so a build outcome that stops at the CLI is a baseline that cannot
// be filtered.
func TestNewCarriesTheBuildOutcome(t *testing.T) {
	f := parse(t, "FROM alpine\nRUN echo hi\n")
	snap, err := New(Options{
		File:           f,
		BuildID:        "b1",
		Run:            "r1",
		Now:            time.Now(),
		ExitCode:       17,
		Degraded:       true,
		DegradedReason: "--progress=plain",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if snap.ExitCode != 17 {
		t.Errorf("ExitCode = %d, want 17", snap.ExitCode)
	}
	if !snap.Degraded || snap.DegradedReason != "--progress=plain" {
		t.Errorf("Degraded=%v reason=%q, want true/--progress=plain", snap.Degraded, snap.DegradedReason)
	}
}

// TestNewDefaultsToACleanOutcome pins the polarity that keeps existing records
// and every `dcd record` snapshot usable as a baseline.
func TestNewDefaultsToACleanOutcome(t *testing.T) {
	f := parse(t, "FROM alpine\nRUN echo hi\n")
	snap, err := New(Options{File: f, BuildID: "b1", Run: "r1", Now: time.Now()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if snap.ExitCode != 0 || snap.Degraded {
		t.Errorf("ExitCode=%d Degraded=%v, want a clean outcome by default", snap.ExitCode, snap.Degraded)
	}
}

// TestNewInfersDegradedFromAReasonAlone: a caller that sets only the reason
// still gets a record that filters correctly — the same force-it-here rule as
// build-arg redaction.
func TestNewInfersDegradedFromAReasonAlone(t *testing.T) {
	f := parse(t, "FROM alpine\nRUN echo hi\n")
	snap, err := New(Options{
		File: f, BuildID: "b1", Run: "r1", Now: time.Now(),
		DegradedReason: "rawjson progress could not be parsed",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !snap.Degraded {
		t.Error("Degraded = false despite a DegradedReason being set")
	}
}

func TestNewRecordsBasesWithPinning(t *testing.T) {
	f := parse(t, "FROM node:20 AS builder\nRUN npm ci\n\nFROM alpine@sha256:deadbeef AS runtime\nRUN echo hi\n")
	snap, err := New(Options{
		File:    f,
		BuildID: "b1",
		Run:     "r1",
		Now:     time.Now(),
		Bases:   map[string]snapshot.Base{"builder": {Ref: "node:20", Digest: "sha256:resolved"}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(snap.Bases) != 2 {
		t.Fatalf("recorded %d bases, want 2", len(snap.Bases))
	}
	if snap.Bases[0].Digest != "sha256:resolved" {
		t.Errorf("builder digest = %q, want the resolved one: Tier 1 has nothing to compare without it", snap.Bases[0].Digest)
	}
	if snap.Bases[0].Pinned {
		t.Error("node:20 marked as pinned; mutable_base_tag would never fire")
	}
	if !snap.Bases[1].Pinned {
		t.Error("a base referenced by digest is not marked pinned; dcd would advise pinning something already pinned")
	}
}

// TestNewFailsLoudlyWithoutAContext: a COPY with no walked context is a
// programming error, and silently recording an empty fileset would make every
// context change look like nothing changed.
func TestNewFailsLoudlyWithoutAContext(t *testing.T) {
	f := parse(t, "FROM alpine\nCOPY . .\n")
	if _, err := New(Options{File: f, BuildID: "b1", Run: "r1", Now: time.Now()}); err == nil {
		t.Error("New succeeded for a COPY with no context walked")
	}

	// A Dockerfile that reads no context is fine without one.
	g := parse(t, "FROM alpine\nRUN echo hi\n")
	if _, err := New(Options{File: g, BuildID: "b1", Run: "r1", Now: time.Now()}); err != nil {
		t.Errorf("New failed for a Dockerfile that reads no context: %v", err)
	}
}

func TestBuildIDIsStableAcrossContentAndSensitiveToScope(t *testing.T) {
	base := snapshot.BuildID("/repo", "Dockerfile", "runtime", "linux/arm64")

	if base != snapshot.BuildID("/repo", "Dockerfile", "runtime", "linux/arm64") {
		t.Error("BuildID is not deterministic")
	}
	for _, tc := range []struct {
		name string
		got  string
	}{
		{"context path", snapshot.BuildID("/other", "Dockerfile", "runtime", "linux/arm64")},
		{"dockerfile path", snapshot.BuildID("/repo", "docker/Dockerfile", "runtime", "linux/arm64")},
		{"target stage", snapshot.BuildID("/repo", "Dockerfile", "dev", "linux/arm64")},
		{"platform", snapshot.BuildID("/repo", "Dockerfile", "runtime", "linux/amd64")},
	} {
		if tc.got == base {
			t.Errorf("BuildID ignores the %s; two incomparable builds would share a series", tc.name)
		}
	}

	// Field boundaries must not be forgeable, or a context path could collide
	// with a different path plus dockerfile.
	if snapshot.BuildID("/repo/x", "Dockerfile", "", "") == snapshot.BuildID("/repo", "xDockerfile", "", "") {
		t.Error("BuildID fields run together")
	}
}
