package team

import (
	"fmt"
	"strings"

	"github.com/kjelly/hufu/internal/config"
)

// Scalar grants use the team's comma-list syntax. YAML list entries are
// individual paths, and an invalid entry must not silently drop a restriction.
func expandAuthorizationPaths(raw any, restricted, source string) ([]string, string, error) {
	var paths []string
	switch v := raw.(type) {
	case nil:
	case string:
		paths = strings.Split(v, ",")
	case []any:
		for i, item := range v {
			path, ok := item.(string)
			if !ok {
				return nil, "", fmt.Errorf("allowed-paths[%d] in %s: expected a path string", i+1, source)
			}
			paths = append(paths, path)
		}
	case []string:
		paths = v
	default:
		return nil, "", fmt.Errorf("allowed-paths in %s: expected a string or list", source)
	}
	allowed, err := config.ExpandAllowedPaths(paths, source, "allowed-paths")
	if err != nil {
		return nil, "", err
	}
	if restricted != "" {
		restricted, err = config.ExpandConfigPath(restricted, config.PathExpandContext{Source: source, Field: "restricted-path"})
		if err != nil {
			return nil, "", err
		}
	}
	return allowed, restricted, nil
}
