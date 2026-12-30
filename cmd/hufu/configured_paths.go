package main

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/kjelly/hufu/internal/config"
	"github.com/kjelly/hufu/internal/team"
)

// Team and profile paths have already been expanded by their parsers. Direct
// CLI occurrences arrive split by pflag, with no profile provenance.
func configuredAllowedPaths(session *team.TeamSession, cfg *config.Config) ([]string, error) {
	paths, err := config.ExpandAllowedPaths(cfg.AllowedPaths, cfg.Source("allowed-paths"), "allowed-paths")
	if err != nil {
		return nil, err
	}
	paths = append(paths, session.Config.AllowedPaths...)
	if _, fromProfile := opts.profilePathNames["allow-path"]; !fromProfile {
		cli, err := config.ExpandAllowedPaths(opts.allowPaths, "command line", "--allow-path")
		if err != nil {
			return nil, err
		}
		return append(paths, cli...), nil
	}
	for i, path := range opts.allowPaths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("--allow-path[%d]: cannot resolve absolute path", i+1)
		}
		paths = append(paths, abs)
	}
	return paths, nil
}

// Bind explicit grants to the existing launch policy, excluding implicit
// roots supplied by workspace resolution. Keep the hash absent for teams
// without grants so their historical launch settings remain unchanged.
func configuredPathPolicyHash(session *team.TeamSession, allowed []string, restricted string) string {
	h := sha256.New()
	hasPaths := false
	add := func(owner string, paths []string, bin string) {
		if len(paths) == 0 && bin == "" {
			return
		}
		hasPaths = true
		_, _ = fmt.Fprintf(h, "%q:%q:%q\n", owner, paths, bin)
	}
	add("team", allowed, restricted)
	for _, name := range slices.Sorted(maps.Keys(session.Agents)) {
		if def := session.Agents[name]; def != nil {
			add("agent:"+name, def.AllowedPaths, def.RestrictedPath)
		}
	}
	if !hasPaths {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
