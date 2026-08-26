package buildctx

import (
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
)

// A workspace monorepo is the one context signal a rule cannot get right from
// the Dockerfile alone: pnpm/npm/yarn workspaces, Turborepo, and Cargo
// workspaces with path dependencies all need every package's manifest across
// the tree, not just the root's, so `COPY . .` before install is often the
// pragmatic correct answer rather than the anti-pattern manifest_copied_with
// _source otherwise names. Detecting it requires reading manifest content —
// a bare "package.json exists" tells you nothing, since almost every Node
// project has one — so this runs once during the walk and hands the result
// to rules as a plain fact, the same way ecosystem detection and the
// .dockerignore census do.

// workspaceCandidates are the root-level files worth reading for a workspace
// signal. pnpm-workspace.yaml and turbo.json are presence-only signals — by
// convention neither file has a reason to exist outside a workspace setup.
// package.json and Cargo.toml need their content inspected, since a plain,
// non-workspace manifest is the overwhelmingly common case for both.
var workspaceCandidates = map[string]bool{
	"package.json":        true,
	"Cargo.toml":          true,
	"pnpm-workspace.yaml": true,
	"turbo.json":          true,
}

// workspaceReadCap bounds how much of a candidate file is read. These are
// hand-written config files; anything past a megabyte is not a manifest dcd
// needs to understand.
const workspaceReadCap = 1 << 20

func (c *Context) detectWorkspace(fsys FS) error {
	for _, e := range c.entries {
		if e.Dir || !e.Sent || depth(e.Path) != 1 || !workspaceCandidates[e.Path] {
			continue
		}
		switch e.Path {
		case "pnpm-workspace.yaml":
			c.workspace, c.workspaceHint = true, "pnpm-workspace.yaml"
			return nil
		case "turbo.json":
			c.workspace, c.workspaceHint = true, "turbo.json"
			return nil
		case "package.json":
			ok, err := c.packageJSONHasWorkspaces(fsys, e.Path)
			if err != nil {
				return err
			}
			if ok {
				c.workspace, c.workspaceHint = true, "workspaces in package.json"
				return nil
			}
		case "Cargo.toml":
			ok, err := c.cargoTomlHasWorkspace(fsys, e.Path)
			if err != nil {
				return err
			}
			if ok {
				c.workspace, c.workspaceHint = true, "[workspace] in Cargo.toml"
				return nil
			}
		}
	}
	return nil
}

func (c *Context) readCapped(fsys FS, rel string) ([]byte, error) {
	f, err := fsys.Open(filepath.Join(c.root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, workspaceReadCap))
}

// packageJSONHasWorkspaces checks for a non-empty top-level "workspaces" key,
// which is npm/yarn's array form ("workspaces": ["packages/*"]) or yarn's
// nohoist object form ("workspaces": {"packages": [...]}) — pnpm uses
// pnpm-workspace.yaml instead and is covered by the presence check above.
func (c *Context) packageJSONHasWorkspaces(fsys FS, rel string) (bool, error) {
	body, err := c.readCapped(fsys, rel)
	if err != nil {
		return false, err
	}
	var head struct {
		Workspaces json.RawMessage `json:"workspaces"`
	}
	// A malformed package.json is not this detector's problem to report;
	// treat it as carrying no workspace signal rather than failing the walk
	// over a file dcd only needed to peek at.
	if err := json.Unmarshal(body, &head); err != nil {
		return false, nil
	}
	raw := strings.TrimSpace(string(head.Workspaces))
	return raw != "" && raw != "null" && raw != "[]" && raw != "{}", nil
}

// cargoTomlHasWorkspace is a plain-text heuristic, not a TOML parse: a line
// that is exactly "[workspace]" (whitespace trimmed) once decoded, which is
// how a workspace root table is written and not something a dependency
// table's key could produce. Good enough for an advisory signal; pulling in a
// TOML dependency for one boolean is not worth it.
func (c *Context) cargoTomlHasWorkspace(fsys FS, rel string) (bool, error) {
	body, err := c.readCapped(fsys, rel)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == "[workspace]" {
			return true, nil
		}
	}
	return false, nil
}
