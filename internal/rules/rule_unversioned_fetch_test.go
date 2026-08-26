package rules

import "testing"

func TestUnversionedRemoteFetch(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"curl piped into sh", "FROM alpine\nRUN curl -fsSL https://get.example.com/install.sh | sh\n", true},
		{"curl piped into bash", "FROM alpine\nRUN curl -fsSL https://get.example.com/install.sh | bash\n", true},
		{"wget piped into bash", "FROM alpine\nRUN wget -O- https://get.example.com/install.sh | bash\n", true},
		{"curl piped into sudo bash", "FROM alpine\nRUN curl -fsSL https://get.example.com/install.sh | sudo bash\n", true},
		{"curl piped into jq is unrelated", "FROM alpine\nRUN curl -s https://api.example.com/data | jq .\n", false},
		{"curl piped into tar is unrelated", "FROM alpine\nRUN curl -sL https://example.com/x.tar.gz | tar xz\n", false},
		{"curl without a pipe at all", "FROM alpine\nRUN curl -o /tmp/x https://example.com/x\n", false},
		{"plain RUN with no curl or wget", "FROM alpine\nRUN echo hello\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{Dockerfile: parseForTest(t, tc.src)}
			got := (unversionedRemoteFetch{}).Check(in)
			if (len(got) > 0) != tc.want {
				t.Errorf("Check(%q) produced %d findings, want any=%v", tc.src, len(got), tc.want)
			}
		})
	}
}

func TestADDRemoteURL(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{
			name: "no version or digest — flagged",
			src:  "FROM alpine\nADD https://example.com/tool.tar.gz /tmp/\n",
			want: true,
		},
		{
			name: "semver in the URL — not flagged",
			src:  "FROM alpine\nADD https://example.com/tool-1.2.3.tar.gz /tmp/\n",
			want: false,
		},
		{
			name: "v-prefixed semver — not flagged",
			src:  "FROM alpine\nADD https://example.com/releases/v2.0.1/tool.tar.gz /tmp/\n",
			want: false,
		},
		{
			name: "sha256 digest in the URL — not flagged",
			src:  "FROM alpine\nADD https://example.com/blobs/e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855 /tmp/\n",
			want: false,
		},
		{
			name: "local source is never flagged, ADD or not",
			src:  "FROM alpine\nADD ./local-file.tar.gz /tmp/\n",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{Dockerfile: parseForTest(t, tc.src)}
			got := (unversionedRemoteFetch{}).Check(in)
			if (len(got) > 0) != tc.want {
				t.Errorf("Check(%q) produced %d findings, want any=%v: %+v", tc.src, len(got), tc.want, got)
			}
		})
	}
}
