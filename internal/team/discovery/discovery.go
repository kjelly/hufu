// Package discovery handles team directory discovery and prompt routing segments.
package discovery

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type TeamRegistry struct {
	searchPaths []string
	teams       map[string]string
}

const defaultTeamDirectoryName = ".agent-teams"

func NewTeamRegistry(searchPaths []string) *TeamRegistry {
	expanded := make([]string, 0, len(searchPaths))
	for _, p := range searchPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "~") {
			home, err := os.UserHomeDir()
			if err != nil {
				continue
			}
			p = filepath.Join(home, p[1:])
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		expanded = append(expanded, abs)
	}
	return &TeamRegistry{
		searchPaths: expanded,
		teams:       make(map[string]string),
	}
}

func DefaultSearchPaths() []string {
	paths := []string{}
	if projectRoot, err := DefaultProjectTeamRoot(); err == nil {
		paths = append(paths, projectRoot)
	}
	if userRoot, err := DefaultUserTeamRoot(); err == nil {
		paths = append(paths, userRoot)
	}
	return paths
}

// DefaultProjectTeamRoot returns the canonical project-local team root.
func DefaultProjectTeamRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve current directory: %w", err)
	}
	return filepath.Join(cwd, defaultTeamDirectoryName), nil
}

// DefaultUserTeamRoot returns the canonical per-user team root.
func DefaultUserTeamRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, defaultTeamDirectoryName), nil
}

func (r *TeamRegistry) Discover() error {
	for _, dir := range r.searchPaths {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("failed to read search path %s: %w", dir, err)
		}
		for _, entry := range entries {
			subDir := filepath.Join(dir, entry.Name())
			if !isDiscoverableTeamDir(entry, subDir) {
				continue
			}
			name := strings.ToLower(entry.Name())
			if r.hasTeamFile(subDir) {
				if _, exists := r.teams[name]; !exists {
					r.teams[name] = subDir
				}
			}
		}
	}
	return nil
}

// isDiscoverableTeamDir reports whether entry is a directory or a symlink that
// resolves to an existing directory. Broken symlinks and non-directory targets
// return false so discovery skips them without failing.
func isDiscoverableTeamDir(entry os.DirEntry, path string) bool {
	if entry.IsDir() {
		return true
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func (r *TeamRegistry) hasTeamFile(dir string) bool {
	for _, name := range []string{"team.yml", "team.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	// Fallback: a directory that contains at least one .md file is treated
	// as a team. The directory basename will be used as the team name when
	// no team.yml/team.yaml is present.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		if strings.HasSuffix(name, ".md") {
			return true
		}
	}
	return false
}

func (r *TeamRegistry) Resolve(name string) (string, error) {
	nameLower := strings.ToLower(name)
	if dir, ok := r.teams[nameLower]; ok {
		return dir, nil
	}
	return "", fmt.Errorf("team %q not found", name)
}

func (r *TeamRegistry) HasTeam(name string) bool {
	_, ok := r.teams[strings.ToLower(name)]
	return ok
}

func (r *TeamRegistry) ListTeams() []string {
	var names []string
	for name := range r.teams {
		names = append(names, name)
	}
	return names
}

func (r *TeamRegistry) TeamCount() int {
	return len(r.teams)
}

func (r *TeamRegistry) SearchPaths() []string {
	return r.searchPaths
}

func (r *TeamRegistry) TeamDirs() []string {
	dirs := make([]string, 0, len(r.teams))
	for _, dir := range r.teams {
		dirs = append(dirs, dir)
	}
	return dirs
}
