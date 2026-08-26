package rules

import (
	"strings"
	"testing"

	"github.com/sibikrish3000/dcd/internal/model"
)

func TestUnpinnedInstall(t *testing.T) {
	cases := []struct {
		name      string
		src       string
		wantRules []string // substrings expected somewhere in the finding titles
		wantNone  []string // substrings that must NOT appear in any title
		wantCount int
	}{
		{
			name:      "unpinned apt-get install",
			src:       "FROM ubuntu\nRUN apt-get update && apt-get install -y --no-install-recommends curl\n",
			wantRules: []string{"apt-get install without a version pin"},
			wantCount: 1,
		},
		{
			name:      "pinned apt-get install has no version finding",
			src:       "FROM ubuntu\nRUN apt-get update && apt-get install -y --no-install-recommends curl=7.68.0-1ubuntu2\n",
			wantNone:  []string{"apt-get install without a version pin"},
			wantCount: 0,
		},
		{
			name:      "apt-get update in a separate RUN from install",
			src:       "FROM ubuntu\nRUN apt-get update\nRUN apt-get install -y --no-install-recommends curl=7.68.0-1ubuntu2\n",
			wantRules: []string{"apt-get update is in a separate RUN from the install it feeds"},
			wantCount: 1,
		},
		{
			name:      "apt-get update and install combined has no stale-index finding",
			src:       "FROM ubuntu\nRUN apt-get update && apt-get install -y --no-install-recommends curl=7.68.0-1ubuntu2\n",
			wantNone:  []string{"separate RUN"},
			wantCount: 0,
		},
		{
			name:      "missing --no-install-recommends",
			src:       "FROM ubuntu\nRUN apt-get update && apt-get install -y curl=7.68.0-1ubuntu2\n",
			wantRules: []string{"without --no-install-recommends"},
			wantCount: 1,
		},
		{
			name:      "apk add without a pin",
			src:       "FROM alpine\nRUN apk add curl\n",
			wantRules: []string{"apk install without a version pin"},
			wantCount: 1,
		},
		{
			name:      "apk add with a pin",
			src:       "FROM alpine\nRUN apk add curl=8.9.1-r2\n",
			wantNone:  []string{"apk install without a version pin"},
			wantCount: 0,
		},
		{
			name:      "pip install a bare package is unpinned",
			src:       "FROM python:3.12\nRUN pip install flask\n",
			wantRules: []string{"pip install without a version pin"},
			wantCount: 1,
		},
		{
			name:      "pip install with == is pinned",
			src:       "FROM python:3.12\nRUN pip install flask==3.0.0\n",
			wantNone:  []string{"pip install without a version pin"},
			wantCount: 0,
		},
		{
			name:      "pip install -r requirements.txt must never be flagged",
			src:       "FROM python:3.12\nRUN pip install -r requirements.txt\n",
			wantNone:  []string{"pip install without a version pin"},
			wantCount: 0,
		},
		{
			name:      "pip install -r combined with a bare package still flags the bare one",
			src:       "FROM python:3.12\nRUN pip install -r requirements.txt flask\n",
			wantRules: []string{"pip install without a version pin"},
			wantCount: 1,
		},
		{
			name:      "pip install -e . editable install is not an unpinned package",
			src:       "FROM python:3.12\nRUN pip install -e .\n",
			wantNone:  []string{"pip install without a version pin"},
			wantCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{Dockerfile: parseForTest(t, tc.src)}
			got := (unpinnedPackageInstall{}).Check(in)

			titles := make([]string, len(got))
			for i, f := range got {
				titles[i] = f.Title
			}
			for _, want := range tc.wantRules {
				if !anyContains(titles, want) {
					t.Errorf("titles %v do not contain %q", titles, want)
				}
			}
			for _, none := range tc.wantNone {
				if anyContains(titles, none) {
					t.Errorf("titles %v unexpectedly contain %q", titles, none)
				}
			}
			if tc.wantCount > 0 && len(got) < tc.wantCount {
				t.Errorf("got %d findings, want at least %d: %v", len(got), tc.wantCount, titles)
			}
		})
	}
}

// TestUnpinnedInstallMultiplePackagesOnePinnedOneNot: a single unpinned
// package among several pinned ones must still be caught.
func TestUnpinnedInstallMultiplePackagesOnePinnedOneNot(t *testing.T) {
	in := Input{Dockerfile: parseForTest(t,
		"FROM ubuntu\nRUN apt-get install -y --no-install-recommends curl=7.68.0-1 git\n")}
	got := (unpinnedPackageInstall{}).Check(in)
	if !anyContains(titlesOf(got), "apt-get install without a version pin") {
		t.Errorf("a mix of pinned and unpinned packages was not flagged: %v", titlesOf(got))
	}
}

func titlesOf(fs []model.Finding) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Title
	}
	return out
}

func anyContains(list []string, substr string) bool {
	for _, s := range list {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}
