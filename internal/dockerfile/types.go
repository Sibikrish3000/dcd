// Package dockerfile wraps BuildKit's own Dockerfile parser. Every line number
// dcd reports comes from this AST; nothing here guesses with a regex.
package dockerfile

// File is a parsed Dockerfile.
type File struct {
	Path            string // relative to the context root
	EscapeChar      rune   // from the escape directive, default '\\'
	SyntaxDirective string // "" when absent
	Stages          []Stage
	// GlobalArgs are ARGs declared before the first FROM: in scope for FROM
	// lines, and not for step bodies unless redeclared.
	GlobalArgs []Arg
}

// Stage is one FROM block.
type Stage struct {
	Name     string // "" when unnamed
	Index    int
	BaseRef  string // as written, pre-expansion
	BaseExpr string // post-ARG-expansion
	Platform string // from FROM --platform
	Line     int
	Steps    []Instruction
	// DependsOn names stages this one reads from, via FROM, COPY --from or
	// RUN --mount=type=bind,from=.
	DependsOn []string
}

// Instruction is one command in a stage.
type Instruction struct {
	N        int    // build-wide step number, as printed
	Cmd      string // uppercase: RUN, COPY, ADD, ARG, ...
	Text     string // as written, continuations joined
	Norm     string // post-ARG-expansion, canonicalized
	Line     int
	EndLine  int
	JSONForm bool // exec form, e.g. RUN ["a","b"]
	Heredocs []string

	// Sources and Dest are set for COPY/ADD. From is the --from value.
	Sources []string
	Dest    string
	From    string
	Chown   string
	Chmod   string

	Mounts []Mount

	// ArgsInScope lists the build args in scope at this instruction, sorted.
	// It is every arg declared above it, not only the ones it references: an
	// ARG participates in the cache key of every step after its declaration,
	// which is the part that surprises people.
	ArgsInScope []string
	// ArgScope is those args with their resolved values, so the chain hash can
	// fold them in and a changed value can be attributed to the exact steps it
	// invalidated. Recorded per instruction because an ARG may be redeclared
	// mid-stage with a different default.
	ArgScope map[string]string
}

// Mount is a parsed RUN --mount flag.
type Mount struct {
	Type   string
	Target string
	From   string
	ID     string
	// AffectsKey: bind mounts do, cache/secret/tmpfs/ssh do not. Users
	// believe the opposite, so this is stated explicitly rather than inferred
	// at each use site.
	AffectsKey bool
}

// Arg is an ARG declaration with its default.
type Arg struct {
	Key     string
	Default *string
	Line    int
}
