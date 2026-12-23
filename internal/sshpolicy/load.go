package sshpolicy

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/ssh"
)

var (
	idPattern               = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	userPattern             = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	remoteEntrypointPattern = regexp.MustCompile(`^[A-Za-z0-9_./:-]+$`)
)

var allowedHostKeyTypes = map[string]bool{
	"ssh-ed25519":                        true,
	"ssh-rsa":                            true,
	"ecdsa-sha2-nistp256":                true,
	"ecdsa-sha2-nistp384":                true,
	"ecdsa-sha2-nistp521":                true,
	"sk-ssh-ed25519@openssh.com":         true,
	"sk-ecdsa-sha2-nistp256@openssh.com": true,
}

// LoadInventoryFile reads, strictly parses, and validates an external inventory YAML file.
// It returns the validated Inventory and the SHA-256 hex digest of the raw file bytes.
func LoadInventoryFile(path string) (*Inventory, string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, "", fmt.Errorf("inventory_path is required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", fmt.Errorf("stat inventory %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("inventory %q must be a regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("read inventory %q: %w", path, err)
	}
	return ParseInventory(data)
}

// ParseInventory strictly parses YAML inventory bytes (rejecting duplicate keys,
// unknown fields, and trailing documents) and validates all targets, operations,
// host keys, and schemas.
func ParseInventory(data []byte) (*Inventory, string, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, "", fmt.Errorf("inventory YAML is empty")
	}

	var root yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&root); err != nil {
		return nil, "", fmt.Errorf("parse inventory YAML: %w", err)
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, "", fmt.Errorf("inventory YAML must contain a single document")
	}
	if err := checkNoDuplicateYAMLKeys(&root, "$"); err != nil {
		return nil, "", err
	}

	var inv Inventory
	strictDec := yaml.NewDecoder(bytes.NewReader(data))
	strictDec.KnownFields(true)
	if err := strictDec.Decode(&inv); err != nil {
		return nil, "", fmt.Errorf("decode inventory YAML: %w", err)
	}

	if err := ValidateInventory(&inv); err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	return &inv, hex.EncodeToString(sum[:]), nil
}

func checkNoDuplicateYAMLKeys(node *yaml.Node, path string) error {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			if err := checkNoDuplicateYAMLKeys(child, path); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		seen := make(map[string]bool, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := node.Content[i]
			v := node.Content[i+1]
			if seen[k.Value] {
				return fmt.Errorf("duplicate YAML key %q at %s", k.Value, path)
			}
			seen[k.Value] = true
			if err := checkNoDuplicateYAMLKeys(v, path+"."+k.Value); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for idx, child := range node.Content {
			if err := checkNoDuplicateYAMLKeys(child, fmt.Sprintf("%s[%d]", path, idx)); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateInventory validates structural and security invariants of an Inventory.
func ValidateInventory(inv *Inventory) error {
	if inv == nil {
		return fmt.Errorf("inventory is nil")
	}
	if strings.TrimSpace(inv.Version) == "" {
		return fmt.Errorf("inventory version is required")
	}
	if len(inv.Operations) == 0 {
		return fmt.Errorf("inventory must define at least one operation")
	}
	if len(inv.Targets) == 0 {
		return fmt.Errorf("inventory must define at least one target")
	}

	opsByID := make(map[string]OperationSpec, len(inv.Operations))
	for i, op := range inv.Operations {
		if !idPattern.MatchString(op.OperationID) {
			return fmt.Errorf("operations[%d].operation_id %q is invalid", i, op.OperationID)
		}
		if _, dup := opsByID[op.OperationID]; dup {
			return fmt.Errorf("duplicate operation_id %q", op.OperationID)
		}
		if op.Mode != OperationModeReadOnly && op.Mode != OperationModeMutating {
			return fmt.Errorf("operation %q has invalid mode %q (want read_only or mutating)", op.OperationID, op.Mode)
		}
		if strings.HasPrefix(op.RemoteEntrypoint, "-") || !remoteEntrypointPattern.MatchString(op.RemoteEntrypoint) {
			return fmt.Errorf("operation %q remote_entrypoint %q is invalid (must be a fixed shell-safe entrypoint token)", op.OperationID, op.RemoteEntrypoint)
		}
		if op.TimeoutSeconds < 0 || op.TimeoutSeconds > 600 {
			return fmt.Errorf("operation %q timeout_seconds %d out of range [0, 600]", op.OperationID, op.TimeoutSeconds)
		}
		if len(op.ParamsSchema) == 0 {
			return fmt.Errorf("operation %q params_schema is required", op.OperationID)
		}
		if _, err := compileParamsSchema(op.OperationID, op.ParamsSchema); err != nil {
			return fmt.Errorf("operation %q params_schema invalid: %w", op.OperationID, err)
		}
		opsByID[op.OperationID] = op
	}

	seenTargets := make(map[string]bool, len(inv.Targets))
	for i, target := range inv.Targets {
		if !idPattern.MatchString(target.TargetID) {
			return fmt.Errorf("targets[%d].target_id %q is invalid", i, target.TargetID)
		}
		if seenTargets[target.TargetID] {
			return fmt.Errorf("duplicate target_id %q", target.TargetID)
		}
		seenTargets[target.TargetID] = true

		if strings.TrimSpace(target.Environment) == "" {
			return fmt.Errorf("target %q environment is required", target.TargetID)
		}
		if err := validateEndpoint(target.Endpoint); err != nil {
			return fmt.Errorf("target %q endpoint invalid: %w", target.TargetID, err)
		}
		if target.Port < 1 || target.Port > 65535 {
			return fmt.Errorf("target %q port %d out of range [1, 65535]", target.TargetID, target.Port)
		}
		if strings.HasPrefix(target.User, "-") || !userPattern.MatchString(target.User) {
			return fmt.Errorf("target %q user %q is invalid", target.TargetID, target.User)
		}
		if strings.TrimSpace(target.CredentialRef) == "" || strings.HasPrefix(target.CredentialRef, "-") {
			return fmt.Errorf("target %q credential_ref %q is invalid", target.TargetID, target.CredentialRef)
		}
		if len(target.HostKeys) == 0 {
			return fmt.Errorf("target %q must specify at least one pinned host key", target.TargetID)
		}
		for kIdx, hk := range target.HostKeys {
			if err := validateHostKey(hk); err != nil {
				return fmt.Errorf("target %q host_keys[%d] invalid: %w", target.TargetID, kIdx, err)
			}
		}
		if len(target.AllowedOperations) == 0 {
			return fmt.Errorf("target %q must specify at least one allowed operation", target.TargetID)
		}
		seenOps := make(map[string]bool, len(target.AllowedOperations))
		for _, opID := range target.AllowedOperations {
			if seenOps[opID] {
				return fmt.Errorf("target %q has duplicate allowed_operation %q", target.TargetID, opID)
			}
			if _, ok := opsByID[opID]; !ok {
				return fmt.Errorf("target %q references unknown operation %q", target.TargetID, opID)
			}
			seenOps[opID] = true
		}
	}
	return nil
}

func validateEndpoint(endpoint string) error {
	if endpoint == "" {
		return fmt.Errorf("endpoint is empty")
	}
	if strings.HasPrefix(endpoint, "-") {
		return fmt.Errorf("endpoint must not start with '-'")
	}
	if strings.Contains(endpoint, "@") {
		return fmt.Errorf("endpoint must not contain '@'")
	}
	if strings.ContainsAny(endpoint, " \t\r\n/\\?*[]") {
		return fmt.Errorf("endpoint contains forbidden characters")
	}
	for _, r := range endpoint {
		if r < 0x21 || r > 0x7e {
			return fmt.Errorf("endpoint contains non-printable or non-ASCII character")
		}
	}
	// A hostname would be resolved by the local resolver immediately before
	// OpenSSH connects, so DNS could redirect the connection to a different
	// address than the approved inventory entry. Only literal addresses are
	// accepted; the pinned host key then authenticates that exact endpoint.
	addr, err := netip.ParseAddr(endpoint)
	if err != nil {
		return fmt.Errorf("endpoint must be a literal IP address: %w", err)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("endpoint must not carry an IPv6 zone")
	}
	return nil
}

func validateHostKey(line string) error {
	if strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("host key must be a single line")
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return fmt.Errorf("host key must have format '<keytype> <base64>'")
	}
	keyType, keyData := fields[0], fields[1]
	if strings.ContainsAny(keyType, "*?@") {
		return fmt.Errorf("host key type must not contain wildcards or markers")
	}
	if !allowedHostKeyTypes[keyType] {
		return fmt.Errorf("unsupported host key type %q", keyType)
	}
	decoded, err := base64.StdEncoding.DecodeString(keyData)
	if err != nil || len(decoded) == 0 {
		return fmt.Errorf("host key data is not valid base64")
	}
	// OpenSSH silently skips a known_hosts line it cannot parse, so a damaged
	// pin must fail here rather than leave the target with fewer usable keys.
	key, err := ssh.ParsePublicKey(decoded)
	if err != nil {
		return fmt.Errorf("host key data is not a complete SSH public key: %w", err)
	}
	if key.Type() != keyType {
		return fmt.Errorf("host key type %q does not match key data type %q", keyType, key.Type())
	}
	return nil
}

// ResolveCredentialPath maps a credential_ref to a verified local regular file path.
func ResolveCredentialPath(ref string, credentials map[string]string) (string, error) {
	if strings.TrimSpace(ref) == "" || strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid credential_ref %q", ref)
	}
	if len(credentials) == 0 {
		return "", fmt.Errorf("credential_ref %q has no configured mapping", ref)
	}
	path, ok := credentials[ref]
	if !ok || strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("credential_ref %q is not registered in operator credentials", ref)
	}
	if strings.HasPrefix(path, "-") {
		return "", fmt.Errorf("credential path for %q must not start with '-'", ref)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("credential file for %q unavailable: %w", ref, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("credential path for %q must be a regular file", ref)
	}
	return path, nil
}

func compileParamsSchema(operationID string, schema map[string]any) (*jsonschema.Schema, error) {
	compiler := jsonschema.NewCompiler()
	resource := fmt.Sprintf("hufu-ssh://operation/%s/params.json", operationID)
	if err := compiler.AddResource(resource, schema); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
}
