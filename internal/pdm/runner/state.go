package runner

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	runnerStateFileName = "state.json"
	pendingJoinFileName = "pending-join.json"
	runnerTokenPrefix   = "pdp_runner_"
	dataDirPerm         = 0o700
	stateFilePerm       = 0o600
)

// RunnerState is the persisted runner identity and credential written atomically
// with mode 0600 inside the runner data directory.
type RunnerState struct {
	Server      string `json:"server"`
	Token       string `json:"token"`
	RunnerID    int64  `json:"runner_id"`
	JoinKeyHash string `json:"join_key_hash"`
}

// PendingJoin stores a generated token before calling /api/v1/runner/join so
// that a lost response can be retried idempotently with the same token without
// overwriting an existing state.json.
type PendingJoin struct {
	Server      string `json:"server"`
	Token       string `json:"token"`
	JoinKeyHash string `json:"join_key_hash"`
}

type stateStore struct {
	dir         string
	writeAtomic func(path string, data []byte, perm os.FileMode) error
}

func newStateStore(dir string) *stateStore {
	return &stateStore{
		dir:         dir,
		writeAtomic: writeFileAtomic,
	}
}

func (s *stateStore) statePath() string {
	return filepath.Join(s.dir, runnerStateFileName)
}

func (s *stateStore) pendingPath() string {
	return filepath.Join(s.dir, pendingJoinFileName)
}

func (s *stateStore) ensureDir() error {
	if err := os.MkdirAll(s.dir, dataDirPerm); err != nil {
		return fmt.Errorf("create runner data directory: %w", err)
	}
	if err := os.Chmod(s.dir, dataDirPerm); err != nil {
		return fmt.Errorf("set runner data directory permissions: %w", err)
	}
	return nil
}

func (s *stateStore) loadState() (*RunnerState, error) {
	data, err := os.ReadFile(s.statePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read runner state: %w", err)
	}
	var st RunnerState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse runner state: %w", err)
	}
	if strings.TrimSpace(st.Token) == "" || st.RunnerID <= 0 {
		return nil, errors.New("saved runner state is incomplete")
	}
	return &st, nil
}

func (s *stateStore) saveState(st RunnerState) error {
	if err := s.ensureDir(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(&st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode runner state: %w", err)
	}
	data = append(data, '\n')
	writer := s.writeAtomic
	if writer == nil {
		writer = writeFileAtomic
	}
	if err := writer(s.statePath(), data, stateFilePerm); err != nil {
		return fmt.Errorf("save runner state: %w", err)
	}
	return nil
}

func (s *stateStore) loadPending() (*PendingJoin, error) {
	data, err := os.ReadFile(s.pendingPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read pending join: %w", err)
	}
	var p PendingJoin
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, nil
	}
	if strings.TrimSpace(p.Token) == "" || strings.TrimSpace(p.JoinKeyHash) == "" {
		return nil, nil
	}
	return &p, nil
}

func (s *stateStore) savePending(p PendingJoin) error {
	if err := s.ensureDir(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(&p, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pending join: %w", err)
	}
	data = append(data, '\n')
	writer := s.writeAtomic
	if writer == nil {
		writer = writeFileAtomic
	}
	if err := writer(s.pendingPath(), data, stateFilePerm); err != nil {
		return fmt.Errorf("save pending join: %w", err)
	}
	return nil
}

func (s *stateStore) removePending() {
	_ = os.Remove(s.pendingPath())
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

func hashJoinKey(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:])
}

func generateRunnerToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate runner token: %w", err)
	}
	return runnerTokenPrefix + hex.EncodeToString(buf), nil
}
