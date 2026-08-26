package rules

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
)

func init() { Register(unversionedRemoteFetch{}) }

// unversionedRemoteFetch is rule 5: curl ... | sh, wget ... | bash, and
// ADD <remote-url> where the URL carries no version or digest. Contents
// change silently upstream; the layer caches forever and then abruptly
// doesn't, with no Dockerfile edit to explain why.
type unversionedRemoteFetch struct{}

func (unversionedRemoteFetch) Name() string { return "unversioned_remote_fetch" }

func (unversionedRemoteFetch) Check(in Input) []model.Finding {
	if in.Dockerfile == nil {
		return nil
	}
	var out []model.Finding
	for _, st := range in.Dockerfile.Stages {
		for i := range st.Steps {
			ins := &st.Steps[i]
			switch ins.Cmd {
			case "RUN":
				if isPipedShellFetch(ins.Text) {
					out = append(out, model.Finding{
						Rule:     "unversioned_remote_fetch",
						Tier:     4,
						Severity: model.SeverityWarning,
						Title:    "Remote script piped straight into a shell",
						Detail: fmt.Sprintf(
							"%s downloads and executes a script in one step with no pinned version or "+
								"checksum. The URL's content can change upstream at any time — the layer "+
								"caches until it does, then busts with nothing in your Dockerfile having moved.",
							ins.Text),
						Location: &model.Location{File: in.Context.Dockerfile, Stage: st.Name, Line: ins.Line, EndLine: ins.EndLine, Step: ins.N},
						Evidence: model.Evidence{Kind: model.EvStatic, Key: "curl-pipe-shell"},
					})
				}
			case "ADD":
				for _, src := range ins.Sources {
					if url, ok := remoteURL(src); ok && !looksVersioned(url) {
						out = append(out, model.Finding{
							Rule:     "unversioned_remote_fetch",
							Tier:     4,
							Severity: model.SeverityWarning,
							Title:    "ADD fetches a remote URL with no version or digest",
							Detail: fmt.Sprintf(
								"%s has no version or checksum in the URL. Unlike a local COPY, ADD with a "+
									"remote URL participates in the cache key by the URL text, not by content — "+
									"so this layer stays cached even after the file at that URL changes, and "+
									"only busts if the URL string itself changes.",
								url),
							Location: &model.Location{File: in.Context.Dockerfile, Stage: st.Name, Line: ins.Line, EndLine: ins.EndLine, Step: ins.N},
							Evidence: model.Evidence{Kind: model.EvStatic, Key: "add-remote-url", Note: url},
						})
					}
				}
			}
		}
	}
	return out
}

// isPipedShellFetch matches curl/wget piped into a shell interpreter. This is
// intentionally specific — curl piped into something else (jq, tar) is a
// different, unrelated pattern and must not be flagged.
var pipedShellFetch = regexp.MustCompile(`\b(curl|wget)\b[^|]*\|\s*(sudo\s+)?(sh|bash|zsh)\b`)

func isPipedShellFetch(cmd string) bool {
	return pipedShellFetch.MatchString(cmd)
}

func remoteURL(src string) (string, bool) {
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return src, true
	}
	return "", false
}

// looksVersioned is a soft heuristic, appropriate for an advisory rule: a
// digest-length hex string, or something semver-shaped, is treated as
// intentionally pinned. Anything else is flagged. False negatives (missing a
// real pin written in an unusual way) are the acceptable failure mode here —
// false positives are not.
var (
	hexDigest  = regexp.MustCompile(`\b[0-9a-fA-F]{40,64}\b`)
	semverLike = regexp.MustCompile(`\bv?\d+\.\d+(\.\d+)?\b`)
)

func looksVersioned(url string) bool {
	return hexDigest.MatchString(url) || semverLike.MatchString(url)
}
