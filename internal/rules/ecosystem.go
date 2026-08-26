package rules

import (
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
)

// Detect is the one shared ecosystem detector, reused by every rule that
// needs to know "is this a Node project" — so there is a single notion of
// that question instead of three inconsistent ones.
//
// It reads only the parsed Dockerfile: a RUN instruction's normalized text is
// matched against each known ecosystem's install-command phrases. This is
// deliberately Dockerfile-only, not context-derived — running before any
// context walk happens, and requiring no file content — because it is itself
// an input to the context walk (buildctx.Context.Summary needs the detected
// ecosystems to classify build-output directories and build its file
// interest list).
func Detect(f *dockerfile.File) []Ecosystem {
	if f == nil {
		return nil
	}
	found := map[string]bool{}
	for _, st := range f.Stages {
		for _, ins := range st.Steps {
			if ins.Cmd != "RUN" {
				continue
			}
			for _, eco := range knownEcosystems {
				if found[eco.Name] {
					continue
				}
				if matchesInstall(ins.Norm, eco) {
					found[eco.Name] = true
				}
			}
		}
	}

	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)

	out := make([]Ecosystem, 0, len(names))
	for _, n := range names {
		out = append(out, byName[n])
	}
	return out
}

// matchesInstall reports whether a RUN's normalized text contains one of an
// ecosystem's install-command phrases, at a word boundary.
//
// A plain substring check was the first version of this, and it broke on the
// first real test: "cargo build" contains "go build" as a literal substring
// ("car-go build"), so a Rust project's cargo build was detected as a Go
// project too. Word-boundary matching is the fix — \b requires the character
// before "go" to not be a letter, which "r" is, so it correctly stops
// matching inside "cargo".
func matchesInstall(norm string, eco Ecosystem) bool {
	for _, cmd := range eco.InstallCmds {
		if installCmdPatterns[cmd].MatchString(norm) {
			return true
		}
	}
	return false
}

// installCmdPatterns is one compiled regexp per install-command phrase across
// every known ecosystem, built once at load time from the closed
// knownEcosystems literal — read-only afterward, so no locking is needed
// around what would otherwise be a lazily-populated shared map.
var installCmdPatterns = func() map[string]*regexp.Regexp {
	m := map[string]*regexp.Regexp{}
	for _, eco := range knownEcosystems {
		for _, cmd := range eco.InstallCmds {
			if _, ok := m[cmd]; !ok {
				m[cmd] = regexp.MustCompile(`\b` + regexp.QuoteMeta(cmd) + `\b`)
			}
		}
	}
	return m
}()

// knownEcosystems is the closed set Detect matches against. Install command
// phrases are checked against Norm, which is already ARG-expanded and
// canonicalized, so `RUN ["npm", "ci"]` and `RUN npm ci` both match.
var knownEcosystems = []Ecosystem{
	{
		Name:          "node",
		Manifests:     []string{"package.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml"},
		ManifestGlobs: []string{"package.json", "package*.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml"},
		Outputs:       []string{"node_modules", "dist", ".next", "build", "out"},
		InstallCmds:   []string{"npm ci", "npm install", "npm i ", "yarn install", "yarn add", "pnpm install", "pnpm i "},
	},
	{
		Name:          "python",
		Manifests:     []string{"requirements.txt", "pyproject.toml", "poetry.lock", "Pipfile", "Pipfile.lock"},
		ManifestGlobs: []string{"requirements*.txt", "pyproject.toml", "poetry.lock", "Pipfile", "Pipfile.lock"},
		Outputs:       []string{"__pycache__", ".venv", "venv"},
		InstallCmds:   []string{"pip install", "pip3 install", "poetry install", "pipenv install"},
	},
	{
		Name:          "go",
		Manifests:     []string{"go.mod", "go.sum"},
		ManifestGlobs: []string{"go.mod", "go.sum"},
		Outputs:       nil, // no conventional checked-in build-output dir
		InstallCmds:   []string{"go mod download", "go build", "go install"},
	},
	{
		Name:          "rust",
		Manifests:     []string{"Cargo.toml", "Cargo.lock"},
		ManifestGlobs: []string{"Cargo.toml", "Cargo.lock"},
		Outputs:       []string{"target"},
		InstallCmds:   []string{"cargo build", "cargo install", "cargo fetch"},
	},
	{
		Name:          "ruby",
		Manifests:     []string{"Gemfile", "Gemfile.lock"},
		ManifestGlobs: []string{"Gemfile", "Gemfile.lock"},
		Outputs:       nil,
		InstallCmds:   []string{"bundle install"},
	},
}

var byName = func() map[string]Ecosystem {
	m := make(map[string]Ecosystem, len(knownEcosystems))
	for _, e := range knownEcosystems {
		m[e.Name] = e
	}
	return m
}()

// isManifestSource reports whether a COPY/ADD source, by basename, is scoped
// to one of an ecosystem's manifests — as opposed to a broad copy that would
// pull in source too. Only the basename is matched: a COPY source in these
// rules is essentially always a bare filename or a root-relative glob, and
// matching on the basename is what makes "package*.json" recognizable as
// manifest-scoped without hand-listing every glob variant a Dockerfile author
// might write.
func isManifestSource(eco Ecosystem, src string) bool {
	base := path.Base(strings.TrimSuffix(src, "/"))
	for _, glob := range eco.ManifestGlobs {
		if ok, err := path.Match(glob, base); ok && err == nil {
			return true
		}
	}
	return false
}
