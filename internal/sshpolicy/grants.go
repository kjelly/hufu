package sshpolicy

import (
	"fmt"
	"strings"
)

// grantField names one authored narrowing list so an empty-grant error says
// which field the operator must omit instead of emptying.
type grantField struct {
	name   string
	values []string
}

// rejectEmptyGrants distinguishes an omitted grant from an explicitly empty
// one. An omitted list means "no restriction from this layer"; an explicitly
// empty list is an authoring mistake that would otherwise decode to the same
// unrestricted set and silently widen the effective policy.
func rejectEmptyGrants(grants ...grantField) error {
	for _, grant := range grants {
		if grant.values == nil {
			continue
		}
		nonEmpty := false
		for _, value := range grant.values {
			if strings.TrimSpace(value) != "" {
				nonEmpty = true
				break
			}
		}
		if !nonEmpty {
			return fmt.Errorf("restricted-ssh: %s must not be an explicit empty list; omit the field to leave it unset", grant.name)
		}
	}
	return nil
}

func (p OperatorPolicy) validateGrants() error {
	return rejectEmptyGrants(
		grantField{"allowed_targets", p.AllowedTargets},
		grantField{"allowed_environments", p.AllowedEnvironments},
		grantField{"allowed_operations", p.AllowedOperations},
	)
}

func (p TeamPolicy) validateGrants() error {
	return rejectEmptyGrants(
		grantField{"allowed_targets", p.AllowedTargets},
		grantField{"allowed_environments", p.AllowedEnvironments},
		grantField{"allowed_operations", p.AllowedOperations},
	)
}

func (r RolePolicy) validateGrants() error {
	return rejectEmptyGrants(
		grantField{"allowed_targets", r.AllowedTargets},
		grantField{"allowed_environments", r.AllowedEnvironments},
		grantField{"allowed_operations", r.AllowedOperations},
	)
}

func (s ApprovedScope) validateGrants() error {
	return rejectEmptyGrants(
		grantField{"approved_targets", s.ApprovedTargets},
		grantField{"allowed_operations", s.AllowedOperations},
	)
}
