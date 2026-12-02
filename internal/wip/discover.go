package wip

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"caravan/internal/manifest"
)

// maxDepth is how far below each root discovery looks for repos.
const maxDepth = 3

// discover returns the absolute paths of git repos and linked worktrees
// (".git" dir or file) at or below each root, at most maxDepth levels down.
// It does not descend into a repo once found, into node_modules, or into
// hidden directories. Missing roots produce warnings, not errors.
func discover(roots []string) (repos []string, warnings []string) {
	seen := map[string]bool{}
	var visit func(dir string, depth int)
	visit = func(dir string, depth int) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			real, err := filepath.EvalSymlinks(dir)
			if err != nil {
				real = dir
			}
			if !seen[real] {
				seen[real] = true
				repos = append(repos, dir)
			}
			return
		}
		if depth >= maxDepth {
			return
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			if depth == 0 {
				warnings = append(warnings, fmt.Sprintf("root %s: %v", tildePath(dir), err))
			}
			return
		}
		for _, e := range ents {
			name := e.Name()
			if !e.IsDir() || strings.HasPrefix(name, ".") || name == "node_modules" {
				continue
			}
			visit(filepath.Join(dir, name), depth+1)
		}
	}
	for _, r := range roots {
		p := manifest.ExpandPath(r)
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		fi, err := os.Stat(p)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("root %s: %v", r, err))
			continue
		}
		if !fi.IsDir() {
			warnings = append(warnings, fmt.Sprintf("root %s: not a directory", r))
			continue
		}
		visit(p, 0)
	}
	sort.Strings(repos)
	return repos, warnings
}
