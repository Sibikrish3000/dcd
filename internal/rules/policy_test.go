package rules

import (
	"testing"

	"github.com/sibikrish3000/dcd/internal/model"
)

func TestShouldShow(t *testing.T) {
	cases := []struct {
		name string
		in   ShowInput
		want bool
		why  string
	}{
		{
			name: "first run, no baseline",
			in:   ShowInput{Verdict: model.VerdictNoBaseline},
			want: true,
			why:  "static advice is what carries the empty first invocation",
		},
		{
			name: "fully cached",
			in:   ShowInput{Verdict: model.VerdictFullyCached},
			want: false,
			why:  "nothing wasted; printing findings here is a lecture nobody asked for",
		},
		{
			name: "fully cached but forced",
			in:   ShowInput{Verdict: model.VerdictFullyCached, Forced: true},
			want: true,
			why:  "an explicit request must win over the fully-cached suppression",
		},
		{
			name: "cache was invalidated",
			in:   ShowInput{Verdict: model.VerdictCacheInvalidated},
			want: true,
			why:  "there was waste to explain, so Tier 4 has something to add",
		},
		{
			name: "cache was misconfigured",
			in:   ShowInput{Verdict: model.VerdictCacheMisconfigured},
			want: true,
			why:  "a Tier 0 halt still leaves the static advice as useful output",
		},
		{
			name: "cache was unavailable",
			in:   ShowInput{Verdict: model.VerdictCacheUnavailable},
			want: true,
			why:  "nothing could hit, so advice is the only actionable part of the report",
		},
		{
			name: "unexplained miss",
			in:   ShowInput{Verdict: model.VerdictUnexplainedMiss},
			want: true,
			why:  "dcd has no Tier 0-3 answer, so it must not also withhold the Tier 4 ones",
		},
		{
			// The zero value is not a verdict any caller should pass, but it
			// must not silently suppress output: unset reads as "not proven
			// fully cached", which errs toward showing.
			name: "the zero verdict shows rather than hides",
			in:   ShowInput{},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldShow(tc.in); got != tc.want {
				t.Errorf("ShouldShow(%+v) = %v, want %v (%s)", tc.in, got, tc.want, tc.why)
			}
		})
	}
}
