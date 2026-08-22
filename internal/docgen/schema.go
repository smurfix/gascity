// Package docgen generates JSON Schema and markdown documentation from
// Gas City's Go config structs.
package docgen

import (
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	gopath "path"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/git"
	"github.com/invopop/jsonschema"
)

// ModuleRoot finds the repo root by walking up from the current directory
// looking for go.mod. Returns the absolute path.
func ModuleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getting working directory: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found in any parent of %s", dir)
		}
		dir = parent
	}
}

// gitTrackedTopLevelDirs returns the set of top-level directory names known
// to git at HEAD, scoped to root via cmd.Dir. The bool result reports
// whether the lookup was usable at all; it is false when root is not a git
// repository or the lookup otherwise fails, in which case callers should
// fall back to walking every non-hidden directory instead of filtering.
func gitTrackedTopLevelDirs(root string) (map[string]bool, bool) {
	if !git.New(root).IsRepo() {
		return nil, false
	}
	cmd := exec.Command("git", "ls-tree", "-d", "--name-only", "HEAD")
	cmd.Dir = root
	cmd.Env = git.SanitizedEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	tracked := make(map[string]bool)
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if name != "" {
			tracked[name] = true
		}
	}
	return tracked, true
}

// addGoCommentsFiltered calls r.AddGoComments for each visible (non-hidden),
// git-tracked top-level directory under root, skipping any directory whose
// name begins with ".". CWD must already be set to root before calling.
//
// This avoids the TOCTOU failure where .gc/*/pr-checkout/ dirs are deleted by
// mpr cleanup while filepath.Walk is in progress: r.AddGoComments("module",
// ".") walks the entire tree including .gc/; if a directory disappears
// mid-scan the walk surfaces an I/O error that propagates up and fails schema
// generation. By enumerating only visible top-level dirs, we never enter .gc/.
//
// It also bounds the walk to directories git actually tracks at root (see
// ga-vfurlv): stray untracked directories accumulating at the module root —
// leaked worktree-stage dirs, abandoned PR-checkout dirs, and the like — are
// each a full nested checkout that the recursive go/parser.ParseDir would
// otherwise walk in its entirety, multiplying the walk cost by however
// many have piled up. When root is not a git repository (or the tracked-dir
// lookup otherwise fails), this filter is skipped and every non-hidden
// top-level directory is walked, matching the prior behavior.
//
// The walk itself skips hidden and unreadable subtrees instead of aborting:
//
// The library's AddGoComments recurses via filepath.Walk and propagates any
// walk error. A stale mode-0700 .gc/ left inside a package dir (e.g.
// cmd/gc/.gc from a prior operator's run) makes os.ReadDir fail with EACCES,
// which propagates up and fails schema generation for everyone else on a
// shared host. The earlier top-level-only filter excluded .gc at the module
// root but not nested .gc dirs, so this drives go/parser itself with
// filepath.WalkDir, skipping any directory whose name begins with "." (thus
// .gc, .beads, .git) plus node_modules/testdata, and treating an unreadable
// directory as a skipped subtree rather than a fatal error. Only git-tracked
// top-level directories are descended into, matching the prior behavior.
func addGoCommentsFiltered(r *jsonschema.Reflector, module, root string) error {
	if r.CommentMap == nil {
		r.CommentMap = make(map[string]string)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("reading %s: %w", root, err)
	}
	tracked, filterByGit := gitTrackedTopLevelDirs(root)
	fset := token.NewFileSet()
	dict := make(map[string][]*ast.Package)
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if filterByGit && !tracked[entry.Name()] {
			continue
		}
		walkErr := filepath.WalkDir(entry.Name(), func(path string, d fs.DirEntry, e error) error {
			if e != nil {
				// Skip directory subtrees we cannot read (e.g. a stale
				// mode-0700 .gc left by another operator) instead of
				// aborting schema generation. A read/stat error on the
				// scan root itself (d == nil) still aborts.
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return e
			}
			if !d.IsDir() {
				return nil
			}
			if name := d.Name(); strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" {
				return filepath.SkipDir
			}
			pkgs, perr := parser.ParseDir(fset, path, nil, parser.ParseComments)
			if perr != nil {
				return perr
			}
			for _, v := range pkgs {
				k := gopath.Join(module, path)
				dict[k] = append(dict[k], v)
			}
			return nil
		})
		if walkErr != nil {
			return fmt.Errorf("extracting Go comments from %s: %w", entry.Name(), walkErr)
		}
	}
	// Populate the comment map, mirroring the library's per-package Inspect.
	// fullObjectText is always false here, matching the prior no-option
	// AddGoComments calls, so descriptions are always go/doc.Synopsis'd.
	for pkg, p := range dict {
		for _, f := range p {
			gtxt := ""
			typ := ""
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.TypeSpec:
					typ = x.Name.String()
					if !ast.IsExported(typ) {
						typ = ""
					} else {
						txt := x.Doc.Text()
						if txt == "" && gtxt != "" {
							txt = gtxt
							gtxt = ""
						}
						txt = doc.Synopsis(txt)
						r.CommentMap[fmt.Sprintf("%s.%s", pkg, typ)] = strings.TrimSpace(txt)
					}
				case *ast.Field:
					txt := x.Doc.Text()
					if txt == "" {
						txt = x.Comment.Text()
					}
					if typ != "" && txt != "" {
						for _, n := range x.Names {
							if ast.IsExported(n.String()) {
								r.CommentMap[fmt.Sprintf("%s.%s.%s", pkg, typ, n)] = strings.TrimSpace(txt)
							}
						}
					}
				case *ast.GenDecl:
					gtxt = x.Doc.Text()
				}
				return true
			})
		}
	}
	return nil
}

// newReflector creates a jsonschema.Reflector configured for TOML field
// names with Go doc comments extracted from the source tree.
//
// AddGoComments requires CWD to be set to the module root so that
// filepath.Walk produces paths like "internal/config" which map to the
// correct import paths. Hidden directories (names beginning with ".") are
// excluded via addGoCommentsFiltered.
func newReflector() (*jsonschema.Reflector, error) {
	root, err := ModuleRoot()
	if err != nil {
		return nil, err
	}

	// Save and restore CWD — AddGoComments needs CWD at module root.
	orig, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("getting working directory: %w", err)
	}
	if err := os.Chdir(root); err != nil {
		return nil, fmt.Errorf("chdir to module root: %w", err)
	}
	defer func() { _ = os.Chdir(orig) }()

	r := &jsonschema.Reflector{
		FieldNameTag: "toml",
	}
	if err := addGoCommentsFiltered(r, "github.com/gastownhall/gascity", "."); err != nil {
		return nil, fmt.Errorf("extracting Go comments: %w", err)
	}
	return r, nil
}

// GenerateCitySchema produces a JSON Schema for the city.toml config format.
// It reflects the config.City struct using TOML field names and extracts
// doc comments as descriptions.
func GenerateCitySchema() (*jsonschema.Schema, error) {
	r, err := newReflector()
	if err != nil {
		return nil, err
	}
	s := r.Reflect(&config.City{})
	s.Title = "Gas City Configuration"
	s.Description = "Schema for city.toml — the deployment file for a Gas City instance. " +
		"Pack definitions live in pack.toml and conventional pack directories such as agents/, formulas/, orders/, and commands/. " +
		"Use [imports.*] for pack composition; legacy includes and [[agent]] fields remain visible for migration compatibility. " +
		"Legacy [packs.*] entries are still accepted by the runtime for migration/fetch compatibility but are intentionally omitted from this public schema.\n\n" +
		"> **Pack format source of truth:** Public pack format and loader semantics are specified in [Gas City Pack Specification](/reference/specs/pack-spec)."
	removeRequiredField(s, "DaemonConfig", "formula_v2")
	return s, nil
}

// GeneratePackSchema produces a JSON Schema for the pack.toml manifest format.
// It reflects the config.PackConfig struct using TOML field names and extracts
// doc comments as descriptions.
func GeneratePackSchema() (*jsonschema.Schema, error) {
	r, err := newReflector()
	if err != nil {
		return nil, err
	}
	s := r.Reflect(&config.PackConfig{})
	s.Title = "Gas City Pack Manifest"
	s.Description = "Schema for pack.toml — the manifest that declares " +
		"a pack's metadata, providers, services, commands, and import surface. " +
		"Current agent authoring uses agents/<name>/agent.toml; inline [[agent]] " +
		"tables remain schema-visible for migration compatibility. Cities and rigs " +
		"compose packs via [imports.*]."
	return s, nil
}

func removeRequiredField(s *jsonschema.Schema, definitionName, fieldName string) {
	if s == nil || s.Definitions == nil {
		return
	}
	def := s.Definitions[definitionName]
	if def == nil || len(def.Required) == 0 {
		return
	}
	required := def.Required[:0]
	for _, name := range def.Required {
		if name != fieldName {
			required = append(required, name)
		}
	}
	def.Required = required
}
