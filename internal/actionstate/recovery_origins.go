package actionstate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	RecoveryOriginsEnv  = "HUFU_RECOVERED_TASK_RUNS"
	inlineOriginsLimit  = 64 << 10
	fileOriginsLimit    = 1 << 20
	recoveryOriginsFile = ".recovery-origins.json"
)

// PrepareRecoveryOrigins passes a runtime-authorized grant to a local action.
// Trusted Go actions can read larger grants from their private staging root.
func PrepareRecoveryOrigins(workspace, runID, actionID string, origins map[string]string, trustedGo bool) (string, func(), error) {
	if origins == nil {
		origins = map[string]string{}
	}
	encoded, err := json.Marshal(origins, json.Deterministic(true))
	if err != nil {
		return "", nil, err
	}
	if len(encoded) <= inlineOriginsLimit {
		return string(encoded), func() {}, nil
	}
	if !trustedGo {
		return "", nil, errors.New("runtime action recovery origins exceed the 64 KiB environment limit")
	}
	if len(encoded) > fileOriginsLimit {
		return "", nil, errors.New("runtime action recovery origins exceed the 1 MiB file limit")
	}
	return stageRecoveryOrigins(workspace, runID, actionID, encoded)
}

func openRecoveryActionRoot(workspace, runID, actionID string) (*os.Root, error) {
	root, _, err := actionCheckpointRoot(workspace, runID, actionID)
	if err != nil {
		return nil, err
	}
	parent, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	return parent.OpenRoot(filepath.Join("runtime", "runs", runID, "actions", actionID))
}

func stageRecoveryOrigins(workspace, runID, actionID string, encoded []byte) (string, func(), error) {
	root, err := openRecoveryActionRoot(workspace, runID, actionID)
	if err != nil {
		return "", nil, err
	}
	file, err := root.OpenFile(recoveryOriginsFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = root.Close()
		return "", nil, err
	}
	cleanup := func() {
		_ = root.Remove(recoveryOriginsFile)
		_ = root.Close()
	}
	_, writeErr := file.Write(encoded)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		cleanup()
		return "", nil, err
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:]), cleanup, nil
}

func actionRecoveryOrigins(workspace, runID, actionID string) (map[string]string, error) {
	encoded := os.Getenv(RecoveryOriginsEnv)
	origins := map[string]string{}
	if encoded == "" {
		return origins, nil
	}
	if len(encoded) > inlineOriginsLimit {
		return nil, errors.New("runtime recovery origins exceed 64 KiB")
	}
	data := []byte(encoded)
	if digest, staged := strings.CutPrefix(encoded, "sha256:"); staged {
		var err error
		data, err = readRecoveryOrigins(workspace, runID, actionID, digest)
		if err != nil {
			return nil, err
		}
	}
	if err := json.Unmarshal(data, &origins); err != nil {
		return nil, fmt.Errorf("invalid runtime recovery origins: %w", err)
	}
	return origins, nil
}

func readRecoveryOrigins(workspace, runID, actionID, digest string) ([]byte, error) {
	if !validSourceSHA256(digest) {
		return nil, errors.New("invalid runtime recovery origins digest")
	}
	root, err := openRecoveryActionRoot(workspace, runID, actionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(recoveryOriginsFile)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > fileOriginsLimit {
		return nil, errors.New("invalid runtime recovery origins file")
	}
	file, err := root.Open(recoveryOriginsFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, fileOriginsLimit+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if len(data) > fileOriginsLimit || hex.EncodeToString(sum[:]) != digest {
		return nil, errors.New("runtime recovery origins file does not match its digest")
	}
	return data, nil
}
