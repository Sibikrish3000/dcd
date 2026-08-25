// Package invoke runs the build and captures what BuildKit reports about it.
//
// dcd invokes buildx itself rather than parsing output someone pasted, which is
// what makes structured progress available at all: the default TTY renderer
// rewrites lines in place and is unparseable, and `--progress=plain` throws away
// the cached flag's precision. Controlling the invocation is the difference
// between reading a log and reading data.
package invoke

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// rawjson is one line of `--progress=rawjson`. Each line is a delta: the same
// vertex appears repeatedly, first with a start time, later with a completion,
// so the last observation of a digest wins.
//
// It arrives on **stderr**, not stdout — stdout carries build output such as an
// exported image. Reading the wrong stream yields an empty parse and a snapshot
// that claims nothing ran.
type rawLine struct {
	Vertexes []rawVertex `json:"vertexes"`
}

type rawVertex struct {
	Digest    string     `json:"digest"`
	Inputs    []string   `json:"inputs"`
	Name      string     `json:"name"`
	Started   *time.Time `json:"started"`
	Completed *time.Time `json:"completed"`
	Cached    bool       `json:"cached"`
	Error     string     `json:"error"`
}

// Vertex is one build operation as BuildKit reported it, after deltas are
// folded together.
type Vertex struct {
	Digest string
	Name   string
	Inputs []string

	// Stage is the stage name parsed from the vertex name, empty for a
	// single-stage build or an internal operation.
	Stage string
	// Index is the step's position within its stage, 1-based and counting the
	// FROM. Total is the stage's step count. Both are zero for internal
	// operations.
	Index int
	Total int
	// Text is the instruction as BuildKit rendered it, with the "[stage k/n] "
	// prefix removed.
	Text string
	// Internal marks BuildKit's own bookkeeping vertices — loading the
	// Dockerfile, the context, image metadata. They are not build steps and
	// must never be attributed to a Dockerfile line.
	Internal bool

	Cached     bool
	Error      string
	Started    time.Time
	Completed  time.Time
	DurationMS int64
}

// ParseProgress folds a rawjson stream into vertices, in first-seen order.
//
// Unparseable lines are skipped rather than fatal. The rawjson schema is not
// versioned and buildx may add fields or emit a line dcd does not model; losing
// one status line degrades a duration, whereas failing the parse would lose the
// whole build's evidence.
func ParseProgress(r io.Reader) ([]Vertex, error) {
	byDigest := map[string]*Vertex{}
	var order []string

	sc := bufio.NewScanner(r)
	// Build logs embedded in a status line can be long; the default 64KB token
	// limit truncates them and would drop the vertex that shares the line.
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] != '{' {
			// buildx writes plain diagnostics to the same stream, notably on
			// failure. They are not JSON and are not ours to interpret here.
			continue
		}
		var parsed rawLine
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			continue
		}
		for _, rv := range parsed.Vertexes {
			v, seen := byDigest[rv.Digest]
			if !seen {
				v = &Vertex{Digest: rv.Digest}
				byDigest[rv.Digest] = v
				order = append(order, rv.Digest)
			}
			applyDelta(v, rv)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("invoke: read progress: %w", err)
	}

	out := make([]Vertex, 0, len(order))
	for _, d := range order {
		out = append(out, *byDigest[d])
	}
	return out, nil
}

func applyDelta(v *Vertex, rv rawVertex) {
	if rv.Name != "" && rv.Name != v.Name {
		v.Name = rv.Name
		v.Stage, v.Index, v.Total, v.Text, v.Internal = parseVertexName(rv.Name)
	}
	if len(rv.Inputs) > 0 {
		v.Inputs = rv.Inputs
	}
	// Cached is sticky: BuildKit reports it once, and a later delta carrying
	// only timings must not clear it.
	if rv.Cached {
		v.Cached = true
	}
	if rv.Error != "" {
		v.Error = rv.Error
	}
	if rv.Started != nil {
		v.Started = *rv.Started
	}
	if rv.Completed != nil {
		v.Completed = *rv.Completed
	}
	if !v.Started.IsZero() && !v.Completed.IsZero() {
		v.DurationMS = v.Completed.Sub(v.Started).Milliseconds()
	}
}

// vertexName matches "[builder 3/7] COPY src ./src", "[2/2] RUN echo hi" and
// "[internal] load build context".
var vertexName = regexp.MustCompile(`^\[([^\]]*)\]\s*(.*)$`)

// parseVertexName splits a vertex name into stage, position and instruction.
//
// The bracketed prefix carries the position *within a stage*, not the build-wide
// step number dcd prints, and the stage name is omitted entirely in a
// single-stage build. Both facts have to be handled here or step attribution
// silently shifts by one stage.
func parseVertexName(name string) (stage string, index, total int, text string, internal bool) {
	m := vertexName.FindStringSubmatch(name)
	if m == nil {
		return "", 0, 0, name, false
	}
	prefix, body := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	if prefix == "internal" {
		return "", 0, 0, body, true
	}

	// The position is the last space-separated field of the prefix; anything
	// before it is the stage name, which may itself contain spaces in a
	// platform-qualified build.
	fields := strings.Fields(prefix)
	if len(fields) == 0 {
		return "", 0, 0, body, false
	}
	idx, tot, ok := parsePosition(fields[len(fields)-1])
	if !ok {
		return prefix, 0, 0, body, false
	}
	if len(fields) > 1 {
		stage = strings.Join(fields[:len(fields)-1], " ")
	}
	return stage, idx, tot, body, false
}

func parsePosition(s string) (index, total int, ok bool) {
	slash := strings.IndexByte(s, '/')
	if slash <= 0 || slash == len(s)-1 {
		return 0, 0, false
	}
	i, err := strconv.Atoi(s[:slash])
	if err != nil {
		return 0, 0, false
	}
	t, err := strconv.Atoi(s[slash+1:])
	if err != nil {
		return 0, 0, false
	}
	return i, t, true
}
