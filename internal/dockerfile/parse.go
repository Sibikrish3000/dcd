package dockerfile

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
)

// ParseOptions configures a parse.
type ParseOptions struct {
	// Path is the Dockerfile path relative to the context root, reported in
	// every finding's location.
	Path string
	// BuildArgs are the resolved --build-arg values. A key absent here falls
	// back to the ARG default, exactly as the builder does.
	BuildArgs map[string]string
}

// Parse turns Dockerfile bytes into the AST dcd reasons over.
//
// Every structural fact — line numbers, stage boundaries, heredoc bodies,
// continuations, JSON forms, the escape directive — comes from BuildKit's own
// parser. Nothing here matches a regex against source text, because a finding
// that points at the wrong line is worse than no finding.
func Parse(src []byte, opts ParseOptions) (*File, error) {
	res, err := parser.Parse(bytes.NewReader(src))
	if err != nil {
		return nil, fmt.Errorf("dockerfile: parse %s: %w", opts.Path, err)
	}

	stages, metaArgs, err := instructions.Parse(res.AST, nil)
	if err != nil {
		return nil, fmt.Errorf("dockerfile: %s: %w", opts.Path, err)
	}

	f := &File{Path: opts.Path, EscapeChar: res.EscapeToken}
	if syntax, _, _, ok := parser.DetectSyntax(src); ok {
		f.SyntaxDirective = syntax
	}

	lex := shell.NewLex(res.EscapeToken)

	// Args declared before the first FROM. They are in scope for FROM lines and
	// nowhere else until redeclared inside a stage — getting this wrong is the
	// difference between expanding a base image reference correctly and not.
	global := newScope()
	for _, ma := range metaArgs {
		for _, kv := range ma.Args {
			f.GlobalArgs = append(f.GlobalArgs, Arg{
				Key:     kv.Key,
				Default: kv.Value,
				Line:    lineOf(ma.Location()),
			})
			global.set(kv.Key, resolve(kv.Key, kv.Value, opts.BuildArgs, global, lex))
		}
	}

	n := 0
	for i, st := range stages {
		stage := Stage{
			Name:     st.Name,
			Index:    i,
			BaseRef:  st.BaseName,
			Platform: st.Platform,
			Line:     lineOf(st.Location),
		}
		stage.BaseExpr = expand(st.BaseName, global, lex)

		// A stage inherits only the meta args; an ARG inside a stage must be
		// redeclared to be in scope, and that redeclaration is what puts it in
		// the cache key of the steps below it.
		scope := global.clone()

		n++
		stage.Steps = append(stage.Steps, Instruction{
			N:           n,
			Cmd:         "FROM",
			Text:        strings.TrimSpace(st.SourceCode),
			Norm:        "FROM " + stage.BaseExpr + platformSuffix(st.Platform),
			Line:        stage.Line,
			EndLine:     endLineOf(st.Location),
			ArgsInScope: scope.keys(),
			ArgScope:    scope.snapshot(),
		})

		for _, cmd := range st.Commands {
			n++
			ins := Instruction{
				N:       n,
				Cmd:     strings.ToUpper(cmd.Name()),
				Text:    sourceOf(cmd),
				Line:    lineOf(cmd.Location()),
				EndLine: endLineOf(cmd.Location()),
			}

			switch c := cmd.(type) {
			case *instructions.ArgCommand:
				for _, kv := range c.Args {
					scope.set(kv.Key, resolve(kv.Key, kv.Value, opts.BuildArgs, scope, lex))
				}
				ins.Norm = normArg(c, scope)

			case *instructions.RunCommand:
				ins.JSONForm = !c.PrependShell
				for _, h := range c.Files {
					ins.Heredocs = append(ins.Heredocs, h.Data)
				}
				// Mount flags are only half-parsed at parse time: without an
				// expander, BuildKit defers every field except `from` and
				// leaves Type at its default of bind. Expanding here is what
				// makes a cache mount readable as a cache mount — and the
				// bind-vs-cache distinction decides whether the mount belongs
				// in the cache key at all.
				if err := c.Expand(func(w string) (string, error) {
					return expand(w, scope, lex), nil
				}); err != nil {
					return nil, fmt.Errorf("dockerfile: %s:%d: %w", opts.Path, ins.Line, err)
				}
				for _, m := range instructions.GetMounts(c) {
					mount := Mount{
						Type:   string(m.Type),
						Target: expand(m.Target, scope, lex),
						From:   expand(m.From, scope, lex),
						ID:     expand(m.CacheID, scope, lex),
						// Only a bind mount contributes to the cache key.
						// Cache, secret, tmpfs and ssh mounts do not, and
						// users reliably believe the opposite.
						AffectsKey: m.Type == instructions.MountTypeBind,
					}
					ins.Mounts = append(ins.Mounts, mount)
					if mount.From != "" {
						stage.DependsOn = appendUnique(stage.DependsOn, mount.From)
					}
				}
				ins.Norm = normRun(c, ins, scope, lex)

			case *instructions.CopyCommand:
				ins.Sources = expandAll(c.SourcePaths, scope, lex)
				ins.Dest = expand(c.DestPath, scope, lex)
				ins.From = c.From
				ins.Chown = c.Chown
				ins.Chmod = c.Chmod
				if ins.From != "" {
					stage.DependsOn = appendUnique(stage.DependsOn, ins.From)
				}
				ins.Norm = normCopyLike("COPY", ins)

			case *instructions.AddCommand:
				ins.Sources = expandAll(c.SourcePaths, scope, lex)
				ins.Dest = expand(c.DestPath, scope, lex)
				ins.Chown = c.Chown
				ins.Chmod = c.Chmod
				ins.Norm = normCopyLike("ADD", ins)

			default:
				ins.Norm = normGeneric(ins.Cmd, ins.Text, scope, lex)
			}

			ins.ArgsInScope = scope.keys()
			ins.ArgScope = scope.snapshot()
			stage.Steps = append(stage.Steps, ins)
		}

		// A stage whose base is another stage is an edge too: it inherits that
		// stage's layers, so a bust there is a bust here.
		if isStageRef(st.BaseName, stages, i) {
			stage.DependsOn = appendUnique(stage.DependsOn, st.BaseName)
		}
		f.Stages = append(f.Stages, stage)
	}
	return f, nil
}

// StageByName resolves a --from value, which may be a stage name or an index.
// It returns nil when the value names an image rather than a stage.
func (f *File) StageByName(ref string) *Stage {
	for i := range f.Stages {
		if f.Stages[i].Name != "" && strings.EqualFold(f.Stages[i].Name, ref) {
			return &f.Stages[i]
		}
	}
	for i := range f.Stages {
		if fmt.Sprint(i) == ref {
			return &f.Stages[i]
		}
	}
	return nil
}

// --- normalization -------------------------------------------------------
//
// Norm is what the chain hash consumes, so it has one job: two instructions
// that mean the same thing must produce the same string, and two that differ in
// any cache-relevant way must not. It is canonical rather than pretty —
// arguments are quoted, flags are sorted, and expansion has already happened.

func normArg(c *instructions.ArgCommand, sc *scopeMap) string {
	var parts []string
	for _, kv := range c.Args {
		// The resolved value, not the default: a --build-arg override is
		// exactly the change dcd exists to attribute.
		v, _ := sc.get(kv.Key)
		parts = append(parts, quote(kv.Key)+"="+quote(v))
	}
	return "ARG " + strings.Join(parts, " ")
}

func normRun(c *instructions.RunCommand, ins Instruction, sc *scopeMap, lex *shell.Lex) string {
	var b strings.Builder
	b.WriteString("RUN")
	for _, f := range sortedFlags(ins.Mounts) {
		b.WriteString(" " + f)
	}
	b.WriteString(" ")
	if ins.JSONForm {
		b.WriteString(jsonArray(expandAll(c.CmdLine, sc, lex)))
	} else {
		b.WriteString(quote(expand(strings.Join(c.CmdLine, " "), sc, lex)))
	}
	for _, h := range ins.Heredocs {
		// A heredoc body is part of the instruction, and editing it must bust
		// the step even though the first line is unchanged.
		b.WriteString(" <<" + quote(h))
	}
	return b.String()
}

func normCopyLike(name string, ins Instruction) string {
	var b strings.Builder
	b.WriteString(name)
	if ins.From != "" {
		b.WriteString(" --from=" + ins.From)
	}
	if ins.Chown != "" {
		b.WriteString(" --chown=" + ins.Chown)
	}
	if ins.Chmod != "" {
		b.WriteString(" --chmod=" + ins.Chmod)
	}
	b.WriteString(" " + jsonArray(append(append([]string{}, ins.Sources...), ins.Dest)))
	return b.String()
}

func normGeneric(cmd, text string, sc *scopeMap, lex *shell.Lex) string {
	body := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), cmd))
	return cmd + " " + quote(expand(body, sc, lex))
}

// sortedFlags renders mount flags in a stable order so that reordering flags in
// the source does not read as a change.
func sortedFlags(mounts []Mount) []string {
	var out []string
	for _, m := range mounts {
		parts := []string{"type=" + m.Type}
		if m.Target != "" {
			parts = append(parts, "target="+m.Target)
		}
		if m.From != "" {
			parts = append(parts, "from="+m.From)
		}
		if m.ID != "" {
			parts = append(parts, "id="+m.ID)
		}
		out = append(out, "--mount="+strings.Join(parts, ","))
	}
	sort.Strings(out)
	return out
}

func jsonArray(items []string) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, quote(it))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString("\\n")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func platformSuffix(p string) string {
	if p == "" {
		return ""
	}
	return " --platform=" + p
}

// --- ARG scope -----------------------------------------------------------

// scopeMap is the set of build args in scope at one point in the file, with
// their resolved values.
type scopeMap struct{ m map[string]string }

func newScope() *scopeMap { return &scopeMap{m: map[string]string{}} }

func (s *scopeMap) set(k, v string) { s.m[k] = v }

func (s *scopeMap) get(k string) (string, bool) {
	v, ok := s.m[k]
	return v, ok
}

func (s *scopeMap) clone() *scopeMap {
	c := newScope()
	for k, v := range s.m {
		c.m[k] = v
	}
	return c
}

func (s *scopeMap) snapshot() map[string]string {
	out := make(map[string]string, len(s.m))
	for k, v := range s.m {
		out[k] = v
	}
	return out
}

// keys returns the in-scope arg names, sorted, so a step's recorded scope does
// not depend on map iteration order.
func (s *scopeMap) keys() []string {
	out := make([]string, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Get and Keys satisfy shell.EnvGetter so the scope can drive expansion.
func (s *scopeMap) Get(k string) (string, bool) { return s.get(k) }
func (s *scopeMap) Keys() []string              { return s.keys() }

// resolve picks the value an ARG has: the --build-arg override when supplied,
// otherwise the expanded default, otherwise empty.
func resolve(key string, def *string, args map[string]string, sc *scopeMap, lex *shell.Lex) string {
	if v, ok := args[key]; ok {
		return v
	}
	if def == nil {
		return ""
	}
	return expand(*def, sc, lex)
}

func expand(s string, sc *scopeMap, lex *shell.Lex) string {
	if s == "" || !strings.ContainsRune(s, '$') {
		return s
	}
	out, _, err := lex.ProcessWord(s, sc)
	if err != nil {
		// An expansion dcd cannot perform is not a reason to guess. Keeping
		// the unexpanded text means the step looks changed only when the text
		// changed, which is the honest failure mode.
		return s
	}
	return out
}

func expandAll(in []string, sc *scopeMap, lex *shell.Lex) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, expand(s, sc, lex))
	}
	return out
}

// --- misc ----------------------------------------------------------------

func lineOf(r []parser.Range) int {
	if len(r) == 0 {
		return 0
	}
	return r[0].Start.Line
}

func endLineOf(r []parser.Range) int {
	if len(r) == 0 {
		return 0
	}
	return r[len(r)-1].End.Line
}

// sourceOf returns the instruction as written. BuildKit's command types carry
// their own source text, which is the only form guaranteed to match what the
// user sees in their editor.
func sourceOf(cmd instructions.Command) string {
	if s, ok := cmd.(fmt.Stringer); ok {
		return strings.TrimSpace(s.String())
	}
	return strings.ToUpper(cmd.Name())
}

func isStageRef(base string, stages []instructions.Stage, self int) bool {
	for i, st := range stages {
		if i >= self {
			break
		}
		if st.Name != "" && strings.EqualFold(st.Name, base) {
			return true
		}
	}
	return false
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return list
		}
	}
	return append(list, v)
}
