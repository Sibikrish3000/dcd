package rules

import "testing"

func TestShouldShow(t *testing.T) {
	cases := []struct {
		name string
		in   ShowInput
		want bool
		why  string
	}{
		{
			name: "first run, no baseline",
			in:   ShowInput{HasBaseline: false, FullyCached: false},
			want: true,
			why:  "static advice is what carries the empty first invocation",
		},
		{
			name: "no baseline even if somehow fully cached",
			in:   ShowInput{HasBaseline: false, FullyCached: true},
			want: true,
			why:  "no_baseline always shows Tier 4, regardless of the cache proxy",
		},
		{
			name: "baseline exists, fully cached, not forced",
			in:   ShowInput{HasBaseline: true, FullyCached: true},
			want: false,
			why:  "nothing wasted; printing findings here is a lecture nobody asked for",
		},
		{
			name: "baseline exists, cache missed",
			in:   ShowInput{HasBaseline: true, FullyCached: false},
			want: true,
			why:  "there was waste to explain, so Tier 4 has something to add",
		},
		{
			name: "baseline exists, fully cached, but forced",
			in:   ShowInput{HasBaseline: true, FullyCached: true, Forced: true},
			want: true,
			why:  "an explicit request must win over the fully-cached suppression",
		},
		{
			name: "forced and no baseline",
			in:   ShowInput{HasBaseline: false, FullyCached: false, Forced: true},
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
